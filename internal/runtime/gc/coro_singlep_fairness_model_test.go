package gc_test

import "fmt"

// Model E2: Exhaustive BFS + zero-progress-subgraph Tarjan SCC verification of
// single-P fair FIFO P-handoff across 13 contention scenarios, grounded in real
// preempt consumption, 2-step sysmon runSeq observation (separate rtAttachP vs
// rtLockedMYield bumps), packed indivisible rtPWaitActive, atomic
// rtPWaitTryClaimP, in-lock overflow registration, and explicit STW park.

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
	spMutantOmitAttachPRunSeqBump
	spMutantWorkerCapNoFallbackToWaiter
	spMutantTimeoutWaiterBargesAheadOfHead
	spMutantIgnoreTimerNetpollNeedWake
	spMutantSplitCanClaimAndAcquirePTOCTOU
	spMutantDisableStalledGrantExpire
	spMutantSplitCountAndGrantedSyscallSteal
	spMutantOverflowRegisterOutsideLock
	spMutantOverflowNoSlotWake
	spMutantSTWOmitsClearGrant
	spMutantWorkerTimeoutOmitsWakeWaiter
	spMutantFastPathOmitsPostAcquireWaiterRecheck
	spMutantRollbackOmitsReWakeGranted
	spMutantSpeculativeAcquireAcksWorkerHandoff
	spMutantBusyZeroIdleTimeExpiresGrant
	spMutantYielderBreaksWorkerHandoffOnNoIdleP
	spMutantWorkerHandoffSharesWaitersSeq
	spMutantGlobalWorkHandSeqWakesBothYielders
	spMutantSplitZeroToOneReleaseAndGrantRefresh
	spMutantFairYieldIgnoresNetpollOwner
	spMutantAcquireOneToZeroOmitsClearClock
	spMutantZeroToOneReleaseOmitsClockReset
	spMutantTryClaimRepollSeesStaleClock
	spMutantShrink2To1OmitsClearClock
	spMutantGrow1To2ResetsClock
	spMutantUncontendedAcquireIgnoresHandoffUnderLock
	spMutantTwoWorkersSkipGrantCheckAfterPop
	spMutantFairYieldPreservesIneligibleMainNetpollOwner
	spMutantOneToTwoReleaseResetsClock
	spMutantTwoToOneAcquireClearsClock
	spMutantOmitGrantClockResetOnZeroToOne
	spMutantOmitGrantClockStartOnZeroToOne
	spMutantWorkerAcksY0WithoutAcquiringProcB
	spMutantSplitParkWakingScanMissesTransition
	spMutantWorkerSleepsDuringActiveHandoff
	spMutantBoundedRingOverflowLaterArrivalBarges
	spMutantTimeoutCancelForgesCommitAndAck
	spMutantSTWCancelForgesCommitAndAck
)

// spEventKind classifies transition edges structurally so edge invariants NEVER
// inspect debug label strings (closing any label-substring bypass).
type spEventKind uint8

const (
	spEventNormal spEventKind = iota
	spEventHandoffTimeout
	spEventSTWCancel
	spEventHandoffCancel
	spEventTimedRetry250us
)

type spEdge struct {
	label string
	kind  spEventKind
	next  spFairState
}

