// Formal Verification: Exhaustive explicit-state BFS model for LLGo's
// Concurrent Tri-Color GC Marking (STW1 Mark Setup -> Concurrent Parallel Mark
// with Hybrid Yuasa + Dijkstra Write Barrier & Allocate-Black -> STW2 Mark
// Termination with WB Flush, Stack Rescan, Residual Drain & Finalizer
// Resurrection -> Sweep).
//
// Model bounds & participants:
//   - 4 heap objects (Obj0..Obj3), each with 1 outgoing pointer slot.
//   - 2 goroutine stacks: root0 (initial goroutine G0) and root1 (newly spawned
//     goroutine G1).
//   - 1 mutator performing bounded concurrent pointer overwrites (both Dijkstra-
//     critical stack->black-heap stores and Yuasa-critical black-copy+delete
//     rewires), mid-cycle Allocate-Black object creation, goroutine spawn with
//     stack-slot transfer, and optional mid-cycle WB buffer flushes.
//   - 2 concurrent mark workers independently popping grey objects into private
//     local buffers (workerLocal[0..1]), scanning children, and marking Black.
//   - Finalizer resurrection at STW2: an unreachable finalized object (Obj2)
//     holding a child (Obj3) must resurrect BOTH Obj2 and Obj3 before Sweep.
//
// Verified invariants across every reachable state:
//  1. Zero Live-Object Loss: at Sweep/Done, every object reachable from root0,
//     root1, or any resurrected finalizer target is marked Black and surviving.
//  2. Zero Premature Sweep: no swept object is reachable from any root or from
//     any surviving object (zero dangling references).
//  3. Quiescent Termination: Sweep/Done is entered only when globalGray == 0,
//     workerLocal == [0, 0], and wbBuf == 0.
//  4. Zero Deadlocks: 100% of reachable states can reach Done (reverse BFS).
//  5. Scavenge-Before-Return: an explicit runtime.GC() waiter never observes
//     cycle completion while unlocked OS page free/scavenge is still in flight.
//  6. Non-Blocking Auto-GC: automatic GOMEMLIMIT/GOGC triggers are never blocked
//     while a previous cycle's detached OS spans are still scavenging unlocked.
//
// Fault-injection mutants (all verified CAUGHT with concrete counterexamples):
//  1. cmMutantDropYuasaOldShade:      omits Yuasa deletion (old-slot) WB shade.
//  2. cmMutantDropDijkstraNewShade:   omits Dijkstra insertion (new-ptr) WB shade.
//  3. cmMutantMissingAllocBlack:      allocates mid-cycle object White.
//  4. cmMutantSkipWBFlushAtSTW2:      skips per-M WB buffer flush in STW2.
//  5. cmMutantSkipSpawnedGStackScan:  skips STW2 rescan of spawned G1 stack.
//  6. cmMutantSkipFinalizerRedrain:   resurrects finalizer target without re-draining children.
//  7. cmMutantIgnoreWorkerLocalGray:  enters STW2/Sweep dropping worker 1's local grey work.
//  8. cmMutantReturnBeforeScavenge:   explicit runtime.GC() ignores gcScavengeInFlight.
//  9. cmMutantBlockAutoGCWhileScav:   holds gcInProgress/gcConcState across unlocked scavenge.
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type cmColor uint8

const (
	cmWhite cmColor = iota
	cmGray
	cmBlack
)

type cmCycleState uint8

const (
	cmIdle cmCycleState = iota
	cmSTW1
	cmConcMark
	cmSTW2Flush
	cmSTW2Finalizer
	cmSweep
	cmScavenge
	cmDone
)

const cmNoObj int8 = -1

type cmMutant uint8

const (
	cmMutantNone cmMutant = iota
	cmMutantDropYuasaOldShade
	cmMutantDropDijkstraNewShade
	cmMutantMissingAllocBlack
	cmMutantSkipWBFlushAtSTW2
	cmMutantSkipSpawnedGStackScan
	cmMutantSkipFinalizerRedrain
	cmMutantIgnoreWorkerLocalGray
	cmMutantReturnBeforeScavenge
	cmMutantBlockAutoGCWhileScav
)

