package gc_test

import (
	"fmt"
	"testing"
)

// Model E2: Exhaustive BFS + strict zero-progress-subgraph Tarjan SCC
// verification of single-P (GOMAXPROCS=1) fair P-handoff across all 5
// contention scenarios:
//   1. 3 mutually-dependent spinning iter.Pull producers (runq dispatch),
//   2. Reverse P-waiter starvation under continuously refilling runq,
//   3. Goroutine returning from blocking C (exitsyscallSlow -> rtPWaiters),
//   4. GOMAXPROCS shrink (2 -> 1) with detached procB mutator + queued runq work,
//   5. Worker-cap saturation (cannot spawn more workers -> safe fallback to
//      existing FIFO P-waiter so an active M finishes and frees a worker).
//
// Implementation-grounded time-slice modeling:
//   Each M has an explicit preemptArmed[id] bit cleared ONLY when the M
//   acquires P (rtPreemptClearM / rtPreemptOnStepStartWakeOrClear). Sysmon
//   arms preemptArmed only when a producer spins without finishing. Omitting
//   the preemptArmed clear on P acquisition triggers an immediate zero-progress
//   cycle mutant, proving no artificial fairness assumptions hide real bugs.

type singlePPreemptMutant uint8

const (
	spMutantNone singlePPreemptMutant = iota
	spMutantPingPongWaiterWithRunq
	spMutantEarlyLockedMsDecrement
	spMutantUnfairWaiterAlwaysWins
	spMutantUnfairWorkerAlwaysWins
	spMutantRecursiveSingleMCoro
	spMutantLIFOPWaitQueue
	spMutantOmitClearPreemptArmedOnPAcquire
	spMutantWorkerCapNoFallbackToWaiter
)

const (
	spModeThreeProducerBarrier uint8 = 0
	spModeReverseWaiterStarve  uint8 = 1
	spModeBlockingCReturn      uint8 = 2
	spModeShrink2To1Contention uint8 = 3
	spModeWorkerCapSaturation  uint8 = 4
)

// Task/M states for slots 0..2.
const (
	spProdQueued   uint8 = 0 // Sitting in runq waiting for a worker M to dispatch it
	spProdRunning  uint8 = 1 // Bound to an M currently holding a valid P
	spProdYielding uint8 = 2 // Released procA, waiting for target M to claim procA before queueing
	spProdWaitingP uint8 = 3 // Queued in rtPWaitRing waiting for procA
	spProdWokenP   uint8 = 4 // Popped from rtPWaitRing, racing to acquireP
	spProdPinned   uint8 = 5 // Pinned under recursive rtScheduleStep on M0 (mutant)
	spProdDone     uint8 = 6 // Finished execution (and freed its M in worker-cap mode)
)

const (
	spWorkerNone     uint8 = 0 // No free worker available yet
	spWorkerSpawning uint8 = 1 // Spawned via rtSpawnWorkerMIfAllowed, not yet calling acquireP
	spWorkerIdle     uint8 = 2 // Idle worker woken and ready to call acquireP
	spWorkerHasP     uint8 = 3 // Worker acquired procA, ready to call dispatchRunq
)

const (
	spHandNone   uint8 = 0
	spHandWorker uint8 = 1 // Worker turn: wait for worker acquireP before P-waiters grab procA
	spHandWaiter uint8 = 2 // Waiter turn: woken P-waiter claims procA
)

type spFairState struct {
	mode          uint8
	multiM        bool
	np            uint8    // GOMAXPROCS (1 or 2 -> shrinks to 1 in shrink mode)
	pOwner        int8     // -1=idle, 0..2=slot holding procA, 3=free worker holding procA
	procBOwner    int8     // -1=none/retired, 0..2=slot holding procB before shrink
	prod          [3]uint8 // spProd* for slots 0, 1, 2
	doneWork      [3]bool  // slot completed its pre-barrier work
	preemptArmed  [3]bool  // real M preemptArmed bit (cleared on acquireP/dispatchRunq)
	activeWorkers uint8    // spawned worker Ms (excluding gMainM)
	workerCap     uint8    // max workers allowed by OS/rtMaxM-1
	lockedMs      uint8    // Go-managed Ms holding rtLockedMs quota
	freeWorker    uint8    // spWorker* state of free/spawning worker
	runqOrdActive bool     // true in reverse-starve mode: ordinary Gs continuously refill runq
	ordRuns       uint8    // bounded ordinary G slices run in reverse-starve mode
	handTarget    uint8    // spHand* for current procA release handoff
	turnParity    uint8    // 0/1 fair alternation between Worker turn and FIFO P-waiter turn
	qLen          uint8    // entries currently in rtPWaitRing
	q             [3]uint8 // FIFO/LIFO queue of waiting slots
}

