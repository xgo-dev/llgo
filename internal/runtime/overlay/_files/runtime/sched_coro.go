//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Public runtime goroutine controls (Gosched, Goexit, LockOSThread, NumGoroutine),
// Go 1.23+ symmetric pull-iterator coroutine primitives (newcoro/coroswitch),
// and suspending-defer named-result recovery wrappers.

func GC() {
	rtRunGC()
	rtPreemptAfterGC()
}

//go:noinline
//go:nosplit
func goschedNeedsSysPoll() bool {
	if rtPollWaiterCount() > 0 {
		return true
	}
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) == 0 {
		return false
	}
	next := int64(rtAtomicLoadRelaxed64(&rtTimerNextWhen))
	if next > 0 && osNanotime() < next {
		return false
	}
	return true
}

//go:noinline
//go:nosplit
func goschedAllocFallback() (unsafe.Pointer, uintptr) {
	pc := rtLoadPC(&rtLeafYieldResumePC)
	if pc == 0 {
		pc = rtResumeCodePtr(leafYieldResume)
		rtStorePC(&rtLeafYieldResumePC, pc)
	}
	return coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), pc
}

//go:noinline
//go:nosplit
func goschedSlow(mp *mState, gp *g) {
	gcSTWCheck()
	if gp == nil {
		gp = rtCurrentG()
	}
	if mp == nil {
		mp = rtCurrentM()
	}
	if gp != nil && gp.lockedCount > 0 {
		rtLockedMYield(mp)
		return
	}
	if rtCanSuspend() {
		gp.clearFlag(gFlagParked)
		gp.waitReason = waitReasonGosched
		pc := rtLoadPC(&rtLeafYieldResumePC)
		if !gp.hasFlag(gFlagInlineLeaf) && pc != 0 {
			gTLS.suspFrame = initInlineYieldLeaf(gp, pc)
			return
		}
		frame, fpc := goschedAllocFallback()
		rtPublishLeafFrame(frame, fpc)
		return
	}
	if rtMultiM == 0 && osSupportsThreads() && rtLiveGoroutines() > 1 {
		rtEnableMultiMForceIfHooked()
	}
	if rtMultiM != 0 && (mp.id >= 0 || rtNeedsPForGo(mp)) {
		rtLockedMYield(mp)
		return
	}
	if !rtScheduleStep(false) {
		osYield()
	}
}

//go:nosplit
//go:nowritebarrier
func initInlineYieldLeaf(gp *g, pc uintptr) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.meta, chdr.parent = cframeMagicInline, 0, nil
	hdr := &gp.inlineLeaf.frame.hdr
	hdr.child, hdr.resume, hdr.state, hdr.flags = nil, pc, 1, cframeFlagCFrame|cframeFlagLeaf
	gp.inlineLeaf.frame.sg = nil
	return unsafe.Pointer(hdr)
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func goschedSoloTick64(mp *mState, gp *g) {
	if !goschedNeedsSysPoll() {
		if rtMultiM == 0 {
			mp.schedPollTicks++
			return
		}
		pp := (*pState)(mp.p)
		if pp != nil {
			otherMask := rtAtomicLoadRelaxed64(&rtActivePMask) &^ (uint64(1) << uint32(pp.id))
			if otherMask == 0 || !rtAnyPNonEmpty() {
				pp.schedTick++
				return
			}
		}
	}
	gp.clearFlag(gFlagParked)
	gp.waitReason = waitReasonGosched
	pc := rtLoadPC(&rtLeafYieldResumePC)
	if !gp.hasFlag(gFlagInlineLeaf) && pc != 0 {
		gTLS.suspFrame = initInlineYieldLeaf(gp, pc)
		return
	}
	frame, fpc := goschedAllocFallback()
	rtPublishLeafFrame(frame, fpc)
}

