package gc_test

import (
	"fmt"
	"testing"
)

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
	// Slot 1 returns from exitsyscall/rtEnsurePForGo (fromYield[1]==false) with a
	// stale quantum observation (obsSeq[1]==runSeq[1] && obsQuantumReady[1]==true),
	// proving rtAttachP's own runSeq bump is necessary independent of rtLockedMYield.
	blockingCReturnInit := spFairState{
		mode: spModeBlockingCReturn, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdRunning, spProdWaitingP, spProdQueued}, doneWork: [3]bool{true, false, false},
		runSeq: [3]uint8{1, 1, 0}, obsSeq: [3]uint8{0, 1, 0}, obsQuantumReady: [3]bool{false, true, false},
		activeWorkers: 1, workerCap: 4, lockedMs: 1, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	shrink2To1Init := spFairState{
		mode: spModeShrink2To1Contention, multiM: true, np: 2, pOwner: 0, procBOwner: 1, grantM: -1,
		prod: [3]uint8{spProdRunning, spProdRunning, spProdQueued}, doneWork: [3]bool{true, false, false},
		runSeq: [3]uint8{1, 1, 0}, activeWorkers: 1, workerCap: 4,
	}
	workerCapSatInit := spFairState{
		mode: spModeWorkerCapSaturation, multiM: true, np: 1, pOwner: 1, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdWaitingP, spProdRunning, spProdQueued}, doneWork: [3]bool{false, true, false},
		runSeq: [3]uint8{0, 1, 0}, activeWorkers: 1, workerCap: 1, lockedMs: 1, qLen: 1, q: [3]uint8{0, 0, 0},
	}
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
	// Explicit 2-step STW parked interval: stwStep=1 parks grantM=0 into spProdSTWParked
	// before STW shrinks and finishes (stwStep=2).
	stwClearGrantInit := spFairState{
		mode: spModeSTWClearsGrant, multiM: true, np: 2, pOwner: -1, procBOwner: 2, grantM: 0, stwStep: 1,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdRunning}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, handTarget: spHandWaiter, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Genuinely full ring (qLen == ringCap == 1) + arriving slot 2 that hits
	// capacity rejection in spQueuePush, registers rtPWaitOverflow inside lock,
	// wakes when slot 0 exits and pops slot 1, and enters the freed ring slot.
	ringOverflowInit := spFairState{
		mode: spModeRingOverflowFallback, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1, ringCap: 1,
		prod: [3]uint8{spProdRunning, spProdWaitingP, spProdArriving}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Two locked spinners with empty runq and an armed future timer / blocked netpoll fd
	// (spTimerNotYetDue: pre-yield poll sees nothing ready, requiring a worker turn).
	lockedSpinnersTimerInit := spFairState{
		mode: spModeLockedSpinnersTimer, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		timerState: spTimerNotYetDue, prod: [3]uint8{spProdRunning, spProdWaitingP, spProdWaitingP},
		doneWork: [3]bool{true, true, false}, runSeq: [3]uint8{1, 1, 0},
		activeWorkers: 1, workerCap: 4, lockedMs: 1, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Two locked spinners at worker cap where the sole unlocked worker is
	// currently the active netpoll owner (rtNetpollOwner != 0, not parked in
	// rtWorkerPark): rtReleasePFairYield must preserve the worker handoff
	// when rtWakeP() breaks the netpoll owner instead of aborting back to S2.
	lockedSpinnersNetpollOwnerInit := spFairState{
		mode: spModeLockedSpinnersTimer, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		timerState: spTimerNotYetDue, prod: [3]uint8{spProdRunning, spProdWaitingP, spProdWaitingP},
		doneWork: [3]bool{true, true, false}, runSeq: [3]uint8{1, 1, 0},
		activeWorkers: 2, workerCap: 2, lockedMs: 2, freeWorker: spWorkerNetpoll,
		qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Two locked spinners with an already-due timer (spTimerDuePreYield: fired by
	// pre-yield rtTimersPoll onto runq).
	lockedSpinnersDuePreYieldInit := spFairState{
		mode: spModeLockedSpinnersTimer, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		timerState: spTimerDuePreYield, prod: [3]uint8{spProdRunning, spProdWaitingP, spProdWaitingP},
		doneWork: [3]bool{true, true, false}, runSeq: [3]uint8{1, 1, 0},
		activeWorkers: 1, workerCap: 4, lockedMs: 1, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Worker handoff timeout with an already-queued FIFO waiter (slot 1) and worker
	// unavailable independently of timeout so fallback MUST call spWakeOnePWaiter.
	workerHandoffTimeoutInit := spFairState{
		mode: spModeWorkerHandoffTimeout, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		workerDelayed: true, prod: [3]uint8{spProdRunning, spProdWaitingP, spProdQueued},
		doneWork: [3]bool{true, false, false}, runSeq: [3]uint8{1, 1, 0},
		activeWorkers: 1, workerCap: 4, lockedMs: 1, freeWorker: spWorkerIdle, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Indivisible packed rtPWaitActive vs split 2-store (rtPWaitCount=0 before rtPWaitGranted=1)
	// raced by an exitsyscall M entering rtReacquirePFromSyscall.
	syscallSplitInit := spFairState{
		mode: spModeSyscallSplitGrantWindow, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod:     [3]uint8{spProdRunning, spProdWaitingP, spProdSyscallReturn},
		doneWork: [3]bool{true, false, false}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Fast-path stale pre-check TOCTOU: slot 2 reads genuine rtPWaitActive==0 at T0
	// while slot 0 holds P, pauses while slot 1 pushes and gets granted P, then
	// resumes rtAcquireIdleP -> RCsc post-acquire check rolls back and wakes slot 1.
	fastStalePreCheckInit := spFairState{
		mode: spModeFastPathStalePreCheck, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod:     [3]uint8{spProdRunning, spProdArriving, spProdSyscallReturn},
		doneWork: [3]bool{true, false, false}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2,
	}
	// Speculative non-worker M2 passed T0 precheck before Yielder0 started a
	// worker-turn handoff; M2's speculative CAS must NOT acknowledge/clear
	// rtPWorkHandWaiters (ack belongs strictly to committed rtAcquireIdlePForWorker).
	speculativeHandoffAckInit := spFairState{
		mode: spModeSpeculativeHandoffAck, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: -1,
		prod:     [3]uint8{spProdYielding, spProdQueued, spProdFastPreChecked},
		doneWork: [3]bool{true, false, false}, runSeq: [3]uint8{1, 0, 1},
		activeWorkers: 1, workerCap: 4, lockedMs: 1, freeWorker: spWorkerIdle, handTarget: spHandWorker,
	}
	// 0-idle-P busy window across >= 500us while responsive A(0) holds grantM=0
	// and B(1) is ring head: 0->1 beganIdle P release refreshes rtPWaitGrantSince
	// so B(1) never overtakes responsive A(0).
	busyWindowGrantInit := spFairState{
		mode: spModeBusyWindowGrant, multiM: true, np: 1, pOwner: 3, procBOwner: -1, grantM: 0,
		prod:     [3]uint8{spProdWokenP, spProdWaitingP, spProdDone},
		doneWork: [3]bool{false, false, true}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, freeWorker: spWorkerHasP,
		runqOrdActive: true, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Two concurrent yielders Y0 and Y1 at np=1: speculative X holds the sole P
	// so NO worker can ack Y0 until X rolls back and Worker actually acquires procA;
	// first worker commit pops ONLY Y0 (leaving Y1 in spProdYielding until 2nd commit).
	twoYielderSinglePInit := spFairState{
		mode: spModeTwoYielderPerRoundAck, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: -1,
		prod:     [3]uint8{spProdYielding, spProdYielding, spProdFastPreChecked},
		doneWork: [3]bool{true, false, false}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, freeWorker: spWorkerIdle,
		runqOrdActive: true, handTarget: spHandWorker, handCount: 2,
	}
	// Two concurrent yielders Y0 and Y1 at np=2 (procB genuinely idle while X holds procA):
	// Worker1 actually acquires idle procB and acks strictly ONE yielder Y0 (keeping
	// handCount==1 and Y1 in spProdYielding so X still rolls back procA).
	twoYielderTwoPInit := spFairState{
		mode: spModeTwoYielderPerRoundAck, multiM: true, np: 2, pOwner: -1, procBOwner: -1, grantM: -1,
		prod:     [3]uint8{spProdYielding, spProdYielding, spProdFastPreChecked},
		doneWork: [3]bool{true, false, false}, runSeq: [3]uint8{1, 1, 1},
		activeWorkers: 2, workerCap: 4, lockedMs: 2, freeWorker: spWorkerIdle,
		runqOrdActive: true, handTarget: spHandWorker, handCount: 2,
	}
	// Unified rtPWaitLock: 1 -> 0 acquire clears clock, 0 -> 1 release resets
	// clock fresh, and HeadB repoll before A confirms zero premature revocation.
	unifiedZeroToOneInit := spFairState{
		mode: spModeUnifiedZeroToOneRelease, multiM: true, np: 2, pOwner: -1, procBOwner: -1,
		grantM: 0, grantClockActive: true, grantClockExpired: true, curIdleMask: 1 << 1,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdDone}, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Unified rtPublishMaxProcs: 2 -> 1 shrink clears clock (nowZeroIdle), busy
	// window passes, 1 -> 2 grow starts fresh clock -> B cannot revoke A!
	unifiedShrink2To1To2Init := spFairState{
		mode: spModeUnifiedShrink2To1To2, multiM: true, np: 2, pOwner: -1, procBOwner: -1,
		grantM: 0, grantClockActive: true, grantClockExpired: false, curIdleMask: 1 << 1,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdDone}, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Unified rtPublishMaxProcs: 2 -> 3 grow while procB is idle (!wasZeroIdle)
	// followed by worker acquiring procB (2 -> 1, procC stays idle) preserves
	// stalled A's clock so B promotes on first poll!
	unifiedGrow1To2To1Init := spFairState{
		mode: spModeUnifiedGrow1To2To1, multiM: true, np: 2, pOwner: -1, procBOwner: -1,
		grantM: 0, grantStalled: true, grantClockActive: true, grantClockExpired: true, curIdleMask: 1 << 1,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdDone}, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Speculative X attempts rtAcquireIdlePUncontended under rtPWaitLock while
	// Y0 has handCount==1 -> refused immediately; worker commits procA & acks Y0.
	specSuppressWakePInit := spFairState{
		mode: spModeSpeculativeXSuppressWakeP, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: -1,
		prod:       [3]uint8{spProdYielding, spProdQueued, spProdFastPreChecked},
		handTarget: spHandWorker, handCount: 1,
	}
	// Two workers W1+W2 both call rtAcquireIdlePForWorker under rtPWaitLock while
	// handCount==1 and A(0) holds grant: W1 pops handoff, W2 refuses procB immediately!
	twoWorkersOneHandoffInit := spFairState{
		mode: spModeTwoWorkersOneHandoffGrantA, multiM: true, np: 2, pOwner: -1, procBOwner: -1,
		grantM: 0, curIdleMask: (1 << 0) | (1 << 1), handTarget: spHandWorker, handCount: 1,
		prod: [3]uint8{spProdWokenP, spProdDone, spProdDone},
	}
	// Ineligible main netpoll owner (rtNetpollOwner==2 with rtNeedWorkerMs!=0)
	// at worker cap: rtReleasePFairYield must fall back immediately to B(1).
	ineligibleMainNetpollInit := spFairState{
		mode: spModeIneligibleMainNetpollOwner, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod: [3]uint8{spProdRunning, spProdWaitingP, spProdDone}, qLen: 1, q: [3]uint8{1, 0, 0},
		freeWorker: spWorkerMainNetpollInelig, activeWorkers: 2, workerCap: 2, lockedMs: 2,
	}
	// Stalled A(0) while two Ps rotate being idle (1 -> 2 -> 1): under unified
	// rtPWaitLock, neither 1->2 release nor 2->1 acquire touches rtPWaitGrantSince!
	rotatingIdlePStalledInit := spFairState{
		mode: spModeRotatingIdlePStalledGrant, multiM: true, np: 2, pOwner: -1, procBOwner: -1,
		grantM: 0, grantStalled: true, grantClockActive: true, grantClockExpired: true, curIdleMask: 1 << 0,
		prod: [3]uint8{spProdWokenP, spProdWaitingP, spProdDone}, qLen: 1, q: [3]uint8{1, 0, 0},
	}
	// Worker cap reached: atomic (rtWorkerPark, rtWorkerWaking) snapshot under
	// rtWorkerWakeLock prevents split-scan miss across waking <-> parked transitions.
	// Starts before Y publishes handoff so BOTH sleeping->token-wake (wParkState==2)
	// and no-token park-abort (wParkState==1 -> 3 with !wParkTok) are reachable.
	atomicParkWakingInit := spFairState{
		mode: spModeUnifiedAtomicParkWaking, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod:          [3]uint8{spProdRunning, spProdQueued, spProdFastPreChecked},
		activeWorkers: 1, workerCap: 1, freeWorker: spWorkerWaking,
	}
	// Unbounded intrusive doubly-linked FIFO queue on mState: BOTH clean and
	// bounded-ring mutant start with identical ringCap=1 so spQueuePush's
	// unbounded enqueue rule is what separates clean PASS from mutant FAIL.
	unboundedIntrusiveFIFOInit := spFairState{
		mode: spModeUnboundedIntrusiveFIFO, multiM: true, np: 1, pOwner: -1, procBOwner: -1, grantM: -1, ringCap: 1,
		prod: [3]uint8{spProdWaitingP, spProdArriving, spProdArriving}, qLen: 1, q: [3]uint8{0, 0, 0},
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
		{"11a_LockedSpinnersWithFutureTimerAndNetpoll", lockedSpinnersTimerInit},
		{"11b_LockedSpinnersWithDueTimerPreYieldPoll", lockedSpinnersDuePreYieldInit},
		{"11c_LockedSpinnersWithNetpollOwnerWorker", lockedSpinnersNetpollOwnerInit},
		{"12_WorkerHandoffTimeoutFallback", workerHandoffTimeoutInit},
		{"13_PackedPWaitActiveIndivisibleSyscallAdmission", syscallSplitInit},
		{"14_FastPathStalePreCheckCommitAndRollback", fastStalePreCheckInit},
		{"15_SpeculativeNonWorkerMustNotAckWorkerHandoff", speculativeHandoffAckInit},
		{"16_BusyZeroIdleWindowDoesNotExpireResponsiveGrant", busyWindowGrantInit},
		{"17a_TwoConcurrentYieldersSingleP_AckRequiresRealCommit", twoYielderSinglePInit},
		{"17b_TwoConcurrentYieldersTwoP_OneCommitAcksOnlyY0", twoYielderTwoPInit},
		{"18_UnifiedLock_ZeroToOneReleaseAndRepoll", unifiedZeroToOneInit},
		{"19_UnifiedLock_Shrink2To1To2ClearsAndRestartsClock", unifiedShrink2To1To2Init},
		{"20_UnifiedLock_Grow1To2To1PreservesStalledClock", unifiedGrow1To2To1Init},
		{"21_UnifiedLock_TwoWorkersOneHandoffWithGrantedA", twoWorkersOneHandoffInit},
		{"22_UnifiedLock_IneligibleMainNetpollOwnerNoStall", ineligibleMainNetpollInit},
		{"23_UnifiedLock_RotatingIdleP1To2To1PreservesClock", rotatingIdlePStalledInit},
		{"24_UnifiedLock_AtomicParkWakingSnapshotAtCap", atomicParkWakingInit},
		{"25_UnifiedLock_SpeculativeXRefusedUnderLock", specSuppressWakePInit},
		{"26_UnboundedIntrusiveFIFO_NoOverflowBarge", unboundedIntrusiveFIFOInit},
	} {
		n, viol, dl, cyc, timedRec := exploreNoProgressCycles(cfg.init, spMutantNone)
		if viol != "" || dl || cyc || timedRec {
			t.Fatalf("%s failed: states=%d viol=%q dl=%v noProgressCycle=%v timedRecovery=%v", cfg.name, n, viol, dl, cyc, timedRec)
		}
		t.Logf("Model E2 (%s): %d states, 0 violations, 0 deadlocks, 0 zero-progress cycles, 0 timed recoveries", cfg.name, n)
	}

	for _, tc := range []struct {
		name         string
		init         spFairState
		mut          singlePPreemptMutant
		wantViol     string
		wantDL       bool
		wantCycle    bool
		wantTimedRec bool
	}{
		{"Mutant_CoroPreemptPingPongsWaiterWithQueuedRunq", threeProdInit, spMutantPingPongWaiterWithRunq, "", false, true, false},
		{"Mutant_EarlyLockedMsDecrementStarvesSpawn", threeProdInit, spMutantEarlyLockedMsDecrement, "", false, true, false},
		{"Mutant_UnfairWaiterAlwaysWinsStarvesRunq", threeProdInit, spMutantUnfairWaiterAlwaysWins, "", false, true, false},
		{"Mutant_UnfairWorkerAlwaysWinsStarvesPWaiter", reverseStarveInit, spMutantUnfairWorkerAlwaysWins, "", false, true, false},
		{"Mutant_PreemptPollRecursesSingleMCoro", threeProdInit, spMutantRecursiveSingleMCoro, "", true, false, false},
		{"Mutant_PWaitQueueLIFOStarvesThirdM", threeSpinningInit, spMutantLIFOPWaitQueue, "", false, true, false},
		{"Mutant_OmitBumpRunSeqOnPAcquire", threeSpinningInit, spMutantOmitBumpRunSeqOnPAcquire, "", false, true, false},
		{"Mutant_OmitAttachPRunSeqBumpOnSyscallReturn", blockingCReturnInit, spMutantOmitAttachPRunSeqBump, "", false, true, false},
		{"Mutant_WorkerCapNoFallbackToWaiter", workerCapSatInit, spMutantWorkerCapNoFallbackToWaiter, "", true, false, false},
		{"Mutant_TimeoutWaiterBargesAheadOfHead", fifoNonBargeInit, spMutantTimeoutWaiterBargesAheadOfHead, "FIFO_BARGE: grant=0 owner=1", false, false, false},
		{"Mutant_ReleasePFairYieldIgnoresTimerNetpollNeedWake", lockedSpinnersTimerInit, spMutantIgnoreTimerNetpollNeedWake, "", false, true, false},
		{"Mutant_SplitCanClaimAndAcquirePTOCTOU", grantExpireInit, spMutantSplitCanClaimAndAcquirePTOCTOU, "FIFO_BARGE: grant=1 owner=0", false, false, false},
		{"Mutant_DisableStalledGrantExpire", grantExpireInit, spMutantDisableStalledGrantExpire, "", true, false, false},
		{"Mutant_SplitCountAndGrantedSyscallSteal", syscallSplitInit, spMutantSplitCountAndGrantedSyscallSteal, "FIFO_BARGE: grant=1 owner=2", false, false, false},
		{"Mutant_OverflowRegisterOutsideLockLosesWake", ringOverflowInit, spMutantOverflowRegisterOutsideLock, "LOST_OVERFLOW_WAKE: qLen=0 cap=1 overflow=1", false, false, false},
		{"Mutant_OverflowNoSlotWakeLosesAdmission", ringOverflowInit, spMutantOverflowNoSlotWake, "LOST_OVERFLOW_WAKE: qLen=0 cap=1 overflow=1", false, false, false},
		{"Mutant_STWOmitsClearGrant", stwClearGrantInit, spMutantSTWOmitsClearGrant, "STW_PARKED_GRANT: grant=0 parked in STW", false, false, false},
		{"Mutant_WorkerTimeoutOmitsWakeWaiter", workerHandoffTimeoutInit, spMutantWorkerTimeoutOmitsWakeWaiter, "", true, false, false},
		{"Mutant_FastPathOmitsPostAcquireWaiterRecheck", fastStalePreCheckInit, spMutantFastPathOmitsPostAcquireWaiterRecheck, "FIFO_BARGE: grant=1 owner=2", false, false, false},
		{"Mutant_RollbackOmitsReWakeGranted", fastStalePreCheckInit, spMutantRollbackOmitsReWakeGranted, "", false, false, true},
		{"Mutant_SpeculativeAcquireAcksWorkerHandoff", speculativeHandoffAckInit, spMutantSpeculativeAcquireAcksWorkerHandoff, "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder0", false, false, false},
		{"Mutant_YielderBreaksWorkerHandoffOnNoIdleP", speculativeHandoffAckInit, spMutantYielderBreaksWorkerHandoffOnNoIdleP, "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder0", false, false, false},
		{"Mutant_WorkerHandoffSharesWaitersSeq", speculativeHandoffAckInit, spMutantWorkerHandoffSharesWaitersSeq, "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder0", false, false, false},
		{"Mutant_GlobalWorkHandSeqWakesBothYielders_TwoP", twoYielderTwoPInit, spMutantGlobalWorkHandSeqWakesBothYielders, "EDGE_ACK_WITHOUT_IDLE_TO_WORKER_P: popped=2 workerPAcq=1 label=Worker1:acquireIdleProcB->ackOnlyY0", false, false, false},
		{"Mutant_GlobalWorkHandSeqWakesBothYielders_SingleP", twoYielderSinglePInit, spMutantGlobalWorkHandSeqWakesBothYielders, "EDGE_ACK_WITHOUT_IDLE_TO_WORKER_P: popped=2 workerPAcq=1 label=Worker:acquireP(procA)", false, false, false},
		{"Mutant_WorkerAcksY0WithoutAcquiringProcB", twoYielderTwoPInit, spMutantWorkerAcksY0WithoutAcquiringProcB, "EDGE_ACK_WITHOUT_IDLE_TO_WORKER_P: popped=1 workerPAcq=0 label=Worker1:acquireIdleProcB->ackOnlyY0", false, false, false},
		{"Mutant_BusyZeroIdleTimeExpiresGrant", busyWindowGrantInit, spMutantBusyZeroIdleTimeExpiresGrant, "EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK: 0->1 release left grantClockExpired=true", false, false, false},
		{"Mutant_OmitGrantClockResetOnZeroToOne", busyWindowGrantInit, spMutantOmitGrantClockResetOnZeroToOne, "EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK: 0->1 release left grantClockExpired=true", false, false, false},
		{"Mutant_SplitZeroToOneReleaseAndGrantRefresh", busyWindowGrantInit, spMutantSplitZeroToOneReleaseAndGrantRefresh, "PREMATURE_GRANT_REVOKE: head B(1) revoked responsive A(0) without continuous idle P", false, false, false},
		{"Mutant_FairYieldIgnoresNetpollOwner", lockedSpinnersNetpollOwnerInit, spMutantFairYieldIgnoresNetpollOwner, "", false, true, false},
		{"Mutant_AcquireOneToZeroOmitsClearClock", unifiedZeroToOneInit, spMutantAcquireOneToZeroOmitsClearClock, "EDGE_ONE_TO_ZERO_ACTIVE_GRANT_CLOCK: 1->0 left grantClockActive=true", false, false, false},
		{"Mutant_OmitGrantClockStartOnZeroToOne", unifiedZeroToOneInit, spMutantOmitGrantClockStartOnZeroToOne, "EDGE_ZERO_TO_ONE_INACTIVE_GRANT_CLOCK: 0->1 left grantClockActive=false", false, false, false},
		{"Mutant_ZeroToOneReleaseOmitsClockReset", unifiedZeroToOneInit, spMutantZeroToOneReleaseOmitsClockReset, "EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK: 0->1 left grantClockExpired=true", false, false, false},
		{"Mutant_TryClaimRepollSeesStaleClock", unifiedZeroToOneInit, spMutantTryClaimRepollSeesStaleClock, "PREMATURE_GRANT_REVOKE: head B(1) revoked responsive A(0) without continuous idle P", false, false, false},
		{"Mutant_Shrink2To1OmitsClearClock", unifiedShrink2To1To2Init, spMutantShrink2To1OmitsClearClock, "EDGE_ONE_TO_ZERO_ACTIVE_GRANT_CLOCK: 1->0 left grantClockActive=true", false, false, false},
		{"Mutant_Grow1To2ResetsClock", unifiedGrow1To2To1Init, spMutantGrow1To2ResetsClock, "", false, true, false},
		{"Mutant_UncontendedAcquireIgnoresHandoffUnderLock", specSuppressWakePInit, spMutantUncontendedAcquireIgnoresHandoffUnderLock, "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder0", false, false, false},
		{"Mutant_TwoWorkersSkipGrantGuardInLock", twoWorkersOneHandoffInit, spMutantTwoWorkersSkipGrantCheckAfterPop, "WORKER_STOLE_GRANTED_P: second worker kept sole P needed by grant=0", false, false, false},
		{"Mutant_FairYieldPreservesIneligibleMainNetpollOwner", ineligibleMainNetpollInit, spMutantFairYieldPreservesIneligibleMainNetpollOwner, "INELIGIBLE_MAIN_HANDOFF_STALL: yielder stalled waiting for ineligible main netpoll owner", false, false, false},
		{"Mutant_OneToTwoReleaseResetsClock", rotatingIdlePStalledInit, spMutantOneToTwoReleaseResetsClock, "", false, true, false},
		{"Mutant_TwoToOneAcquireClearsClock", rotatingIdlePStalledInit, spMutantTwoToOneAcquireClearsClock, "", false, true, false},
		{"Mutant_SplitParkWakingScanMissesTransition", atomicParkWakingInit, spMutantSplitParkWakingScanMissesTransition, "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder0", false, false, false},
		{"Mutant_WorkerSleepsDuringActiveHandoff", atomicParkWakingInit, spMutantWorkerSleepsDuringActiveHandoff, "", true, false, false},
		{"Mutant_BoundedRingOverflowLaterArrivalBarges", unboundedIntrusiveFIFOInit, spMutantBoundedRingOverflowLaterArrivalBarges, "FIFO_ORDER_VIOLATION: later=2 served before earlier=1", false, false, false},
		{"Mutant_TimeoutCancelForgesCommitAndAck", workerHandoffTimeoutInit, spMutantTimeoutCancelForgesCommitAndAck, "EDGE_CANCEL_FORGED_COMMIT: commits 0->1 acks 0->1 label=Yielder:workerHandoffTimeout->fallbackWakeWaiter", false, false, false},
		{"Mutant_STWCancelForgesCommitAndAck", stwClearGrantInit, spMutantSTWCancelForgesCommitAndAck, "EDGE_CANCEL_FORGED_COMMIT: commits 0->1 acks 0->1 label=Waiter0:enterSTWPark(clearGrant)", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, viol, dl, cyc, timedRec := exploreNoProgressCycles(tc.init, tc.mut)
			if tc.wantViol != "" && viol != tc.wantViol {
				t.Fatalf("%s: expected safety violation %q, got %q (states=%d dl=%v cyc=%v timedRec=%v)", tc.name, tc.wantViol, viol, n, dl, cyc, timedRec)
			}
			if tc.wantDL && !dl {
				t.Fatalf("%s: expected deadlock, got states=%d viol=%q dl=%v cyc=%v timedRec=%v", tc.name, n, viol, dl, cyc, timedRec)
			}
			if tc.wantCycle && !cyc {
				t.Fatalf("%s: expected zero-progress starvation cycle, got states=%d viol=%q dl=%v cyc=%v timedRec=%v", tc.name, n, viol, dl, cyc, timedRec)
			}
			if tc.wantTimedRec && !timedRec {
				t.Fatalf("%s: expected missed prompt rollback wake (250us timed recovery), got states=%d viol=%q dl=%v cyc=%v timedRec=%v", tc.name, n, viol, dl, cyc, timedRec)
			}
			t.Logf("%s caught cleanly: states=%d viol=%q dl=%v noProgressCycle=%v timedRecovery=%v", tc.name, n, viol, dl, cyc, timedRec)
		})
	}
}

// TestFormalSinglePCoroEdgeInvariantRejectsLabelBypass proves checkTransitionEdge
// classifies transitions strictly by typed spEventKind and NEVER exempts an
// invalid ack edge because of debug label substrings such as "BeforeSTWCheck"
// or "Timeout".
func TestFormalSinglePCoroEdgeInvariantRejectsLabelBypass(t *testing.T) {
	prev := spFairState{
		mode:       spModeTwoYielderPerRoundAck,
		multiM:     true,
		np:         2,
		pOwner:     4, // speculative X holds procA
		procBOwner: -1,
		handCount:  2,
		prod:       [3]uint8{spProdYielding, spProdYielding, spProdFastTempHold},
	}
	next := prev
	next.handCount = 1 // acked without transitioning any idle P (-1 -> 3)!
	next.prod[0] = spProdDone

	for _, trickyLabel := range []string{
		"Worker1:ackBeforeSTWCheck",
		"Worker1:ackBeforeTimeoutSTWCheck",
		"Worker1:ackBeforeHandoffCancel",
		"STWTimeoutFakeAck",
	} {
		viol := checkTransitionEdge(prev, next, spEventNormal, trickyLabel)
		if viol != fmt.Sprintf("EDGE_ACK_WITHOUT_IDLE_TO_WORKER_P: popped=1 workerPAcq=0 label=%s", trickyLabel) {
			t.Fatalf("label %q bypassed edge invariant: got %q", trickyLabel, viol)
		}
	}

	// Prove atomicParkWakingInit clean BFS visits BOTH the sleeping->token-wake
	// path (wParkState==2 -> 3) AND the no-token post-park abort path
	// (wParkState==1 && !wParkTok -> 3).
	init := spFairState{
		mode: spModeUnifiedAtomicParkWaking, multiM: true, np: 1, pOwner: 0, procBOwner: -1, grantM: -1,
		prod:          [3]uint8{spProdRunning, spProdQueued, spProdFastPreChecked},
		activeWorkers: 1, workerCap: 1, freeWorker: spWorkerWaking,
	}
	queue := []spFairState{init}
	seen := map[spFairState]bool{init: true}
	var sawSleepTokenWake, sawNoTokenAbort bool
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range spFairNextStates(cur, spMutantNone) {
			if cur.wParkState == 2 && e.next.wParkState == 3 {
				sawSleepTokenWake = true
			}
			if cur.wParkState == 1 && !cur.wParkTok && e.next.wParkState == 3 {
				sawNoTokenAbort = true
			}
			if !seen[e.next] {
				seen[e.next] = true
				queue = append(queue, e.next)
			}
		}
	}
	if !sawSleepTokenWake || !sawNoTokenAbort {
		t.Fatalf("atomicParkWaking clean BFS must visit both paths: sawSleepTokenWake=%v sawNoTokenAbort=%v", sawSleepTokenWake, sawNoTokenAbort)
	}
}