type cmScenario uint8

const (
	cmScenHybridRewireAndSpawn cmScenario = iota
	cmScenDijkstraStackToBlack
	cmScenYuasaCopyAndDelete
	cmScenMidAllocBlack
	cmScenFinalizerResurrect
)

type cmState struct {
	cycle cmCycleState

	// Heap graph (4 objects: 0..3, each with 1 outgoing pointer field).
	root0          int8
	root1          int8
	g1Spawned      bool
	ptr            [4]int8
	color          [4]cmColor
	allocated      [4]bool
	swept          [4]bool
	hasFin         [4]bool
	finResurrected [4]bool

	// Write barrier & mutator action bounds.
	wbEnabled     bool
	wbBufMask     uint8
	mutDidRewire  bool
	mutDidAlloc   bool
	mutDidSpawn   bool
	stw2WBFlushed bool
	stw2StacksRes bool
	finProcessed  bool

	// Lock-free global grey queue and 2 independent concurrent worker buffers.
	globalGrayMask uint8
	workerLocal    [2]uint8

	// Post-STW2 unlocked OS page free/scavenge, explicit runtime.GC() waiter,
	// and overlapping automatic GOMEMLIMIT/GOGC trigger state.
	scavInFlight   uint8
	gcLockHeld     bool
	autoGCStarted  bool
	autoGCBlocked  bool
	waiterReturned bool
}

func (s cmState) reachableMask() uint8 {
	var seen uint8
	visit := func(start int8) {
		cur := start
		for cur != cmNoObj && (seen&(1<<uint(cur))) == 0 {
			seen |= 1 << uint(cur)
			cur = s.ptr[cur]
		}
	}
	visit(s.root0)
	if s.g1Spawned {
		visit(s.root1)
	}
	for i := range 4 {
		if s.finResurrected[i] {
			visit(int8(i))
		}
	}
	return seen
}

func (s cmState) checkInvariants() string {
	if s.waiterReturned && s.scavInFlight > 0 {
		return "Invariant 5 (Premature GC Return): explicit runtime.GC() waiter returned while gcScavengeInFlight > 0"
	}
	if s.autoGCBlocked {
		return "Invariant 6 (Auto-GC Starvation): automatic GOMEMLIMIT/GOGC trigger blocked while unlocked OS scavenge was in flight"
	}
	if s.cycle == cmSweep || s.cycle == cmScavenge || s.cycle == cmDone {
		// Invariant 3: Quiescent termination.
		if s.globalGrayMask != 0 || s.workerLocal[0] != 0 || s.workerLocal[1] != 0 || s.wbBufMask != 0 {
			return fmt.Sprintf("Invariant 3 (Quiescent Termination): cycle=%d with residual work (global=%04b w0=%04b w1=%04b wb=%04b)",
				s.cycle, s.globalGrayMask, s.workerLocal[0], s.workerLocal[1], s.wbBufMask)
		}
		// Invariant 1: Zero live-object loss.
		reach := s.reachableMask()
		for i := range 4 {
			if (reach & (1 << uint(i))) != 0 {
				if s.color[i] != cmBlack {
					return fmt.Sprintf("Invariant 1 (Live-Object Loss): reachable Obj%d left color=%d (want Black) root0=%d root1=%d ptr=%v colors=%v finRes=%v",
						i, s.color[i], s.root0, s.root1, s.ptr, s.color, s.finResurrected)
				}
				if s.swept[i] {
					return fmt.Sprintf("Invariant 2 (Premature Sweep): reachable Obj%d was swept! root0=%d root1=%d ptr=%v",
						i, s.root0, s.root1, s.ptr)
				}
			}
		}
	}
	if s.cycle == cmDone {
		// Invariant 2: Zero dangling pointers from any surviving object to a swept object.
		for i := range 4 {
			if s.allocated[i] && !s.swept[i] {
				if dst := s.ptr[i]; dst != cmNoObj && s.swept[dst] {
					return fmt.Sprintf("Invariant 2 (Premature Sweep): surviving Obj%d points to swept Obj%d!", i, dst)
				}
			}
		}
	}
	return ""
}