//go:nosplit
//go:nowritebarrier
func Gosched() {
	t := &gTLS
	mp := t.m
	gp := (*g)(t.curG)
	if rtMultiM == 0 {
		if !rtCanSuspendOn(mp, gp) {
			goschedSlow(mp, gp)
			return
		}
		if rtAtomicLoadRelaxed32(&t.preemptFlag) == 0 {
			pp := (*pState)(t.p)
			if pp != nil && pp.runqHead == pp.runqTail && pp.runnext == nil &&
				rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
				ticks := mp.schedPollTicks
				if (ticks & 63) != 63 {
					mp.schedPollTicks = ticks + 1
					return
				}
				goschedSoloTick64(mp, gp)
				return
			}
		}
	} else {
		if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 || !rtCanSuspendOn(mp, gp) {
			goschedSlow(mp, gp)
			return
		}
		if rtAtomicLoadRelaxed32(&t.preemptFlag) == 0 {
			pp := (*pState)(t.p)
			if pp != nil &&
				rtAtomicLoadRelaxed32(&pp.runqHead) == pp.runqTail &&
				rtAtomicLoadPtr(&pp.runnext) == nil &&
				rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 &&
				!gp.hasFlag(gFlagNeedWorkerM) &&
				pp.id < rtNumProcs() &&
				rtAtomicLoadRelaxed32(&rtPYieldTickets) == 0 &&
				rtAtomicLoadRelaxed32(&gcConcMarkingFlag) == 0 &&
				(rtAtomicLoadRelaxed64(&rtActivePMask)&^rtAtomicLoadRelaxed64(&rtRunningPMask)) == 0 &&
				(!mp.isMain || rtAtomicLoadRelaxed32(&rtMainDone) == 0) {
				tick := pp.schedTick
				if (tick & 63) != 63 {
					pp.schedTick = tick + 1
					return
				}
				goschedSoloTick64(mp, gp)
				return
			}
		}
	}
	gp.clearFlag(gFlagParked)
	gp.waitReason = waitReasonGosched
	pc := rtLoadPC(&rtLeafYieldResumePC)
	if !gp.hasFlag(gFlagInlineLeaf) && pc != 0 {
		t.suspFrame = initInlineYieldLeaf(gp, pc)
		return
	}
	frame, fpc := goschedAllocFallback()
	rtPublishLeafFrame(frame, fpc)
}

//go:nosplit
func Goexit() {
	gp := rtCurrentG()
	mp := rtCurrentM()
	if gp != nil && mp != nil && mp.activeLoop && rtAtomicLoadRelaxed32(&gp.execKind) == gExecStackless {
		gp.setFlag(gFlagGoexitPending)
		gp.clearFlag(gFlagParked)
		if ehRaiseGoexit() {
			return
		}
		gp.setFlag(gFlagGoexitForceKill)
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafYieldResume))
		return
	}
	if gp != nil {
		gp.setFlag(gFlagGoexitPending)
	}
	if ehRaiseGoexit() {
		return
	}
	if !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 || rtLiveGoroutines() > 1 {
		rtScheduleLoop()
	}
	if rtLiveGoroutines() <= 1 {
		osExit(0)
	}
}

func Breakpoint() {}

//go:nosplit
func leafLockOSThreadResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	mp := rtCurrentM()
	gp := rtCurrentG()
	if gp == nil || mp == nil {
		return coroDone
	}
	if mp.isMain && gp.role == gRoleNormal && rtMultiM != 0 {
		gp.clearFlag(gFlagParked)
		return coroSuspended
	}
	if gp.hasFlag(gFlagNeedWorkerM) {
		gp.clearFlag(gFlagNeedWorkerM)
		rtAtomicXadd32(&rtNeedWorkerMs, -1)
	}
	gp.lockedCount++
	gp.m = mp
	mp.lockedThread++
	return coroDone
}

//go:nosplit
func LockOSThread() {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if mp == nil || gp == nil {
		return
	}
	rtAtomicStoreRelaxed32(&rtHasLockedThread, 1)
	if rtLiveGoroutines() > 1 || gp.role != gRoleMain || osSupportsThreads() {
		rtEnableMultiMForceIfHooked()
	}
	// A child goroutine executing on gMainM must migrate onto a worker M before
	// locking so blocking while locked never traps gMainM or mainG. Pull-coro
	// producers (gp.isCoro) execute synchronously on their caller's M and lock
	// directly without migrating onto a runqueue.
	if mp.isMain && gp.role == gRoleNormal && !gp.isCoro && rtMultiM != 0 && rtCanSuspend() {
		gp.setFlag(gFlagNeedWorkerM)
		rtAtomicXadd32(&rtNeedWorkerMs, 1)
		gp.clearFlag(gFlagParked)
		gp.waitReason = waitReasonGosched
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafLockOSThreadResume))
		return
	}
	gp.lockedCount++
	gp.m = mp
	mp.lockedThread++
}