const (
	spModeThreeProducerBarrier       uint8 = 0
	spModeReverseWaiterStarve        uint8 = 1
	spModeBlockingCReturn            uint8 = 2
	spModeShrink2To1Contention       uint8 = 3
	spModeWorkerCapSaturation        uint8 = 4
	spModeFIFONonBargingABC          uint8 = 5
	spModeGrantExpiration            uint8 = 6
	spModeSTWClearsGrant             uint8 = 7
	spModeRingOverflowFallback       uint8 = 8
	spModeLockedSpinnersTimer        uint8 = 9
	spModeWorkerHandoffTimeout       uint8 = 10
	spModeSyscallSplitGrantWindow    uint8 = 11
	spModeFastPathStalePreCheck      uint8 = 12
	spModeSpeculativeHandoffAck      uint8 = 13
	spModeBusyWindowGrant            uint8 = 14
	spModeTwoYielderPerRoundAck      uint8 = 15
	spModeUnifiedZeroToOneRelease    uint8 = 16
	spModeUnifiedShrink2To1To2       uint8 = 17
	spModeSpeculativeXSuppressWakeP  uint8 = 18
	spModeTwoWorkersOneHandoffGrantA uint8 = 19
	spModeIneligibleMainNetpollOwner uint8 = 20
	spModeRotatingIdlePStalledGrant  uint8 = 21
	spModeUnifiedAtomicParkWaking    uint8 = 22
	spModeUnifiedGrow1To2To1         uint8 = 23
	spModeUnboundedIntrusiveFIFO     uint8 = 24
)

const (
	spProdQueued         uint8 = 0  // Sitting in runq waiting for a worker M to dispatch it
	spProdRunning        uint8 = 1  // Bound to an M currently holding a valid P
	spProdYielding       uint8 = 2  // Released procA, waiting for target M to claim procA before queueing
	spProdWaitingP       uint8 = 3  // Queued in rtPWaitRing waiting for procA
	spProdWokenP         uint8 = 4  // Popped as rtPWaitGrantM, between wake and acquireP
	spProdPinned         uint8 = 5  // Pinned under recursive rtScheduleStep on M0 (mutant)
	spProdDone           uint8 = 6  // Finished execution (and freed its M in worker-cap mode)
	spProdOverflowWait   uint8 = 7  // Registered in rtPWaitOverflow, sleeping on rtPIdleSeq
	spProdClaimChecked   uint8 = 8  // Split TOCTOU mutant: passed rtPWaitCanClaim, unlocked before acquireP
	spProdSTWParked      uint8 = 9  // Parked inside gcSTWWait during an active STW interval
	spProdArriving       uint8 = 10 // About to call rtPWaitPush on a genuinely full ring
	spProdOverflowUnreg  uint8 = 11 // Mutant: rtPWaitPush unlocked on full ring before rtPWaitOverflow++
	spProdSyscallReturn  uint8 = 12 // Returning from exitsyscall into rtReacquirePFromSyscall fast path
	spProdFastPreChecked uint8 = 13 // Read genuine rtPWaitActive==0 at T0, paused before rtAcquireIdleP
	spProdFastTempHold   uint8 = 14 // Temporarily reserved idle P via CAS prior to rtAcquireIdlePPostCheck
)

const (
	spWorkerNone              uint8 = 0 // No free worker available yet
	spWorkerSpawning          uint8 = 1 // Spawned via rtSpawnWorkerMIfAllowed, not yet calling acquireP
	spWorkerIdle              uint8 = 2 // Idle worker woken and ready to call acquireP
	spWorkerHasP              uint8 = 3 // Worker acquired procA, ready to call dispatchRunq
	spWorkerNetpoll           uint8 = 4 // Eligible netpoll owner (owner==1 or eligible main owner==2)
	spWorkerMainNetpollInelig uint8 = 5 // Ineligible main netpoll owner (owner==2 with rtNeedWorkerMs!=0)
	spWorkerWaking            uint8 = 6 // Worker between rtWorkerParkExit and rtAcquireIdlePForWorker (rtWorkerWaking > 0)
)

const (
	spHandNone   uint8 = 0
	spHandWorker uint8 = 1 // Worker turn: wait for worker acquireP before P-waiters grab procA
	spHandWaiter uint8 = 2 // Waiter turn: granted P-waiter claims procA
)

const (
	spTimerNone        uint8 = 0 // No pending timer/netpoll waiter
	spTimerNotYetDue   uint8 = 1 // Armed future timer / blocked netpoll fd (pre-yield poll sees nothing ready)
	spTimerDuePreYield uint8 = 2 // Timer due right now (pre-yield rtTimersPoll fires it onto runq)
)

