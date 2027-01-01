//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Cooperative goroutine stepping engine, low-level //go:nosplit function/resume
// trampolines, and park commit protocol shared by M0 and worker Ms.

// --- Low-level //go:nosplit raw-function-pointer & resume trampolines ---

//go:nosplit
//go:nowritebarrierrec
func rtResumeCodePtr(fn func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32) uintptr {
	mp := rtCurrentM()
	mp.scratchResumeFn = fn
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchResumeFn))
	mp.scratchResumeFn = nil
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
func rtCallRawFn0(fnAddr unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	mp := rtCurrentM()
	mp.scratchFV = uintptr(fnAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	f := *(*func())(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f()
}

//go:nosplit
func rtCallRawFn1(fnAddr, arg unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	mp := rtCurrentM()
	mp.scratchFV = uintptr(fnAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	f := *(*func(unsafe.Pointer))(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f(arg)
}

//go:nosplit
func rtCallFuncVal0(fvPtr unsafe.Pointer) {
	if fvPtr == nil {
		return
	}
	mp := rtCurrentM()
	mp.scratchPtr = fvPtr
	f := *(*func())(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f()
}

//go:noinline
//go:nosplit
func rtResolveResumeFV(resumePC uintptr, tls unsafe.Pointer) unsafe.Pointer {
	var mp *mState
	if tls != nil {
		mp = (*tlsState)(tls).m
	}
	if mp == nil {
		mp = rtCurrentM()
	}
	mp.scratchFV = resumePC
	return unsafe.Pointer(&mp.scratchFV)
}

//go:nosplit
func rtCallResume(resumePC uintptr, tls, frame, retOut unsafe.Pointer) int32 {
	if resumePC == 0 {
		return coroDone
	}
	wrapTok := ehWrapNoTok
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		wrapTok = ehEnterWrap(ehWrapKindCoroRecoverWrap)
	}
	var fvp unsafe.Pointer
	if frame != nil && (*coroFrameHeader)(frame).resume == resumePC {
		fvp = unsafe.Pointer(&(*coroFrameHeader)(frame).resume)
	} else {
		fvp = rtResolveResumeFV(resumePC, tls)
	}
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
	status := f(tls, frame, retOut)
	if wrapTok != ehWrapNoTok {
		ehLeaveWrap(wrapTok)
	}
	return status
}

//go:nosplit
func rtCallCoroFn(fn func(*coro), c *coro) {
	if fn != nil {
		fn(c)
	}
}

//go:nosplit
//go:nowritebarrier
func leafYieldResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	if tls != nil {
		if gp := (*g)((*tlsState)(tls).curG); gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
			gp.inlineLeaf.cframeRaw[1] = 0
			gp.clearFlag(gFlagInlineLeaf)
		}
	}
	return coroDone
}

// --- Cooperative Goroutine Step Engine & Park Commit ---

// rtStepGRunInitial runs gp's entry function inside a DWARF EH catch boundary
// so runtime.Goexit() unwinds all defers in gp and terminates only gp cleanly.
// Marked //go:nosplit so coroutine lowering does not split the trampoline and
// shadow-stack lowering does not push an extra GC shadow frame onto gp.gcFrame.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtStepGRunInitial(gp *g) {
	defer ehCatchGoexit()
	fn := gp.fn
	gp.fn = nil
	if gp.isFuncVal {
		rtCallFuncVal0(fn)
	} else if gp.hasFlag(gFlagHasArg) {
		arg := gp.inlineWait.elem
		gp.inlineWait.elem = nil
		gp.clearFlag(gFlagHasArg)
		rtCallRawFn1(fn, arg)
	} else {
		rtCallRawFn0(fn)
	}
}

const (
	coroChainCommitted    int32 = 3 // gp already cursor-advanced and committed; chain ended
	coroChainNextG        int32 = 4 // previous gp committed; t.curG holds next G for rtRunCoroChain
	coroChainDeferredMain int32 = 5 // previous gp committed; mainM deferred gFlagNeedWorkerM
)

// rtStepGResume drives gp's coroutine $resume loop inside ONE DWARF EH catch
// boundary, popping completed non-root activeFrames inline and, when invoked
// from rtRunCoroChain with maxHops > 1 and gp.gcFrame == nil, chaining up to
// maxHops consecutive started goroutines without re-entering EH defer setup or
// teardown on each hop.
// Uses mp.scratchResumeStatus instead of a named return value so the defer
// does not cause SSA to heap-allocate an unrooted return cell inside //go:nosplit.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtStepGResume(mp *mState, t *tlsState, gp *g, done *uint32, maxHops int, startMultiM uint32) {
	mp.scratchResumeStatus = coroDone
	mp.scratchDirectNoRetFrame = nil
	defer ehCatchStepResume()
	root := gp.rootFrame
	af := gp.activeFrame
	if af == nil {
		af = root
		gp.activeFrame = af
	}
	remHops := maxHops
	for {
		isRoot := af == root
		hdr := (*coroFrameHeader)(af)
		var retOut unsafe.Pointer
		if !isRoot {
			retSize := cframeRetSizeFromFlags(hdr.flags)
			if (hdr.flags&cframeFlagCursorOK) != 0 && retSize > 0 && retSize <= cframeRetBufBytes {
				retOut = unsafe.Pointer(&mp.coroRetBuf[0])
			} else {
				mp.scratchDirectNoRetFrame = af
			}
		}
		mp.scratchResumeIsRoot = isRoot
		mp.scratchResumeStatus = coroDone
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), af, retOut)
		if !isRoot && retOut == nil {
			mp.scratchDirectNoRetFrame = nil
		}
		if status == coroDone && !isRoot && !gp.hasFlag(gFlagGoexitForceKill) && t.suspFrame == nil {
			af = rtStepGResumePopParent(mp, gp, af, root)
			continue
		}
		if remHops <= 1 || status != coroSuspended || t.suspFrame != nil || t.gcFrame != nil || gp.hasFlag(gFlagGoexitForceKill) {
			mp.scratchResumeStatus = status
			return
		}
		// Hot path: af re-suspended cleanly and we can chain directly to the
		// next runnable goroutine without tearing down this EH boundary.
		if cframeHasHeader() {
			if ch := (*coroFrameHeader)(af).child; ch != nil && (*coroFrameHeader)(ch).child != nil {
				rtAdvanceCursor(gp, af)
			}
		} else {
			gp.activeFrame = root
		}
		var next *g
		if startMultiM == 0 && !rtSchedStatsOn && rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
			pp := (*pState)(mp.p)
			if pp == nil {
				rtCommitParkedG(mp, gp)
				mp.scratchResumeStatus = coroChainCommitted
				return
			}
			if gp.hasFlag(gFlagParked) {
				gp.status, gp.parkState = gWaiting, gParkWaiting
				if (done != nil && rtAtomicLoadRelaxed32(done) != 0) ||
					rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
					mp.scratchResumeStatus = coroChainCommitted
					return
				}
				ticks := mp.schedPollTicks
				if (ticks & 63) == 63 {
					mp.scratchResumeStatus = coroChainCommitted
					return
				}
				h := pp.runqHead
				tail := pp.runqTail
				if rn := (*g)(pp.runnext); rn != nil && (h == tail || pp.runnextStreak < runnextStreakCap) {
					rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
					if h != tail {
						pp.runnextStreak++
					} else {
						pp.runnextStreak, pp.runnextSliceStart = 0, 0
					}
					next = rn
				} else if h != tail {
					if pp.runnext != nil {
						mp.scratchResumeStatus = coroChainCommitted
						return
					}
					next = pRunqSlotLoad(pp, h)
					rtAtomicStoreRelaxed32(&pp.runqHead, h+1)
					pp.runnextStreak, pp.runnextSliceStart = 0, 0
				} else if rn != nil {
					rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
					pp.runnextStreak, pp.runnextSliceStart = 0, 0
					next = rn
				} else {
					mp.scratchResumeStatus = coroChainCommitted
					return
				}
				mp.schedPollTicks = ticks + 1
			} else {
				gp.status = gRunnable
				h := pp.runqHead
				tail := pp.runqTail
				if tail-h < rtLocalQSize {
					pRunqSlotStore(pp, tail, gp)
					tail++
					rtAtomicStoreRelaxed32(&pp.runqTail, tail)
				} else {
					pRunqPutSlow(pp, gp, h, tail)
					h = pp.runqHead
					tail = pp.runqTail
				}
				if (done != nil && rtAtomicLoadRelaxed32(done) != 0) ||
					rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
					mp.scratchResumeStatus = coroChainCommitted
					return
				}
				ticks := mp.schedPollTicks
				if (ticks & 63) == 63 {
					mp.scratchResumeStatus = coroChainCommitted
					return
				}
				if rn := (*g)(pp.runnext); rn != nil && pp.runnextStreak < runnextStreakCap {
					rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
					pp.runnextStreak++
					next = rn
				} else if h != tail {
					if pp.runnext != nil {
						mp.scratchResumeStatus = coroChainCommitted
						return
					}
					next = pRunqSlotLoad(pp, h)
					rtAtomicStoreRelaxed32(&pp.runqHead, h+1)
					pp.runnextStreak, pp.runnextSliceStart = 0, 0
				} else {
					mp.scratchResumeStatus = coroChainCommitted
					return
				}
				mp.schedPollTicks = ticks + 1
			}
		} else {
			next = rtInvokeChainCommitMultiMHook(mp, t, gp, done, startMultiM)
			if next == nil {
				return
			}
		}
		fl := next.flags
		nextRoot := next.rootFrame
		if (fl&gFlagStarted) == 0 || nextRoot == nil || next.gcFrame != nil {
			t.curG = unsafe.Pointer(next)
			mp.scratchResumeStatus = coroChainNextG
			return
		}
		gp = next
		t.curG, t.closureCtx = unsafe.Pointer(gp), nil
		gp.m, gp.status = mp, gRunning
		rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
		if (fl & gFlagParked) != 0 {
			gp.flags = fl &^ gFlagParked
		}
		rtAtomicStoreRelaxed32(&mp.preemptRunSeq, mp.preemptRunSeq+1)
		remHops--
		root = nextRoot
		af = gp.activeFrame
		if af == nil {
			af = root
			gp.activeFrame = af
		}
	}
}

