// Formal Verification (Group 6): Exhaustive explicit-state BFS model for
// NewGen's Concurrent Tri-Color Hybrid Write Barrier (Yuasa Deletion + Dijkstra
// Insertion), Per-M Buffered WB Flush at STW2, Atomic Allocation Visibility
// (`inAlloc` guard + Allocate-Black), and Parallel Mark Termination.
//
// Model bounds & assumptions:
//   - Small heap with 3 objects (Obj0, Obj1, Obj2):
//   - Initially root -> Obj0, Obj0.next -> Obj1, Obj1.next -> Obj2 (all White).
//   - Obj2 may also be freshly allocated mid-cycle via a 2-step allocation
//     (HalfInit -> Published Black) guarded by `inAlloc`.
//   - Participants: 1 mutator (performs pointer rewiring + buffered hybrid WB +
//     optional 2-step allocation), 1 GC collector (STW1 -> ConcMark -> STW2Flush -> Done),
//     and 1 parallel mark helper worker (steals from global gray queue into local
//     unshared buffer before scanning and marking Black).
//   - 4 KiB chunk buffer size is abstracted to a bounded per-M WB bitset (checked
//     separately in runtime implementation tests).
//
// Verified properties:
//  1. Atomic Allocation Visibility: STW1 and STW2 NEVER observe an object in HalfInit.
//  2. STW2 Mark Completeness (Main Theorem): Once STW2 flushes per-M WB buffers and
//     all gray work (global + worker local) drains, EVERY object reachable from roots
//     in the final heap graph is marked Black (zero lost live objects).
//  3. Termination Soundness: Mark phase declares Done ONLY when globalGray == 0,
//     workerLocal == 0, AND per-M wbBuf == 0.
//  4. Reachability of Done from every reachable state.
//
// Negative mutants (Criterion #2):
//   - Mutant 1: Allocation omits `inAlloc` guard -> STW observes HalfInit object.
//   - Mutant 2: Write barrier omits Yuasa deletion + Dijkstra insertion -> live white
//     object hidden in a black object is missed at STW2!
//   - Mutant 3: STW2 skips flushing buffered per-M WB entries -> live object left White!
//   - Mutant 4: Termination check ignores helper's local gray buffer -> premature Done!
package gc_test

import (
	"fmt"
	"strings"
	"testing"
)

type gcColor uint8

const (
	colWhite gcColor = iota
	colGray
	colBlack
)

type gcPhase uint8

const (
	phIdle gcPhase = iota
	phSTW1
	phConcMark
	phSTW2Flush
	phDone
)

const noObj int8 = -1

type wbState struct {
	phase gcPhase

	// Heap topology (3 objects: 0, 1, 2; each has 1 outgoing pointer field)
	root      int8
	ptr       [3]int8
	color     [3]gcColor
	allocated [3]bool
	halfInit  [3]bool // true between alloc step 1 and publication step 2

	// Mutator guards & buffered write barrier (bitmask of buffered object IDs)
	inAlloc     bool
	wbEnabled   bool
	wbBufMask   uint8 // per-M buffered WB entries not yet flushed to globalGray
	mutDidEdit  bool  // bound: at most 1 pointer mutation during ConcMark
	mutDidAlloc bool  // bound: at most 1 mid-cycle allocation of Obj2

	// Parallel mark worklists (bitmasks of object IDs 0..2)
	globalGrayMask  uint8
	workerLocalMask uint8 // helper's private unshared gray work
}

type wbMutant uint8

const (
	wbMutantNone wbMutant = iota
	wbMutantNoInAllocGuard
	wbMutantNoWriteBarrier
	wbMutantSkipSTW2Flush
	wbMutantIgnoreWorkerLocal
	wbMutantAllocWhiteDuringConcMark // Allocates Obj2 White (instead of Black) and publishes it under Black Obj0!
)

func (s wbState) reachableMask() uint8 {
	var seen uint8
	cur := s.root
	for cur != noObj && (seen&(1<<uint(cur))) == 0 {
		seen |= 1 << uint(cur)
		cur = s.ptr[cur]
	}
	return seen
}

