package gc_test

import "testing"

func TestFormalSinglePCoroPreemptProtocol(t *testing.T) {
	threeProdInit := spFairState{
		mode: spModeThreeProducerBarrier, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdRunning, spProdQueued, spProdQueued}, runSeq: [3]uint8{1, 0, 0}, workerCap: 4,
	}
	reverseStarveInit := spFairState{
		mode: spModeReverseWaiterStarve, multiM: true, np: 1, pOwner: 3, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdWaitingP, spProdDone, spProdDone}, activeWorkers: 1, workerCap: 4,
		lockedMs: 1, freeWorker: spWorkerHasP, runqOrdActive: true, qLen: 1, q: [3]uint8{0, 0, 0},
	}
	blockingCReturnInit := spFairState{
		mode: spModeBlockingCReturn, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdRunning, spProdWaitingP, spProdQueued}, doneWork: [3]bool{true, false, false},
		runSeq: [3]uint8{1, 0, 0}, activeWorkers: 1, workerCap: 4, lockedMs: 1, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	shrink2To1Init := spFairState{
		mode: spModeShrink2To1Contention, multiM: true, np: 2, pOwner: 0, procBOwner: 1, grantM: -1,
		prod: [3]uint8{spProdRunning, spProdRunning, spProdQueued}, doneWork: [3]bool{true, false, false},
		runSeq: [3]uint8{1, 1, 0}, activeWorkers: 1, workerCap: 4,
	}
	// Note on Worker-Cap Saturation: if workerCap < K mutually-dependent
	// non-suspendable native C stacks exist (Go maxmcount physical thread limit),
	// OS threads are physically exhausted. This scenario verifies that whenever
	// cap is reached and a bound waiter (slot 0) can finish and free its M,
	// rtReleasePFairYield falls back to FIFO rtWakeOnePWaiter instead of hanging.
	workerCapSatInit := spFairState{
		mode: spModeWorkerCapSaturation, multiM: true, np: 1, pOwner: 1, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdWaitingP, spProdRunning, spProdQueued}, doneWork: [3]bool{false, true, false},
		runSeq: [3]uint8{0, 1, 0}, activeWorkers: 1, workerCap: 1, lockedMs: 1, qLen: 1, q: [3]uint8{0, 0, 0},
	}
	// Three spinning Ms bound; A(0) had a previous quantum expire (obsSeq==runSeq,
	// obsQuantumReady==true) before yielding, so omitting runSeq bump on acquireP
	// allows immediate Step 2 sysmon re-arm before A runs doBoundedWork.
	threeSpinningInit := spFairState{
		mode: spModeThreeProducerBarrier, multiM: true, np: 1, pOwner: 1, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdWaitingP, spProdRunning, spProdWaitingP}, doneWork: [3]bool{false, true, true},
		runSeq: [3]uint8{1, 1, 1}, obsSeq: [3]uint8{1, 0, 1}, obsQuantumReady: [3]bool{true, false, true},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, qLen: 2, q: [3]uint8{0, 2, 0},
	}
	fifoNonBargeInit := spFairState{
		mode: spModeFIFONonBargingABC, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: 0,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdWaitingP}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 3, handTarget: spHandWaiter, qLen: 2, q: [3]uint8{1, 2, 0},
	}
	grantExpireInit := spFairState{
		mode: spModeGrantExpiration, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: 0, grantStalled: true,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdWaitingP}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 3, handTarget: spHandWaiter, qLen: 2, q: [3]uint8{1, 2, 0},
	}
	stwClearGrantInit := spFairState{
		mode: spModeSTWClearsGrant, multiM: true, np: 2, pOwner: -1, procBOwner: 2, grantM: 0, stwPending: true,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdRunning}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, handTarget: spHandWaiter, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	ringOverflowInit := spFairState{
		mode: spModeRingOverflowFallback, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: 0, ringCap: 2,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdOverflowWait}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 3, handTarget: spHandWaiter, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Two locked spinners contending on procA with empty runq while a timer/netpoll
	// waiter (slot 2) waits for a worker turn to poll timers and set barrier.
	lockedSpinnersTimerInit := spFairState{
		mode: spModeLockedSpinnersTimer, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		pendingTimer: true, prod: [3]uint8{spProdRunning, spProdWaitingP, spProdWaitingP},
		doneWork: [3]bool{true, true, false}, runSeq: [3]uint8{1, 1, 0},
		activeWorkers: 1, workerCap: 4, lockedMs: 1, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Worker handoff timeout: woken worker delays past bounded 2ms rtPWorkHandWaiters
	// window; yielder falls back to FIFO waiter without deadlock or cycle.
	workerHandoffTimeoutInit := spFairState{
		mode: spModeWorkerHandoffTimeout, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		workerDelayed: true, prod: [3]uint8{spProdRunning, spProdQueued, spProdQueued},
		runSeq: [3]uint8{1, 0, 0}, workerCap: 4,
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
		{"8_GrantExpirationOnStalledOwner", grantExpireInit},
		{"9_STWAndShrinkClearActiveGrant", stwClearGrantInit},
		{"10_RingOverflowFallbackNoDeadlock", ringOverflowInit},
		{"11_LockedSpinnersWithPendingTimerAndNetpoll", lockedSpinnersTimerInit},
		{"12_WorkerHandoffTimeoutFallback", workerHandoffTimeoutInit},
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
		{"Mutant_TimeoutWaiterBargesAheadOfHead", fifoNonBargeInit, spMutantTimeoutWaiterBargesAheadOfHead, "FIFO_BARGE: grant=0 owner=1", false, false},
		{"Mutant_ReleasePFairYieldIgnoresTimerNetpollNeedWake", lockedSpinnersTimerInit, spMutantIgnoreTimerNetpollNeedWake, "", false, true},
		{"Mutant_SplitCanClaimAndAcquirePTOCTOU", grantExpireInit, spMutantSplitCanClaimAndAcquirePTOCTOU, "FIFO_BARGE: grant=1 owner=0", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, cyc := exploreNoProgressCycles(tc.init, tc.mut)
			if tc.wantViol != "" && viol != tc.wantViol {
				t.Fatalf("%s: expected safety violation %q, got %q (states=%d dl=%v cyc=%v)", tc.name, tc.wantViol, viol, n, dl, cyc)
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