// rtCommitParkedG finalizes a suspended goroutine's transition after rtStepG
// anchors gp.rootFrame and saves gp.gcFrame. If another M already called
// goready(gp) while gp was unwinding (gParkWoken), gp is re-enqueued right away.
//
//go:nosplit
//go:nowritebarrier
func rtCommitParkedG(mp *mState, gp *g) {
	if rtSchedStatsOn {
		rtSchedStatIncSuspend()
	}
	if !gp.hasFlag(gFlagParked) {
		gp.status = gRunnable
		if gp.hasFlag(gFlagNeedWorkerM) && mp != nil && mp.isMain {
			globRunqPush(gp)
			if rtMultiM != 0 {
				rtWakeP()
			}
			return
		}
		soleLocal := false
		if mp != nil {
			if pp := (*pState)(mp.p); pp != nil {
				soleLocal = pRunqPut(pp, gp, false)
			} else {
				globRunqPush(gp)
			}
		} else {
			runqPut(gp, false)
		}
		if rtMultiM != 0 {
			if !(soleLocal && mp != nil && mp.inWorkerLoop && rtAtomicLoadRelaxed32(&rtSched.globLen) == 0) {
				rtWakeP()
			}
		}
		return
	}
	if rtMultiM == 0 {
		if rtSchedStatsOn {
			rtSchedStatIncPark()
		}
		gp.status, gp.parkState = gWaiting, gParkWaiting
		return
	}
	gp.status = gWaiting
	if rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting) {
		if rtSchedStatsOn {
			rtSchedStatIncPark()
		}
		return
	}
	rtAtomicStore32(&gp.parkState, gParkNone)
	gp.clearFlag(gFlagParked)
	gp.waitReason, gp.status = waitReasonZero, gRunnable
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	if pp == nil {
		globRunqPush(gp)
		rtWakeP()
		return
	}
	if pRunqPut(pp, gp, true) && rtAtomicLoadRelaxed32(&pp.directHandoffs) >= 1 &&
		rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 &&
		(rtAtomicLoadSeq32(&rtWatchdogArmed) != 0 || rtAtomicLoadSeq32(&rtSpinningMs) > 0) {
		return
	}
	rtWakeP()
}