func (s wbState) checkInvariants() string {
	// Property 1: STW NEVER observes a half-initialized object.
	if s.phase == phSTW1 || s.phase == phSTW2Flush {
		for i := range 3 {
			if s.halfInit[i] {
				return fmt.Sprintf("Property 1 (Atomic Alloc): STW (phase=%d) observed HalfInit Obj%d", s.phase, i)
			}
		}
	}

	// Property 2 & 3: At phDone, all work queues MUST be empty AND every reachable object MUST be Black.
	if s.phase == phDone {
		if s.globalGrayMask != 0 || s.workerLocalMask != 0 || s.wbBufMask != 0 {
			return fmt.Sprintf("Property 3 (Termination): Done with residual work (global=%b, workerLocal=%b, wbBuf=%b)",
				s.globalGrayMask, s.workerLocalMask, s.wbBufMask)
		}
		reach := s.reachableMask()
		for i := range 3 {
			if (reach&(1<<uint(i))) != 0 && s.color[i] != colBlack {
				return fmt.Sprintf("Property 2 (STW2 Completeness): reachable Obj%d left %d (not Black) at Done! root=%d ptr=%v colors=%v",
					i, s.color[i], s.root, s.ptr, s.color)
			}
		}
	}
	return ""
}

type wbEdge struct {
	label string
	next  wbState
}

func shadeGray(s *wbState, id int8, toWBBuf bool) {
	if id == noObj || !s.allocated[id] || s.color[id] != colWhite {
		return
	}
	if toWBBuf {
		s.wbBufMask |= 1 << uint(id)
	} else {
		s.color[id] = colGray
		s.globalGrayMask |= 1 << uint(id)
	}
}