func UnlockOSThread() {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if mp == nil || gp == nil {
		return
	}
	if gp.lockedCount > 0 {
		gp.lockedCount--
	}
	if mp.lockedThread > 0 {
		mp.lockedThread--
	}
}

func NumGoroutine() int {
	n := int(rtLiveGoroutines())
	if n < 1 {
		return 1
	}
	return n
}

//go:noinline
func KeepAlive(x any) {
	if x != nil {
		words := (*[2]unsafe.Pointer)(unsafe.Pointer(&x))
		keepAlive(words[1])
	}
}

// --- Bounded 64-Hop Direct-Handoff Coroutine Chain Dispatcher ---

const rtCoroChainMaxHops = 64

// rtChainPopNext pops the next runnable goroutine from mp's P (runnext or FIFO
// runq) for the outer rtRunCoroChain loop and stats/single-M fallback. Returns
// (nil, true) iff mp.isMain deferred a gFlagNeedWorkerM goroutine.
//
//go:nosplit
//go:nowritebarrier
func rtChainPopNext(mp *mState, t *tlsState, done *uint32, startMultiM uint32) (*g, bool) {
	if (done != nil && rtAtomicLoadRelaxed32(done) != 0) ||
		rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
		return nil, false
	}
	curMultiM := rtAtomicLoadRelaxed32(&rtMultiM)
	if curMultiM != startMultiM {
		return nil, false
	}
	pp := (*pState)(mp.p)
	if pp == nil {
		return nil, false
	}
	if curMultiM == 0 {
		if (mp.schedPollTicks & 63) == 63 {
			return nil, false
		}
		rn := (*g)(pp.runnext)
		h := pp.runqHead
		tail := pp.runqTail
		var next *g
		if rn != nil && (h == tail || rtRunnextSliceAllows(pp)) {
			rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
			pp.runnextStreak = 0
			if h == tail {
				pp.runnextSliceStart = 0
			}
			next = rn
		} else if h != tail {
			next = pRunqSlotLoad(pp, h)
			rtAtomicStoreRelaxed32(&pp.runqHead, h+1)
			pp.runnextStreak = 0
			pp.runnextSliceStart = 0
		} else if rn != nil {
			rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
			pp.runnextStreak = 0
			pp.runnextSliceStart = 0
			next = rn
		} else {
			return nil, false
		}
		mp.schedPollTicks++
		return next, false
	}
	if pp.id >= rtNumProcs() || rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 {
		return nil, false
	}
	tick := pp.schedTick
	if (tick&63) == 63 || ((tick+1)%61) == 0 {
		return nil, false
	}
	next := pRunqGet(pp)
	if next == nil {
		return nil, false
	}
	pp.schedTick = tick + 1
	if mp.isMain && next.hasFlag(gFlagNeedWorkerM) {
		globRunqPush(next)
		rtReleasePIdle(mp)
		rtWakeP()
		return nil, true
	}
	return next, false
}

