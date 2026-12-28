package gc_test

import "fmt"

// Model E2: Exhaustive BFS + zero-progress-subgraph Tarjan SCC verification of
// single-P fair FIFO P-handoff across 12 contention scenarios, grounded in real
// preempt consumption, 2-step sysmon runSeq observation, and atomic rtPWaitTryClaimP.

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
	spMutantIgnoreTimerNetpollNeedWake
	spMutantSplitCanClaimAndAcquirePTOCTOU
)

const (
	spModeThreeProducerBarrier uint8 = 0
	spModeReverseWaiterStarve  uint8 = 1
	spModeBlockingCReturn      uint8 = 2
	spModeShrink2To1Contention uint8 = 3
	spModeWorkerCapSaturation  uint8 = 4
	spModeFIFONonBargingABC    uint8 = 5
	spModeGrantExpiration      uint8 = 6
	spModeSTWClearsGrant       uint8 = 7
	spModeRingOverflowFallback uint8 = 8
	spModeLockedSpinnersTimer  uint8 = 9
	spModeWorkerHandoffTimeout uint8 = 10
)

const (
	spProdQueued       uint8 = 0 // Sitting in runq waiting for a worker M to dispatch it
	spProdRunning      uint8 = 1 // Bound to an M currently holding a valid P
	spProdYielding     uint8 = 2 // Released procA, waiting for target M to claim procA before queueing
	spProdWaitingP     uint8 = 3 // Queued in rtPWaitRing waiting for procA
	spProdWokenP       uint8 = 4 // Popped as rtPWaitGrantM, between wake and acquireP
	spProdPinned       uint8 = 5 // Pinned under recursive rtScheduleStep on M0 (mutant)
	spProdDone         uint8 = 6 // Finished execution (and freed its M in worker-cap mode)
	spProdOverflowWait uint8 = 7 // Overflowed rtPWaitRing, sleeping on rtPIdleSeq fallback
	spProdClaimChecked uint8 = 8 // Split TOCTOU mutant only: passed rtPWaitCanClaim, unlocked before acquireP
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
	grantStalled    bool     // true in grant-expiration mode: OS descheduled grantM across 2 timeouts
	stwPending      bool     // true in STW-clears-grant mode until STW finishes
	ringCap         uint8    // bounded rtPWaitRing capacity (0 means default 3; 2 exercises overflow)
	pendingTimer    bool     // true while a due timer / unpolled netpoll waiter needs a worker turn
	workerDelayed   bool     // true in worker-handoff-timeout mode: woken worker delays past 2ms window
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

func (s spFairState) countState(st uint8) uint8 {
	var n uint8
	for _, p := range s.prod {
		if p == st {
			n++
		}
	}
	return n
}

func (s spFairState) barrierCount() uint8 {
	var n uint8
	for _, d := range s.doneWork {
		if d {
			n++
		}
	}
	return n
}

func (s spFairState) finishedCount() uint8   { return s.countState(spProdDone) }
func (s spFairState) queuedProdCount() uint8 { return s.countState(spProdQueued) }
func (s spFairState) hasRunqWork() bool      { return s.queuedProdCount() > 0 || s.runqOrdActive }
func (s spFairState) hasWorkerWork(mut singlePPreemptMutant) bool {
	return s.hasRunqWork() || (mut != spMutantIgnoreTimerNetpollNeedWake && s.pendingTimer)
}

func (s spFairState) progressKey() uint32 {
	var shrunk, timerDone uint32
	if s.np == 1 {
		shrunk = 1
	}
	if !s.pendingTimer {
		timerDone = 1
	}
	return shrunk*128 + timerDone*64 + uint32(s.barrierCount())*8 + uint32(s.finishedCount())
}

func (s spFairState) checkSafety() string {
	// Non-tautological FIFO ownership invariant derived directly from real
	// state fields (grantM & pOwner): while an active un-expired grantM holds
	// P-claim ownership, no OTHER P-waiter M may acquire procA ahead of grantM.
	if s.grantM >= 0 && s.pOwner >= 0 && s.pOwner < 3 && s.pOwner != s.grantM {
		return fmt.Sprintf("FIFO_BARGE: grant=%d owner=%d", s.grantM, s.pOwner)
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
	capLim := ns.ringCap
	if capLim == 0 {
		capLim = 3
	}
	if ns.qLen >= capLim {
		ns.prod[id] = spProdOverflowWait
		return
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

	// 0. STW GOMAXPROCS(2 -> 1) shrink or STW GC clearing an active grant.
	if s.stwPending {
		emit("STW:clearGrantAndFinishSTW", func(ns *spFairState) {
			ns.stwPending = false
			if ns.grantM >= 0 {
				g := uint8(ns.grantM)
				ns.grantM = -1
				ns.prod[g] = spProdWaitingP
				spQueuePush(ns, g)
			}
			if ns.np > 1 {
				ns.np = 1
				if ns.procBOwner >= 0 {
					b := uint8(ns.procBOwner)
					ns.procBOwner = -1
					ns.prod[b] = spProdWaitingP
					ns.lockedMs++
					spQueuePush(ns, b)
				}
			}
			if ns.pOwner == -1 && spWakeOnePWaiter(ns, lifo) {
				ns.handTarget = spHandWaiter
			}
		})
		return out
	}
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

	// 0b. Overflow slot admission: when rtWakeOnePWaiter / rtPWaitFinish pops from
	// a full ring and wakes rtPIdleSeq, the woken overflow waiter enters the freed
	// ring tail before another 10ms spin quantum elapses.
	capLim := s.ringCap
	if capLim == 0 {
		capLim = 3
	}
	if s.qLen < capLim {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdOverflowWait {
				emit(fmt.Sprintf("OverflowWaiter%d:admitToFreedRingSlot", i), func(ns *spFairState) {
					ns.prod[i] = spProdWaitingP
					spQueuePush(ns, i)
				})
				return out
			}
		}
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

				hasWork := ns.hasWorkerWork(mut)
				hasWaiters := ns.qLen > 0 || ns.grantM >= 0
				chooseWorker := false

				switch mut {
				case spMutantPingPongWaiterWithRunq, spMutantUnfairWaiterAlwaysWins:
					chooseWorker = hasWork && !hasWaiters
				case spMutantUnfairWorkerAlwaysWins:
					chooseWorker = hasWork
				default:
					if hasWork && hasWaiters {
						ns.turnParity ^= 1
						chooseWorker = ns.turnParity == 1
					} else {
						chooseWorker = hasWork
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

	// 2. Step 2 of 3 (acquireP): spawning/idle worker acquires idle procA, OR
	// bounded rtPWorkHandWaiters timeout (2ms) expires if worker is delayed ->
	// clears handTarget and falls back to waking FIFO P-waiter.
	if s.pOwner == -1 && (s.freeWorker == spWorkerSpawning || s.freeWorker == spWorkerIdle) &&
		(s.handTarget == spHandWorker || s.handTarget == spHandNone) {
		if s.workerDelayed && s.handTarget == spHandWorker {
			emit("Yielder:workerHandoffTimeout->fallbackWakeWaiter", func(ns *spFairState) {
				ns.workerDelayed = false
				ns.handTarget = spHandNone
				for i := uint8(0); i < 3; i++ {
					if ns.prod[i] == spProdYielding {
						ns.prod[i] = spProdWaitingP
						spQueuePush(ns, i)
					}
				}
				if spWakeOnePWaiter(ns, lifo) {
					ns.handTarget = spHandWaiter
				}
			})
		} else {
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
	}

	// 3. Step 3 of 3 (dispatchRunq / pollTimers): worker holding procA runs work.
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
		} else if s.pendingTimer {
			emit("Worker:pollTimersAndNetpoll->wakeTimerG", func(ns *spFairState) {
				ns.pendingTimer = false
				ns.doneWork[2] = true
				ns.prod[2] = spProdDone
				ns.pOwner = -1
				ns.freeWorker = spWorkerIdle
				if spWakeOnePWaiter(ns, lifo) {
					ns.handTarget = spHandWaiter
				} else {
					ns.handTarget = spHandNone
				}
			})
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

	// 4. Step 2 of 3 (acquireP for granted P-waiter): atomic rtPWaitTryClaimP.
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.grantM >= 0 &&
		(s.prod[s.grantM] == spProdWokenP || s.prod[s.grantM] == spProdClaimChecked) {
		if s.grantStalled && s.qLen > 0 {
			oldG := uint8(s.grantM)
			head := s.q[0]
			if mut == spMutantSplitCanClaimAndAcquirePTOCTOU && s.prod[oldG] == spProdWokenP {
				// Split mutant step 1: oldG passes rtPWaitCanClaim and unlocks BEFORE acquireP.
				emit(fmt.Sprintf("Prod%d:splitCanClaimUnlocked", oldG), func(ns *spFairState) {
					ns.prod[oldG] = spProdClaimChecked
				})
				return out
			}
			if mut == spMutantSplitCanClaimAndAcquirePTOCTOU && s.prod[oldG] == spProdClaimChecked {
				// Split mutant step 2: while oldG is paused unlocked, head promotes itself to grantM=head
				// (holding grantM=head before acquiring P).
				emit(fmt.Sprintf("Head%d:promoteGrantWhileOldGPaused", head), func(ns *spFairState) {
					spQueueRemove(ns, head)
					ns.grantM = int8(head)
					ns.grantStalled = false
					ns.prod[head] = spProdWokenP
				})
				return out
			}
			// Clean atomic rtPWaitTryClaimP: head promotes grant AND reserves procA
			// under ONE rtPWaitLock critical section.
			emit(fmt.Sprintf("Head%d:atomicExpireStalledGrant(%d)+claimP", head, oldG), func(ns *spFairState) {
				spQueueRemove(ns, head)
				ns.grantM = -1
				ns.grantStalled = false
				ns.pOwner = int8(head)
				ns.prod[head] = spProdRunning
				ns.handTarget = spHandNone
				spAttachRunSeq(ns, head, mut)
				ns.prod[oldG] = spProdWaitingP
				spQueuePush(ns, oldG)
			})
		} else {
			g := uint8(s.grantM)
			emit(fmt.Sprintf("Prod%d:atomicTryClaimP(fromGrantWake)", g), func(ns *spFairState) {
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
	}

	// 4a. Split TOCTOU mutant step 3: paused oldG resumes and calls unlocked
	// rtAcquireIdleP after grantM was already transferred to head -> caught by
	// real FIFO_BARGE invariant (grant=1 owner=0), zero synthetic flags!
	if mut == spMutantSplitCanClaimAndAcquirePTOCTOU && s.pOwner == -1 && s.handTarget != spHandWorker {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdClaimChecked && s.grantM >= 0 && int8(i) != s.grantM {
				emit(fmt.Sprintf("Prod%d:unlockedAcquirePAfterRevokedGrant", i), func(ns *spFairState) {
					ns.pOwner = int8(i)
					ns.prod[i] = spProdRunning
				})
			}
		}
	}

	// 4b. Interleaving: 250us futex timeout on a queued non-grant waiter (e.g. B or C
	// in rtPWaitRing while popped grantM A is between wake and acquireP).
	// No synthetic flag: Mutant simply uses the broken `queued || rtPWaitCount == 0`
	// guard, leaving grantM == A while B/C sets pOwner -> real FIFO_BARGE invariant!
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.qLen > 0 && s.grantM >= 0 && !s.grantStalled {
		if mut == spMutantTimeoutWaiterBargesAheadOfHead {
			for qi := uint8(0); qi < s.qLen; qi++ {
				cand := s.q[qi]
				if s.prod[cand] != spProdWaitingP {
					continue
				}
				emit(fmt.Sprintf("Waiter%d:250usTimeout->acquireP(oldQueuedGuard)", cand), func(ns *spFairState) {
					spQueueRemove(ns, cand)
					ns.pOwner = int8(cand)
					ns.prod[cand] = spProdRunning
				})
			}
		}
	}

	// 4c. Overflow waiter (rtPIdleSeq fallback): permitted to claim procA directly
	// ONLY when grantM < 0 && qLen == 0.
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.grantM < 0 && s.qLen == 0 {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdOverflowWait {
				emit(fmt.Sprintf("OverflowWaiter%d:acquireP(rtPIdleSeqFallback)", i), func(ns *spFairState) {
					ns.pOwner = int8(i)
					ns.prod[i] = spProdRunning
					ns.handTarget = spHandNone
					spAttachRunSeq(ns, i, mut)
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