func (s spFairState) targetBarrier() uint8 {
	switch s.mode {
	case spModeReverseWaiterStarve:
		return 1
	case spModeWorkerCapSaturation:
		// Slot 0 finishes first (freeing M0), then slot 2 runs on freed M0, then slot 1 finishes.
		return 3
	default:
		return 3
	}
}

func (s spFairState) barrierCount() uint8 {
	var n uint8
	for i := 0; i < 3; i++ {
		if s.doneWork[i] {
			n++
		}
	}
	return n
}

func (s spFairState) finishedCount() uint8 {
	var n uint8
	for i := 0; i < 3; i++ {
		if s.prod[i] == spProdDone {
			n++
		}
	}
	return n
}

func (s spFairState) queuedProdCount() uint8 {
	var n uint8
	for i := 0; i < 3; i++ {
		if s.prod[i] == spProdQueued {
			n++
		}
	}
	return n
}

func (s spFairState) hasRunqWork() bool {
	return s.queuedProdCount() > 0 || s.runqOrdActive
}

func (s spFairState) progressKey() uint32 {
	shrunk := uint32(0)
	if s.np == 1 {
		shrunk = 1
	}
	return shrunk*64 + uint32(s.barrierCount())*8 + uint32(s.finishedCount())
}

func (s spFairState) checkSafety() string {
	procAHolders := 0
	for i := 0; i < 3; i++ {
		if s.prod[i] == spProdRunning && s.procBOwner != int8(i) {
			procAHolders++
			if s.pOwner != int8(i) {
				return fmt.Sprintf("POwnerMismatch Violation: prod[%d] running on procA but pOwner=%d", i, s.pOwner)
			}
		}
	}
	if s.freeWorker == spWorkerHasP {
		procAHolders++
		if s.pOwner != 3 {
			return fmt.Sprintf("POwnerMismatch Violation: freeWorker has procA but pOwner=%d", s.pOwner)
		}
	}
	if procAHolders > 1 {
		return fmt.Sprintf("GOMAXPROCS1 Violation: %d threads hold procA simultaneously", procAHolders)
	}
	if s.np == 1 && s.procBOwner != -1 {
		return fmt.Sprintf("StaleProcB Violation: slot %d still owns retired procB after shrink", s.procBOwner)
	}
	return ""
}

func (s spFairState) isTerminal() bool {
	if s.mode == spModeReverseWaiterStarve {
		return s.prod[0] == spProdDone
	}
	return s.np == 1 && s.finishedCount() == 3
}

func spQueuePush(ns *spFairState, id uint8) {
	for i := uint8(0); i < ns.qLen; i++ {
		if ns.q[i] == id {
			return
		}
	}
	ns.q[ns.qLen] = id
	ns.qLen++
}

func spQueuePop(ns *spFairState, lifo bool) (uint8, bool) {
	if ns.qLen == 0 {
		return 0, false
	}
	if lifo {
		ns.qLen--
		id := ns.q[ns.qLen]
		ns.q[ns.qLen] = 0
		return id, true
	}
	id := ns.q[0]
	for i := uint8(0); i+1 < ns.qLen; i++ {
		ns.q[i] = ns.q[i+1]
	}
	ns.qLen--
	ns.q[ns.qLen] = 0
	return id, true
}

func spNextWakeOnFinish(ns *spFairState, lifo bool, freedWorker bool) {
	if freedWorker && ns.freeWorker == spWorkerNone {
		ns.freeWorker = spWorkerIdle
	}
	hasRunq := ns.hasRunqWork()
	if hasRunq && (ns.freeWorker == spWorkerIdle || ns.freeWorker == spWorkerSpawning) {
		ns.handTarget = spHandWorker
		return
	}
	if id, ok := spQueuePop(ns, lifo); ok {
		ns.prod[id] = spProdWokenP
		ns.handTarget = spHandWaiter
		return
	}
	ns.handTarget = spHandNone
}