func cmShadeDirect(s *cmState, id int8) {
	if id == cmNoObj || !s.allocated[id] || s.color[id] != cmWhite {
		return
	}
	s.color[id] = cmGray
	s.globalGrayMask |= 1 << uint(id)
}

func cmShadeToWBBuf(s *cmState, id int8) {
	if id == cmNoObj || !s.allocated[id] {
		return
	}
	s.wbBufMask |= 1 << uint(id)
}

type cmEdge struct {
	label string
	next  cmState
}

func cmNextStates(s cmState, scen cmScenario, mut cmMutant) []cmEdge {
	var out []cmEdge
	add := func(label string, ns cmState) { out = append(out, cmEdge{label, ns}) }

	switch s.cycle {
	case cmIdle:
		ns := s
		ns.cycle = cmSTW1
		add("GC:enterSTW1", ns)

	case cmSTW1:
		// Mark Setup (brief STW1): enable hybrid WB + allocate-black, scan initial
		// roots (root0 and any already-running G1), seed globalGray, resume world.
		ns := s
		ns.wbEnabled = true
		cmShadeDirect(&ns, ns.root0)
		if ns.g1Spawned {
			cmShadeDirect(&ns, ns.root1)
		}
		ns.cycle = cmConcMark
		add("STW1:enableWB_seedRoots->ConcMark", ns)

	case cmConcMark:
		// 1. Scenario-specific mutator actions during concurrent marking.
		switch scen {
		case cmScenHybridRewireAndSpawn:
			// Classic tri-color overwrite: install Obj2 under Obj0 (possibly Black)
			// while deleting Obj1 -> Obj2, with hybrid Yuasa + Dijkstra WB.
			if !s.mutDidRewire && s.ptr[0] == 1 && s.ptr[1] == 2 {
				ns := s
				old0, old1 := ns.ptr[0], ns.ptr[1]
				ns.ptr[0] = 2
				ns.ptr[1] = cmNoObj
				ns.mutDidRewire = true
				if ns.wbEnabled {
					if mut != cmMutantDropYuasaOldShade {
						cmShadeToWBBuf(&ns, old0)
						cmShadeToWBBuf(&ns, old1)
					}
					if mut != cmMutantDropDijkstraNewShade {
						cmShadeToWBBuf(&ns, 2)
					}
				}
				add("Mut:rewire(Obj0->Obj2,Obj1->nil)+HybridWB", ns)
			}
			// Spawn goroutine G1 transferring Obj3 (unbarriered runtime handoff
			// onto G1's stack root1) so STW2 stack rescan must discover root1.
			if !s.mutDidSpawn && !s.g1Spawned && s.allocated[3] {
				ns := s
				ns.g1Spawned = true
				ns.root1 = 3
				ns.mutDidSpawn = true
				add("Mut:spawnG1(root1=Obj3)", ns)
			}

		case cmScenDijkstraStackToBlack:
			// Isolates Dijkstra new-ptr shade: Obj2 lives on G1 stack (root1=2),
			// Obj0.ptr is currently nil (so Yuasa sees old=nil). Mutator stores
			// Obj0.ptr = Obj2 (into already-Black Obj0!) and clears root1 = nil!
			// Note: Obj2 starts White because it was placed on G1 right after STW1
			// via an unbarriered stack slot move before G1 was scanned.
			if !s.mutDidSpawn && !s.g1Spawned {
				ns := s
				ns.g1Spawned = true
				ns.root1 = 2
				ns.mutDidSpawn = true
				add("Mut:spawnG1(root1=Obj2)", ns)
			}
			if s.g1Spawned && s.root1 == 2 && !s.mutDidRewire && s.ptr[0] == cmNoObj {
				ns := s
				old0 := ns.ptr[0]
				ns.ptr[0] = 2
				ns.root1 = cmNoObj
				ns.mutDidRewire = true
				if ns.wbEnabled {
					if mut != cmMutantDropYuasaOldShade {
						cmShadeToWBBuf(&ns, old0) // nil: no-op
					}
					if mut != cmMutantDropDijkstraNewShade {
						cmShadeToWBBuf(&ns, 2) // Dijkstra saves Obj2!
					}
				}
				add("Mut:store(Obj0.ptr=Obj2,root1=nil)+HybridWB", ns)
			}

		case cmScenYuasaCopyAndDelete:
			// Isolates Yuasa old-ptr shade: mutator copies Obj2 from Obj1 into
			// Black Obj0 (modeling an internal black-allocated slice/struct copy
			// without Dijkstra on Obj0) and deletes Obj1.ptr = nil (running Yuasa
			// on old Obj1.ptr = Obj2).
			if !s.mutDidRewire && s.ptr[1] == 2 && s.color[0] == cmBlack {
				ns := s
				old1 := ns.ptr[1]
				ns.ptr[0] = 2       // copy into Black Obj0
				ns.ptr[1] = cmNoObj // delete edge Obj1 -> Obj2
				ns.mutDidRewire = true
				if ns.wbEnabled && mut != cmMutantDropYuasaOldShade {
					cmShadeToWBBuf(&ns, old1) // Yuasa saves Obj2!
				}
				add("Mut:copyToBlack(Obj0->Obj2)&delete(Obj1->nil)+YuasaWB", ns)
			}

		case cmScenMidAllocBlack:
			// Mid-cycle allocation of Obj3 (Allocate-Black!) installed directly
			// under Black Obj0 (old Obj0.ptr shaded via Yuasa).
			if !s.mutDidAlloc && !s.allocated[3] {
				ns := s
				ns.allocated[3] = true
				ns.ptr[3] = cmNoObj
				if mut == cmMutantMissingAllocBlack {
					ns.color[3] = cmWhite
				} else {
					ns.color[3] = cmBlack
				}
				old0 := ns.ptr[0]
				ns.ptr[0] = 3
				ns.mutDidAlloc = true
				if ns.wbEnabled && mut != cmMutantDropYuasaOldShade {
					cmShadeToWBBuf(&ns, old0)
				}
				add("Mut:allocBlack(Obj3)&attach(Obj0->Obj3)", ns)
			}

		case cmScenFinalizerResurrect:
			// Obj2 is unreachable from root0, has a finalizer, and points to Obj3.
			// Mutator may concurrently rewire root0 -> Obj0 -> Obj1 (normal work).
			if !s.mutDidRewire && s.ptr[0] == 1 {
				ns := s
				old0 := ns.ptr[0]
				ns.ptr[0] = cmNoObj
				ns.mutDidRewire = true
				if ns.wbEnabled && mut != cmMutantDropYuasaOldShade {
					cmShadeToWBBuf(&ns, old0)
				}
				add("Mut:drop(Obj0->Obj1)+YuasaWB", ns)
			}
		}

		// 2. Optional mid-cycle mutator WB buffer flush (models gcWBFlushM).
		if s.wbBufMask != 0 {
			ns := s
			for i := range 4 {
				if (ns.wbBufMask & (1 << uint(i))) != 0 {
					cmShadeDirect(&ns, int8(i))
				}
			}
			ns.wbBufMask = 0
			add("Mut:midCycleFlushWBBuf", ns)
		}

		// 3. Two independent concurrent mark workers: pop from globalGray into
		//    workerLocal[w], or scan an object in workerLocal[w] -> mark Black.
		for w := range 2 {
			if s.workerLocal[w] == 0 {
				for i := range 4 {
					bit := uint8(1 << uint(i))
					if (s.globalGrayMask & bit) != 0 {
						ns := s
						ns.globalGrayMask &^= bit
						ns.workerLocal[w] |= bit
						add(fmt.Sprintf("W%d:popGray(Obj%d)", w, i), ns)
					}
				}
			} else {
				for i := range 4 {
					bit := uint8(1 << uint(i))
					if (s.workerLocal[w] & bit) != 0 {
						ns := s
						ns.workerLocal[w] &^= bit
						ns.color[i] = cmBlack
						cmShadeDirect(&ns, ns.ptr[i])
						add(fmt.Sprintf("W%d:scanAndBlacken(Obj%d)", w, i), ns)
					}
				}
			}
		}

		// 4. Termination check -> enter STW2 when globalGray == 0 and all workers
		//    are idle (mutant cmMutantIgnoreWorkerLocalGray ignores worker 1!).
		workersIdle := s.workerLocal[0] == 0 && (s.workerLocal[1] == 0 || mut == cmMutantIgnoreWorkerLocalGray)
		if s.globalGrayMask == 0 && workersIdle {
			ns := s
			ns.cycle = cmSTW2Flush
			add("GC:enterSTW2", ns)
		}

	case cmSTW2Flush:
		// Step 1: Flush per-M WB buffers (unless mutant skips WB flush!).
		if !s.stw2WBFlushed {
			ns := s
			ns.stw2WBFlushed = true
			if mut != cmMutantSkipWBFlushAtSTW2 {
				for i := range 4 {
					if (ns.wbBufMask & (1 << uint(i))) != 0 {
						cmShadeDirect(&ns, int8(i))
					}
				}
				ns.wbBufMask = 0
			}
			add("STW2:flushPerMWBBuf", ns)
			return out
		}
		// Step 2: Re-scan live goroutine stacks (root0 and spawned G1 root1).
		if !s.stw2StacksRes {
			ns := s
			ns.stw2StacksRes = true
			cmShadeDirect(&ns, ns.root0)
			if ns.g1Spawned && mut != cmMutantSkipSpawnedGStackScan {
				cmShadeDirect(&ns, ns.root1)
			}
			add("STW2:rescanLiveStacks", ns)
			return out
		}
		// Step 3: Drain residual globalGray work to quiescence inside STW2.
		if s.globalGrayMask != 0 {
			for i := range 4 {
				bit := uint8(1 << uint(i))
				if (s.globalGrayMask & bit) != 0 {
					ns := s
					ns.globalGrayMask &^= bit
					ns.color[i] = cmBlack
					cmShadeDirect(&ns, ns.ptr[i])
					add(fmt.Sprintf("STW2:drainGray(Obj%d)", i), ns)
					return out
				}
			}
		}
		// Step 4: Proceed to finalizer processing inside STW2.
		ns := s
		ns.cycle = cmSTW2Finalizer
		add("STW2:enterFinalizerPass", ns)

	case cmSTW2Finalizer:
		if !s.finProcessed {
			ns := s
			ns.finProcessed = true
			for i := range 4 {
				if ns.allocated[i] && ns.hasFin[i] && ns.color[i] == cmWhite {
					ns.finResurrected[i] = true
					ns.hasFin[i] = false
					if mut == cmMutantSkipFinalizerRedrain {
						// BUG: marks Obj2 Black without queueing its children for re-drain!
						ns.color[i] = cmBlack
					} else {
						cmShadeDirect(&ns, int8(i))
					}
				}
			}
			add("STW2:resurrectFinalizers", ns)
			return out
		}
		// Re-drain resurrected finalizer object graphs to quiescence!
		if s.globalGrayMask != 0 {
			for i := range 4 {
				bit := uint8(1 << uint(i))
				if (s.globalGrayMask & bit) != 0 {
					ns := s
					ns.globalGrayMask &^= bit
					ns.color[i] = cmBlack
					cmShadeDirect(&ns, ns.ptr[i])
					add(fmt.Sprintf("STW2:redrainFinalizer(Obj%d)", i), ns)
					return out
				}
			}
		}
		ns := s
		ns.wbEnabled = false
		ns.cycle = cmSweep
		add("STW2:disableWB->Sweep", ns)

	case cmSweep:
		ns := s
		for i := range 4 {
			if ns.allocated[i] && ns.color[i] == cmWhite {
				ns.swept[i] = true
			}
		}
		// Increment gcScavengeInFlight before releasing gcConcState/gcInProgress
		// and resuming the world; only Mutant9 holds gcLockHeld across scavenge.
		ns.scavInFlight = 1
		ns.gcLockHeld = (mut == cmMutantBlockAutoGCWhileScav)
		ns.cycle = cmScavenge
		add("Sweep:reclaimWhite_incScavInFlight_resumeWorld->Scavenge", ns)

	case cmScavenge:
		// Automatic GOMEMLIMIT/GOGC trigger arriving while unlocked OS scavenge runs.
		if s.scavInFlight > 0 && !s.autoGCStarted && !s.autoGCBlocked {
			ns := s
			if s.gcLockHeld {
				ns.autoGCBlocked = true
				add("AutoGC:blockedByHeldGCLockDuringScavenge", ns)
			} else {
				ns.autoGCStarted = true
				add("AutoGC:startNextCycleDuringScavenge", ns)
			}
		}
		// Explicit runtime.GC() waiter polling completion.
		if s.scavInFlight > 0 && !s.waiterReturned && mut == cmMutantReturnBeforeScavenge {
			ns := s
			ns.waiterReturned = true
			add("Waiter:ignoreScavInFlight->returnGC", ns)
		}
		if s.scavInFlight > 0 {
			ns := s
			ns.scavInFlight = 0
			ns.gcLockHeld = false
			add("GC:finishUnlockedScavenge->decScavInFlight", ns)
			return out
		}
		ns := s
		ns.waiterReturned = true
		ns.cycle = cmDone
		add("Waiter:observeScavInFlightZero->Done", ns)
	}

	return out
}