// rtChainCommitAndPopMultiM commits a suspended gp and pops the next runnable
// goroutine from mp's P (runnext or FIFO runq) on the multi-M or stats-enabled
// path. Kept //go:noinline so rtStepGResume keeps zero barriers and zero strong
// atomics in its own machine code while still hoisting EH across 64 hops.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtChainCommitAndPopMultiM(mp *mState, t *tlsState, gp *g, done *uint32, startMultiM uint32) *g {
	if rtSchedStatsOn || startMultiM == 0 {
		rtCommitParkedG(mp, gp)
		next, deferred := rtChainPopNext(mp, t, done, startMultiM)
		if next == nil {
			if deferred {
				mp.scratchResumeStatus = coroChainDeferredMain
			} else {
				mp.scratchResumeStatus = coroChainCommitted
			}
		}
		return next
	}
	pp := (*pState)(mp.p)
	np := rtNumProcs()
	if pp == nil ||
		(done != nil && rtAtomicLoadRelaxed32(done) != 0) ||
		rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 ||
		rtAtomicLoadRelaxed32(&rtMultiM) != startMultiM ||
		pp.id >= np ||
		rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 {
		rtCommitParkedG(mp, gp)
		mp.scratchResumeStatus = coroChainCommitted
		return nil
	}
	tick := pp.schedTick
	if (tick&63) == 63 || ((tick+1)%61) == 0 {
		rtCommitParkedG(mp, gp)
		mp.scratchResumeStatus = coroChainCommitted
		return nil
	}

	pushedFast := false
	var h, tail uint32
	if gp.hasFlag(gFlagParked) {
		gp.status = gWaiting
		if !rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting) {
			rtCommitParkedG(mp, gp)
		}
		h = rtAtomicLoad32(&pp.runqHead)
		tail = pp.runqTail
	} else {
		if mp.isMain && gp.hasFlag(gFlagNeedWorkerM) {
			rtCommitParkedG(mp, gp)
			mp.scratchResumeStatus = coroChainCommitted
			return nil
		}
		gp.status = gRunnable
		if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
			rtAtomicStore32(&pp.directHandoffs, 0)
		}
		h = rtAtomicLoad32(&pp.runqHead)
		tail = pp.runqTail
		if tail-h < rtLocalQSize {
			pRunqSlotStore(pp, tail, gp)
			tail++
			rtAtomicStore32(&pp.runqTail, tail)
			pushedFast = true
		} else {
			if !pRunqPutSlow(pp, gp, h, tail) {
				pRunqPut(pp, gp, false)
			}
			rtWakeP()
			h = rtAtomicLoad32(&pp.runqHead)
			tail = pp.runqTail
		}
	}

	var next *g
	rn := rtAtomicLoadPtr(&pp.runnext)
	if rn != nil && (h == tail || rtRunnextSliceAllows(pp)) {
		if rtAtomicCasPtr(&pp.runnext, rn, nil) {
			pp.schedTick = tick + 1
			if h != tail {
				pp.runnextStreak++
				if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
					rtAtomicStore32(&pp.directHandoffs, 0)
				}
			} else {
				pp.runnextStreak = 0
				pp.runnextSliceStart = 0
				if dh := rtAtomicLoadRelaxed32(&pp.directHandoffs); dh < 64 {
					rtAtomicStore32(&pp.directHandoffs, dh+1)
				}
			}
			next = (*g)(rn)
		}
	}
	if next == nil {
		for {
			if h == tail {
				break
			}
			cand := pRunqSlotLoad(pp, h)
			if rtAtomicCas32(&pp.runqHead, h, h+1) {
				h++
				pp.schedTick = tick + 1
				pp.runnextStreak = 0
				pp.runnextSliceStart = 0
				if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
					rtAtomicStore32(&pp.directHandoffs, 0)
				}
				next = cand
				break
			}
			h = rtAtomicLoad32(&pp.runqHead)
			tail = pp.runqTail
		}
	}
	if next == nil {
		if pushedFast && rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
			rtWakeP()
		}
		mp.scratchResumeStatus = coroChainCommitted
		return nil
	}
	if pushedFast {
		// The SeqCst CAS popping next already StoreLoad-orders the prior Release
		// store to pp.runqTail before this SeqCst load of rtRunningPMask. Only
		// invoke rtWakeP when surplus runnable work remains and an idle P exists.
		if h != tail || rtAtomicLoadPtr(&pp.runnext) != nil || rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
			valid := rtValidPMask(np)
			if (rtAtomicLoadSeq64(&rtRunningPMask) & valid) != valid {
				rtWakeP()
			}
		}
	}
	if mp.isMain && next.hasFlag(gFlagNeedWorkerM) {
		globRunqPush(next)
		rtReleasePIdle(mp)
		rtWakeP()
		mp.scratchResumeStatus = coroChainDeferredMain
		return nil
	}
	return next
}