type spFairState struct {
	mode              uint8
	multiM            bool
	np                uint8    // GOMAXPROCS (1 or 2 -> shrinks to 1 in shrink mode)
	pOwner            int8     // -1=idle, 0..2=slot holding procA, 3=free worker holding procA
	procBOwner        int8     // -1=none/retired, 0..2=slot holding procB before shrink
	grantM            int8     // -1=none, 0..2=rtPWaitGrantM popped FIFO head permitted to claim procA
	grantStalled      bool     // true in grant-expiration mode: OS descheduled grantM >= 500us
	busyElapsed       bool     // true in busy-window mode once >= 500us elapsed with 0 idle Ps
	grantClockActive  bool     // true iff rtPWaitGrantSince != 0 (invariant: active <=> idle >= 1)
	grantClockExpired bool     // true when active rtPWaitGrantSince age >= 500us
	pendingGrantRefr  bool     // split mutant only: P released to idle before rtPWaitLock refresh
	yCheckedNoIdle    bool     // reference model: Yielder observed pOwner==4 and checked workHandAck==0
	fifoSeqBumped     bool     // unrelated FIFO waiter completion advanced rtPWaitersSeq
	curIdleMask       uint8    // current bitmask of idle Ps in multi-P unified-lock modes
	extStep           uint8    // deterministic sub-step in unified-lock multi-P / admission modes
	wParkState        uint8    // 0=waking, 1=parked(canSleep check), 2=sleeping, 3=exitedPark/retrying
	wParkTok          bool     // wake token published in rtWorkerPark
	yWakeDone         bool     // Yielder0 completed rtWakePForHandoff decision
	ySplitStep        uint8    // mutant only: split scan saw rtWorkerPark empty before checking rtWorkerWaking
	workerCommits     uint8    // count of real idle-P acquisitions committed by workers
	handoffAcks       uint8    // count of worker-handoff acks delivered to yielders
	stwStep           uint8    // 0=none, 1=STW requested, 2=waiter parked in gcSTWWait
	ringCap           uint8    // bounded rtPWaitRing capacity (0 means default 3; 1 exercises full-ring overflow)
	overflowCount     uint8    // rtPWaitOverflow count of overflow waiters registered on rtPIdleSeq
	overflowWoken     bool     // true once rtPIdleSeq advanced past overflow waiter's captured seq
	wakeSplitWindow   bool     // mutant only: rtPWaitCount=0 written before rtPWaitGranted=1
	timerState        uint8    // spTimer* state of pending timer/netpoll waiter
	workerDelayed     bool     // true in worker-handoff-timeout mode while worker is OS-delayed
	prod              [3]uint8 // spProd* for slots 0, 1, 2
	doneWork          [3]bool  // slot completed its pre-barrier work
	fromYield         [3]bool  // true iff slot released P via rtLockedMYield (vs exitsyscall/rtEnsurePForGo)
	preemptArmed      [3]bool  // real M preemptFlag bit (consumed by rtPreemptCheck BEFORE yielding)
	runSeq            [3]uint8 // mod-4 mp.preemptRunSeq bumped on rtAttachP / rtLockedMYield
	obsSeq            [3]uint8 // sysmon mp.preemptLastSeq
	obsQuantumReady   [3]bool  // true once sysmon observed runSeq AND quantum elapsed while spinning
	activeWorkers     uint8    // spawned worker Ms (excluding gMainM)
	workerCap         uint8    // max workers allowed by OS/rtMaxM-1
	lockedMs          uint8    // Go-managed Ms holding rtLockedMs quota
	freeWorker        uint8    // spWorker* state of free/spawning worker
	runqOrdActive     bool     // true in reverse-starve mode: ordinary Gs continuously refill runq
	ordRuns           uint8    // bounded ordinary G slices run in reverse-starve mode
	handTarget        uint8    // spHand* for current procA release handoff
	handCount         uint8    // active yielders in rtPWorkHandRing (per-M workHandAck isolation)
	turnParity        uint8    // 0/1 fair alternation between Worker turn and FIFO P-waiter turn
	qLen              uint8    // entries currently in rtPWaitRing
	q                 [3]uint8 // FIFO/LIFO queue of waiting slots
}

