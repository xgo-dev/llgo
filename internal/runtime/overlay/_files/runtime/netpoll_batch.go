//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

const (
	rtPollWaiterShardCount = 8
	rtPollWaiterShardMask  = rtPollWaiterShardCount - 1
)

type rtPollWaiterShard struct {
	count uint32 // Atomic count of parked netpoll waiters in this shard
	_     [124]byte
}

type rtPollWaitersMaskLine struct {
	_    [128]byte
	mask uint32 // Atomic bitmask: bit i is 1 while rtPollWaiterShards[i].count > 0
	_    [124]byte
}

type rtNetpollBusyLine struct {
	busy      uint32 // Atomic guard for non-blocking netpollPoll
	_         [124]byte
	pollUntil uint64 // Atomic deadline ns for active blocking netpoll owner (0 = unbounded)
	_         [120]byte
}

var (
	rtPollWaitersMaskPad rtPollWaitersMaskLine
	rtPollWaiterShards   [rtPollWaiterShardCount]rtPollWaiterShard
	rtNetpollBusyPad     rtNetpollBusyLine
)

//go:nosplit
//go:nowritebarrierrec
func rtPollShardFor(pd *pollDesc) uint32 {
	return uint32(uintptr(unsafe.Pointer(pd))>>7) & rtPollWaiterShardMask
}

//go:nosplit
//go:nowritebarrierrec
func rtPollHasWaiters() bool {
	return rtAtomicLoadRelaxed32(&rtPollWaitersMaskPad.mask) != 0
}

