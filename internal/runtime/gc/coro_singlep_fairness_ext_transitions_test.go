package gc_test

// spFairExtNextStates models the dedicated multi-P / admission-boundary modes
// (18..22) added to verify rtPWaitGrantIdleMask, unconditional grow lock,
// speculative X suppressing rtWakeP, 2-worker 1-handoff contention with
// granted A, and ineligible main netpoll owner immediate fallback.
func spFairExtNextStates(s spFairState, mut singlePPreemptMutant, emit func(string, func(*spFairState))) ([]bfsEdge[spFairState], bool) {
	switch s.mode {
	case spModeGrantIdleMaskFastRelease:
		// Step 0: Fast releaser R already read rtPWaitActive==0 while holding procA
		// (bit 0); procB (bit 1) is idle at grant creation for A(0), so grantIdleMask={procB}.
		// Step 1: Opportunistic worker takes procB (curIdleMask=0) and >= 500us elapses.
		// Step 2: Fast releaser R clears bit 0 (curIdleMask={procA}) and pauses before
		// rtPWaitRefreshGrant; head B(1) calls rtPWaitTryClaimP.
		switch s.extStep {
		case 0:
			emit("Worker:takeProcB+500usElapsed", func(ns *spFairState) {
				ns.curIdleMask = 0
				ns.grantClockExpired = true
				ns.extStep = 1
			})
		case 1:
			emit("FastReleaserR:clearBit0BeforeRefresh", func(ns *spFairState) {
				ns.curIdleMask = 1 << 0
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(checkGrantIdleMask)", func(ns *spFairState) {
				if mut != spMutantOmitGrantIdleMaskOnFastRelease && (ns.curIdleMask&ns.grantIdleMask) == 0 {
					ns.grantIdleMask = ns.curIdleMask
					if mut != spMutantFastReleaseTryClaimOmitsClockReset {
						ns.grantClockExpired = false
					}
				}
				if ns.grantClockExpired && (mut == spMutantOmitGrantIdleMaskOnFastRelease || (ns.curIdleMask&ns.grantIdleMask) != 0) {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.extStep = 3
			})
		case 3:
			// Allow B to repoll before A runs so omitting grantClockExpired=false
			// in Step 2 fails organically via PREMATURE_GRANT_REVOKE!
			emit("HeadB:repollBeforeA", func(ns *spFairState) {
				if (ns.curIdleMask & ns.grantIdleMask) == 0 {
					ns.grantIdleMask = ns.curIdleMask
					ns.grantClockExpired = false
				}
				if ns.grantClockExpired && (ns.curIdleMask&ns.grantIdleMask) != 0 {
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
				ns.extStep = 9
			})
		case 4:
			emit("GranteeA:claimProcA->done", func(ns *spFairState) {
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.doneWork[0] = true
				ns.grantM = -1
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeGrowMaxProcsBusyRefresh:
		// Step 0: GOMAXPROCS(2->3) starts while procB (bit 1) is idle (grantIdleMask={procB}).
		// In mutant, grow snapshots hadIdle=true BEFORE acquiring rtPWaitLock!
		// Step 1: Worker takes procB (curIdleMask=0) and >= 500us elapses.
		// Step 2: Grow publishes procC (bit 2) under rtPWaitLock, narrowing grantIdleMask&=curIdle (0)
		// and refreshing clock to {procC} (unless mutant skipped refresh via stale hadIdle=true!).
		// Step 3: Head B(1) calls rtPWaitTryClaimP.
		switch s.extStep {
		case 0:
			emit("Worker:takeLastIdleProcB+500usElapsed", func(ns *spFairState) {
				ns.curIdleMask = 0
				ns.grantClockExpired = true
				ns.extStep = 1
			})
		case 1:
			emit("GOMAXPROCSGrow:publishProcC", func(ns *spFairState) {
				if mut == spMutantGrowSnapshotBeforeLockStaleHadIdle {
					// Unlocked stale hadIdle=true skipped refresh -> grantClockExpired stays true!
					ns.curIdleMask = 1 << 2
					ns.grantIdleMask = 1 << 2
					ns.extStep = 2
					return
				}
				// Unconditional rtPWaitLock narrows grantIdleMask &= curIdle (0), publishes procC, refreshes!
				ns.grantIdleMask &= ns.curIdleMask
				ns.curIdleMask = 1 << 2
				if ns.grantM >= 0 && ns.grantIdleMask == 0 {
					ns.grantIdleMask = ns.curIdleMask
					ns.grantClockExpired = false
				}
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(afterGrow)", func(ns *spFairState) {
				if ns.grantClockExpired && (ns.curIdleMask&ns.grantIdleMask) != 0 {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.extStep = 3
			})
		case 3:
			emit("GranteeA:claimNewProcC->done", func(ns *spFairState) {
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.doneWork[0] = true
				ns.grantM = -1
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeSpeculativeXSuppressWakeP:
		// Step 0: Yielder Y0 published handTarget=spHandWorker and released P, then
		// speculative X(2) transiently reserved P (pOwner=4, !rtHasIdleP()) BEFORE
		// Y0 calls rtWakeP().
		// Step 1: Y0 runs rtWakeP() (no-op because !rtHasIdleP(), so no worker woken!).
		// Clean: !rtHasIdleP() preserves handTarget=spHandWorker.
		// Mutant: Y0 sees !workerWoken and aborts handoff (handTarget=spHandNone).
		// Step 2: X(2) executes rtAcquireIdlePPostCheck (rolls back & wakes worker if
		// handTarget==spHandWorker; otherwise steals P -> HANDOFF_STEAL!).
		switch s.extStep {
		case 0:
			emit("SpeculativeX:reserveSolePBeforeWakeP", func(ns *spFairState) {
				ns.pOwner = 4
				ns.prod[2] = spProdFastTempHold
				ns.extStep = 1
			})
		case 1:
			emit("Yielder0:rtWakeP(suppressedByTempHold)->decideHandoff", func(ns *spFairState) {
				if mut == spMutantFairYieldAbortsWhenSpeculativeXHoldsP {
					// Ignores !rtHasIdleP() -> aborts handoff!
					ns.handTarget = spHandNone
				}
				ns.extStep = 2
			})
		case 2:
			emit("SpeculativeX:rtAcquireIdlePPostCheck", func(ns *spFairState) {
				if ns.handTarget == spHandWorker {
					ns.pOwner = -1
					ns.prod[2] = spProdWaitingP
					ns.freeWorker = spWorkerIdle
					ns.extStep = 3
				} else {
					ns.pOwner = 2
					ns.prod[2] = spProdRunning
					ns.extStep = 9
				}
			})
		case 3:
			emit("Worker:commitRolledBackP->ackY0", func(ns *spFairState) {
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
		// Step 0: W1 acquires procA (pOwner: -1 -> 3) and pops the sole handoff
		// under rtPWaitLock (handCount: 1 -> 0).
		// Step 1: W2 acquires procB (procBOwner: -1 -> 3, curIdleMask=0).
		// Step 2: W2 acquires rtPWaitLock, sees handCount==0 && grantM==0 && curIdleMask==0.
		// Clean: unified lock decision sets needRollback -> W2 rolls back procB & wakes A(0).
		// Mutant: W2 skipped rollback because precheck saw handCount==1 -> keeps procB -> WORKER_STOLE_GRANTED_P!
		switch s.extStep {
		case 0:
			emit("W1:acquireProcA+popSoleHandoff", func(ns *spFairState) {
				ns.pOwner = 3
				ns.curIdleMask = 1 << 1
				ns.workerCommits++
				ns.handoffAcks++
				ns.handCount = 0
				ns.handTarget = spHandNone
				ns.extStep = 1
			})
		case 1:
			emit("W2:acquireProcB(curIdleMask=0)", func(ns *spFairState) {
				ns.procBOwner = 3
				ns.curIdleMask = 0
				ns.extStep = 2
			})
		case 2:
			emit("W2:unifiedLockDecision(handCount==0,grantM==0)", func(ns *spFairState) {
				if mut != spMutantTwoWorkersSkipGrantCheckAfterPop {
					// W2 rolls back procB and wakes granted A(0).
					ns.procBOwner = -1
					ns.curIdleMask = 1 << 1
				}
				ns.extStep = 3
			})
		case 3:
			if s.procBOwner == -1 {
				emit("GranteeA:claimRolledBackProcB->done", func(ns *spFairState) {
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
				// Immediate fallback to FIFO waiter B(1), zero 2ms stall!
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
		// Stalled A(0) with rotating idle-P identities (1 -> 2 -> 1):
		// At least 1 P is ALWAYS idle across every step, rotating between procA
		// (bit 0) and procB (bit 1).
		// Step 0: Other P is released (1 -> 2 idle): clean unions newly released P
		// into grantIdleMask without resetting grantClockExpired; mutant omits union.
		// Step 1: Worker takes the previously idle P (2 -> 1, rotating idle identity!).
		// Step 2: Head B(1) calls rtPWaitTryClaimP:
		//   - Clean: (curIdleMask & grantIdleMask) != 0 && grantClockExpired -> B promotes!
		//   - Mutant: (curIdleMask & grantIdleMask) == 0 -> resets clock -> loops back to
		//     Step 0 with swapped bit -> zero-progress starvation cycle!
		switch s.extStep {
		case 0:
			emit("Releaser:releaseOtherP(1->2_unionContinuity)", func(ns *spFairState) {
				preIdle := ns.curIdleMask
				otherBit := uint8((1<<0)|(1<<1)) ^ preIdle
				postIdle := preIdle | otherBit
				ns.curIdleMask = postIdle
				if (preIdle & ns.grantIdleMask) != 0 {
					if mut == spMutantOmitUnionOnOneToTwoRelease {
						// Buggy mutant: narrows without unioning otherBit!
						ns.grantIdleMask = ns.grantIdleMask & preIdle
					} else {
						// Clean: preserves continuity and unions newly released otherBit!
						ns.grantIdleMask = (ns.grantIdleMask & preIdle) | (postIdle & otherBit)
					}
				} else {
					ns.grantIdleMask = postIdle
					ns.grantClockExpired = false
				}
				ns.extStep = 1
			})
		case 1:
			emit("Worker:takeOldIdleP(2->1_rotateIdentity)", func(ns *spFairState) {
				// Take whichever bit was idle at start of cycle so only the rotated bit remains.
				if (ns.curIdleMask & (1 << 0)) != 0 {
					if (ns.grantIdleMask & (1 << 0)) != 0 {
						ns.curIdleMask = 1 << 1
					} else {
						ns.curIdleMask = 1 << 0
					}
				} else {
					ns.curIdleMask = 1 << 0
				}
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(afterRotation)", func(ns *spFairState) {
				if (ns.curIdleMask & ns.grantIdleMask) == 0 {
					// Continuity lost -> clock resets and another rotation starts (cycle!).
					ns.grantIdleMask = ns.curIdleMask
					ns.grantClockExpired = false
					ns.extStep = 0
					return
				}
				ns.grantIdleMask &= ns.curIdleMask
				if ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdDone
					ns.extStep = 9
					return
				}
				ns.grantClockExpired = true
				ns.extStep = 0
			})
		}
		return nil, true

	case spModeWakingWorkerCapReached:
		// Worker cap reached (activeWorkers == workerCap), rtWorkerPark w==0,
		// but a worker is already awake in-flight between rtWorkerParkExit() and
		// rtAcquireIdlePForWorker() (freeWorker==spWorkerWaking, rtWorkerWaking > 0).
		// Step 0: Yielder0 runs rtWakePForHandoff after releasing procA:
		//   Clean: observes rtWorkerWaking > 0 and preserves handTarget=spHandWorker.
		//   Mutant: ignores rtWorkerWaking, sees w==0 && cap reached, aborts handoff!
		// Step 1: Speculative X(2) reserves procA and runs rtAcquireIdlePPostCheck:
		//   Clean: sees handTarget==spHandWorker -> rolls back procA!
		//   Mutant: sees handTarget==spHandNone -> keeps procA -> HANDOFF_STEAL!
		// Step 2: Waking worker completes rtAcquireIdlePForWorker (idle->worker) & acks Y0.
		switch s.extStep {
		case 0:
			emit("Yielder0:rtWakePForHandoff(wakingWorkerAtCap)", func(ns *spFairState) {
				if mut == spMutantFairYieldIgnoresWakingWorker {
					ns.handTarget = spHandNone
				}
				ns.extStep = 1
			})
		case 1:
			emit("SpeculativeX:reserveAndPostCheck(procA)", func(ns *spFairState) {
				if ns.handTarget == spHandWorker {
					ns.pOwner = -1
					ns.prod[2] = spProdWaitingP
					ns.extStep = 2
				} else {
					ns.pOwner = 2
					ns.prod[2] = spProdRunning
					ns.extStep = 9
				}
			})
		case 2:
			emit("WakingWorker:acquireProcA->commitAndAckY0", func(ns *spFairState) {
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

	case spModeGrowPreIdleBusyGap:
		// Step 0: Grow acquires rtPWaitLock while procB (bit 1) is idle
		// (grantIdleMask={procB}); buggy mutant snapshots preIdle={procB} BEFORE
		// storing rtMaxProcsVal.
		// Step 1: Speculative acquirer takes procB (curIdleMask=0) and >= 500us
		// elapses BEFORE grow stores rtMaxProcsVal=3.
		// Step 2: Grow stores rtMaxProcsVal=3 (curIdleMask={procC}) and checks
		// continuity:
		//   Clean: checks postIdle ({procC}) & grantIdleMask ({procB}) == 0 ->
		//     resets grantIdleMask={procC} and grantClockExpired=false!
		//   Mutant: checks stale preIdle ({procB}) & grantIdleMask ({procB}) != 0 ->
		//     unions procC while preserving grantClockExpired=true -> caught by
		//     EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK!
		// Step 3: Head B(1) calls rtPWaitTryClaimP; Step 4: Grantee A(0) claims procC.
		switch s.extStep {
		case 0:
			emit("Grow:lockPWaitLock(procBIdle)", func(ns *spFairState) {
				ns.preIdleSnap = ns.curIdleMask
				ns.extStep = 1
			})
		case 1:
			emit("SpecAcquirer:takeProcB+500usBeforeStore", func(ns *spFairState) {
				ns.curIdleMask = 0
				ns.grantClockExpired = true
				ns.extStep = 2
			})
		case 2:
			emit("Grow:storeMaxProcs3+refreshGrant", func(ns *spFairState) {
				ns.curIdleMask = 1 << 2
				postIdle := ns.curIdleMask
				if mut == spMutantGrowUsesPreIdleBeforeStore {
					if (ns.preIdleSnap & ns.grantIdleMask) != 0 {
						ns.grantIdleMask = (ns.grantIdleMask & ns.preIdleSnap) | postIdle
					} else {
						ns.grantIdleMask = postIdle
						ns.grantClockExpired = false
					}
				} else {
					if (postIdle & ns.grantIdleMask) != 0 {
						ns.grantIdleMask = postIdle
					} else {
						ns.grantIdleMask = postIdle
						ns.grantClockExpired = false
					}
				}
				ns.extStep = 3
			})
		case 3:
			emit("HeadB:rtPWaitTryClaimP(afterGrowBusyGap)", func(ns *spFairState) {
				if ns.grantClockExpired && (ns.curIdleMask&ns.grantIdleMask) != 0 {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				ns.extStep = 4
			})
		case 4:
			emit("GranteeA:claimProcC->done", func(ns *spFairState) {
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.doneWork[0] = true
				ns.grantM = -1
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeFastReleaseSpanningGrant:
		// Fast-path 1 -> 2 -> 1 release spanning grant creation with stalled A(0):
		// Releaser R read rtPWaitActive==0 while holding procA (bit 0); A(0) is then
		// granted with procB (bit 1) idle (grantIdleMask={procB}, grantClockExpired=true).
		// Step 0: R atomically clears bit 0 while procB is still idle (1 -> 2 overlap!)
		//   and calls rtPWaitOnFastRelease(bit0, oldRunning, np):
		//   Clean: sees (preIdleAtClear & grantIdleMask) != 0 && (curIdle & bit0) != 0 ->
		//     unions bit0 into grantIdleMask ({procA, procB}), keeping clock expired!
		//   Mutant: skips 1 -> 2 fast-release reconciliation -> grantIdleMask stays {procB}.
		// Step 1: Worker takes procB (2 -> 1, curIdleMask={procA}).
		// Step 2: Head B(1) calls rtPWaitTryClaimP:
		//   Clean: {procA} & {procA, procB} != 0 && grantClockExpired -> B promotes!
		//   Mutant: {procA} & {procB} == 0 -> resets clock -> loops back (starvation cycle!).
		switch s.extStep {
		case 0:
			emit("FastReleaserR:clearBit0+rtPWaitOnFastRelease(1->2)", func(ns *spFairState) {
				preIdleAtClear := ns.curIdleMask
				otherBit := uint8((1<<0)|(1<<1)) ^ preIdleAtClear
				ns.curIdleMask = preIdleAtClear | otherBit
				if mut != spMutantFastReleaseOmitsOneToTwoUnion {
					if (preIdleAtClear&ns.grantIdleMask) != 0 && (ns.curIdleMask&otherBit) != 0 {
						ns.grantIdleMask |= otherBit
					}
				}
				ns.extStep = 1
			})
		case 1:
			emit("Worker:takeOldIdleP(2->1)", func(ns *spFairState) {
				if (ns.grantIdleMask & (1 << 1)) != 0 {
					ns.curIdleMask = 1 << 0
				} else {
					ns.curIdleMask = 1 << 1
				}
				ns.extStep = 2
			})
		case 2:
			emit("HeadB:rtPWaitTryClaimP(afterFastRelease1To2)", func(ns *spFairState) {
				if (ns.curIdleMask & ns.grantIdleMask) == 0 {
					ns.grantIdleMask = ns.curIdleMask
					ns.grantClockExpired = false
					ns.extStep = 0
					return
				}
				ns.grantIdleMask &= ns.curIdleMask
				if ns.grantClockExpired {
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdDone
					ns.extStep = 9
					return
				}
				ns.grantClockExpired = true
				ns.extStep = 0
			})
		}
		return nil, true
	}
	return nil, false
}