func wbNextStates(s wbState, mut wbMutant) []wbEdge {
	var out []wbEdge
	add := func(l string, ns wbState) { out = append(out, wbEdge{l, ns}) }

	switch s.phase {
	case phIdle:
		// Mutator may start a 2-step allocation of Obj2 before STW1.
		if !s.mutDidAlloc && !s.inAlloc && !s.allocated[2] {
			ns := s
			ns.inAlloc = true
			ns.halfInit[2] = true
			add("Mut:beginAlloc(Obj2,inAlloc=1)", ns)
		}
		if s.inAlloc && s.halfInit[2] {
			ns := s
			ns.halfInit[2] = false
			ns.allocated[2] = true
			ns.ptr[2] = noObj
			ns.inAlloc = false
			ns.mutDidAlloc = true
			add("Mut:finishAlloc(Obj2,inAlloc=0)", ns)
		}
		// Collector enters STW1 (blocked while inAlloc unless mutant drops guard).
		if !s.inAlloc || mut == wbMutantNoInAllocGuard {
			ns := s
			ns.phase = phSTW1
			add("GC:enterSTW1", ns)
		}

	case phSTW1:
		// Enable hybrid WB + allocate-black, scan root -> gray, resume mutator in ConcMark.
		ns := s
		ns.wbEnabled = true
		shadeGray(&ns, ns.root, false)
		ns.phase = phConcMark
		add("GC:STW1_enableWB_scanRoots->ConcMark", ns)

	case phConcMark:
		// 1. Mutator 2-step allocation during ConcMark (allocate-black!).
		if !s.mutDidAlloc && !s.inAlloc && !s.allocated[2] {
			ns := s
			ns.inAlloc = true
			ns.halfInit[2] = true
			add("Mut:concBeginAlloc(Obj2)", ns)
		}
		if s.inAlloc && s.halfInit[2] {
			ns := s
			ns.halfInit[2] = false
			ns.allocated[2] = true
			ns.ptr[2] = noObj
			if mut == wbMutantAllocWhiteDuringConcMark {
				// BUG: allocates Obj2 WHITE during ConcMark instead of Allocate-Black!
				ns.color[2] = colWhite
			} else {
				ns.color[2] = colBlack // Allocate-Black during concurrent mark!
			}
			// Publish newly allocated Obj2 directly into the reachable heap graph (Obj0.ptr = Obj2),
			// relying on Allocate-Black (with Yuasa shading of overwritten old Obj0.ptr)!
			old0 := ns.ptr[0]
			ns.ptr[0] = 2
			if ns.wbEnabled && mut != wbMutantNoWriteBarrier {
				shadeGray(&ns, old0, true) // Yuasa deletion barrier for overwritten old slot
			}
			ns.inAlloc = false
			ns.mutDidAlloc = true
			add("Mut:concFinishAllocAndPublish(Obj0->Obj2)", ns)
		}

		// 2. Mutator pointer mutation (classic tri-color hazard: move white Obj1
		//    under already-Black Obj0 while breaking the edge from gray/other holder,
		//    OR rewire Obj0.ptr = Obj2 / root = Obj1).
		if !s.mutDidEdit && !s.inAlloc {
			// Classic hazard A: Obj0 (possibly already Black) points to Obj1 (White),
			// while Obj1's old parent edge is overwritten! Specifically:
			// Initially root->0, 0->1, 1->2 (if 2 allocated), OR root->0, 0->noObj and 1->0:
			// Test rewiring: Obj0.ptr = Obj1.ptr (bypassing Obj1) AND root = Obj1 (or Obj0.ptr = Obj2, Obj1.ptr = noObj).
			// Specifically, model BOTH:
			//   (a) Insert white Obj2 into Black Obj0 while deleting Obj1.ptr -> Obj2!
			//       (When Obj0 is Black, Obj1 is Gray, Obj2 is White: Obj0.ptr = Obj2; Obj1.ptr = noObj!)
			if s.allocated[2] && s.ptr[1] == 2 && s.ptr[0] == 1 {
				ns := s
				old0 := ns.ptr[0]
				old1 := ns.ptr[1]
				ns.ptr[0] = 2     // insert Obj2 into Obj0 (may be Black!)
				ns.ptr[1] = noObj // delete edge Obj1 -> Obj2!
				ns.mutDidEdit = true
				if ns.wbEnabled && mut != wbMutantNoWriteBarrier {
					// Hybrid WB: shade BOTH old overwritten slots (Yuasa) AND new target (Dijkstra) into per-M wbBuf!
					shadeGray(&ns, old0, true)
					shadeGray(&ns, 2, true)
					shadeGray(&ns, old1, true)
				}
				add("Mut:rewire(Obj0->Obj2,Obj1->nil)+HybridWB", ns)
			}
			//   (b) Even simpler single-slot overwrite: root = Obj1 (old=Obj0, new=Obj1), Obj0.ptr = noObj.
			if s.root == 0 && s.ptr[0] == 1 {
				ns := s
				oldRoot := ns.root
				old0 := ns.ptr[0]
				ns.root = 1
				ns.ptr[0] = noObj
				ns.mutDidEdit = true
				if ns.wbEnabled && mut != wbMutantNoWriteBarrier {
					shadeGray(&ns, oldRoot, true)
					shadeGray(&ns, 1, true)
					shadeGray(&ns, old0, true)
				}
				add("Mut:rewire(root->Obj1,Obj0->nil)+HybridWB", ns)
			}
		}

		// 3. Collector pops one gray object from globalGray, scans its ptr field, marks Black.
		for i := range 3 {
			bit := uint8(1 << uint(i))
			if (s.globalGrayMask & bit) != 0 {
				ns := s
				ns.globalGrayMask &^= bit
				ns.color[i] = colBlack
				shadeGray(&ns, ns.ptr[i], false)
				add(fmt.Sprintf("GC:markBlack(Obj%d)", i), ns)

				// 4. Or parallel helper steals this gray object into its private workerLocalMask!
				nsSteal := s
				nsSteal.globalGrayMask &^= bit
				nsSteal.workerLocalMask |= bit
				add(fmt.Sprintf("Helper:stealToLocal(Obj%d)", i), nsSteal)
			}
		}

		// 5. Parallel helper processes one object from its private workerLocalMask.
		for i := range 3 {
			bit := uint8(1 << uint(i))
			if (s.workerLocalMask & bit) != 0 {
				ns := s
				ns.workerLocalMask &^= bit
				ns.color[i] = colBlack
				shadeGray(&ns, ns.ptr[i], false)
				add(fmt.Sprintf("Helper:markLocalBlack(Obj%d)", i), ns)
			}
		}

		// 6. Collector attempts to enter STW2 when globalGray == 0 (and helper done unless mutant!).
		canTrySTW2 := s.globalGrayMask == 0 && (s.workerLocalMask == 0 || mut == wbMutantIgnoreWorkerLocal)
		if canTrySTW2 && (!s.inAlloc || mut == wbMutantNoInAllocGuard) {
			ns := s
			ns.phase = phSTW2Flush
			add("GC:enterSTW2", ns)
		}

	case phSTW2Flush:
		// Step 1: Flush per-M buffered WB entries into globalGray (unless mutant skips flush!).
		if s.wbBufMask != 0 && mut != wbMutantSkipSTW2Flush {
			ns := s
			for i := range 3 {
				if (ns.wbBufMask & (1 << uint(i))) != 0 {
					shadeGray(&ns, int8(i), false)
				}
			}
			ns.wbBufMask = 0
			add("STW2:flushPerMWBBuffers", ns)
			return out
		}
		// Step 2: Drain any residual gray work inside STW2.
		if s.globalGrayMask != 0 {
			for i := range 3 {
				bit := uint8(1 << uint(i))
				if (s.globalGrayMask & bit) != 0 {
					ns := s
					ns.globalGrayMask &^= bit
					ns.color[i] = colBlack
					shadeGray(&ns, ns.ptr[i], false)
					add(fmt.Sprintf("STW2:drainGray(Obj%d)", i), ns)
					return out
				}
			}
		}
		// Step 3: Complete mark termination!
		if s.workerLocalMask == 0 || mut == wbMutantIgnoreWorkerLocal {
			ns := s
			ns.wbEnabled = false
			ns.phase = phDone
			add("STW2:markTerminate->Done", ns)
		}
	}

	return out
}

