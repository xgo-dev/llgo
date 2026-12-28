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
				if mut == spMutantOmitGrantIdleMaskOnFastRelease {
					// Without grantIdleMask, B sees stale grantClockExpired && curIdle!=0 and revokes A!
					ns.grantM = -1
					ns.pOwner = 1
					ns.prod[1] = spProdRunning
					ns.extStep = 9
					return
				}
				// curIdleMask ({procA}) & grantIdleMask ({procB}) == 0 -> resets clock, B returns nil!
				if (ns.curIdleMask & ns.grantIdleMask) == 0 {
					ns.grantIdleMask = ns.curIdleMask
					ns.grantClockExpired = false
				}
				ns.extStep = 3
			})
		case 3:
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
				ns.prod[0] = spProdDone
				ns.handTarget = spHandNone
				ns.extStep = 9
			})
		}
		return nil, true

	case spModeTwoWorkersOneHandoffGrantA:
		// Two idle Ps (procA, procB), 1 active worker handoff (handCount==1), granted A(0).
		// Step 0: W1 and W2 both pass precheck and take procA and procB (curIdleMask=0).
		// Step 1: W1 acquires rtPWaitLock, pops sole handoff (handCount: 1->0), keeps procA.
		// Step 2: W2 acquires rtPWaitLock, sees handCount==0 && grantM==0 && curIdleMask==0.
		// Clean: unified lock decision sets needRollback -> W2 rolls back procB & wakes A(0).
		// Mutant: W2 skipped rollback because precheck saw handCount==1 -> keeps procB -> WORKER_STOLE_GRANTED_P!
		switch s.extStep {
		case 0:
			emit("W1+W2:bothAcquireIdlePs(curIdleMask=0)", func(ns *spFairState) {
				ns.curIdleMask = 0
				ns.extStep = 1
			})
		case 1:
			emit("W1:popSoleHandoffUnderLock(handCount=0)", func(ns *spFairState) {
				ns.handCount = 0
				ns.handTarget = spHandNone
				ns.extStep = 2
			})
		case 2:
			emit("W2:unifiedLockDecision(handCount==0,grantM==0)", func(ns *spFairState) {
				if mut == spMutantTwoWorkersSkipGrantCheckAfterPop {
					ns.w2KeptGrantP = true
					ns.extStep = 9
					return
				}
				// W2 rolls back procB and wakes granted A(0).
				ns.curIdleMask = 1 << 1
				ns.extStep = 3
			})
		case 3:
			emit("GranteeA:claimRolledBackProcB->done", func(ns *spFairState) {
				ns.grantM = -1
				ns.pOwner = 0
				ns.prod[0] = spProdDone
				ns.extStep = 9
			})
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
	}
	return nil, false
}