// rtStepG runs or resumes a single runnable goroutine for one cooperative step,
// enforcing zero-gap GC root handoff and Holder-Unlinks-Before-Free.
//
//go:nosplit
//go:nowritebarrier
func rtStepG(gp *g) {
	if gp == nil {
		return
	}
	gcSTWCheck()

	t := &gTLS
	mp := t.m
	prevG, prevGC, prevClosureCtx, prevActive := t.curG, t.gcFrame, t.closureCtx, mp.activeLoop
	var prevEHPanic, prevEHSlot unsafe.Pointer
	var prevWrapFence uint64
	var prevSavedGC *shadowFrame
	var prevLockedThread int32
	if prevG != nil {
		prevEHPanic, prevEHSlot = ehSaveAndClear()
		prevWrapFence = ehWrapSaveFence(mp)
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
		prevLockedThread = mp.lockedThread
		mp.lockedThread = int32(gp.lockedCount)
	} else {
		_, _ = ehSaveAndClear()
		ehWrapReset(mp)
	}
	t.curG, t.gcFrame, t.closureCtx, t.suspFrame = unsafe.Pointer(gp), gp.gcFrame, nil, nil
	mp.activeLoop = true
	gp.m, gp.status = mp, gRunning
	rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
	gp.clearFlag(gFlagParked)
	preemptTracked := false
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, mp.preemptRunSeq+1)
	if mp.preemptInStepG == 0 {
		rtAtomicStoreRelaxed32(&mp.preemptInStepG, 1)
		preemptTracked = true
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 || rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
			rtPreemptOnStepStartWakeOrClear(mp)
		}
	} else if rtAtomicLoadRelaxed32(&t.preemptFlag) != 0 {
		rtPreemptOnStepEndClear(mp)
	}

	if !gp.hasFlag(gFlagStarted) {
		gp.setFlag(gFlagStarted)
		rtStepGRunInitial(gp)
		susp := t.suspFrame
		if gp.hasFlag(gFlagGoexitForceKill) {
			t.suspFrame = nil
			rtFreeCoroChain(susp)
			gp.gcFrame = nil
			rtFinishGOnM(mp, gp)
		} else if susp != nil {
			// Anchor on g.rootFrame FIRST, clear tls.suspFrame SECOND.
			gp.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
			}
			rtAdvanceCursor(gp, susp)
			t.suspFrame = nil
			gp.gcFrame = nil
			rtCommitParkedG(mp, gp)
		} else {
			gp.gcFrame = nil
			rtFinishGOnM(mp, gp)
		}
	} else if gp.rootFrame != nil {
		prevStatus, prevIsRoot := mp.scratchResumeStatus, mp.scratchResumeIsRoot
		prevDirectNoRet, prevPendingEx := mp.scratchDirectNoRetFrame, mp.pendingUnwindEx
		mp.pendingUnwindEx = nil

		for {
			rtStepGResume(mp, t, gp, nil, 1, 0)
			af := gp.activeFrame
			isRoot := af == gp.rootFrame
			status := mp.scratchResumeStatus
			susp := t.suspFrame
			t.suspFrame = nil

			if gp.hasFlag(gFlagGoexitForceKill) {
				root := gp.rootFrame
				gp.rootFrame, gp.activeFrame = nil, nil
				rtClearRetBuf(mp)
				rtFreeCoroChain(root)
				rtFreeCoroChain(susp)
				gp.gcFrame = nil
				rtFinishGOnM(mp, gp)
				break
			}
			if status == coroUnwind {
				if rtStepGHandleUnwind(mp, gp, af) {
					break
				}
				continue
			}
			if status == coroDone && susp != nil {
				rtStepGHandleDoneSusp(mp, t, gp, af, susp, isRoot)
				break
			}
			if status == coroDone {
				root := gp.rootFrame
				gp.rootFrame, gp.activeFrame = nil, nil
				rtClearRetBuf(mp)
				rtFreeCoroChain(root)
				gp.gcFrame = nil
				rtFinishGOnM(mp, gp)
				break
			}

			// Hot path: af re-suspended cleanly in O(1).
			rtAdvanceCursor(gp, af)
			gp.gcFrame = nil
			rtCommitParkedG(mp, gp)
			break
		}

		mp.scratchResumeStatus = prevStatus
		mp.scratchResumeIsRoot = prevIsRoot
		mp.scratchDirectNoRetFrame = prevDirectNoRet
		mp.pendingUnwindEx = prevPendingEx
	} else {
		gp.gcFrame = nil
		rtFinishGOnM(mp, gp)
	}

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
		ehWrapReset(mp)
		t.curG, t.gcFrame, t.closureCtx = nil, nil, nil
	}

	gcSTWCheck()
}