func (s spFairState) capLimit() uint8 {
	if s.ringCap == 0 {
		return 3
	}
	return s.ringCap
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
	return s.hasRunqWork() || (mut != spMutantIgnoreTimerNetpollNeedWake && s.timerState != spTimerNone)
}

func (s spFairState) progressKey() uint32 {
	var shrunk, timerDone uint32
	if s.np == 1 {
		shrunk = 1
	}
	if s.timerState == spTimerNone {
		timerDone = 1
	}
	return shrunk*128 + timerDone*64 + uint32(s.barrierCount())*8 + uint32(s.finishedCount())
}

func (s spFairState) checkSafety() string {
	// 1. Non-tautological FIFO grant ownership invariant derived directly from
	// real state fields (grantM & pOwner): while an active un-expired grantM
	// holds P-claim ownership, no OTHER M may acquire procA ahead of grantM.
	if s.grantM >= 0 && s.pOwner >= 0 && s.pOwner < 3 && s.pOwner != s.grantM {
		return fmt.Sprintf("FIFO_BARGE: grant=%d owner=%d", s.grantM, s.pOwner)
	}
	// 2. Non-tautological STW parked-grant invariant: a waiter parked inside
	// gcSTWWait MUST NOT retain rtPWaitGrantM.
	if s.grantM >= 0 && s.prod[s.grantM] == spProdSTWParked {
		return fmt.Sprintf("STW_PARKED_GRANT: grant=%d parked in STW", s.grantM)
	}
	// 3. Non-tautological overflow-wakeup invariant: if a ring slot is open
	// (qLen < ringCap) while a waiter is registered in rtPWaitOverflow, rtPIdleSeq
	// MUST have advanced (overflowWoken == true) so the admission wakeup is never lost.
	if s.qLen < s.capLimit() && s.overflowCount > 0 && !s.overflowWoken {
		return fmt.Sprintf("LOST_OVERFLOW_WAKE: qLen=%d cap=%d overflow=%d", s.qLen, s.capLimit(), s.overflowCount)
	}
	// 4. Non-tautological worker-handoff invariant: a speculative non-worker M2
	// must never steal a worker-handoff P while any yielder awaits worker commit.
	if (s.mode == spModeSpeculativeHandoffAck || s.mode == spModeSpeculativeXSuppressWakeP || s.mode == spModeUnifiedAtomicParkWaking) && s.prod[0] == spProdYielding && s.pOwner == 2 {
		return "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder0"
	}
	if s.mode == spModeTwoYielderPerRoundAck && s.prod[1] == spProdYielding && s.pOwner == 2 {
		return "HANDOFF_STEAL: speculative M2 stole worker-handoff P from Yielder1"
	}
	// 5. Non-tautological grant-clock invariant: head B(1) must never revoke
	// responsive grantee A(0) when idle dropped to 0 before >= 500us elapsed.
	if (s.mode == spModeBusyWindowGrant || s.mode == spModeUnifiedZeroToOneRelease || s.mode == spModeUnifiedShrink2To1To2) &&
		!s.grantStalled && s.pOwner == 1 && !s.doneWork[0] {
		return "PREMATURE_GRANT_REVOKE: head B(1) revoked responsive A(0) without continuous idle P"
	}
	// 6. Non-tautological 2-worker single-handoff invariant derived purely from
	// real procB ownership (zero mutant-only flags): after W2 completes its
	// unified rtPWaitLock decision (extStep==2), procB must stay idle for A(0).
	if s.mode == spModeTwoWorkersOneHandoffGrantA && s.extStep == 2 && s.grantM == 0 && s.procBOwner == 3 && s.curIdleMask == 0 {
		return "WORKER_STOLE_GRANTED_P: second worker kept sole P needed by grant=0"
	}
	// 7. Non-tautological ineligible main netpoll owner invariant: Yielder must
	// not keep handTarget==spHandWorker when only an ineligible main netpoll
	// owner exists and spawning is capped.
	if s.mode == spModeIneligibleMainNetpollOwner && s.handTarget == spHandWorker && s.freeWorker == spWorkerMainNetpollInelig {
		return "INELIGIBLE_MAIN_HANDOFF_STALL: yielder stalled waiting for ineligible main netpoll owner"
	}
	// 8. Non-tautological 1:1 ack-to-commit invariant: every worker handoff ack
	// MUST correspond to an actual idle-P acquisition committed by a worker, and
	// no terminal state may leave an unacknowledged worker handoff entry behind.
	if s.handoffAcks > s.workerCommits {
		return fmt.Sprintf("HANDOFF_ACK_WITHOUT_COMMIT: acks=%d commits=%d", s.handoffAcks, s.workerCommits)
	}
	if s.isTerminal() && s.handCount > 0 {
		return fmt.Sprintf("UNRESOLVED_HANDOFF_AT_TERMINAL: handCount=%d", s.handCount)
	}
	// 9. Non-tautological unbounded intrusive FIFO order invariant: later
	// arrival 2 must never acquire P ahead of earlier waiting arrival 1.
	if s.mode == spModeUnboundedIntrusiveFIFO && s.pOwner == 2 && s.prod[1] != spProdDone {
		return "FIFO_ORDER_VIOLATION: later=2 served before earlier=1"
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
	if s.mode == spModeTwoYielderPerRoundAck {
		return s.finishedCount() == 3
	}
	if s.mode == spModeUnifiedZeroToOneRelease || s.mode == spModeUnifiedShrink2To1To2 ||
		s.mode == spModeSpeculativeXSuppressWakeP || s.mode == spModeTwoWorkersOneHandoffGrantA ||
		s.mode == spModeIneligibleMainNetpollOwner || s.mode == spModeRotatingIdlePStalledGrant ||
		s.mode == spModeUnifiedGrow1To2To1 || s.mode == spModeUnboundedIntrusiveFIFO {
		return s.extStep == 9
	}
	if s.mode == spModeUnifiedAtomicParkWaking {
		return s.prod[0] == spProdDone
	}
	return s.np == 1 && s.finishedCount() == 3
}

func spQueuePush(ns *spFairState, id uint8, mut singlePPreemptMutant) bool {
	for i := uint8(0); i < ns.qLen; i++ {
		if ns.q[i] == id {
			return true
		}
	}
	// Clean unbounded intrusive FIFO enqueues unconditionally (no ring cap).
	if ns.mode == spModeUnboundedIntrusiveFIFO && mut != spMutantBoundedRingOverflowLaterArrivalBarges {
		ns.q[ns.qLen] = id
		ns.qLen++
		return true
	}
	if ns.qLen >= ns.capLimit() {
		if mut == spMutantOverflowRegisterOutsideLock {
			ns.prod[id] = spProdOverflowUnreg
		} else {
			ns.prod[id] = spProdOverflowWait
			ns.overflowCount++
			ns.overflowWoken = false
		}
		return false
	}
	ns.q[ns.qLen] = id
	ns.qLen++
	return true
}

func spQueueRemove(ns *spFairState, id uint8, mut singlePPreemptMutant) {
	for i := uint8(0); i < ns.qLen; i++ {
		if ns.q[i] == id {
			for j := i; j+1 < ns.qLen; j++ {
				ns.q[j] = ns.q[j+1]
			}
			ns.qLen--
			ns.q[ns.qLen] = 0
			if mut != spMutantOverflowNoSlotWake && ns.qLen < ns.capLimit() && ns.overflowCount > 0 {
				ns.overflowWoken = true
			}
			return
		}
	}
}

// spWakeOnePWaiter mirrors rtWakeOnePWaiter: if rtPWaitGrantM already holds
// the single grant, re-wake it; otherwise pop FIFO head (or LIFO top in mutant),
// assign rtPWaitGrantM, publish packed rtPWaitActive indivisibly (unless split
// mutant), and wake overflow waiters whenever a ring slot opens.
func spWakeOnePWaiter(ns *spFairState, mut singlePPreemptMutant) bool {
	if ns.grantM >= 0 {
		ns.prod[ns.grantM] = spProdWokenP
		return true
	}
	if ns.qLen == 0 {
		if ns.overflowCount > 0 {
			ns.overflowWoken = true
		}
		return false
	}
	var id uint8
	if mut == spMutantLIFOPWaitQueue {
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
	if mut == spMutantSplitCountAndGrantedSyscallSteal && ns.qLen == 0 {
		ns.wakeSplitWindow = true
	}
	if mut != spMutantOverflowNoSlotWake && ns.qLen < ns.capLimit() && ns.overflowCount > 0 {
		ns.overflowWoken = true
	}
	return true
}

func spNextWakeOnFinish(ns *spFairState, mut singlePPreemptMutant, freedWorker bool) {
	if freedWorker && ns.freeWorker == spWorkerNone {
		ns.freeWorker = spWorkerIdle
	}
	hasRunq := ns.hasRunqWork()
	if hasRunq && (ns.freeWorker == spWorkerIdle || ns.freeWorker == spWorkerSpawning) {
		ns.handTarget = spHandWorker
		return
	}
	if spWakeOnePWaiter(ns, mut) {
		ns.handTarget = spHandWaiter
		return
	}
	ns.handTarget = spHandNone
}

// spOnAttachP models rtAttachP bumping mp.preemptRunSeq for EVERY P attachment
// (including exitsyscall / rtEnsurePForGo paths that bypass rtLockedMYield).
// spOnLockedMYieldExit models rtLockedMYield's own runSeq bump only when
// fromYield[id] is true.
func spOnPAcquired(ns *spFairState, id uint8, mut singlePPreemptMutant) {
	if mut != spMutantOmitAttachPRunSeqBump && mut != spMutantOmitBumpRunSeqOnPAcquire {
		ns.runSeq[id] = (ns.runSeq[id] + 1) & 3
	}
	if ns.fromYield[id] {
		ns.fromYield[id] = false
		if mut != spMutantOmitBumpRunSeqOnPAcquire {
			ns.runSeq[id] = (ns.runSeq[id] + 1) & 3
		}
	}
}

// checkTransitionEdge enforces direct (prev -> next) transition invariants on
// every explored edge using strictly typed spEventKind (ZERO string matching on
// debug labels):
//  1. Worker handoff ack ownership transition: every non-timeout/non-STW-cancel
//     handoff pop (next.handCount < prev.handCount) must correspond to strictly
//     ONE valid P (id < np) transitioning idle (-1) -> worker (3) and strictly
//     ONE acknowledged yielder (leaving sibling yielders in spProdYielding).
//  2. Grant-clock 1 -> 0 clear and 0 -> 1 active+fresh start invariant.
func checkTransitionEdge(prev, next spFairState, kind spEventKind, label string) string {
	// Edge invariant 1a: timeout/STW/cancel edges MUST NOT forge worker commits
	// or handoff acks (zero counter change without a real P acquisition).
	if kind == spEventHandoffTimeout || kind == spEventSTWCancel || kind == spEventHandoffCancel {
		if next.workerCommits != prev.workerCommits || next.handoffAcks != prev.handoffAcks {
			return fmt.Sprintf("EDGE_CANCEL_FORGED_COMMIT: commits %d->%d acks %d->%d label=%s",
				prev.workerCommits, next.workerCommits, prev.handoffAcks, next.handoffAcks, label)
		}
	}
	// Edge invariant 1b: worker handoff ack ownership transition.
	if next.handCount < prev.handCount &&
		kind != spEventHandoffTimeout &&
		kind != spEventSTWCancel &&
		kind != spEventHandoffCancel {
		popped := prev.handCount - next.handCount
		pAcquiredByWorker := 0
		if prev.pOwner == -1 && next.pOwner == 3 {
			pAcquiredByWorker++
		}
		if prev.np >= 2 && prev.procBOwner == -1 && next.procBOwner == 3 {
			pAcquiredByWorker++
		}
		if popped != 1 || pAcquiredByWorker != 1 {
			return fmt.Sprintf("EDGE_ACK_WITHOUT_IDLE_TO_WORKER_P: popped=%d workerPAcq=%d label=%s", popped, pAcquiredByWorker, label)
		}
		prevYielding := prev.countState(spProdYielding)
		nextYielding := next.countState(spProdYielding)
		if prevYielding > 0 && prevYielding-nextYielding != 1 {
			return fmt.Sprintf("EDGE_ACK_MULTI_YIELDER: prevYielding=%d nextYielding=%d", prevYielding, nextYielding)
		}
	}
	// Edge invariant 2: 0 -> 1 idle-P transition with active grant MUST start
	// grantClockActive and clear grantClockExpired; 1 -> 0 MUST clear grantClockActive.
	if prev.grantM >= 0 && next.grantM == prev.grantM {
		if prev.mode == spModeBusyWindowGrant && prev.pOwner == 3 && next.pOwner == -1 && !next.pendingGrantRefr {
			if next.grantClockExpired {
				return "EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK: 0->1 release left grantClockExpired=true"
			}
			if !next.grantClockActive {
				return "EDGE_ZERO_TO_ONE_INACTIVE_GRANT_CLOCK: 0->1 left grantClockActive=false"
			}
		}
		if prev.mode == spModeUnifiedZeroToOneRelease || prev.mode == spModeUnifiedShrink2To1To2 {
			if prev.curIdleMask != 0 && next.curIdleMask == 0 && next.grantClockActive {
				return "EDGE_ONE_TO_ZERO_ACTIVE_GRANT_CLOCK: 1->0 left grantClockActive=true"
			}
			if prev.curIdleMask == 0 && next.curIdleMask != 0 {
				if !next.grantClockActive {
					return "EDGE_ZERO_TO_ONE_INACTIVE_GRANT_CLOCK: 0->1 left grantClockActive=false"
				}
				if next.grantClockExpired {
					return "EDGE_ZERO_TO_ONE_STALE_GRANT_CLOCK: 0->1 left grantClockExpired=true"
				}
			}
		}
	}
	return ""
}

// exploreNoProgressCycles performs exhaustive BFS and runs Tarjan SCC on the
// strict zero-progress subgraph (edges u -> v with progressKey(v) == progressKey(u)),
// catching ANY starvation cycle even when it has exiting edges.
func exploreNoProgressCycles(init spFairState, mut singlePPreemptMutant) (states int, viol string, dl bool, cycleFound bool, usedTimedRecovery bool) {
	adj := make(map[spFairState][]spFairState)
	queue := []spFairState{init}
	seen := map[spFairState]bool{init: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		states++
		if v := cur.checkSafety(); v != "" {
			return states, v, false, false, usedTimedRecovery
		}
		if cur.isTerminal() {
			continue
		}
		edges := spFairNextStates(cur, mut)
		if len(edges) == 0 {
			return states, "", true, false, usedTimedRecovery
		}
		curKey := cur.progressKey()
		for _, e := range edges {
			if ev := checkTransitionEdge(cur, e.next, e.kind, e.label); ev != "" {
				return states, ev, false, false, usedTimedRecovery
			}
			if e.kind == spEventTimedRetry250us {
				usedTimedRecovery = true
			}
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
	return states, "", false, cycleFound, usedTimedRecovery
}
