//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Batched netpoll readiness collection and direct-handoff goroutine dispatch.
// Keeps all ready-goroutine buffers strictly stack-local (zero address-of
// escapes and zero runtime.gcAlloc calls under //go:nosplit), coalesces
// rtPollWaiters into one atomic update, and issues at most one batched
// rtWakePN wakeup while returning the first ready goroutine directly to the
// polling M with zero runqueue round-trip and zero futex wakeup.

//go:nosplit
func rtPollCollectOne(pd *pollDesc, mode int) (*g, *g, int32) {
	if pd == nil {
		return nil, nil, 0
	}
	var rg, wg *g
	var d1, d2 int32
	if mode == 'r' || mode == 'r'+'w' {
		rg, d1 = rtPollUnblockSlot(pd, 'r', true)
	}
	if mode == 'w' || mode == 'r'+'w' {
		wg, d2 = rtPollUnblockSlot(pd, 'w', true)
	}
	return rg, wg, d1 + d2
}

// rtPollTryClaimDirect atomically transitions a parked goroutine directly to
// gRunnable for immediate execution on mp without pushing it through pp.runq
// or issuing rtWakeP. Returns false if gp must instead be woken through
// goreadyNoWake (direct-parked OS thread, gParkParking race, or main-M
// LockOSThread migration).
//
//go:nosplit
func rtPollTryClaimDirect(mp *mState, gp *g) bool {
	if gp == nil {
		return false
	}
	if gp.lockedCount > 0 || (gp.isMain && rtAtomicLoadRelaxed32(&gp.isMainCoro) == 0) {
		return false
	}
	if mp != nil && mp.isMain && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) != 0 {
		return false
	}
	if rtMultiM == 0 {
		if gp.isMain && gp.parkState == gParkNone {
			return false
		}
		if gp.status == gDead || gp.status == gRunnable || gp.status == gRunning {
			return false
		}
		if gp.hasFlag(gFlagNeedWorkerM) {
			gp.clearFlag(gFlagNeedWorkerM)
			rtAtomicXadd32(&rtNeedWorkerMs, -1)
		}
		gp.clearFlag(gFlagParked)
		gp.parkState, gp.waitReason, gp.status = gParkNone, waitReasonZero, gRunnable
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
		return true
	}
	for {
		st := rtAtomicLoad32(&gp.parkState)
		if st != gParkWaiting {
			return false
		}
		if rtAtomicCas32(&gp.parkState, gParkWaiting, gParkNone) {
			if gp.hasFlag(gFlagNeedWorkerM) {
				gp.clearFlag(gFlagNeedWorkerM)
				rtAtomicXadd32(&rtNeedWorkerMs, -1)
			}
			gp.clearFlag(gFlagParked)
			gp.waitReason, gp.status = waitReasonZero, gRunnable
			return true
		}
	}
}

// rtPollMarkForGlob transitions gp from gParkWaiting to gRunnable for batch
// global-runqueue insertion when idle Ps exist (Stock Go injectglist pattern).
// Returns false when gp must fall back to goreadyNoWake (LockOSThread, main
// direct park, or gParkParking race).
//
//go:nosplit
//go:nowritebarrierrec
func rtPollMarkForGlob(gp *g) bool {
	if gp == nil || gp.lockedCount > 0 || (gp.isMain && rtAtomicLoadRelaxed32(&gp.isMainCoro) == 0) {
		return false
	}
	for {
		st := rtAtomicLoad32(&gp.parkState)
		if st != gParkWaiting {
			return false
		}
		if rtAtomicCas32(&gp.parkState, gParkWaiting, gParkNone) {
			if gp.hasFlag(gFlagNeedWorkerM) {
				gp.clearFlag(gFlagNeedWorkerM)
				rtAtomicXadd32(&rtNeedWorkerMs, -1)
			}
			gp.clearFlag(gFlagParked)
			gp.waitReason, gp.status = waitReasonZero, gRunnable
			gp.schedNext = nil
			return true
		}
	}
}

// rtPollBatchGlobBudget returns how many extra ready goroutines should be
// routed directly to globRunq so waking idle Ps each pop one in O(1) without
// work-stealing contention or runnext-hiding misses.
//
//go:nosplit
func rtPollBatchGlobBudget(nReady int) uint32 {
	if nReady <= 1 || rtMultiM == 0 {
		return 0
	}
	idle := rtIdlePCount()
	if idle <= 0 {
		return 0
	}
	return uint32(idle)
}