//go:nosplit
func rtPollWaiterCount() int {
	m := rtAtomicLoadRelaxed32(&rtPollWaitersMaskPad.mask)
	if m == 0 {
		return 0
	}
	total := 0
	for m != 0 {
		i := rtTrailingZeros64(uint64(m))
		m &= m - 1
		if c := int32(rtAtomicLoadRelaxed32(&rtPollWaiterShards[i].count)); c > 0 {
			total += int(c)
		}
	}
	return total
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtPollWaiterMaskSet(idx uint32) {
	bit := uint32(1) << idx
	for {
		old := rtAtomicLoad32(&rtPollWaitersMaskPad.mask)
		if (old & bit) != 0 {
			return
		}
		if rtAtomicCas32(&rtPollWaitersMaskPad.mask, old, old|bit) {
			return
		}
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtPollWaiterMaskClear(idx uint32) {
	bit := uint32(1) << idx
	for {
		old := rtAtomicLoad32(&rtPollWaitersMaskPad.mask)
		if (old & bit) == 0 {
			break
		}
		if rtAtomicCas32(&rtPollWaitersMaskPad.mask, old, old&^bit) {
			break
		}
	}
	// SC Dekker pair: CASAL(mask) -> LDAR(shard.count) pairs with
	// LDADDAL(shard.count) -> LDAR(mask) in rtPollAdjustWaitersShard.
	if int32(rtAtomicLoadSeq32(&rtPollWaiterShards[idx].count)) > 0 {
		rtPollWaiterMaskSet(idx)
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtPollAdjustWaitersShard(shard uint32, delta int32) {
	if delta == 0 {
		return
	}
	idx := shard & rtPollWaiterShardMask
	next := rtAtomicXadd32(&rtPollWaiterShards[idx].count, delta)
	if delta > 0 {
		if (rtAtomicLoad32(&rtPollWaitersMaskPad.mask) & (uint32(1) << idx)) == 0 {
			rtPollWaiterMaskSet(idx)
		}
	} else if next <= 0 {
		rtPollWaiterMaskClear(idx)
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtPollAdjustWaiters(delta int32) {
	rtPollAdjustWaitersShard(0, delta)
}

//go:nosplit
//go:nowritebarrierrec
func rtPollWakeCount(wakeN int) {
	if wakeN <= 0 {
		return
	}
	if wakeN == 1 {
		rtWakeP()
		return
	}
	rtWakePN(wakeN)
}

//go:nosplit
func rtPollBreakIfNoWaiters() {
	if rtMultiM != 0 && !rtPollHasWaiters() && rtAtomicLoad32(&rtNetpollOwner) != 0 {
		rtNetpollBreak()
	}
}

//go:nosplit
func rtPollWakeIfNoOwner(t *tlsState, mp *mState) {
	if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		return
	}
	if mp != nil && mp.inWorkerLoop {
		pp := (*pState)(t.p)
		if pp != nil {
			if pRunqEmpty(pp) && rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
				return
			}
			selfBit := uint64(1) << uint32(pp.id)
			if (rtAtomicLoadRelaxed64(&rtRunningPMask) &^ selfBit) != 0 {
				return
			}
		}
	}
	if rtAtomicLoadSeq32(&rtSpinningMs) > 0 || !rtHasIdleP() {
		return
	}
	rtWakeP()
}

// Batched netpoll readiness collection and direct-handoff goroutine dispatch.
// Keeps all ready-goroutine buffers strictly stack-local (zero address-of
// escapes and zero runtime.gcAlloc calls under //go:nosplit), coalesces
// rtPollWaiters into one atomic update, and issues at most one batched
// rtWakePN wakeup while returning the first ready goroutine directly to the
// polling M with zero runqueue round-trip and zero futex wakeup.

// rtPollTryParkDirect handles non-suspending (direct-thread) parking via the
// two-step pdWait -> *g handshake.
//
//go:noinline
//go:nosplit
func rtPollTryParkDirect(pd *pollDesc, mode int, gp *g, seq uint64) (uint8, int) {
	gpp, readyPtr, waitPtr := rtPollSlot(pd, mode), pollReadyPtr(), pollWaitPtr()
	for {
		old := rtAtomicLoadPtr(gpp)
		if old == readyPtr {
			if rtAtomicCasPtr(gpp, readyPtr, nil) {
				return pollParkDone, pollNoError
			}
			continue
		}
		if old == nil {
			if rtAtomicCasPtr(gpp, nil, waitPtr) {
				break
			}
			continue
		}
		if old == unsafe.Pointer(gp) {
			if rtAtomicCasPtr(gpp, old, waitPtr) {
				rtPollAdjustWaitersShard(rtPollShardFor(pd), -1)
				break
			}
			continue
		}
		rtProcPause()
	}
	if rtAtomicLoadSeq64(&pd.seq) != seq {
		rtAtomicCasPtr(gpp, waitPtr, nil)
		return pollParkDone, pollErrClosing
	}
	if e := rtPollCheckErr(pd, mode); e != pollNoError {
		if !rtAtomicCasPtr(gpp, waitPtr, nil) && e != pollErrClosing && rtAtomicCasPtr(gpp, readyPtr, nil) {
			return pollParkDone, pollNoError
		}
		return pollParkDone, e
	}
	shard := rtPollShardFor(pd)
	rtPollAdjustWaitersShard(shard, 1)
	if rtAtomicCasPtr(gpp, waitPtr, unsafe.Pointer(gp)) {
		return pollParkParked, pollNoError
	}
	rtPollAdjustWaitersShard(shard, -1)
	rtPollBreakIfNoWaiters()
	if rtAtomicCasPtr(gpp, readyPtr, nil) {
		return pollParkDone, pollNoError
	}
	if rtAtomicLoad64(&pd.seq) != seq {
		return pollParkDone, pollErrClosing
	}
	if e := rtPollCheckErr(pd, mode); e != pollNoError {
		return pollParkDone, e
	}
	return pollParkRetry, pollNoError
}

//go:nosplit
func rtPollCollectOne(pd *pollDesc, mode int) (*g, *g, int32) {
	if pd == nil {
		return nil, nil, 0
	}
	// Acquire-load pd.atomicInfo (published with seq_cst by rtPollOpen's
	// publishInfoLocked before epoll_ctl/kevent) so raw-syscall poller handoff
	// establishes a happens-before edge from osAllocPages(mmap) under TSan.
	_ = rtAtomicLoad32(&pd.atomicInfo)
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
	if gp.usesDirectPark() || gp.isCoro {
		return false
	}
	if mp != nil && mp.isMain && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) != 0 {
		return false
	}
	if rtMultiM == 0 {
		if gp.parkState == gParkNone {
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
	if gp == nil || gp.usesDirectPark() || gp.isCoro {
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
// routed directly to globRunq (1 per idle or spinning P) so waiting Ps pick
// them up in O(1) while all remaining goroutines stay in the lock-free local
// runqueue without globLock contention.
//
//go:nosplit
func rtPollBatchGlobBudget(nReady int) uint32 {
	if nReady <= 1 || rtMultiM == 0 {
		return 0
	}
	want := int(rtIdlePCount()) + int(rtAtomicLoadRelaxed32(&rtSpinningMs))
	if want <= 0 {
		return 0
	}
	if want > nReady-1 {
		want = nReady - 1
	}
	return uint32(want)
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

// netpollSpinNonBlock keeps idle worker Ms warm as registered scheduler
// spinners (rtSpinningMs) while other Ps are actively running I/O, avoiding
// P-release / futex-park thrashing right before a peer write completes.
//
//go:noinline
//go:nosplit
func netpollSpinNonBlock(mp *mState, pp *pState, np int32) *g {
	selfBit := uint64(1) << uint32(pp.id)
	if (rtAtomicLoadRelaxed64(&rtRunningPMask)&^selfBit) == 0 ||
		rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 ||
		rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 ||
		rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 ||
		pp.id >= np {
		return nil
	}
	if np <= 2 {
		if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) == 0 {
			return nil
		}
		for p := 0; p < 32; p++ {
			if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
				if gp := globRunqPop(pp, 1); gp != nil {
					return gp
				}
			}
			if rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) == 0 ||
				rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 ||
				rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 ||
				!rtPollHasWaiters() {
				break
			}
			rtProcPause()
		}
		if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
			return globRunqPop(pp, 1)
		}
		return nil
	}
	if mp.spinning {
		return nil
	}
	maxSpin := rtMaxSpinningMs(np)
	acquired := false
	for s := rtAtomicLoadRelaxed32(&rtSpinningMs); s < maxSpin; s = rtAtomicLoadRelaxed32(&rtSpinningMs) {
		if rtAtomicCas32(&rtSpinningMs, s, s+1) {
			mp.spinning = true
			acquired = true
			break
		}
	}
	if !acquired {
		return nil
	}
	lastGen := rtAtomicLoadRelaxed32(&rtNetpollGen)
	for round := 0; round < 6; round++ {
		for p := 0; p < 64; p++ {
			if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
				if gp := globRunqPop(pp, 1); gp != nil {
					rtStopSpinning(mp, true)
					return gp
				}
			}
			if (p & 15) == 15 {
				if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 ||
					rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 ||
					(*pState)(mp.p) != pp ||
					pp.id >= rtNumProcs() ||
					!rtPollHasWaiters() ||
					(rtAtomicLoadRelaxed64(&rtRunningPMask)&^selfBit) == 0 {
					rtStopSpinning(mp, false)
					return nil
				}
			}
			rtProcPause()
		}
		if gp := rtStealWork(mp, false); gp != nil {
			rtStopSpinning(mp, true)
			return gp
		}
		if rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 && rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) == 0 {
			gen := rtAtomicLoadRelaxed32(&rtNetpollGen)
			if gen != lastGen {
				lastGen = gen
				continue
			}
			if round == 2 || round == 5 {
				fg, wn, _ := rtInvokeNetpollPollDispatchHook(0, mp, true)
				lastGen = rtAtomicLoadRelaxed32(&rtNetpollGen)
				if fg != nil {
					if wn > 0 {
						rtStopSpinning(mp, false)
						rtPollWakeCount(wn)
					} else {
						rtStopSpinning(mp, true)
					}
					return fg
				}
				if wn > 0 {
					rtPollWakeCount(wn)
					if gp := globRunqPop(pp, 1); gp != nil {
						rtStopSpinning(mp, true)
						return gp
					}
					if gp := pRunqGet(pp); gp != nil {
						rtStopSpinning(mp, true)
						return gp
					}
				}
			}
		}
	}
	rtStopSpinning(mp, false)
	return nil
}

// netpollPollNonBlock performs a non-blocking poll when waiters exist and no
// blocking netpoll owner holds rtNetpollOwner, returning the first ready
// goroutine directly to mp (when mp owns a P) and waking any remaining ready
// goroutines with a single rtWakePN call.
//
//go:nosplit
func netpollPollNonBlock(mp *mState) *g {
	var pp *pState
	if mp != nil && mp.p != nil {
		pp = (*pState)(mp.p)
		if (pp.schedTick & 63) == 63 {
			pp.schedTick++
		}
	}
	if !rtPollHasWaiters() {
		return nil
	}
	if rtMultiM != 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		return nil
	}
	if rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollBusyPad.busy) == 0 {
		firstG, wakeN, _ := rtInvokeNetpollPollDispatchHook(0, mp, pp != nil)
		if wakeN > 0 {
			rtPollWakeCount(wakeN)
		}
		if firstG != nil {
			return firstG
		}
	}
	if rtMultiM == 0 || pp == nil || !mp.inWorkerLoop || !pRunqEmpty(pp) || !rtPollHasWaiters() {
		return nil
	}
	return rtInvokeNetpollSpinNonBlockHook(mp, pp, rtNumProcs())
}

// netpollPoll polls the OS netpoller, enqueues all unblocked goroutines with
// one aggregated waiter-count update and one batched rtWakePN wakeup, and
// returns the number of goroutines unblocked.
//
//go:nosplit
func netpollPoll(delayNs int64) int {
	_, wakeN, n := rtInvokeNetpollPollDispatchHook(delayNs, rtCurrentM(), false)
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
	hasIdleP := rtHasIdleP()
	var delayNs int64 = -1
	var pollUntil uint64
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		nextDeadline := rtInvokeNextTimerDeadlineHook()
		if nextDeadline > 0 {
			pollUntil = uint64(nextDeadline)
		}
		delayNs = rtDelayUntil(nextDeadline)
		if delayNs == 0 {
			if !hasIdleP && rtAtomicLoadRelaxed64(&rtExtWaiters) == 0 {
				delayNs = rtWatchdogTimeoutNs
			} else {
				delayNs = rtNetpollZeroOwned
			}
		}
	}
	var firstG *g
	var wakeN int
	if (done == nil || rtAtomicLoadSeq32(done) == 0) &&
		rtPollHasWaiters() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
		(!hasIdleP || (rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyIdlePHasWork() &&
			(rtIdleWorkerCount() > 0 || !rtAnyStealableWork()))) {
		if pollUntil != 0 {
			rtAtomicStoreRelaxed64(&rtNetpollBusyPad.pollUntil, pollUntil)
		}
		firstG, wakeN, _ = rtInvokeNetpollPollDispatchHook(delayNs, mp, true)
		if pollUntil != 0 {
			rtAtomicStoreRelaxed64(&rtNetpollBusyPad.pollUntil, 0)
		}
	}
	rtAtomicStorePtr(&rtNetpollOwnerM, nil)
	exitingMain := mp.isMain && done != nil && rtAtomicLoadRelaxed32(done) != 0
	if wakeN > 0 {
		rtNetpollReleaseOwner(false)
		rtPollWakeCount(wakeN)
		if ext := rtAtomicLoadSeq64(&rtExtWaiters); ext != 0 {
			if uint32(ext>>32) > 0 || (uint32(ext) > 0 && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0) {
				rtWakeExtPoller()
			}
		}
	} else if firstG != nil {
		if exitingMain {
			rtNetpollReleaseOwner(true)
		} else {
			// Clear rtNetpollOwner + Dekker fence BEFORE inspecting foreign
			// waiters so a concurrent rtWakeExtPoller cannot break the old
			// owner and miss handoff.
			rtAtomicStore32(&rtNetpollOwner, 0)
			rtAtomicFence()
			if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 {
				if uint32(ext>>32) > 0 || (uint32(ext) > 0 && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0) {
					rtWakeExtPoller()
				}
			}
		}
	} else {
		// Clear rtNetpollOwner with a Dekker fence before checking handoff so a
		// concurrent work producer cannot see stale owner != 0 while we miss
		// runnable work and skip external waiter handoff. Never call
		// rtNetpollReleaseOwner here because a peer M may already have claimed
		// rtNetpollOwner via CAS immediately after the store above.
		rtAtomicStore32(&rtNetpollOwner, 0)
		rtAtomicFence()
		if exitingMain ||
			rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork() ||
			(rtIdleWorkerCount() == 0 && rtAnyStealableWork()) {
			if rtPollWaiterCount() > 0 {
				rtWakeP()
			}
			if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 {
				if uint32(ext>>32) > 0 || (uint32(ext) > 0 && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0) {
					rtWakeExtPoller()
				}
			}
		}
	}
	gcSTWCheck()
	if firstG != nil && mp.p == nil {
		if gotP := rtAcquireIdlePForWorker((*pState)(mp.oldP)); gotP != nil {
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
			if gotP := rtAcquireIdlePForWorker((*pState)(mp.oldP)); gotP != nil {
				rtAttachP(mp, gotP)
			}
		}
		if mp.p != nil || rtAtomicLoadRelaxed64(&rtExtWaiters) != 0 {
			if rtInvokeTimersPollHook(osNanotime()) > 0 {
				clearFlushed = true
			}
		}
	}
	return firstG, clearFlushed
}
