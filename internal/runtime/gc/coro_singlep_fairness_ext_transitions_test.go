package gc_test

// spFairExtNextStates models the linearizable unified-lock (rtPWaitLock +
// rtWorkerWakeLock) multi-P / admission-boundary modes (18..25):
//   - 1 -> 0 acquire clears rtPWaitGrantSince (grantClockActive=false)
//   - 0 -> 1 release/grow sets fresh rtPWaitGrantSince (grantClockExpired=false)
//   - 2 -> 1 -> 2 shrink+grow clears on 2->1 and restarts fresh on 1->2
//   - 1 -> 2 -> 1 grow+acquire and rotating-idle preserve rtPWaitGrantSince
//   - 2-worker single-handoff refusal under rtPWaitLock (zero rollback)
//   - speculative X refusal under rtPWaitLock (zero rollback)
//   - atomic (rtWorkerPark, rtWorkerWaking) snapshot under rtWorkerWakeLock
func spFairExtNextStates(s spFairState, mut singlePPreemptMutant, emit func(string, func(*spFairState))) ([]bfsEdge[spFairState], bool) {
	switch s.mode {
	case spModeUnifiedZeroToOneRelease:
		// Step 0: Acquire takes last idle P (1 -> 0) under rtPWaitLock:
		//   Clean: clears grantClockActive=false, grantClockExpired=false.
		//   Mutant_AcquireOneToZeroOmitsClearClock: leaves grantClockActive=true -> caught by EDGE_ONE_TO_ZERO_ACTIVE_GRANT_CLOCK!
		// Step 1: Release restores idle P (0 -> 1) under rtPWaitLock:
		//   Clean: sets grantClockActive=true, grantClockExpired=false.
		//   Mutant_ZeroToOneReleaseOmitsClockReset: leaves grantClockExpired=true -> caught by EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK!
		// Step 2: Head B(1) calls rtPWaitTryClaimP; Step 3: Head B repolls BEFORE A runs
		//   (Mutant_TryClaimRepollSeesStaleClock fails organically on HeadB:repollBeforeA!).
		switch s.extStep {
		case 0:
			emit("Acquire:takeLastIdleP(1->0)_underLock", func(ns *spFairState) {
				ns.curIdleMask = 0
				if mut != spMutantAcquireOneToZeroOmitsClearClock {
					ns.grantClockActive = false
					ns.grantClockExpired = false
				}
				ns.extStep = 1
			})
		case 1:
			emit("Release:restoreIdleP(0->1)_underLock", func(ns *spFairState) {
				ns.curIdleMask = 1 << 0
				ns.grantClockActive = true
				if mut == spMutantZeroToOneReleaseOmitsClockReset {
					ns.grantClockExpired = true
				} else {
					ns.grantClockExpired = false
				}
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(after0To1)", func(ns *spFairState) {
				if mut == spMutantTryClaimRepollSeesStaleClock {
					// Simulates stale clock surviving first check to be caught by repoll!
					ns.grantClockExpired = true
					ns.extStep = 3
					return
				}
				if ns.grantClockActive && ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.extStep = 3
			})
		case 3:
			emit("HeadB:repollBeforeA", func(ns *spFairState) {
				if ns.grantClockActive && ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.extStep = 4
			})
			emit("GranteeA:claimProcA->done", func(ns *spFairState) {
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.doneWork[0] = true
				ns.grantM = -1
				ns.grantClockActive = false
				ns.extStep = 9
			})
		case 4:
			emit("GranteeA:claimProcA->done", func(ns *spFairState) {
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.doneWork[0] = true
				ns.grantM = -1
				ns.grantClockActive = false
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeUnifiedShrink2To1To2:
		// 2 -> 1 -> 2 shrink-busy-grow under rtPublishMaxProcs (rtPWaitLock):
		// Step 0: GOMAXPROCS(2 -> 1) removes last idle procB (nowZeroIdle=true) -> clears clock!
		// Step 1: Busy window elapses at GOMAXPROCS(1) (0 idle Ps).
		// Step 2: GOMAXPROCS(1 -> 2) restores procB (wasZeroIdle=true) -> starts fresh clock!
		// Step 3: Head B(1) calls rtPWaitTryClaimP; Step 4: Grantee A(0) claims procB.
		switch s.extStep {
		case 0:
			emit("rtPublishMaxProcs(2->1)_underLock", func(ns *spFairState) {
				ns.np = 1
				ns.curIdleMask = 0
				if mut != spMutantShrink2To1OmitsClearClock {
					ns.grantClockActive = false
					ns.grantClockExpired = false
				}
				ns.extStep = 1
			})
		case 1:
			emit("BusyWindowAtGOMAXPROCS1", func(ns *spFairState) {
				if ns.grantClockActive {
					ns.grantClockExpired = true
				}
				ns.extStep = 2
			})
		case 2:
			emit("rtPublishMaxProcs(1->2)_underLock", func(ns *spFairState) {
				wasZeroIdle := ns.curIdleMask == 0
				ns.np = 2
				ns.curIdleMask = 1 << 1
				if wasZeroIdle {
					if !ns.grantClockActive {
						ns.grantClockActive = true
						ns.grantClockExpired = false
					}
				}
				ns.extStep = 3
			})
		case 3:
			emit("HeadB:rtPWaitTryClaimP(after2To1To2)", func(ns *spFairState) {
				if ns.grantClockActive && ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.extStep = 4
			})
		case 4:
			emit("GranteeA:claimProcB->done", func(ns *spFairState) {
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.doneWork[0] = true
				ns.grantM = -1
				ns.grantClockActive = false
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeUnifiedGrow1To2To1:
		// 1 -> 2 -> 1 grow-then-acquire-old-P with stalled A(0):
		// Step 0: GOMAXPROCS(2 -> 3) while procB is idle (!wasZeroIdle && !nowZeroIdle):
		//   Clean: preserves grantClockActive=true, grantClockExpired=true!
		//   Mutant_Grow1To2ResetsClock: resets grantClockExpired=false -> starvation cycle!
		// Step 1: Worker acquires old procB (2 -> 1, procC stays idle): preserves clock!
		// Step 2: Head B(1) calls rtPWaitTryClaimP: promotes on FIRST poll!
		switch s.extStep {
		case 0:
			emit("rtPublishMaxProcs(2->3)_1To2PreservesClock", func(ns *spFairState) {
				ns.np = 3
				ns.curIdleMask = (1 << 1) | (1 << 2)
				if mut == spMutantGrow1To2ResetsClock {
					ns.grantClockExpired = false
				}
				ns.extStep = 1
			})
		case 1:
			emit("Worker:acquireOldProcB(2->1)_preservesClock", func(ns *spFairState) {
				ns.curIdleMask = 1 << 2
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(afterGrow1To2To1)", func(ns *spFairState) {
				if ns.grantClockActive && ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdDone
					ns.grantClockActive = false
					ns.extStep = 9
					return
				}
				// Reset clock forces another grow/shrink rotation -> starvation cycle!
				ns.np = 2
				ns.curIdleMask = 1 << 1
				ns.extStep = 0
			})
		}
		return nil, true

	case spModeSpeculativeXSuppressWakeP:
		// Under unified rtPWaitLock: Yielder Y0 published handCount=1 and released procA.
		// Step 0: Speculative X(2) calls rtAcquireIdlePUncontended under rtPWaitLock:
		//   Clean: sees rtPWorkHandCount > 0 and returns nil immediately (0 steals!).
		//   Mutant_UncontendedAcquireIgnoresHandoffUnderLock: ignores handCount and takes procA -> HANDOFF_STEAL!
		// Step 1: Worker commits procA under rtPWaitLock, decrements handCount 1->0, acks Y0.
		switch s.extStep {
		case 0:
			emit("SpeculativeX:rtAcquireIdlePUncontended_underLock", func(ns *spFairState) {
				if mut == spMutantUncontendedAcquireIgnoresHandoffUnderLock {
					ns.pOwner = 2
					ns.prod[2] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.prod[2] = spProdWaitingP
				ns.freeWorker = spWorkerIdle
				ns.extStep = 1
			})
		case 1:
			emit("Worker:rtAcquireIdlePForWorker_underLock->ackY0", func(ns *spFairState) {
				ns.pOwner = 3
				ns.freeWorker = spWorkerHasP
				ns.workerCommits++
				ns.handoffAcks++
				ns.handCount = 0
				ns.prod[0] = spProdDone
				ns.handTarget = spHandNone
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeTwoWorkersOneHandoffGrantA:
		// Two idle Ps (procA, procB), 1 active worker handoff (handCount==1), granted A(0).
		// Step 0: W1 enters rtPWaitLock (idle=2, handCount=1), acquires procA, pops handoff (handCount: 1->0).
		// Step 1: W2 enters rtPWaitLock (idle=1, handCount=0, grantM==0):
		//   Clean: sees handCount==0 && grantM>=0 && idle<=1 -> refuses procB immediately (0 rollback)!
		//   Mutant_TwoWorkersSkipGrantCheckAfterPop: takes procB -> WORKER_STOLE_GRANTED_P!
		// Step 2: Guarded strictly on procBOwner == -1, A(0) claims procB.
		switch s.extStep {
		case 0:
			emit("W1:rtAcquireIdlePForWorker(procA)+popSoleHandoff", func(ns *spFairState) {
				ns.pOwner = 3
				ns.curIdleMask = 1 << 1
				ns.workerCommits++
				ns.handoffAcks++
				ns.handCount = 0
				ns.handTarget = spHandNone
				ns.extStep = 1
			})
		case 1:
			emit("W2:rtAcquireIdlePForWorker(handCount==0,grantM==0,idle==1)", func(ns *spFairState) {
				if mut == spMutantTwoWorkersSkipGrantCheckAfterPop {
					ns.procBOwner = 3
					ns.curIdleMask = 0
				}
				ns.extStep = 2
			})
		case 2:
			if s.procBOwner == -1 {
				emit("GranteeA:claimProcB->done", func(ns *spFairState) {
					ns.grantM = -1
					ns.procBOwner = 0
					ns.curIdleMask = 0
					ns.prod[0] = spProdDone
					ns.extStep = 9
				})
			}
		}
		return nil, true

	case spModeIneligibleMainNetpollOwner:
		// Two locked spinners at worker cap where gMainM owns netpoll with
		// rtNeedWorkerMs != 0 (spWorkerMainNetpollInelig). Yielder must cancel
		// worker handoff immediately and hand P to queued waiter B(1).
		switch s.extStep {
		case 0:
			emit("Yielder0:rtReleasePFairYield(ineligibleMainNetpoll)", func(ns *spFairState) {
				ns.pOwner = -1
				ns.prod[0] = spProdYielding
				if mut == spMutantFairYieldPreservesIneligibleMainNetpollOwner {
					ns.handTarget = spHandWorker
					ns.extStep = 1
					return
				}
				spWakeOnePWaiter(ns, mut)
				ns.handTarget = spHandWaiter
				ns.extStep = 1
			})
		case 1:
			emit("WaiterB:claimImmediateFallbackP->done", func(ns *spFairState) {
				ns.grantM = -1
				ns.pOwner = 1
				ns.prod[1] = spProdDone
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeRotatingIdlePStalledGrant:
		// Stalled A(0) while two Ps rotate being idle (1 -> 2 -> 1):
		// Under unified rtPWaitLock:
		//   Step 0 (1 -> 2 release): !wasZeroIdle -> preserves rtPWaitGrantSince!
		//   Step 1 (2 -> 1 acquire): idleAfter > 0 -> preserves rtPWaitGrantSince!
		//   Step 2: Head B(1) promotes on FIRST poll!
		switch s.extStep {
		case 0:
			emit("Release:1To2_preservesGrantClock", func(ns *spFairState) {
				ns.curIdleMask = (1 << 0) | (1 << 1)
				if mut == spMutantOneToTwoReleaseResetsClock {
					ns.grantClockExpired = false
				}
				ns.extStep = 1
			})
		case 1:
			emit("Acquire:2To1_preservesGrantClock", func(ns *spFairState) {
				if (ns.curIdleMask & (1 << 0)) != 0 {
					ns.curIdleMask = 1 << 1
				} else {
					ns.curIdleMask = 1 << 0
				}
				if mut == spMutantTwoToOneAcquireClearsClock {
					ns.grantClockActive = false
					ns.grantClockExpired = false
				}
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(after1To2To1)", func(ns *spFairState) {
				if ns.grantClockActive && ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdDone
					ns.grantClockActive = false
					ns.extStep = 9
					return
				}
				ns.extStep = 0
			})
		}
		return nil, true

	case spModeUnifiedAtomicParkWaking:
		// Worker transitioning waking <-> parked under rtWorkerWakeLock at cap:
		// Step 0: Yielder0 enters rtWakePForHandoff under rtWorkerWakeLock:
		//   Clean: single atomic snapshot sees either parked or waking -> preserves handoff!
		//   Mutant_SplitParkWakingScanMissesTransition: split scan misses transition -> aborts handoff!
		// Step 1: Speculative X(2) tries rtAcquireIdlePUncontended under rtPWaitLock.
		// Step 2: Waking/woken worker commits procA and acks Y0.
		switch s.extStep {
		case 0:
			emit("Yielder0:rtWakePForHandoff_underWorkerWakeLock", func(ns *spFairState) {
				if mut == spMutantSplitParkWakingScanMissesTransition {
					ns.handTarget = spHandNone
				}
				ns.extStep = 1
			})
		case 1:
			emit("SpeculativeX:rtAcquireIdlePUncontended_underLock", func(ns *spFairState) {
				if ns.handTarget == spHandWorker {
					ns.prod[2] = spProdWaitingP
					ns.extStep = 2
				} else {
					ns.pOwner = 2
					ns.prod[2] = spProdRunning
					ns.extStep = 9
				}
			})
		case 2:
			emit("Worker:acquireProcA->commitAndAckY0", func(ns *spFairState) {
				ns.pOwner = 3
				ns.freeWorker = spWorkerHasP
				ns.workerCommits++
				ns.handoffAcks++
				ns.handCount = 0
				ns.handTarget = spHandNone
				ns.prod[0] = spProdDone
				ns.extStep = 9
			})
		}
		return nil, true
	}
	return nil, false
}