// rtRunCoroChain executes gp and chains up to rtCoroChainMaxHops (64) direct
// runnext and FIFO runq handoffs on mp's current P without returning to the
// outer scheduler loop, amortizing TLS/EH/STW-entry overhead across hot
// ping-pong and Gosched chains while yielding immediately for done,
// STW/preemption, global runq fairness (% 61), FIFO runq fairness
// (runnextStreakCap), timer/netpoll polls (& 63), yield tickets, retired Ps,
// or LockOSThread main-M migration.
//
// Returns false iff mp.isMain deferred a gFlagNeedWorkerM goroutine and
// released mp.p (matching rtStepOrDeferMain).
//
//go:nosplit
//go:nowritebarrier
func rtRunCoroChain(mp *mState, gp *g, done *uint32) bool {
	if gp == nil {
		return true
	}
	if mp != nil && mp.isMain && gp.hasFlag(gFlagNeedWorkerM) {
		globRunqPush(gp)
		rtReleasePIdle(mp)
		rtWakeP()
		return false
	}
	gcSTWCheck()
	if mp != nil && mp.id >= 0 && rtMultiM != 0 && rtAtomicLoadPtr(&mp.p) == nil {
		globRunqPush(gp)
		rtWakeP()
		return false
	}

	var t *tlsState
	if mp != nil && mp.tls != nil {
		t = mp.tls
	} else {
		t = rtCurTLS()
		mp = t.m
	}
	prevG, prevGC, prevClosureCtx, prevActive := t.curG, t.gcFrame, t.closureCtx, mp.activeLoop
	var prevEHPanic, prevEHSlot unsafe.Pointer
	var prevWrapFence uint64
	var prevSavedGC *shadowFrame
	var prevLockedThread int32
	if prevG != nil {
		prevEHPanic, prevEHSlot = ehSaveAndClear()
		prevWrapFence = ehWrapSaveFence(mp)
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
		prevLockedThread = mp.lockedThread
	} else {
		ehResetRoot(mp)
		ehWrapReset(mp)
	}
	mp.activeLoop = true

	preemptTracked := false
	if mp.preemptInStepG == 0 {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, 1)
		preemptTracked = true
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 || rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
			rtPreemptOnStepStartWakeOrClear(mp)
		}
	} else if rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
		rtPreemptOnStepEndClear(mp)
	}

	startMultiM := rtAtomicLoadRelaxed32(&rtMultiM)
	deferredMain := false
	prevStatus, prevIsRoot := mp.scratchResumeStatus, mp.scratchResumeIsRoot
	prevDirectNoRet, prevPendingEx := mp.scratchDirectNoRetFrame, mp.pendingUnwindEx
	mp.pendingUnwindEx = nil

	maxHops := rtCoroChainMaxHops
	if rtDSimOn {
		if dsimActive() {
			maxHops = 1
		}
	}
	for hops := 0; hops < maxHops; hops++ {
		if startMultiM != 0 {
			if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
				if uint32(ext>>32) > 0 || (uint32(ext) > 0 && rtAtomicLoadSeq64(&rtTimerActiveMask) != 0) {
					rtWakeExtPoller()
				}
			}
		}
		if prevG != nil {
			mp.lockedThread = int32(gp.lockedCount)
		}
		t.curG, t.gcFrame, t.closureCtx, t.suspFrame = unsafe.Pointer(gp), gp.gcFrame, nil, nil
		gp.m, gp.status = mp, gRunning
		rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
		if fl := gp.flags; (fl & gFlagParked) != 0 {
			gp.flags = fl &^ gFlagParked
		}
		rtAtomicStoreRelaxed32(&mp.preemptRunSeq, mp.preemptRunSeq+1)
		if rtDSimOn {
			dsimOnGStep(mp, gp, true)
		}

		chainedNext := false
		if !gp.hasFlag(gFlagStarted) {
			gp.setFlag(gFlagStarted)
			rtStepGRunInitial(gp)
			mp.schedResumeFP = 0
			susp := t.suspFrame
			if gp.hasFlag(gFlagGoexitForceKill) {
				t.suspFrame = nil
				rtFreeCoroChain(susp)
				gp.gcFrame = nil
				rtFinishGOnM(mp, gp)
			} else if susp != nil {
				gp.coro.rootFrame = susp
				if cframeHasHeader() {
					cframeSetParent(susp, nil)
				}
				rtAdvanceCursor(gp, susp)
				t.suspFrame = nil
				gp.gcFrame = t.gcFrame
				rtCommitParkedG(mp, gp)
			} else {
				gp.gcFrame = nil
				rtFinishGOnM(mp, gp)
			}
		} else if (&gp.coro).rootFrame != nil {
			chainMax := 1
			if gp.gcFrame == nil {
				chainMax = maxHops - hops
			}
			for {
				rtStepGResume(mp, t, gp, done, chainMax, startMultiM)
				mp.schedResumeFP = 0
				gp = (*g)(t.curG)
				status := mp.scratchResumeStatus
				if status == coroChainCommitted {
					goto doneChain
				}
				if status == coroChainDeferredMain {
					deferredMain = true
					goto doneChain
				}
				if status == coroChainNextG {
					chainedNext = true
					break
				}
				af := (&gp.coro).activeFrame
				susp := t.suspFrame
				if susp != nil {
					t.suspFrame = nil
				}
				if gp.hasFlag(gFlagGoexitForceKill) {
					root := (&gp.coro).rootFrame
					gp.coro.rootFrame, gp.coro.activeFrame = nil, nil
					rtClearRetBuf(mp)
					rtFreeCoroChain(root)
					rtFreeCoroChain(susp)
					gp.gcFrame = nil
					rtFinishGOnM(mp, gp)
					break
				}
				if status == coroUnwind {
					chainMax = 1
					if rtStepGHandleUnwind(mp, gp, af) {
						break
					}
					continue
				}
				if status == coroDone && susp != nil {
					rtStepGHandleDoneSusp(mp, t, gp, af, susp, af == (&gp.coro).rootFrame)
					break
				}
				if status == coroDone {
					root := (&gp.coro).rootFrame
					gp.coro.rootFrame, gp.coro.activeFrame = nil, nil
					rtClearRetBuf(mp)
					rtFreeCoroChain(root)
					gp.gcFrame = nil
					rtFinishGOnM(mp, gp)
					break
				}
				rtAdvanceCursor(gp, af)
				gp.gcFrame = t.gcFrame
				rtCommitParkedG(mp, gp)
				if chainMax > 1 && susp == nil && gp.gcFrame == nil {
					goto doneChain
				}
				break
			}
		} else {
			gp.gcFrame = nil
			rtFinishGOnM(mp, gp)
		}

		if rtDSimOn {
			dsimOnGStep(mp, gp, false)
		}
		if chainedNext {
			continue
		}
		if (!mp.isMain && mp.exitAfterG != 0) || hops+1 >= maxHops {
			break
		}
		next, def := rtChainPopNext(mp, t, done, startMultiM)
		if next == nil {
			deferredMain = def
			break
		}
		gp = next
	}

doneChain:
	mp.scratchResumeStatus, mp.scratchResumeIsRoot = prevStatus, prevIsRoot
	mp.scratchDirectNoRetFrame, mp.pendingUnwindEx = prevDirectNoRet, prevPendingEx

	if preemptTracked {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, 0)
	}
	if rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
		rtPreemptOnStepEndClear(mp)
	}
	mp.activeLoop = prevActive
	if prevG != nil {
		mp.lockedThread = prevLockedThread
		(*g)(prevG).gcFrame = prevSavedGC
		t.curG, t.gcFrame, t.closureCtx = prevG, prevGC, prevClosureCtx
		ehWrapRestoreFence(mp, prevWrapFence)
		ehRestore(prevEHPanic, prevEHSlot)
	} else {
		ehResetRoot(mp)
		ehWrapReset(mp)
		t.curG, t.gcFrame, t.closureCtx = nil, nil, nil
	}
	gcSTWCheck()
	return !deferredMain
}
