package gc_test

import (
	"fmt"
	"testing"
)

// Model E2: Exhaustive BFS + strict zero-progress-subgraph Tarjan SCC
// verification of single-P (GOMAXPROCS=1) fair FIFO P-handoff across all 6
// contention scenarios:
//   1. 3 mutually-dependent spinning iter.Pull producers (runq dispatch),
//   2. Reverse P-waiter starvation under continuously refilling runq,
//   3. Goroutine returning from blocking C (exitsyscallSlow -> rtPWaiters),
//   4. GOMAXPROCS shrink (2 -> 1) with detached procB mutator + queued runq work,
//   5. Worker-cap saturation (cannot spawn more workers -> safe fallback to
//      existing FIFO P-waiter so an active M finishes and frees a worker),
//   6. Non-barging FIFO wake-to-claim ownership (A, B, C queued; A popped &
//      granted; C's 250us futex timeout fires while A is between wake & claim).
//
// Implementation-grounded 2-step sysmon observation + real preempt consumption:
//   - rtPreemptCheck / preemptPoll explicitly consumes preemptArmed[cur]=false
//     BEFORE releasing P in rtLockedMYield.
//   - rtAttachP bumps runSeq[id] on every P acquisition.
//   - Sysmon runs 2 distinct steps: Step 1 observes a new runSeq (setting
//     obsSeq=runSeq, obsQuantumReady=false without arming); Step 2 arms
//     preemptArmed=true only when obsSeq==runSeq && obsQuantumReady==true.
//   - Omitting the runSeq bump on P acquisition leaves obsSeq==runSeq and
//     obsQuantumReady==true from the previous slice, allowing immediate
//     sysmon re-arm before work and triggering a real zero-progress cycle RED.

type singlePPreemptMutant uint8

const (
	spMutantNone singlePPreemptMutant = iota
	spMutantPingPongWaiterWithRunq
	spMutantEarlyLockedMsDecrement
	spMutantUnfairWaiterAlwaysWins
	spMutantUnfairWorkerAlwaysWins
	spMutantRecursiveSingleMCoro
	spMutantLIFOPWaitQueue
	spMutantOmitBumpRunSeqOnPAcquire
	spMutantWorkerCapNoFallbackToWaiter
	spMutantTimeoutWaiterBargesAheadOfHead
)

const (
	spModeThreeProducerBarrier uint8 = 0
	spModeReverseWaiterStarve  uint8 = 1
	spModeBlockingCReturn      uint8 = 2
	spModeShrink2To1Contention uint8 = 3
	spModeWorkerCapSaturation  uint8 = 4
	spModeFIFONonBargingABC    uint8 = 5
)

// Task/M states for slots 0..2.
const (
	spProdQueued   uint8 = 0 // Sitting in runq waiting for a worker M to dispatch it
	spProdRunning  uint8 = 1 // Bound to an M currently holding a valid P
	spProdYielding uint8 = 2 // Released procA, waiting for target M to claim procA before queueing
	spProdWaitingP uint8 = 3 // Queued in rtPWaitRing waiting for procA
	spProdWokenP   uint8 = 4 // Popped as rtPWaitGrantM, between wake and acquireP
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
	spHandWaiter uint8 = 2 // Waiter turn: granted P-waiter claims procA
)

type spFairState struct {
	mode            uint8
	multiM          bool
	np              uint8    // GOMAXPROCS (1 or 2 -> shrinks to 1 in shrink mode)
	pOwner          int8     // -1=idle, 0..2=slot holding procA, 3=free worker holding procA
	procBOwner      int8     // -1=none/retired, 0..2=slot holding procB before shrink
	grantM          int8     // -1=none, 0..2=rtPWaitGrantM popped FIFO head permitted to claim procA
	bargedFIFO      bool     // safety violation latch: non-head/non-grant waiter barged ahead of grantM/head
	prod            [3]uint8 // spProd* for slots 0, 1, 2
	doneWork        [3]bool  // slot completed its pre-barrier work
	preemptArmed    [3]bool  // real M preemptFlag bit (consumed by rtPreemptCheck BEFORE yielding)
	runSeq          [3]uint8 // mod-4 mp.preemptRunSeq bumped on rtAttachP
	obsSeq          [3]uint8 // sysmon mp.preemptLastSeq
	obsQuantumReady [3]bool  // true once sysmon observed runSeq AND quantum elapsed while spinning
	activeWorkers   uint8    // spawned worker Ms (excluding gMainM)
	workerCap       uint8    // max workers allowed by OS/rtMaxM-1
	lockedMs        uint8    // Go-managed Ms holding rtLockedMs quota
	freeWorker      uint8    // spWorker* state of free/spawning worker
	runqOrdActive   bool     // true in reverse-starve mode: ordinary Gs continuously refill runq
	ordRuns         uint8    // bounded ordinary G slices run in reverse-starve mode
	handTarget      uint8    // spHand* for current procA release handoff
	turnParity      uint8    // 0/1 fair alternation between Worker turn and FIFO P-waiter turn
	qLen            uint8    // entries currently in rtPWaitRing
	q               [3]uint8 // FIFO/LIFO queue of waiting slots
}