// rtStepOrDeferMain runs gp on mp, or defers gp to a worker M when gp is a
// child goroutine migrating off gMainM for LockOSThread.
//
//go:nosplit
func rtStepOrDeferMain(mp *mState, gp *g) bool {
	if mp != nil && mp.isMain && gp.hasFlag(gFlagNeedWorkerM) {
		globRunqPush(gp)
		rtReleasePIdle(mp)
		rtWakeP()
		return false
	}
	rtStepG(gp)
	return true
}

// rtStepSingleMSlow handles timer/netpoll polling, stealing fallback, and
// single-M blocking wait when rtFindRunnableFast found no immediate runnable G.
//
//go:noinline
//go:nosplit
func rtStepSingleMSlow(mp *mState, allowBlock bool, done *uint32) bool {
	if gp := rtInvokeNetpollPollNonBlockHook(mp); gp != nil {
		if done != nil && rtAtomicLoadSeq32(done) != 0 {
			pRunqPut((*pState)(mp.p), gp, true)
			return true
		}
		if allowBlock {
			rtRunCoroChain(mp, gp, done)
		} else {
			rtStepG(gp)
		}
		return true
	}
	if done != nil && rtAtomicLoadSeq32(done) != 0 {
		return true
	}
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		rtInvokeTimersPollHook(osNanotime())
	}
	if done != nil && rtAtomicLoadSeq32(done) != 0 {
		return true
	}
	if gp := rtFindRunnableLocal(mp); gp != nil {
		if allowBlock {
			rtRunCoroChain(mp, gp, done)
		} else {
			rtStepG(gp)
		}
		return true
	}
	if !allowBlock {
		return false
	}
	var nextDeadline int64
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		nextDeadline = rtInvokeNextTimerDeadlineHook()
	}
	hasPollers := rtPollWaiterCount() > 0
	if nextDeadline == 0 && !hasPollers {
		return false
	}
	delayNs := rtDelayUntil(nextDeadline)
	if hasPollers {
		if rtAtomicCas32(&rtNetpollOwner, 0, 2) {
			rtAtomicStorePtr(&rtNetpollOwnerM, unsafe.Pointer(mp))
			rtAtomicFence()
			if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
				delayNs = rtDelayUntil(rtInvokeNextTimerDeadlineHook())
				if delayNs == 0 {
					delayNs = rtNetpollZeroOwned
				}
			} else {
				delayNs = -1
			}
			var firstG *g
			var wakeN int
			if (done == nil || rtAtomicLoadSeq32(done) == 0) &&
				rtPollWaiterCount() > 0 &&
				rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() {
				firstG, wakeN, _ = rtInvokeNetpollPollDispatchHook(delayNs, mp, mp.p != nil)
			}
			rtAtomicStorePtr(&rtNetpollOwnerM, nil)
			rtNetpollReleaseOwner(rtMultiM != 0)
			if wakeN > 0 {
				rtWakePN(wakeN)
			}
			if firstG != nil {
				if done != nil && rtAtomicLoadSeq32(done) != 0 {
					pRunqPut((*pState)(mp.p), firstG, true)
					return true
				}
				rtRunCoroChain(mp, firstG, done)
				return true
			}
		} else {
			osYield()
		}
	} else if delayNs > 0 {
		if done != nil && rtAtomicLoadSeq32(done) != 0 {
			return true
		}
		osIdleWaitNs(delayNs)
	}
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		rtInvokeTimersPollHook(osNanotime())
	}
	return !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 ||
		rtAtomicLoadRelaxed32(&rtMultiM) != 0 || (done != nil && rtAtomicLoadSeq32(done) != 0)
}