func spFairNextStates(s spFairState, mut singlePPreemptMutant) []bfsEdge[spFairState] {
	if s.isTerminal() {
		return nil
	}
	var out []bfsEdge[spFairState]
	emit := func(label string, fn func(*spFairState)) {
		ns := s
		fn(&ns)
		out = append(out, bfsEdge[spFairState]{label, ns})
	}
	lifo := mut == spMutantLIFOPWaitQueue
	target := s.targetBarrier()

	// 0. STW GOMAXPROCS(2 -> 1) shrink detaches procB holder into rtPWaitRing.
	if s.mode == spModeShrink2To1Contention && s.np == 2 && s.procBOwner >= 0 {
		procBSlot := uint8(s.procBOwner)
		emit("STW:GOMAXPROCS(2->1)+detachProcBToPWaiters", func(ns *spFairState) {
			ns.np = 1
			ns.procBOwner = -1
			ns.prod[procBSlot] = spProdWaitingP
			ns.lockedMs++
			spQueuePush(ns, procBSlot)
		})
		return out
	}

	// 1. Running slot on procA.
	if s.pOwner >= 0 && s.pOwner < 3 {
		cur := uint8(s.pOwner)
		if s.prod[cur] == spProdRunning {
			// Grounded time-slice invariant: if preemptArmed is STILL set on entry
			// (Mutant_OmitClearPreemptArmedOnPAcquire), the M hits rtPreemptCheck
			// BEFORE doing its work step -> zero-progress starvation cycle!
			if !s.preemptArmed[cur] {
				if !s.doneWork[cur] {
					emit(fmt.Sprintf("Prod%d:doBoundedWork->incBarrier", cur), func(ns *spFairState) {
						ns.doneWork[cur] = true
						canExitNow := ns.mode == spModeReverseWaiterStarve ||
							ns.barrierCount() >= target ||
							(ns.mode == spModeWorkerCapSaturation && cur == 0)
						if canExitNow {
							ns.prod[cur] = spProdDone
							ns.pOwner = -1
							spNextWakeOnFinish(ns, lifo, ns.mode == spModeWorkerCapSaturation && cur == 0)
						}
					})
					return out
				}
				if s.barrierCount() >= target {
					emit(fmt.Sprintf("Prod%d:seeBarrierDone->exit", cur), func(ns *spFairState) {
						ns.prod[cur] = spProdDone
						ns.pOwner = -1
						spNextWakeOnFinish(ns, lifo, ns.mode == spModeWorkerCapSaturation)
					})
					return out
				}
				// Spinning waiting for barrier: sysmon arms preemptArmed[cur] after quantum.
				emit(fmt.Sprintf("Sysmon:armPreempt(Prod%d)", cur), func(ns *spFairState) {
					ns.preemptArmed[cur] = true
				})
				return out
			}

			// preemptArmed[cur] == true -> rtPreemptCheck / preemptPoll fires.
			if !s.multiM {
				if mut == spMutantRecursiveSingleMCoro {
					emit(fmt.Sprintf("Prod%d:mutantRecursiveScheduleStep(pinsA)", cur), func(ns *spFairState) {
						ns.prod[cur] = spProdPinned
						for j := uint8(0); j < 3; j++ {
							if ns.prod[j] == spProdQueued {
								ns.prod[j] = spProdRunning
								ns.pOwner = int8(j)
								break
							}
						}
					})
					return out
				}
				emit(fmt.Sprintf("Prod%d:rtEnableMultiMForce", cur), func(ns *spFairState) {
					ns.multiM = true
				})
				return out
			}

			// Multi-M cooperative yield via rtLockedMYield(mp) -> rtReleasePFairYield.
			emit(fmt.Sprintf("Prod%d:rtLockedMYield(releaseP)", cur), func(ns *spFairState) {
				ns.pOwner = -1
				ns.prod[cur] = spProdYielding
				ns.lockedMs++ // Extended quota lifetime across yield + reacquire

				hasRunq := ns.hasRunqWork()
				hasWaiters := ns.qLen > 0
				chooseWorker := false

				switch mut {
				case spMutantPingPongWaiterWithRunq, spMutantUnfairWaiterAlwaysWins:
					chooseWorker = hasRunq && !hasWaiters
				case spMutantUnfairWorkerAlwaysWins:
					chooseWorker = hasRunq
				default:
					if hasRunq && hasWaiters {
						ns.turnParity ^= 1
						chooseWorker = ns.turnParity == 1
					} else {
						chooseWorker = hasRunq
					}
				}

				if chooseWorker {
					// Step 1 of 3 (spawnWorker): bounded by min(lockedMs, workerCap).
					if ns.freeWorker == spWorkerNone && ns.activeWorkers < ns.lockedMs && ns.activeWorkers < ns.workerCap {
						ns.activeWorkers++
						ns.freeWorker = spWorkerSpawning
					}
					if ns.freeWorker == spWorkerSpawning || ns.freeWorker == spWorkerIdle {
						ns.handTarget = spHandWorker
					} else if mut == spMutantWorkerCapNoFallbackToWaiter {
						// Bug: leaves handTarget=Worker when cap prevented spawn!
						ns.handTarget = spHandWorker
					} else if id, ok := spQueuePop(ns, lifo); ok {
						ns.prod[id] = spProdWokenP
						ns.handTarget = spHandWaiter
					} else {
						ns.handTarget = spHandNone
					}
				} else if id, ok := spQueuePop(ns, lifo); ok {
					ns.prod[id] = spProdWokenP
					ns.handTarget = spHandWaiter
				} else {
					ns.handTarget = spHandNone
				}

				if mut == spMutantEarlyLockedMsDecrement && ns.lockedMs > 0 {
					ns.lockedMs--
				}
			})
		}
	}

	// 2. Step 2 of 3 (acquireP): spawning/idle worker acquires idle procA.
	if s.pOwner == -1 && (s.freeWorker == spWorkerSpawning || s.freeWorker == spWorkerIdle) &&
		(s.handTarget == spHandWorker || s.handTarget == spHandNone) {
		emit("Worker:acquireP(procA)", func(ns *spFairState) {
			ns.pOwner = 3
			ns.freeWorker = spWorkerHasP
			ns.handTarget = spHandNone
			for i := uint8(0); i < 3; i++ {
				if ns.prod[i] == spProdYielding {
					ns.prod[i] = spProdWaitingP
					spQueuePush(ns, i)
				}
			}
		})
	}

	// 3. Step 3 of 3 (dispatchRunq): worker holding procA dispatches queued work.
	if s.pOwner == 3 && s.freeWorker == spWorkerHasP {
		if s.queuedProdCount() > 0 {
			for i := uint8(0); i < 3; i++ {
				if s.prod[i] == spProdQueued {
					emit(fmt.Sprintf("Worker:dispatchRunq(Prod%d)", i), func(ns *spFairState) {
						ns.prod[i] = spProdRunning
						ns.pOwner = int8(i)
						ns.freeWorker = spWorkerNone
						if mut != spMutantOmitClearPreemptArmedOnPAcquire {
							ns.preemptArmed[i] = false
						}
					})
					break
				}
			}
		} else if s.runqOrdActive {
			emit("Worker:dispatchRunq(OrdinaryG)->rtWorkerLoopYield", func(ns *spFairState) {
				if ns.ordRuns < 3 {
					ns.ordRuns++
				}
				ns.pOwner = -1
				ns.freeWorker = spWorkerIdle
				if mut == spMutantUnfairWorkerAlwaysWins {
					ns.handTarget = spHandWorker
					return
				}
				if id, ok := spQueuePop(ns, lifo); ok {
					ns.prod[id] = spProdWokenP
					ns.handTarget = spHandWaiter
				} else {
					ns.handTarget = spHandNone
				}
			})
		}
	}

	// 4. Step 2 of 3 (acquireP for P-waiter): woken P-waiter acquires idle procA.
	if s.pOwner == -1 && s.handTarget != spHandWorker {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdWokenP {
				emit(fmt.Sprintf("Prod%d:acquireP(fromWaiterWake)", i), func(ns *spFairState) {
					ns.pOwner = int8(i)
					ns.prod[i] = spProdRunning
					ns.handTarget = spHandNone
					if mut != spMutantOmitClearPreemptArmedOnPAcquire {
						ns.preemptArmed[i] = false
					}
					if mut != spMutantEarlyLockedMsDecrement && ns.lockedMs > 0 {
						ns.lockedMs--
					}
					for j := uint8(0); j < 3; j++ {
						if ns.prod[j] == spProdYielding {
							ns.prod[j] = spProdWaitingP
							spQueuePush(ns, j)
						}
					}
				})
			}
		}
	}

	// 5. Fallback if yielder released procA when no other M claimed it.
	if s.pOwner == -1 && s.handTarget == spHandNone {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdYielding {
				emit(fmt.Sprintf("Prod%d:reacquireOwnP(noOtherTaker)", i), func(ns *spFairState) {
					ns.pOwner = int8(i)
					ns.prod[i] = spProdRunning
					if mut != spMutantOmitClearPreemptArmedOnPAcquire {
						ns.preemptArmed[i] = false
					}
					if mut != spMutantEarlyLockedMsDecrement && ns.lockedMs > 0 {
						ns.lockedMs--
					}
				})
			}
		}
	}

	return out
}