func (s spFairState) targetBarrier() uint8 {
	if s.mode == spModeReverseWaiterStarve {
		return 1
	}
	return 3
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
	if s.bargedFIFO {
		return "FIFOBarging Violation: non-head timeout waiter barged ahead of granted/head FIFO waiter"
	}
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

func spQueueRemove(ns *spFairState, id uint8) {
	for i := uint8(0); i < ns.qLen; i++ {
		if ns.q[i] == id {
			for j := i; j+1 < ns.qLen; j++ {
				ns.q[j] = ns.q[j+1]
			}
			ns.qLen--
			ns.q[ns.qLen] = 0
			return
		}
	}
}

// spWakeOnePWaiter mirrors rtWakeOnePWaiter: if rtPWaitGrantM already holds
// the single grant, re-wake it; otherwise pop FIFO head (or LIFO top in mutant)
// and assign rtPWaitGrantM.
func spWakeOnePWaiter(ns *spFairState, lifo bool) bool {
	if ns.grantM >= 0 {
		ns.prod[ns.grantM] = spProdWokenP
		return true
	}
	if ns.qLen == 0 {
		return false
	}
	var id uint8
	if lifo {
		ns.qLen--
		id = ns.q[ns.qLen]
		ns.q[ns.qLen] = 0
	} else {
		id = ns.q[0]
		for i := uint8(0); i+1 < ns.qLen; i++ {
			ns.q[i] = ns.q[i+1]
		}
		ns.qLen--
		ns.q[ns.qLen] = 0
	}
	ns.grantM = int8(id)
	ns.prod[id] = spProdWokenP
	return true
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
	if spWakeOnePWaiter(ns, lifo) {
		ns.handTarget = spHandWaiter
		return
	}
	ns.handTarget = spHandNone
}

func spAttachRunSeq(ns *spFairState, id uint8, mut singlePPreemptMutant) {
	if mut != spMutantOmitBumpRunSeqOnPAcquire {
		ns.runSeq[id] = (ns.runSeq[id] + 1) & 3
	}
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
			if !s.preemptArmed[cur] {
				// Sysmon Step 1 (Observe): if runSeq changed since last observation,
				// sysmon records obsSeq=runSeq and resets obsQuantumReady=false (no arm).
				if s.obsSeq[cur] != s.runSeq[cur] {
					emit(fmt.Sprintf("SysmonStep1:observeRunSeq(Prod%d)", cur), func(ns *spFairState) {
						ns.obsSeq[cur] = ns.runSeq[cur]
						ns.obsQuantumReady[cur] = false
					})
					return out
				}
				// Sysmon Step 2 (Arm): if obsSeq==runSeq AND obsQuantumReady is ALREADY
				// true (either producer spun for a full quantum, OR rtAttachP forgot to
				// bump runSeq!), sysmon arms preemptArmed[cur]=true.
				if s.obsQuantumReady[cur] {
					emit(fmt.Sprintf("SysmonStep2:armPreempt(Prod%d)", cur), func(ns *spFairState) {
						ns.preemptArmed[cur] = true
					})
					return out
				}
				// Fresh quantum (obsSeq==runSeq, obsQuantumReady==false): bounded work
				// completes before the 10ms quantum elapses.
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
				// Spinning waiting on barrier < target: quantum elapses so Step 2 becomes eligible.
				emit(fmt.Sprintf("Prod%d:spinQuantumElapsed", cur), func(ns *spFairState) {
					ns.obsQuantumReady[cur] = true
				})
				return out
			}

			// preemptArmed[cur] == true -> rtPreemptCheck / preemptPoll FIRST consumes
			// preemptArmed[cur] = false (matching rtPreemptClearM), THEN yields P!
			if !s.multiM {
				if mut == spMutantRecursiveSingleMCoro {
					emit(fmt.Sprintf("Prod%d:mutantRecursiveScheduleStep(pinsA)", cur), func(ns *spFairState) {
						ns.preemptArmed[cur] = false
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
				emit(fmt.Sprintf("Prod%d:rtPreemptClear+rtEnableMultiMForce", cur), func(ns *spFairState) {
					ns.multiM = true
				})
				return out
			}

			emit(fmt.Sprintf("Prod%d:consumePreempt+rtLockedMYield", cur), func(ns *spFairState) {
				ns.preemptArmed[cur] = false // real rtPreemptClearM BEFORE yielding
				ns.pOwner = -1
				ns.prod[cur] = spProdYielding
				ns.lockedMs++

				hasRunq := ns.hasRunqWork()
				hasWaiters := ns.qLen > 0 || ns.grantM >= 0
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
					if ns.freeWorker == spWorkerNone && ns.activeWorkers < ns.lockedMs && ns.activeWorkers < ns.workerCap {
						ns.activeWorkers++
						ns.freeWorker = spWorkerSpawning
					}
					if ns.freeWorker == spWorkerSpawning || ns.freeWorker == spWorkerIdle {
						ns.handTarget = spHandWorker
					} else if mut == spMutantWorkerCapNoFallbackToWaiter {
						ns.handTarget = spHandWorker
					} else if spWakeOnePWaiter(ns, lifo) {
						ns.handTarget = spHandWaiter
					} else {
						ns.handTarget = spHandNone
					}
				} else if spWakeOnePWaiter(ns, lifo) {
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
						spAttachRunSeq(ns, i, mut)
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
				if spWakeOnePWaiter(ns, lifo) {
					ns.handTarget = spHandWaiter
				} else {
					ns.handTarget = spHandNone
				}
			})
		}
	}

	// 4. Step 2 of 3 (acquireP for granted P-waiter): rtPWaitGrantM claims procA.
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.grantM >= 0 && s.prod[s.grantM] == spProdWokenP {
		g := uint8(s.grantM)
		emit(fmt.Sprintf("Prod%d:acquireP(fromGrantWake)", g), func(ns *spFairState) {
			ns.pOwner = int8(g)
			ns.prod[g] = spProdRunning
			ns.grantM = -1
			ns.handTarget = spHandNone
			spAttachRunSeq(ns, g, mut)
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

	// 4b. Interleaving: 250us futex timeout on a non-head / non-grant waiter (e.g. C
	// behind B in rtPWaitRing while popped grantM A is between wake and acquireP).
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.qLen > 0 && s.grantM >= 0 {
		for qi := uint8(0); qi < s.qLen; qi++ {
			cand := s.q[qi]
			if s.prod[cand] != spProdWaitingP {
				continue
			}
			if mut == spMutantTimeoutWaiterBargesAheadOfHead {
				// Old bug (`queued || rtPWaitCount == 0`): timeout waiter barges ahead of grantM/head!
				emit(fmt.Sprintf("Waiter%d:250usTimeout->MUTANT_BARGE_AHEAD_OF_GRANT", cand), func(ns *spFairState) {
					ns.bargedFIFO = true
					spQueueRemove(ns, cand)
					ns.pOwner = int8(cand)
					ns.prod[cand] = spProdRunning
				})
			} else {
				// Clean rtPWaitCanClaim: cand != grantM and grantM is active -> MUST NOT acquire P!
				// Stays cleanly queued in rtPWaitRing; grantM retains ownership.
				_ = cand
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
					spAttachRunSeq(ns, i, mut)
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
		grantM:     -1,
		prod:       [3]uint8{spProdRunning, spProdQueued, spProdQueued},
		runSeq:     [3]uint8{1, 0, 0},
		workerCap:  4,
	}
	reverseStarveInit := spFairState{
		mode:          spModeReverseWaiterStarve,
		multiM:        true,
		np:            1,
		pOwner:        3,
		procBOwner:    -1,
		grantM:        -1,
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
		grantM:        -1,
		prod:          [3]uint8{spProdRunning, spProdWaitingP, spProdQueued},
		doneWork:      [3]bool{true, false, false},
		runSeq:        [3]uint8{1, 0, 0},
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
		grantM:        -1,
		prod:          [3]uint8{spProdRunning, spProdRunning, spProdQueued},
		doneWork:      [3]bool{true, false, false},
		runSeq:        [3]uint8{1, 1, 0},
		activeWorkers: 1,
		workerCap:     4,
	}
	workerCapSatInit := spFairState{
		mode:          spModeWorkerCapSaturation,
		multiM:        true,
		np:            1,
		pOwner:        1,
		procBOwner:    -1,
		grantM:        -1,
		prod:          [3]uint8{spProdWaitingP, spProdRunning, spProdQueued},
		doneWork:      [3]bool{false, true, false},
		runSeq:        [3]uint8{0, 1, 0},
		activeWorkers: 1,
		workerCap:     1,
		lockedMs:      1,
		qLen:          1,
		q:             [3]uint8{0, 0, 0},
	}
	// Three spinning Ms bound; A(0) had a previous quantum expire (obsSeq==runSeq,
	// obsQuantumReady==true) before yielding, so omitting runSeq bump on acquireP
	// allows immediate Step 2 sysmon re-arm before A runs doBoundedWork.
	threeSpinningInit := spFairState{
		mode:            spModeThreeProducerBarrier,
		multiM:          true,
		np:              1,
		pOwner:          1,
		procBOwner:      -1,
		grantM:          -1,
		prod:            [3]uint8{spProdWaitingP, spProdRunning, spProdWaitingP},
		doneWork:        [3]bool{false, true, true},
		runSeq:          [3]uint8{1, 1, 1},
		obsSeq:          [3]uint8{1, 0, 1},
		obsQuantumReady: [3]bool{true, false, true},
		activeWorkers:   2,
		workerCap:       4,
		lockedMs:        2,
		qLen:            2,
		q:               [3]uint8{0, 2, 0}, // A(0) at FIFO head, C(2) at LIFO top
	}
	// Exact A, B, C FIFO non-barging state: A(0) popped into grantM & waking,
	// B(1) at ring head, C(2) behind B in ring while procA is idle for A.
	fifoNonBargeInit := spFairState{
		mode:          spModeFIFONonBargingABC,
		multiM:        true,
		np:            1,
		pOwner:        -1,
		procBOwner:    -1,
		grantM:        0, // A popped & granted
		prod:          [3]uint8{spProdWokenP, spProdWaitingP, spProdWaitingP},
		doneWork:      [3]bool{false, false, false},
		runSeq:        [3]uint8{1, 1, 1},
		activeWorkers: 2,
		workerCap:     4,
		lockedMs:      3,
		handTarget:    spHandWaiter,
		qLen:          2,
		q:             [3]uint8{1, 2, 0}, // ring = [B, C]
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
		{"7_FIFONonBargingABC_TimeoutCannotStealGrant", fifoNonBargeInit},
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
		wantViol  string
		wantDL    bool
		wantCycle bool
	}{
		{"Mutant_CoroPreemptPingPongsWaiterWithQueuedRunq", threeProdInit, spMutantPingPongWaiterWithRunq, "", false, true},
		{"Mutant_EarlyLockedMsDecrementStarvesSpawn", threeProdInit, spMutantEarlyLockedMsDecrement, "", false, true},
		{"Mutant_UnfairWaiterAlwaysWinsStarvesRunq", threeProdInit, spMutantUnfairWaiterAlwaysWins, "", false, true},
		{"Mutant_UnfairWorkerAlwaysWinsStarvesPWaiter", reverseStarveInit, spMutantUnfairWorkerAlwaysWins, "", false, true},
		{"Mutant_PreemptPollRecursesSingleMCoro", threeProdInit, spMutantRecursiveSingleMCoro, "", true, false},
		{"Mutant_PWaitQueueLIFOStarvesThirdM", threeSpinningInit, spMutantLIFOPWaitQueue, "", false, true},
		{"Mutant_OmitBumpRunSeqOnPAcquire", threeSpinningInit, spMutantOmitBumpRunSeqOnPAcquire, "", false, true},
		{"Mutant_WorkerCapNoFallbackToWaiter", workerCapSatInit, spMutantWorkerCapNoFallbackToWaiter, "", true, false},
		{"Mutant_TimeoutWaiterBargesAheadOfHead", fifoNonBargeInit, spMutantTimeoutWaiterBargesAheadOfHead, "FIFOBarging Violation", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, cyc := exploreNoProgressCycles(tc.init, tc.mut)
			if tc.wantViol != "" && viol == "" {
				t.Fatalf("%s: expected safety violation %q, got none (states=%d dl=%v cyc=%v)", tc.name, tc.wantViol, n, dl, cyc)
			}
			if tc.wantDL && !dl {
				t.Fatalf("%s: expected deadlock, got states=%d viol=%q dl=%v cyc=%v", tc.name, n, viol, dl, cyc)
			}
			if tc.wantCycle && !cyc {
				t.Fatalf("%s: expected zero-progress starvation cycle, got states=%d viol=%q dl=%v cyc=%v", tc.name, n, viol, dl, cyc)
			}
			t.Logf("%s caught cleanly: states=%d viol=%q dl=%v noProgressCycle=%v", tc.name, n, viol, dl, cyc)
		})
	}
}
