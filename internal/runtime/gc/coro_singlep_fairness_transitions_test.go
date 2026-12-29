package gc_test

import "fmt"

// spFairNextStates defines the 1:1 scheduler transitions for Model E2.
func spFairNextStates(s spFairState, mut singlePPreemptMutant) []spEdge {
	if s.isTerminal() {
		return nil
	}
	var out []spEdge
	emitKind := func(kind spEventKind, label string, fn func(*spFairState)) {
		ns := s
		fn(&ns)
		out = append(out, spEdge{label: label, kind: kind, next: ns})
	}
	emit := func(label string, fn func(*spFairState)) {
		emitKind(spEventNormal, label, fn)
	}
	target := s.targetBarrier()
	if _, handled := spFairExtNextStates(s, mut, emit, emitKind); handled {
		return out
	}

	// 0. Explicit 2-step STW parked interval:
	//    stwStep==1: waiter sees gcSTWRequested, clears grantM (unless mutant), parks in gcSTWWait.
	//    stwStep==2: STW finishes, shrinks procs, wakes parked waiter to re-enqueue.
	if s.stwStep == 1 {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdWokenP {
				emitKind(spEventSTWCancel, fmt.Sprintf("Waiter%d:enterSTWPark(clearGrant)", i), func(ns *spFairState) {
					if mut == spMutantSTWCancelForgesCommitAndAck {
						ns.workerCommits++
						ns.handoffAcks++
					}
					if mut != spMutantSTWOmitsClearGrant && ns.grantM == int8(i) {
						ns.grantM = -1
					}
					ns.prod[i] = spProdSTWParked
					ns.stwStep = 2
				})
				return out
			}
		}
	}
	if s.stwStep == 2 {
		emit("STW:shrinkAndExitSTW", func(ns *spFairState) {
			ns.stwStep = 0
			for i := uint8(0); i < 3; i++ {
				if ns.prod[i] == spProdSTWParked {
					ns.prod[i] = spProdWaitingP
					spQueuePush(ns, i, mut)
				}
			}
			if ns.np > 1 {
				ns.np = 1
				if ns.procBOwner >= 0 {
					b := uint8(ns.procBOwner)
					ns.procBOwner = -1
					ns.prod[b] = spProdWaitingP
					ns.lockedMs++
					spQueuePush(ns, b, mut)
				}
			}
			if ns.pOwner == -1 && spWakeOnePWaiter(ns, mut) {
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
			spQueuePush(ns, procBSlot, mut)
		})
		return out
	}

	// 0a. Split 2-store mutant completion (rtPWaitCount=0 written before rtPWaitGranted=1):
	// allow either completing the second store OR an exitsyscall M racing the gap.
	if s.wakeSplitWindow {
		emit("WakeOnePWaiter:finishSecondStoreGranted=1", func(ns *spFairState) {
			ns.wakeSplitWindow = false
		})
	}

	// 0a2. Fast-path M_X reading genuine rtPWaitActive==0 at T0 while P is busy,
	// then pausing before rtAcquireIdleP (prior to M_A pushing and getting grant).
	if s.mode == spModeFastPathStalePreCheck && s.pOwner >= 0 && s.qLen == 0 && s.grantM < 0 && s.overflowCount == 0 {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdSyscallReturn {
				emit(fmt.Sprintf("SyscallReturn%d:preCheckActiveZeroAtT0", i), func(ns *spFairState) {
					ns.prod[i] = spProdFastPreChecked
				})
				return out
			}
		}
	}

	// 0a3. Split 0->1 release/refresh mutant completion: delayed refresh finishes
	// after releasing P to idle (racing with head B observing stale timestamp).
	if s.pendingGrantRefr {
		emit("ReleaseP:delayedRefreshGrantAfterUnlock", func(ns *spFairState) {
			ns.pendingGrantRefr = false
			ns.grantClockExpired = false
		})
	}

	// 0b. Arriving M calling rtPWaitPush (exercises genuine full-ring capacity rejection).
	for i := uint8(0); i < 3; i++ {
		if s.prod[i] == spProdArriving {
			emit(fmt.Sprintf("Arriving%d:rtPWaitPush", i), func(ns *spFairState) {
				if spQueuePush(ns, i, mut) {
					ns.prod[i] = spProdWaitingP
				}
			})
			return out
		}
	}

	// 0c. Mutant-only late overflow registration after rtPWaitPush unlocked on full ring.
	for i := uint8(0); i < 3; i++ {
		if s.prod[i] == spProdOverflowUnreg {
			emit(fmt.Sprintf("Overflow%d:registerOverflowLateAfterUnlock", i), func(ns *spFairState) {
				ns.prod[i] = spProdOverflowWait
				ns.overflowCount++
				ns.overflowWoken = false
			})
		}
	}

	// 0d. Overflow waiter woken by rtPIdleSeq bump re-enters freed ring slot.
	if s.qLen < s.capLimit() && s.overflowWoken {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdOverflowWait {
				emit(fmt.Sprintf("OverflowWaiter%d:leaveOverflow+retryPush", i), func(ns *spFairState) {
					if ns.overflowCount > 0 {
						ns.overflowCount--
					}
					ns.overflowWoken = false
					ns.prod[i] = spProdWaitingP
					spQueuePush(ns, i, mut)
				})
				return out
			}
		}
	}

	// 0e1. Fast-path M_X temporarily holds idle P via CAS (pOwner == 4, NOT yet
	// attached via rtAttachP):
	//   - Step 2: granted M_A wakes once, sees P busy, and re-sleeps (spProdWaitingP)
	//     while retaining grantM.
	//   - Step 3: M_X executes rtAcquireIdlePPostCheck (rolls P back + re-wakes M_A
	//     unless mutant omits post-check or omits re-waking granted M_A).
	if s.pOwner == 4 {
		// Yielder's own wait-entry decision while speculative X transiently holds P
		// (pOwner == 4, !rtHasIdleP()):
		//   - Clean reference model: checks mp.workHandAck == 0 (NOT !rtHasIdleP())
		//     and ignores unrelated FIFO waiter rtPWaitersSeq bumps.
		//   - spMutantYielderBreaksWorkerHandoffOnNoIdleP: exits early on !rtHasIdleP().
		//   - spMutantWorkerHandoffSharesWaitersSeq: exits early ONLY on the distinct
		//     unrelated FIFO waiter completion event bumping rtPWaitersSeq.
		if s.handTarget == spHandWorker && !s.yCheckedNoIdle {
			if mut == spMutantYielderBreaksWorkerHandoffOnNoIdleP {
				emit("Yielder:mutantExitHandoffOnNoIdleP", func(ns *spFairState) {
					ns.yCheckedNoIdle = true
					ns.handTarget = spHandNone
				})
			} else {
				emit("Yielder:checkWorkHandAckStillZero(staysWaiting)", func(ns *spFairState) {
					ns.yCheckedNoIdle = true
				})
			}
		}
		if s.mode == spModeSpeculativeHandoffAck && s.handTarget == spHandWorker && !s.fifoSeqBumped {
			emit("UnrelatedFifoWaiter:complete->bumpWaitersSeq", func(ns *spFairState) {
				ns.fifoSeqBumped = true
				if mut == spMutantWorkerHandoffSharesWaitersSeq {
					// Shared rtPWaitersSeq falsely wakes Yielder on unrelated FIFO completion!
					ns.handTarget = spHandNone
				}
			})
		}
		// Two concurrent yielders Y0, Y1 active (handCount==2) with a genuinely
		// idle second P (np == 2 && procBOwner == -1): Worker1 ACTUALLY acquires
		// idle procB (procBOwner: -1 -> 3, workerCommits++), committing procB and
		// acking strictly ONE yielder Y0 (handCount: 2->1, keeping Y1 in
		// spProdYielding and handTarget==spHandWorker!). When np == 1, NO idle P
		// exists while X holds procA, so no worker can ack until X rolls back.
		if s.mode == spModeTwoYielderPerRoundAck && s.handCount == 2 && s.np == 2 && s.procBOwner == -1 {
			emit("Worker1:acquireIdleProcB->ackOnlyY0", func(ns *spFairState) {
				if mut != spMutantWorkerAcksY0WithoutAcquiringProcB {
					ns.procBOwner = 3
				}
				ns.workerCommits++
				ns.prod[0] = spProdDone
				if mut == spMutantGlobalWorkHandSeqWakesBothYielders {
					// Global counter falsely wakes BOTH Y0 and Y1 on 1 commit!
					ns.handoffAcks += 2
					ns.handCount = 0
					ns.handTarget = spHandNone
				} else {
					ns.handoffAcks++
					ns.handCount = 1
				}
			})
			return out
		}
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdFastTempHold {
				if s.grantM >= 0 && s.prod[s.grantM] == spProdWokenP {
					g := uint8(s.grantM)
					emit(fmt.Sprintf("Granted%d:wakeOnceSeeTempBusy->reSleepOnFutex", g), func(ns *spFairState) {
						ns.prod[g] = spProdWaitingP
					})
					return out
				}
				postActiveNonZero := s.qLen > 0 || s.grantM >= 0 || s.overflowCount > 0 || s.handTarget == spHandWorker
				if mut == spMutantFastPathOmitsPostAcquireWaiterRecheck || !postActiveNonZero {
					emit(fmt.Sprintf("FastTempHold%d:attachPWithoutRollback", i), func(ns *spFairState) {
						ns.pOwner = int8(i)
						ns.prod[i] = spProdRunning
						spOnPAcquired(ns, i, mut)
					})
				} else {
					emit(fmt.Sprintf("FastTempHold%d:postCheckRollback+reWakeGranted+enqueue", i), func(ns *spFairState) {
						ns.pOwner = -1
						ns.prod[i] = spProdWaitingP
						spQueuePush(ns, i, mut)
						if ns.handTarget == spHandWorker {
							// Worker handoff still active: leave handTarget=spHandWorker
							// and wake worker (rtWakeP) after releasing P.
							return
						}
						if mut != spMutantRollbackOmitsReWakeGranted {
							if spWakeOnePWaiter(ns, mut) {
								ns.handTarget = spHandWaiter
							}
						}
					})
				}
				return out
			}
		}
	}

	// 0e. Syscall-return M entering rtReacquirePFromSyscall fast-path admission check
	// right at the P-release window (pOwner == -1):
	//   - spProdFastPreChecked: already saw genuine active==0 at T0, now performs
	//     raw rtAcquireIdleP CAS into spProdFastTempHold (pOwner == 4).
	//   - spProdSyscallReturn: checks packed rtPWaitActive (unless wakeSplitWindow mutant).
	if s.pOwner == -1 {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdFastPreChecked {
				emit(fmt.Sprintf("FastPreChecked%d:tempReserveIdlePCAS", i), func(ns *spFairState) {
					ns.pOwner = 4
					ns.prod[i] = spProdFastTempHold
					if mut == spMutantSpeculativeAcquireAcksWorkerHandoff && ns.handTarget == spHandWorker {
						// Buggy old rtTryAcquirePSlot: speculatively clears worker handoff!
						ns.handTarget = spHandNone
					}
				})
				return out
			}
			if s.prod[i] == spProdSyscallReturn {
				fastActiveZero := (s.qLen == 0 && s.grantM < 0 && s.overflowCount == 0) || s.wakeSplitWindow
				if s.handTarget != spHandWorker && fastActiveZero {
					emit(fmt.Sprintf("SyscallReturn%d:fastAcquireIdleP(active==0)", i), func(ns *spFairState) {
						ns.pOwner = int8(i)
						ns.prod[i] = spProdRunning
						spOnPAcquired(ns, i, mut)
					})
				}
				if !s.wakeSplitWindow {
					emit(fmt.Sprintf("SyscallReturn%d:activeNonZero->enqueuePWaitRing", i), func(ns *spFairState) {
						ns.prod[i] = spProdWaitingP
						spQueuePush(ns, i, mut)
					})
				}
				return out
			}
		}
	}

	// 1. Running slot on procA.
	if s.pOwner >= 0 && s.pOwner < 3 {
		cur := uint8(s.pOwner)
		if s.prod[cur] == spProdRunning {
			if !s.preemptArmed[cur] {
				if s.obsSeq[cur] != s.runSeq[cur] {
					emit(fmt.Sprintf("SysmonStep1:observeRunSeq(Prod%d)", cur), func(ns *spFairState) {
						ns.obsSeq[cur] = ns.runSeq[cur]
						ns.obsQuantumReady[cur] = false
					})
					return out
				}
				if s.obsQuantumReady[cur] {
					emit(fmt.Sprintf("SysmonStep2:armPreempt(Prod%d)", cur), func(ns *spFairState) {
						ns.preemptArmed[cur] = true
					})
					return out
				}
				if !s.doneWork[cur] {
					emit(fmt.Sprintf("Prod%d:doBoundedWork->incBarrier", cur), func(ns *spFairState) {
						ns.doneWork[cur] = true
						// In worker-handoff-timeout mode, OS schedules the delayed
						// worker only after FIFO waiter Prod1 makes real progress.
						if ns.mode == spModeWorkerHandoffTimeout && cur == 1 {
							ns.workerDelayed = false
						}
						canExitNow := ns.mode == spModeReverseWaiterStarve ||
							ns.barrierCount() >= target ||
							(ns.mode == spModeWorkerCapSaturation && cur == 0) ||
							(ns.mode == spModeRingOverflowFallback && cur == 0) ||
							(ns.mode == spModeSyscallSplitGrantWindow && cur == 0) ||
							(ns.mode == spModeFastPathStalePreCheck && cur == 0)
						if canExitNow {
							ns.prod[cur] = spProdDone
							ns.pOwner = -1
							spNextWakeOnFinish(ns, mut, ns.mode == spModeWorkerCapSaturation && cur == 0)
						}
					})
					return out
				}
				if s.barrierCount() >= target ||
					(s.mode == spModeRingOverflowFallback && cur == 0) ||
					(s.mode == spModeSyscallSplitGrantWindow && cur == 0) ||
					(s.mode == spModeFastPathStalePreCheck && cur == 0) {
					emit(fmt.Sprintf("Prod%d:seeBarrierDone->exit", cur), func(ns *spFairState) {
						ns.prod[cur] = spProdDone
						ns.pOwner = -1
						spNextWakeOnFinish(ns, mut, ns.mode == spModeWorkerCapSaturation)
					})
					return out
				}
				emit(fmt.Sprintf("Prod%d:spinQuantumElapsed", cur), func(ns *spFairState) {
					ns.obsQuantumReady[cur] = true
				})
				return out
			}

			// preemptArmed[cur] == true -> consume preemptArmed[cur] = false FIRST.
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

			// In blocking-C-return mode, slot 1 yields via rtTryYieldPForWaiter +
			// rtEnsurePForGo (reacquiring P via rtAttachP ONLY, NOT rtLockedMYield!),
			// proving rtAttachP's own runSeq bump is necessary.
			if s.mode == spModeBlockingCReturn && cur == 1 {
				emit("Prod1:consumePreempt+rtReleasePIdle+rtEnsurePForGo", func(ns *spFairState) {
					ns.preemptArmed[cur] = false
					ns.pOwner = -1
					ns.prod[cur] = spProdWaitingP
					ns.fromYield[cur] = false
					spQueuePush(ns, cur, mut)
					if spWakeOnePWaiter(ns, mut) {
						ns.handTarget = spHandWaiter
					} else {
						ns.handTarget = spHandNone
					}
				})
				return out
			}

			emit(fmt.Sprintf("Prod%d:consumePreempt+preYieldPoll+rtLockedMYield", cur), func(ns *spFairState) {
				ns.preemptArmed[cur] = false
				// Pre-yield cold-path timer/netpoll poll (preempt.go): fires ALREADY-DUE
				// timers onto runq; does NOT fire spTimerNotYetDue future timers/fds.
				if ns.timerState == spTimerDuePreYield {
					ns.timerState = spTimerNone
					ns.prod[2] = spProdQueued
				}
				ns.pOwner = -1
				ns.prod[cur] = spProdYielding
				ns.fromYield[cur] = true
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
					workerWoken := ns.freeWorker == spWorkerSpawning || ns.freeWorker == spWorkerIdle ||
						(mut != spMutantFairYieldIgnoresNetpollOwner && ns.freeWorker == spWorkerNetpoll)
					if workerWoken {
						ns.handTarget = spHandWorker
					} else if mut == spMutantWorkerCapNoFallbackToWaiter {
						ns.handTarget = spHandWorker
					} else if spWakeOnePWaiter(ns, mut) {
						ns.handTarget = spHandWaiter
					} else {
						ns.handTarget = spHandNone
					}
				} else if spWakeOnePWaiter(ns, mut) {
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

	// 2. Worker acquireP OR bounded 2ms rtPWorkHandWaiters timeout fallback.
	// Note: timeout keeps workerDelayed=true so fallback MUST wake a FIFO waiter.
	if s.pOwner == -1 && (s.freeWorker == spWorkerSpawning || s.freeWorker == spWorkerIdle || s.freeWorker == spWorkerNetpoll) &&
		(s.handTarget == spHandWorker || s.handTarget == spHandNone) {
		if s.workerDelayed && s.handTarget == spHandWorker {
			emitKind(spEventHandoffTimeout, "Yielder:workerHandoffTimeout->fallbackWakeWaiter", func(ns *spFairState) {
				if mut == spMutantTimeoutCancelForgesCommitAndAck {
					ns.workerCommits++
					ns.handoffAcks++
				}
				ns.handTarget = spHandNone
				for i := uint8(0); i < 3; i++ {
					if ns.prod[i] == spProdYielding {
						ns.prod[i] = spProdWaitingP
						spQueuePush(ns, i, mut)
					}
				}
				if mut != spMutantWorkerTimeoutOmitsWakeWaiter {
					if spWakeOnePWaiter(ns, mut) {
						ns.handTarget = spHandWaiter
					}
				}
			})
		} else if !s.workerDelayed {
			emit("Worker:acquireP(procA)", func(ns *spFairState) {
				ns.pOwner = 3
				ns.freeWorker = spWorkerHasP
				if ns.handTarget == spHandWorker {
					ns.workerCommits++
					if ns.handCount > 1 {
						if mut == spMutantGlobalWorkHandSeqWakesBothYielders {
							ns.handoffAcks += ns.handCount
							ns.handCount = 0
							ns.handTarget = spHandNone
						} else {
							ns.handoffAcks++
							ns.handCount--
						}
					} else {
						if ns.handCount == 1 {
							ns.handoffAcks++
						}
						ns.handCount = 0
						ns.handTarget = spHandNone
						ns.yCheckedNoIdle = false
					}
				}
				// Ordinary worker commit pops/acks strictly ONE yielding producer
				// (leaving sibling yielding producers in spProdYielding unless the
				// global-seq mutant wakes all yielders at once).
				for i := uint8(0); i < 3; i++ {
					if ns.prod[i] == spProdYielding {
						ns.prod[i] = spProdWaitingP
						spQueuePush(ns, i, mut)
						if mut != spMutantGlobalWorkHandSeqWakesBothYielders {
							break
						}
					}
				}
			})
		}
	}

	// 3. Worker dispatchRunq / pollTimersAndNetpoll / busy-window release.
	if s.pOwner == 3 && s.freeWorker == spWorkerHasP {
		if s.mode == spModeBusyWindowGrant && !s.busyElapsed {
			emit("BusyWindow:500usElapsedWithZeroIdleP", func(ns *spFairState) {
				ns.busyElapsed = true
				ns.grantClockExpired = true
			})
			return out
		}
		if s.queuedProdCount() > 0 {
			for i := uint8(0); i < 3; i++ {
				if s.prod[i] == spProdQueued {
					emit(fmt.Sprintf("Worker:dispatchRunq(Prod%d)", i), func(ns *spFairState) {
						ns.prod[i] = spProdRunning
						ns.pOwner = int8(i)
						ns.freeWorker = spWorkerNone
						spOnPAcquired(ns, i, mut)
					})
					break
				}
			}
		} else if s.timerState != spTimerNone {
			emit("Worker:pollTimersAndNetpoll->wakeTimerG", func(ns *spFairState) {
				ns.timerState = spTimerNone
				ns.doneWork[2] = true
				ns.prod[2] = spProdDone
				ns.pOwner = -1
				ns.freeWorker = spWorkerIdle
				if spWakeOnePWaiter(ns, mut) {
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
				// 0->1 beganIdle P release refreshes rtPWaitGrantSince INDIVISIBLY under
				// rtPWaitLock (unless split mutant publishes pOwner=-1 before refresh!).
				if ns.grantM >= 0 {
					if mut == spMutantSplitZeroToOneReleaseAndGrantRefresh {
						ns.pendingGrantRefr = true
					} else if mut != spMutantBusyZeroIdleTimeExpiresGrant && mut != spMutantOmitGrantClockResetOnZeroToOne {
						ns.grantClockActive = true
						ns.grantClockExpired = false
					}
				}
				if mut == spMutantUnfairWorkerAlwaysWins {
					ns.handTarget = spHandWorker
					return
				}
				// If a second yielder is still waiting in rtPWorkHandRing (handCount > 0),
				// keep handTarget = spHandWorker so the next worker commit pops it!
				if ns.handCount > 0 {
					ns.handTarget = spHandWorker
					return
				}
				if spWakeOnePWaiter(ns, mut) {
					ns.handTarget = spHandWaiter
				} else {
					ns.handTarget = spHandNone
				}
			})
		}
	}

	// 4. Granted P-waiter claim, timed-retry recovery (250us osFutexWait), OR
	// stalled-grant expiration (>= 500us elapsed with idle P available).
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.grantM >= 0 && !s.wakeSplitWindow {
		if s.prod[s.grantM] == spProdWaitingP {
			g := uint8(s.grantM)
			emitKind(spEventTimedRetry250us, fmt.Sprintf("Granted%d:timedRetry250us", g), func(ns *spFairState) {
				ns.prod[g] = spProdWokenP
			})
		}
		if s.prod[s.grantM] == spProdWokenP || s.prod[s.grantM] == spProdClaimChecked {
			if (s.grantStalled || s.grantClockExpired) && s.qLen > 0 {
				if mut != spMutantDisableStalledGrantExpire {
					oldG := uint8(s.grantM)
					head := s.q[0]
					if mut == spMutantSplitCanClaimAndAcquirePTOCTOU && s.prod[oldG] == spProdWokenP {
						emit(fmt.Sprintf("Prod%d:splitCanClaimUnlocked", oldG), func(ns *spFairState) {
							ns.prod[oldG] = spProdClaimChecked
						})
						return out
					}
					if mut == spMutantSplitCanClaimAndAcquirePTOCTOU && s.prod[oldG] == spProdClaimChecked {
						emit(fmt.Sprintf("Head%d:promoteGrantWhileOldGPaused", head), func(ns *spFairState) {
							spQueueRemove(ns, head, mut)
							ns.grantM = int8(head)
							ns.grantStalled = false
							ns.grantClockExpired = false
							ns.prod[head] = spProdWokenP
						})
						return out
					}
					emit(fmt.Sprintf("Head%d:atomicExpireStalledGrant(%d)+claimP", head, oldG), func(ns *spFairState) {
						spQueueRemove(ns, head, mut)
						ns.grantM = -1
						ns.grantStalled = false
						ns.grantClockExpired = false
						ns.pOwner = int8(head)
						ns.prod[head] = spProdRunning
						ns.handTarget = spHandNone
						spOnPAcquired(ns, head, mut)
						ns.prod[oldG] = spProdWaitingP
						spQueuePush(ns, oldG, mut)
					})
				}
			} else {
				g := uint8(s.grantM)
				emit(fmt.Sprintf("Prod%d:atomicTryClaimP(fromGrantWake)", g), func(ns *spFairState) {
					ns.pOwner = int8(g)
					ns.prod[g] = spProdRunning
					ns.grantM = -1
					ns.grantClockExpired = false
					ns.handTarget = spHandNone
					spOnPAcquired(ns, g, mut)
					if mut != spMutantEarlyLockedMsDecrement && ns.lockedMs > 0 {
						ns.lockedMs--
					}
					for j := uint8(0); j < 3; j++ {
						if ns.prod[j] == spProdYielding {
							ns.prod[j] = spProdWaitingP
							spQueuePush(ns, j, mut)
						}
					}
				})
			}
		}
	}

	// 4a. Split TOCTOU mutant: paused oldG resumes and calls unlocked rtAcquireIdleP
	// after grantM transferred to head -> caught by FIFO_BARGE (grant=1 owner=0).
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

	// 4b. Queued non-grant waiter timeout barging mutant (old `queued || count == 0`).
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.qLen > 0 && s.grantM >= 0 && !s.grantStalled {
		if mut == spMutantTimeoutWaiterBargesAheadOfHead {
			for qi := uint8(0); qi < s.qLen; qi++ {
				cand := s.q[qi]
				if s.prod[cand] != spProdWaitingP {
					continue
				}
				emit(fmt.Sprintf("Waiter%d:250usTimeout->acquireP(oldQueuedGuard)", cand), func(ns *spFairState) {
					spQueueRemove(ns, cand, mut)
					ns.pOwner = int8(cand)
					ns.prod[cand] = spProdRunning
				})
			}
		}
	}

	// 4c. Overflow waiter fallback when ring is empty and no grant is active.
	if s.pOwner == -1 && s.handTarget != spHandWorker && s.grantM < 0 && s.qLen == 0 {
		for i := uint8(0); i < 3; i++ {
			if s.prod[i] == spProdOverflowWait && s.overflowWoken {
				emit(fmt.Sprintf("OverflowWaiter%d:acquireP(rtPIdleSeqFallback)", i), func(ns *spFairState) {
					if ns.overflowCount > 0 {
						ns.overflowCount--
					}
					ns.overflowWoken = false
					ns.pOwner = int8(i)
					ns.prod[i] = spProdRunning
					ns.handTarget = spHandNone
					spOnPAcquired(ns, i, mut)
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
					spOnPAcquired(ns, i, mut)
					if mut != spMutantEarlyLockedMsDecrement && ns.lockedMs > 0 {
						ns.lockedMs--
					}
				})
			}
		}
	}

	return out
}