// rtStepSingleM runs one cooperative step on the single-M (rtMultiM == 0) path.
//
//go:nosplit
func rtStepSingleM(mp *mState, allowBlock bool, done *uint32) bool {
	gcSTWCheck()
	if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
		return true
	}
	if gp := rtFindRunnableFast(mp); gp != nil {
		mp.schedPollTicks++
		if (mp.schedPollTicks & 63) == 0 {
			if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
				rtInvokeTimersPollHook(osNanotime())
			}
			if done != nil && rtAtomicLoad32(done) != 0 {
				// rtFindRunnableFast already dequeued gp; losing it here
				// strands a runnable goroutine and can deadlock the waiter.
				pRunqPut((*pState)(mp.p), gp, true)
				return true
			}
			if rtPollWaiterCount() > 0 {
				if ng := rtInvokeNetpollPollNonBlockHook(mp); ng != nil {
					pRunqPut((*pState)(mp.p), ng, false)
				}
			}
		}
		if allowBlock {
			rtRunCoroChain(mp, gp, done)
		} else {
			rtStepG(gp)
		}
		return true
	}
	return rtStepSingleMSlow(mp, allowBlock, done)
}

// rtScheduleStepOnce performs one non-blocking cooperative step on mp.
//
//go:nosplit
func rtScheduleStepOnce(mp *mState) bool {
	gcSTWCheck()
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return rtStepSingleM(mp, false, nil)
	}
	pp := (*pState)(mp.p)
	if pp != nil && pp.id >= rtNumProcs() {
		rtReleasePIdle(mp)
		pp = nil
	}
	if pp != nil && rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 && rtTryYieldPForWaiter(mp) {
		pp = nil
	}
	borrowed := false
	if pp == nil {
		if got := rtAcquireIdlePUncontended((*pState)(mp.oldP)); got != nil {
			rtAttachP(mp, got)
			pp = got
			borrowed = true
		}
	}
	if pp == nil {
		rtEnsurePForGo(mp)
		return false
	}
	ran := false
	if gp := rtFindRunnableWorker(mp, true, false); gp != nil {
		ran = rtStepOrDeferMain(mp, gp)
	}
	if borrowed && !rtNeedsPForGo(mp) && mp.locks == 0 {
		rtReleasePIdle(mp)
	}
	if !ran {
		rtEnsurePForGo(mp)
	}
	return ran
}

//go:nosplit
func rtScheduleStep(allowBlock bool) bool {
	mp := rtCurrentM()
	disp := rtPreemptEnsureDispatch(mp)
	var res bool
	if !allowBlock {
		res = rtScheduleStepOnce(mp)
	} else if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		res = rtStepSingleM(mp, true, nil)
	} else if rtScheduleStepOnce(mp) {
		res = true
	} else {
		rtReleasePIdle(mp)
		osYield()
		rtEnsurePForGo(mp)
		res = !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 || rtHasActiveNonMainWork()
	}
	rtPreemptLeaveDispatch(mp, disp)
	return res
}