// exploreNoProgressCycles performs exhaustive BFS and runs Tarjan SCC on the
// strict zero-progress subgraph (edges u -> v with progressKey(v) == progressKey(u)),
// catching ANY starvation cycle even when it has exiting edges.
func exploreNoProgressCycles(init spFairState, mut singlePPreemptMutant) (states int, viol string, dl bool, cycleFound bool) {
	adj := make(map[spFairState][]spFairState)
	queue := []spFairState{init}
	seen := map[spFairState]bool{init: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		states++
		if v := cur.checkSafety(); v != "" {
			return states, v, false, false
		}
		if cur.isTerminal() {
			continue
		}
		edges := spFairNextStates(cur, mut)
		if len(edges) == 0 {
			return states, "", true, false
		}
		curKey := cur.progressKey()
		for _, e := range edges {
			if e.next.progressKey() == curKey {
				adj[cur] = append(adj[cur], e.next)
			}
			if !seen[e.next] {
				seen[e.next] = true
				queue = append(queue, e.next)
			}
		}
	}
	index := 0
	idx := make(map[spFairState]int, len(seen))
	low := make(map[spFairState]int, len(seen))
	onStack := make(map[spFairState]bool, len(seen))
	var stack []spFairState
	var dfs func(v spFairState)
	dfs = func(v spFairState) {
		index++
		idx[v] = index
		low[v] = index
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range adj[v] {
			if w == v {
				cycleFound = true
			}
			if idx[w] == 0 {
				dfs(w)
				if low[w] < low[v] {
					low[v] = low[w]
				}
			} else if onStack[w] && idx[w] < low[v] {
				low[v] = idx[w]
			}
		}
		if low[v] == idx[v] {
			compSize := 0
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				compSize++
				if w == v {
					break
				}
			}
			if compSize > 1 {
				cycleFound = true
			}
		}
	}
	for v := range seen {
		if !v.isTerminal() && idx[v] == 0 {
			dfs(v)
		}
	}
	return states, "", false, cycleFound
}