func exploreWBModel(init wbState, mut wbMutant) (states int, viol string, trace []string) {
	type pinfo struct {
		prev  wbState
		label string
		has   bool
	}
	visited := map[wbState]pinfo{init: {}}
	queue := []wbState{init}
	revAdj := make(map[wbState][]wbState)
	var terminals []wbState

	traceOf := func(st wbState) []string {
		var rev []string
		cur := st
		for {
			pi := visited[cur]
			if !pi.has {
				break
			}
			rev = append(rev, pi.label)
			cur = pi.prev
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
		if cur.phase == phDone {
			terminals = append(terminals, cur)
			continue
		}
		for _, e := range wbNextStates(cur, mut) {
			revAdj[e.next] = append(revAdj[e.next], cur)
			if _, seen := visited[e.next]; !seen {
				visited[e.next] = pinfo{prev: cur, label: e.label, has: true}
				queue = append(queue, e.next)
			}
		}
	}

	canFinish := make(map[wbState]bool, len(visited))
	rqueue := append([]wbState(nil), terminals...)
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
			return len(visited), "Deadlock: state cannot reach Done", traceOf(st)
		}
	}
	return len(visited), "", nil
}

// TestFormalModelGroup6_HybridWriteBarrierAndMarkTermination exhaustively checks
// atomic allocation visibility, buffered hybrid WB + STW2 flush completeness, and
// parallel mark termination, plus verifies all 4 negative mutants are caught.
func TestFormalModelGroup6_HybridWriteBarrierAndMarkTermination(t *testing.T) {
	// Initial configuration A: 3-object chain root->0->1->2 (exercises white Obj2 moved under Black Obj0!).
	initChain3 := wbState{
		phase:       phIdle,
		root:        0,
		ptr:         [3]int8{1, 2, noObj},
		allocated:   [3]bool{true, true, true},
		mutDidAlloc: true,
	}
	// Initial configuration B: 2-object chain root->0->1 + mid-cycle 2-step allocation of Obj2!
	initMidAlloc := wbState{
		phase:     phIdle,
		root:      0,
		ptr:       [3]int8{1, noObj, noObj},
		allocated: [3]bool{true, true, false},
	}

	for _, tc := range []struct {
		name string
		init wbState
	}{
		{"Chain3_HybridWB", initChain3},
		{"MidCycleAllocBlack_InAllocGuard", initMidAlloc},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreWBModel(tc.init, wbMutantNone)
			if viol != "" {
				t.Fatalf("reference GC model failed (%d states): %s\ntrace: %s", n, viol, strings.Join(tr, " -> "))
			}
			t.Logf("Group 6 %s PASSED: %d reachable states, 0 violations, 100%% terminal-reachable", tc.name, n)
		})
	}

	mutants := []struct {
		name      string
		init      wbState
		mut       wbMutant
		wantMatch string
	}{
		{"Mutant1_NoInAllocGuard", initMidAlloc, wbMutantNoInAllocGuard, "Property 1"},
		{"Mutant2_NoWriteBarrier", initChain3, wbMutantNoWriteBarrier, "Property 2"},
		{"Mutant3_SkipSTW2WBFlush", initChain3, wbMutantSkipSTW2Flush, "Property 3"},
		{"Mutant4_IgnoreWorkerLocalGray", initChain3, wbMutantIgnoreWorkerLocal, "Property 3"},
		{"Mutant5_AllocateWhiteDuringConcMark", initMidAlloc, wbMutantAllocWhiteDuringConcMark, "Property 2"},
	}
	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, tr := exploreWBModel(tc.init, tc.mut)
			if viol == "" {
				t.Fatalf("mutant %s unexpectedly passed (%d states)", tc.name, n)
			}
			if !strings.Contains(viol, tc.wantMatch) {
				t.Fatalf("mutant %s failed with %q, want %q", tc.name, viol, tc.wantMatch)
			}
			t.Logf("mutant %s rejected cleanly (%s)\n  counterexample (%d steps): %s",
				tc.name, viol, len(tr), strings.Join(tr, " -> "))
		})
	}
}