//go:nosplit
func rtPollDispatchBatchStep(dispM *mState, gp, firstG, globHead, globTail *g, globN, globBudget uint32, canClaim bool) (*g, *g, *g, uint32, int) {
	if canClaim && firstG == nil && rtPollTryClaimDirect(dispM, gp) {
		return gp, globHead, globTail, globN, 0
	}
	if globN < globBudget && rtMultiM != 0 && rtPollMarkForGlob(gp) {
		if globHead == nil {
			globHead = gp
		} else {
			globTail.schedNext = gp
		}
		return firstG, globHead, gp, globN + 1, 1
	}
	if goreadyNoWake(gp, false) {
		return firstG, globHead, globTail, globN, 1
	}
	return firstG, globHead, globTail, globN, 0
}

//go:nosplit
func rtPollFlushGlobBatch(head, tail *g, n uint32) {
	if n > 0 && head != nil {
		globRunqPushBatch(head, tail, n)
	}
}

// netpollPollNonBlock performs a non-blocking poll when waiters exist and no
// blocking netpoll owner holds rtNetpollOwner, returning the first ready
// goroutine directly to mp (when mp owns a P) and batch-waking any remaining
// ready goroutines with a single rtWakePN call.
//
//go:nosplit
func netpollPollNonBlock(mp *mState) *g {
	if rtPollWaiterCount() == 0 {
		return nil
	}
	if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		return nil
	}
	firstG, wakeN, _ := netpollPollDispatch(0, mp, mp != nil && mp.p != nil)
	if wakeN > 0 {
		rtWakeP()
	}
	return firstG
}

// netpollPoll polls the OS netpoller, enqueues all unblocked goroutines with
// one aggregated waiter-count update and one batched rtWakePN wakeup, and
// returns the number of goroutines unblocked.
//
//go:nosplit
func netpollPoll(delayNs int64) int {
	_, wakeN, n := netpollPollDispatch(delayNs, rtCurrentM(), false)
	if wakeN > 0 {
		rtWakePN(wakeN)
	}
	return n
}

// rtWorkerNetpollBlock executes one blocking netpoll cycle as the exclusive
// rtNetpollOwner (ownerID == 1 worker, 2 main M0), returning the first ready
// goroutine directly for immediate execution on mp when an idle P is claimed.
// Clears rtNetpollOwner strictly BEFORE issuing rtWakePN so a waking poller
// can never self-trigger netpollBreak.
//
//go:nosplit
func rtWorkerNetpollBlock(mp *mState, done *uint32) (*g, bool) {
	rtAtomicStorePtr(&rtNetpollOwnerM, unsafe.Pointer(mp))
	rtAtomicFence()
	var delayNs int64 = -1
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		delayNs = rtDelayUntil(rtNextTimerDeadlineNs())
		if delayNs == 0 {
			delayNs = rtNetpollZeroOwned
		}
	}
	var firstG *g
	var wakeN int
	hasIdleP := rtHasIdleP()
	if (done == nil || rtAtomicLoadSeq32(done) == 0) &&
		rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
		(!hasIdleP || (rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty())) {
		firstG, wakeN, _ = netpollPollDispatch(delayNs, mp, true)
	}
	rtAtomicStorePtr(&rtNetpollOwnerM, nil)
	exitingMain := mp.isMain && done != nil && rtAtomicLoadRelaxed32(done) != 0
	multiWaiterSoleM := false
	if firstG != nil && wakeN == 0 && rtPollWaiterCount() >= 2 {
		if pp := (*pState)(mp.p); pp != nil {
			selfBit := uint64(1) << uint32(pp.id)
			multiWaiterSoleM = (rtAtomicLoad64(&rtRunningPMask) &^ selfBit) == 0
		}
	}
	handoff := exitingMain || multiWaiterSoleM ||
		(firstG != nil && rtAtomicLoadRelaxed32(&rtExtPollWaiters) > 0) ||
		(firstG == nil && (rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()))
	rtNetpollReleaseOwner(handoff)
	if wakeN > 0 {
		rtWakeP()
	}
	gcSTWCheck()
	if firstG != nil && mp.p == nil {
		if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
			rtAttachP(mp, gotP)
		} else {
			globRunqPush(firstG)
			firstG = nil
			rtWakeP()
		}
	}
	clearFlushed := false
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 && (firstG == nil || delayNs == rtNetpollZeroOwned) {
		if mp.p == nil {
			if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
				rtAttachP(mp, gotP)
			}
		}
		if mp.p != nil || rtAtomicLoadRelaxed32(&rtExtTimerWaiters) > 0 || rtAtomicLoadRelaxed32(&rtExtPollWaiters) > 0 {
			if rtTimersPoll(osNanotime()) > 0 {
				clearFlushed = true
			}
		}
	}
	return firstG, clearFlushed
}