func exploreConcurrentMarkBFS(init cmState, scen cmScenario, mut cmMutant) (states int, viol string, trace []string) {
	type parentRec struct {
		prev  cmState
		label string
		has   bool
	}
	visited := map[cmState]parentRec{init: {}}
	queue := []cmState{init}
	revAdj := make(map[cmState][]cmState)
	var terminals []cmState

	traceOf := func(st cmState) []string {
		var rev []string
		cur := st
		for {
			pr := visited[cur]
			if !pr.has {
				break
			}
			rev = append(rev, pr.label)
			cur = pr.prev
		}
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		return rev
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if v := cur.checkInvariants(); v != "" {
			return len(visited), v, traceOf(cur)
		}
		if cur.cycle == cmDone {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range cmNextStates(cur, scen, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = parentRec{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	// Reverse BFS from all Done states to prove zero deadlocks.
	canFinish := make(map[cmState]bool, len(visited))
	rqueue := append([]cmState(nil), terminals...)
	for _, ts := range terminals {
		canFinish[ts] = true
	}
	for head := 0; head < len(rqueue); head++ {
		cur := rqueue[head]
		for _, prev := range revAdj[cur] {
			if !canFinish[prev] {
				canFinish[prev] = true
				rqueue = append(rqueue, prev)
			}
		}
	}
	for _, st := range queue {
		if !canFinish[st] {
			return len(visited), "Invariant 4 (Deadlock): reachable state cannot reach Done", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalConcurrentGCMarkSafety exhaustively verifies LLGo's concurrent
// tri-color GC marking protocol across 5 scenarios (hybrid rewire + goroutine
// spawn, Dijkstra stack-to-black-heap, Yuasa copy+delete, mid-cycle allocate-
// black, and finalizer resurrection) and proves all 7 realistic fault-injection
// mutants are caught with concrete counterexamples.
func TestFormalConcurrentGCMarkSafety(t *testing.T) {
	initHybridRewire := cmState{
		cycle:     cmIdle,
		root0:     0,
		root1:     cmNoObj,
		ptr:       [4]int8{1, 2, cmNoObj, cmNoObj},
		allocated: [4]bool{true, true, true, true},
	}
	initDijkstra := cmState{
		cycle:     cmIdle,
		root0:     0,
		root1:     cmNoObj,
		ptr:       [4]int8{cmNoObj, cmNoObj, cmNoObj, cmNoObj},
		allocated: [4]bool{true, false, true, false},
	}
	initYuasa := cmState{
		cycle:     cmIdle,
		root0:     0,
		root1:     cmNoObj,
		ptr:       [4]int8{1, 2, cmNoObj, cmNoObj},
		allocated: [4]bool{true, true, true, false},
	}
	initMidAlloc := cmState{
		cycle:     cmIdle,
		root0:     0,
		root1:     cmNoObj,
		ptr:       [4]int8{1, cmNoObj, cmNoObj, cmNoObj},
		allocated: [4]bool{true, true, false, false},
	}
	initFinalizer := cmState{
		cycle:     cmIdle,
		root0:     0,
		root1:     cmNoObj,
		ptr:       [4]int8{1, cmNoObj, 3, cmNoObj},
		allocated: [4]bool{true, true, true, true},
		hasFin:    [4]bool{false, false, true, false},
	}

	totalStates := 0
	for _, tc := range []struct {
		name string
		scen cmScenario
		init cmState
	}{
		{"HybridRewireAndSpawnG1", cmScenHybridRewireAndSpawn, initHybridRewire},
		{"DijkstraStackToBlackHeap", cmScenDijkstraStackToBlack, initDijkstra},
		{"YuasaCopyAndDelete", cmScenYuasaCopyAndDelete, initYuasa},
		{"MidCycleAllocateBlack", cmScenMidAllocBlack, initMidAlloc},
		{"FinalizerResurrectionRedrain", cmScenFinalizerResurrect, initFinalizer},
	} {
		t.Run("Clean_"+tc.name, func(t *testing.T) {
			n, viol, tr := exploreConcurrentMarkBFS(tc.init, tc.scen, cmMutantNone)
			totalStates += n
			if viol != "" {
				t.Fatalf("clean model %s failed (%d states): %s\ntrace: %s",
					tc.name, n, viol, strings.Join(tr, " -> "))
			}
			t.Logf("Clean_%s PASSED: %d reachable states, 0 violations, 100%% Done-reachable", tc.name, n)
		})
	}
	t.Logf("Total clean concurrent GC mark states explored: %d (0 violations)", totalStates)

	mutants := []struct {
		name      string
		scen      cmScenario
		init      cmState
		mut       cmMutant
		wantMatch string
	}{
		{"Mutant1_DropYuasaOldShade", cmScenYuasaCopyAndDelete, initYuasa, cmMutantDropYuasaOldShade, "Invariant 1"},
		{"Mutant2_DropDijkstraNewShade", cmScenDijkstraStackToBlack, initDijkstra, cmMutantDropDijkstraNewShade, "Invariant 1"},
		{"Mutant3_MissingAllocBlack", cmScenMidAllocBlack, initMidAlloc, cmMutantMissingAllocBlack, "Invariant 1"},
		{"Mutant4_SkipWBFlushAtSTW2", cmScenDijkstraStackToBlack, initDijkstra, cmMutantSkipWBFlushAtSTW2, "Invariant 3"},
		{"Mutant5_SkipSpawnedGStackScan", cmScenHybridRewireAndSpawn, initHybridRewire, cmMutantSkipSpawnedGStackScan, "Invariant 1"},
		{"Mutant6_SkipFinalizerRedrain", cmScenFinalizerResurrect, initFinalizer, cmMutantSkipFinalizerRedrain, "Invariant 1"},
		{"Mutant7_IgnoreWorkerLocalGray", cmScenHybridRewireAndSpawn, initHybridRewire, cmMutantIgnoreWorkerLocalGray, "Invariant 3"},
		{"Mutant8_ReturnBeforeScavenge", cmScenFinalizerResurrect, initFinalizer, cmMutantReturnBeforeScavenge, "Invariant 5"},
		{"Mutant9_BlockAutoGCWhileScav", cmScenFinalizerResurrect, initFinalizer, cmMutantBlockAutoGCWhileScav, "Invariant 6"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreConcurrentMarkBFS(tc.init, tc.scen, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, n)
			}
			if !strings.Contains(viol, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want substring %q", tc.name, viol, tc.wantMatch)
			}
			t.Logf("CAUGHT %s (%d states): %s\n  counterexample (%d steps): %s",
				tc.name, n, viol, len(tr), strings.Join(tr, " -> "))
		})
	}
}