func TestFormalSinglePCoroPreemptProtocol(t *testing.T) {
	threeProdInit := spFairState{
		mode:       spModeThreeProducerBarrier,
		np:         1,
		pOwner:     0,
		procBOwner: -1,
		prod:       [3]uint8{spProdRunning, spProdQueued, spProdQueued},
		workerCap:  4,
	}
	reverseStarveInit := spFairState{
		mode:          spModeReverseWaiterStarve,
		multiM:        true,
		np:            1,
		pOwner:        3,
		procBOwner:    -1,
		prod:          [3]uint8{spProdWaitingP, spProdDone, spProdDone},
		activeWorkers: 1,
		workerCap:     4,
		lockedMs:      1,
		freeWorker:    spWorkerHasP,
		runqOrdActive: true,
		qLen:          1,
		q:             [3]uint8{0, 0, 0},
	}
	blockingCReturnInit := spFairState{
		mode:          spModeBlockingCReturn,
		multiM:        true,
		np:            1,
		pOwner:        0,
		procBOwner:    -1,
		prod:          [3]uint8{spProdRunning, spProdWaitingP, spProdQueued}, // slot 1 returned from blocking C into rtPWaitRing
		doneWork:      [3]bool{true, false, false},
		activeWorkers: 1,
		workerCap:     4,
		lockedMs:      1,
		qLen:          1,
		q:             [3]uint8{1, 0, 0},
	}
	shrink2To1Init := spFairState{
		mode:          spModeShrink2To1Contention,
		multiM:        true,
		np:            2,
		pOwner:        0,
		procBOwner:    1,
		prod:          [3]uint8{spProdRunning, spProdRunning, spProdQueued},
		doneWork:      [3]bool{true, false, false},
		activeWorkers: 1,
		workerCap:     4,
	}
	workerCapSatInit := spFairState{
		mode:          spModeWorkerCapSaturation,
		multiM:        true,
		np:            1,
		pOwner:        1,
		procBOwner:    -1,
		prod:          [3]uint8{spProdWaitingP, spProdRunning, spProdQueued}, // cap=1 reached; slot 0 must run & exit to free M0 for slot 2
		doneWork:      [3]bool{false, true, false},
		activeWorkers: 1,
		workerCap:     1,
		lockedMs:      1,
		qLen:          1,
		q:             [3]uint8{0, 0, 0},
	}
	threeSpinningInit := spFairState{
		mode:          spModeThreeProducerBarrier,
		multiM:        true,
		np:            1,
		pOwner:        1,
		procBOwner:    -1,
		prod:          [3]uint8{spProdWaitingP, spProdRunning, spProdWaitingP},
		doneWork:      [3]bool{false, true, true},
		preemptArmed:  [3]bool{true, false, false},
		activeWorkers: 2,
		workerCap:     4,
		lockedMs:      2,
		qLen:          2,
		q:             [3]uint8{0, 2, 0}, // A(0) at FIFO head, C(2) at LIFO top
	}

	for _, cfg := range []struct {
		name string
		init spFairState
	}{
		{"1_ThreeProducerMutualSpinBarrier", threeProdInit},
		{"2_ReverseWaiterStarvationUnderContinuousRunq", reverseStarveInit},
		{"3_BlockingCReturnWaiterFairness", blockingCReturnInit},
		{"4_GOMAXPROCSShrink2To1UnderContention", shrink2To1Init},
		{"5_WorkerCapSaturationFallback", workerCapSatInit},
		{"6_ThreeBoundMsFIFO_NoOldestWaiterStarve", threeSpinningInit},
	} {
		n, viol, dl, cyc := exploreNoProgressCycles(cfg.init, spMutantNone)
		if viol != "" || dl || cyc {
			t.Fatalf("%s failed: states=%d viol=%q dl=%v noProgressCycle=%v", cfg.name, n, viol, dl, cyc)
		}
		t.Logf("Model E2 (%s): %d states, 0 violations, 0 deadlocks, 0 zero-progress cycles", cfg.name, n)
	}

	for _, tc := range []struct {
		name      string
		init      spFairState
		mut       singlePPreemptMutant
		wantDL    bool
		wantCycle bool
	}{
		{"Mutant_CoroPreemptPingPongsWaiterWithQueuedRunq", threeProdInit, spMutantPingPongWaiterWithRunq, false, true},
		{"Mutant_EarlyLockedMsDecrementStarvesSpawn", threeProdInit, spMutantEarlyLockedMsDecrement, false, true},
		{"Mutant_UnfairWaiterAlwaysWinsStarvesRunq", threeProdInit, spMutantUnfairWaiterAlwaysWins, false, true},
		{"Mutant_UnfairWorkerAlwaysWinsStarvesPWaiter", reverseStarveInit, spMutantUnfairWorkerAlwaysWins, false, true},
		{"Mutant_PreemptPollRecursesSingleMCoro", threeProdInit, spMutantRecursiveSingleMCoro, true, false},
		{"Mutant_PWaitQueueLIFOStarvesThirdM", threeSpinningInit, spMutantLIFOPWaitQueue, false, true},
		{"Mutant_OmitClearPreemptArmedOnPAcquire", threeSpinningInit, spMutantOmitClearPreemptArmedOnPAcquire, false, true},
		{"Mutant_WorkerCapNoFallbackToWaiter", workerCapSatInit, spMutantWorkerCapNoFallbackToWaiter, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, cyc := exploreNoProgressCycles(tc.init, tc.mut)
			if tc.wantDL && !dl {
				t.Fatalf("%s: expected deadlock, got states=%d viol=%q dl=%v cyc=%v", tc.name, n, viol, dl, cyc)
			}
			if tc.wantCycle && !cyc {
				t.Fatalf("%s: expected zero-progress starvation cycle, got states=%d viol=%q dl=%v cyc=%v", tc.name, n, viol, dl, cyc)
			}
			t.Logf("%s caught cleanly: states=%d dl=%v noProgressCycle=%v", tc.name, n, dl, cyc)
		})
	}
}
