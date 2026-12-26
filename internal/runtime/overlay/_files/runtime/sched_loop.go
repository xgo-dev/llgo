//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// rtStepGRunInitial runs gp's entry function inside a DWARF EH catch boundary
// so runtime.Goexit() unwinds all defers in gp and terminates only gp cleanly.
// Marked //go:nosplit so Stage 5 does not coroutine-split the trampoline and
// Stage 6 does not push an extra GC shadow frame onto gp.gcFrame.
//
//go:noinline
//go:nosplit
func rtStepGRunInitial(gp *g) {
	defer ehCatchGoexit()
	if gp.isFuncVal {
		rtCallFuncVal0(gp.fn)
	} else if gp.hasArg {
		rtCallRawFn1(gp.fn, gp.arg)
	} else {
		rtCallRawFn0(gp.fn)
	}
}

var (
	rtCompletedChildResumePC uintptr
	rtForwardWrapResumePC    uintptr
	rtRecoverWrapResumePC    uintptr
	rtRethrowChildResumePC   uintptr
)

//go:nosplit
func rtInitCursorTrampolines() {
	rtCompletedChildResumePC = rtResumeCodePtr(rtCompletedChildResume)
	rtForwardWrapResumePC = rtResumeCodePtr(rtForwardWrapResume)
	rtRecoverWrapResumePC = rtResumeCodePtr(rtRecoverWrapResume)
	rtRethrowChildResumePC = rtResumeCodePtr(rtRethrowChildResume)
	rtLeafChanNilResumePC = rtResumeCodePtr(leafChanNilResume)
	rtLeafChanSendResumePC = rtResumeCodePtr(leafChanSendResume)
	rtLeafChanRecvResumePC = rtResumeCodePtr(leafChanRecvResume)
	rtLeafChanRecvGoResumePC = rtResumeCodePtr(leafChanRecvGoResume)
	rtPreemptInitTrampoline()
}

// rtStepGResume drives gp's coroutine $resume loop inside ONE DWARF EH catch
// boundary per step, popping completed non-root activeFrames inline without
// re-entering defer setup/teardown on each unwind level.
// Uses mp.scratchResumeStatus instead of a named return value so the defer
// does not cause SSA to heap-allocate an unrooted return cell inside //go:nosplit.
//
//go:noinline
//go:nosplit
func rtStepGResume(mp *mState, t *tlsState, gp *g) {
	mp.scratchResumeStatus = coroDone
	defer ehCatchStepResume()
	root := gp.rootFrame
	af := gp.activeFrame
	if af == nil {
		af = root
		gp.activeFrame = af
	}
	for {
		isRoot := af == root
		hdr := (*coroFrameHeader)(af)
		var retOut unsafe.Pointer
		var retSize uintptr
		cursorOK := false
		if !isRoot {
			retSize = cframeRetSizeFromFlags(hdr.flags)
			if (hdr.flags&cframeFlagCursorOK) != 0 && retSize <= cframeRetBufBytes {
				cursorOK = true
				if retSize > 0 {
					retOut = unsafe.Pointer(&mp.coroRetBuf[0])
				}
			}
		}
		mp.scratchResumeIsRoot = isRoot
		if !isRoot && retOut == nil {
			mp.scratchDirectNoRetFrame = af
		} else {
			mp.scratchDirectNoRetFrame = nil
		}
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), af, retOut)
		mp.scratchDirectNoRetFrame = nil
		mp.scratchResumeStatus = status
		if status != coroDone || isRoot || gp.goexitForceKill || t.suspFrame != nil {
			return
		}
		if cursorOK {
			mp.completedRetSize = retSize
			hdr.resume = rtCompletedChildResumePC
		} else if hdr.resume != rtForwardWrapResumePC {
			hdr.resume = rtCompletedChildResumePC
		}
		var nextAF unsafe.Pointer
		if cframeHasHeader() {
			p := cframeGetParent(af)
			if p == nil {
				nextAF = root
			} else if p == root || ((*coroFrameHeader)(p).flags&cframeFlagCursorOK) != 0 {
				nextAF = p
			} else {
				nextAF = rtPopResumableAncestor(gp, p)
			}
		} else {
			nextAF = root
		}
		gp.activeFrame = nextAF
		af = nextAF
	}
}

//go:nosplit
func cframeRetSizeFromFlags(flags uint32) uintptr {
	return uintptr((flags & cframeRetSizeMask) >> cframeRetSizeShift)
}

//go:nosplit
func rtClearRetBuf(mp *mState) {
	if mp != nil && mp.completedRetSize > 0 {
		sz := mp.completedRetSize
		if sz > cframeRetBufBytes {
			sz = cframeRetBufBytes
		}
		memclrNoHeapPointers(unsafe.Pointer(&mp.coroRetBuf[0]), sz)
		mp.completedRetSize = 0
	}
}

//go:noinline
//go:nosplit
func rtCompletedChildResumeSlow(mp *mState, retOut unsafe.Pointer, sz uintptr) {
	if sz > cframeRetBufBytes {
		rtFatalWrite("llgo runtime: coroRetBuf overflow\n")
		osExit(2)
	}
	if sz == 16 && (uintptr(retOut)&7) == 0 {
		if retOut != nil {
			*(*uint64)(retOut) = mp.coroRetBuf[0]
			*(*uint64)(unsafe.Add(retOut, 8)) = mp.coroRetBuf[1]
		}
	} else if retOut != nil {
		memmove(retOut, unsafe.Pointer(&mp.coroRetBuf[0]), sz)
	}
	mp.completedRetSize = 0
}

// rtCompletedChildResume is installed on a completed non-root activeFrame so
// its parent's unmodified $resume reads the return payload out of mp.coroRetBuf
// into parent's exact &retSlot before unlinking and freeing the child frame.
//
//go:nosplit
func rtCompletedChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = frame
	mp := (*tlsState)(tls).m
	sz := mp.completedRetSize
	if sz == 8 && (uintptr(retOut)&7) == 0 {
		if retOut != nil {
			*(*uint64)(retOut) = mp.coroRetBuf[0]
		}
		mp.completedRetSize = 0
		return coroDone
	}
	if sz > 0 {
		rtCompletedChildResumeSlow(mp, retOut, sz)
	}
	return coroDone
}

// rtRethrowChildResume re-raises a paused non-root exception directly at the
// ancestor's $resume call site so DWARF unwinding invokes ancestor $resumeUnwind.
//
//go:nosplit
func rtRethrowChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = frame, retOut
	mp := (*tlsState)(tls).m
	ex := mp.pendingUnwindEx
	mp.pendingUnwindEx = nil
	ehRethrow(ex)
	return coroDone
}

// rtAdvanceCursor updates cframeHeader.parent links along any newly suspended
// suffix below start and positions gp.activeFrame at the deepest eligible frame
// for O(1) inner-loop resumes.
//
//go:nosplit
func rtAdvanceCursor(gp *g, start unsafe.Pointer) {
	if start == nil || !cframeHasHeader() {
		gp.activeFrame = gp.rootFrame
		return
	}
	hdr := (*coroFrameHeader)(start)
	ch := hdr.child
	if ch == nil {
		gp.activeFrame = start
		return
	}
	// Fast path (inner-loop resuspend onto a leaf frame): O(1) with 2 loads.
	if (*coroFrameHeader)(ch).child == nil {
		gp.activeFrame = start
		return
	}
	best := start
	if best != gp.rootFrame && (hdr.flags&cframeFlagCursorOK) == 0 {
		best = gp.rootFrame
	}
	cur := start
	for steps := 0; steps < 65536; steps++ {
		next := (*coroFrameHeader)(cur).child
		if next == nil {
			break
		}
		nextHdr := (*coroFrameHeader)(next)
		if nextHdr.child == nil {
			break
		}
		cframeSetParent(next, cur)
		if (nextHdr.flags & cframeFlagCursorOK) != 0 {
			best = next
		}
		cur = next
	}
	gp.activeFrame = best
}

// rtPopResumableAncestor walks up from af to the nearest ancestor eligible to
// execute with mp.coroRetBuf (either gp.rootFrame or a CursorOK frame).
//
//go:nosplit
func rtPopResumableAncestor(gp *g, af unsafe.Pointer) unsafe.Pointer {
	target := cframeGetParent(af)
	for target != nil && target != gp.rootFrame && ((*coroFrameHeader)(target).flags&cframeFlagCursorOK) == 0 {
		target = cframeGetParent(target)
	}
	if target == nil {
		return gp.rootFrame
	}
	return target
}

// rtCommitParkedG finalizes a suspended goroutine's transition after rtStepG
// anchors gp.rootFrame and saves gp.gcFrame. If another M already called
// goready(gp) while gp was unwinding (gParkWoken), gp is re-enqueued right away.
//
//go:nosplit
func rtCommitParkedG(mp *mState, gp *g) {
	if !gp.parked {
		gp.status = gRunnable
		if mp != nil && mp.p != nil {
			pRunqPut((*pState)(mp.p), gp, false)
		} else {
			runqPut(gp, false)
		}
		if rtMultiM != 0 {
			rtWakeP()
		}
		return
	}
	if rtMultiM == 0 {
		gp.status, gp.parkState = gWaiting, gParkWaiting
		return
	}
	gp.status = gWaiting
	if rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting) {
		return
	}
	rtAtomicStore32(&gp.parkState, gParkNone)
	gp.parked, gp.waitReason, gp.status = false, waitReasonZero, gRunnable
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	if pp == nil {
		globRunqPush(gp)
		rtWakeP()
		return
	}
	if pRunqPut(pp, gp, true) && pp.directHandoffs >= 1 &&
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
func rtStepG(gp *g) {
	if gp == nil {
		return
	}
	gcSTWCheck()

	t := rtCurTLS()
	mp := t.m
	prevG, prevGC, prevClosureCtx, prevActive := t.curG, t.gcFrame, t.closureCtx, mp.activeLoop
	prevEHPanic, prevEHSlot := ehSaveAndClear()
	var prevSavedGC *shadowFrame
	if prevG != nil {
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
	}
	t.curG, t.gcFrame, t.closureCtx, t.suspFrame = unsafe.Pointer(gp), gp.gcFrame, nil, nil
	mp.activeLoop = true

	gp.m, gp.status, gp.parked, gp.parkState = mp, gRunning, false, gParkNone
	preemptTracked := false
	if uint32(mp.id) < rtMaxP {
		st := &rtPreemptM[mp.id]
		rtAtomicStoreRelaxed32(&st.runSeq, st.runSeq+1)
		if st.inStepG == 0 {
			rtAtomicStoreRelaxed32(&st.inStepG, 1)
			preemptTracked = true
			if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 || rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
				rtPreemptOnStepStartWakeOrClear(mp)
			}
		} else if rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
			rtPreemptOnStepEndClear(mp)
		}
	}

	if !gp.started {
		gp.started = true
		rtStepGRunInitial(gp)
		susp := t.suspFrame
		if gp.goexitForceKill {
			t.suspFrame = nil
			rtFreeCoroChain(susp)
			gp.gcFrame = nil
			rtFinishG(gp)
		} else if susp != nil {
			// Proposal 03 section 2.2: anchor on g.rootFrame FIRST, clear tls.suspFrame SECOND.
			gp.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
			}
			rtAdvanceCursor(gp, susp)
			t.suspFrame = nil
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(mp, gp)
		} else {
			gp.gcFrame = nil
			rtFinishG(gp)
		}
	} else if gp.rootFrame != nil {
		prevStatus, prevIsRoot := mp.scratchResumeStatus, mp.scratchResumeIsRoot
		prevDirectNoRet, prevPendingEx := mp.scratchDirectNoRetFrame, mp.pendingUnwindEx
		mp.pendingUnwindEx = nil

		for {
			rtStepGResume(mp, t, gp)
			af := gp.activeFrame
			isRoot := af == gp.rootFrame
			status := mp.scratchResumeStatus
			susp := t.suspFrame
			t.suspFrame = nil

			if gp.goexitForceKill {
				// Proposal 03 section 3.1: unlink root/active FIRST, free SECOND.
				root := gp.rootFrame
				gp.rootFrame = nil
				gp.activeFrame = nil
				rtClearRetBuf(mp)
				rtFreeCoroChain(root)
				rtFreeCoroChain(susp)
				gp.gcFrame = nil
				rtFinishG(gp)
				break
			}

			if status == coroUnwind {
				ex := mp.pendingUnwindEx
				mp.pendingUnwindEx = nil
				rtClearRetBuf(mp)
				hdr := (*coroFrameHeader)(af)
				if ch := hdr.child; ch != nil {
					hdr.child = nil
					rtFreeCoroChain(ch)
				}
				// Skip defer-free non-root ancestors directly without re-entering libunwind.
				child := af
				parent := cframeGetParent(child)
				for parent != nil && parent != gp.rootFrame && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0 {
					(*coroFrameHeader)(parent).child = nil
					gp.activeFrame = parent
					coroFreeFrame(child)
					child = parent
					parent = cframeGetParent(child)
				}
				if parent == nil || (parent == gp.rootFrame && ((*coroFrameHeader)(parent).flags&cframeFlagHasDefer) == 0) {
					root := gp.rootFrame
					gp.rootFrame = nil
					gp.activeFrame = nil
					rtFreeCoroChain(root)
					ehFinishOrCrashUnwind(ex)
					gp.gcFrame = nil
					rtFinishG(gp)
					break
				}
				// parent has active defers: rethrow ex directly inside parent$resume.
				(*coroFrameHeader)(child).resume = rtRethrowChildResumePC
				mp.pendingUnwindEx = ex
				gp.activeFrame = parent
				continue
			}

			if status == coroDone && susp != nil {
				rtClearRetBuf(mp)
				if isRoot {
					oldRoot := gp.rootFrame
					gp.rootFrame = susp
					if cframeHasHeader() {
						cframeSetParent(susp, nil)
					}
					rtAdvanceCursor(gp, susp)
					rtFreeCoroChain(oldRoot)
				} else {
					parent := cframeGetParent(af)
					if parent != nil {
						(*coroFrameHeader)(parent).child = susp
						cframeSetParent(susp, parent)
						gp.activeFrame = parent
						coroFreeFrame(af)
						rtAdvanceCursor(gp, susp)
					} else {
						oldRoot := gp.rootFrame
						gp.rootFrame = susp
						if cframeHasHeader() {
							cframeSetParent(susp, nil)
						}
						rtAdvanceCursor(gp, susp)
						rtFreeCoroChain(oldRoot)
					}
				}
				gp.gcFrame = t.gcFrame
				rtCommitParkedG(mp, gp)
				break
			}

			if status == coroDone {
				// Root frame completed cleanly: unlink FIRST, free SECOND.
				root := gp.rootFrame
				gp.rootFrame = nil
				gp.activeFrame = nil
				rtClearRetBuf(mp)
				rtFreeCoroChain(root)
				gp.gcFrame = nil
				rtFinishG(gp)
				break
			}

			// Hot path: af re-suspended cleanly in O(1).
			rtAdvanceCursor(gp, af)
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(mp, gp)
			break
		}

		mp.scratchResumeStatus = prevStatus
		mp.scratchResumeIsRoot = prevIsRoot
		mp.scratchDirectNoRetFrame = prevDirectNoRet
		mp.pendingUnwindEx = prevPendingEx
	} else {
		gp.gcFrame = nil
		rtFinishG(gp)
	}

	if preemptTracked {
		rtAtomicStoreRelaxed32(&rtPreemptM[mp.id].inStepG, 0)
	}
	if rtAtomicLoadRelaxed32(&rtPreemptFlag) != 0 {
		rtPreemptOnStepEndClear(mp)
	}
	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG, t.gcFrame, t.closureCtx = prevG, prevGC, prevClosureCtx
	ehRestore(prevEHPanic, prevEHSlot)

	gcSTWCheck()
}

//go:nosplit
func rtFindRunnableFast(mp *mState) *g {
	pp := (*pState)(mp.p)
	if pp != nil {
		if rtMultiM != 0 {
			pp.schedTick++
			if (pp.schedTick % 61) == 0 {
				if gp := globRunqPop(pp, 1); gp != nil {
					return gp
				}
			}
		}
		if gp := pRunqGet(pp); gp != nil {
			return gp
		}
	}
	return globRunqPop(pp, rtLocalQSize/2)
}

//go:nosplit
func rtFindRunnableLocal(mp *mState) *g {
	if gp := rtFindRunnableFast(mp); gp != nil {
		return gp
	}
	if rtMultiM != 0 {
		return rtStealWork(mp, false)
	}
	return nil
}

//go:nosplit
func rtScheduleStep(allowBlock bool) bool {
	return rtScheduleStepWait(allowBlock, nil)
}

//go:nosplit
func rtScheduleStepWait(allowBlock bool, done *uint32) bool {
	gcSTWCheck()
	if done != nil && rtAtomicLoad32(done) != 0 {
		return true
	}
	mp := rtCurrentM()
	if gp := rtFindRunnableFast(mp); gp != nil {
		mp.schedPollTicks++
		if (mp.schedPollTicks & 63) == 0 {
			if rtTimerCount() > 0 {
				rtTimersPoll(osNanotime())
			}
			if rtPollWaiterCount() > 0 && (rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0) {
				netpollPoll(0)
			}
		}
		rtStepG(gp)
		return true
	}
	if rtTimerCount() > 0 {
		rtTimersPoll(osNanotime())
	}
	if rtPollWaiterCount() > 0 && (rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0) {
		netpollPoll(0)
	}
	if done != nil && rtAtomicLoad32(done) != 0 {
		return true
	}
	if gp := rtFindRunnableLocal(mp); gp != nil {
		rtStepG(gp)
		return true
	}
	if !allowBlock {
		return false
	}

	nextDeadline := rtNextTimerDeadlineNs()
	hasPollers := rtPollWaiterCount() > 0
	if rtMultiM == 0 {
		if nextDeadline == 0 && !hasPollers {
			return false
		}
		delayNs := rtDelayUntil(nextDeadline)
		if hasPollers {
			netpollPoll(delayNs)
		} else if delayNs > 0 {
			osSleepNs(delayNs)
		}
		rtTimersPoll(osNanotime())
		return !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0
	}

	// Multi-M blocking path (primarily M0 waiting for workers / I/O / timers).
	if done != nil {
		pp := (*pState)(mp.p)
		var seenP int32 = -1
		var seenG unsafe.Pointer
		var seenGen uint32
		for spin := 0; spin < 32; spin++ {
			if rtAtomicLoadRelaxed32(done) != 0 {
				return true
			}
			if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
				gcSTWCheck()
			}
			if gp := pRunqGet(pp); gp != nil {
				rtStepG(gp)
				return true
			}
			if spin == 15 || spin == 31 {
				if gp := rtStealWorkHysteresis(mp, spin == 31, &seenP, &seenG, &seenGen); gp != nil {
					rtStepG(gp)
					return true
				}
			}
			if rtTotalParkedWorkers() >= rtAtomicLoadRelaxed32(&rtActiveWorkers) &&
				rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
				break
			}
			rtSpinPause(8)
		}
		if rtAtomicLoad32(done) != 0 {
			return true
		}
	}
	if hasPollers && rtAtomicCas32(&rtNetpollOwner, 0, 2) {
		rtAtomicFence()
		delayNs := rtDelayUntil(rtNextTimerDeadlineNs())
		if done == nil || rtAtomicLoad32(done) == 0 {
			netpollPoll(delayNs)
		}
		rtAtomicStore32(&rtNetpollOwner, 0)
		gcSTWCheck()
		if rtTimerCount() > 0 {
			rtTimersPoll(osNanotime())
		}
		return true
	}

	workersBusy := rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers) ||
		rtAtomicLoad32(&rtNetpollOwner) != 0
	if !workersBusy && nextDeadline == 0 && !hasPollers {
		rtAtomicFence()
		if done != nil && rtAtomicLoad32(done) != 0 {
			return true
		}
		if rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
			rtTotalParkedWorkers() >= rtAtomicLoad32(&rtActiveWorkers) &&
			rtAtomicLoad32(&rtNetpollOwner) == 0 &&
			rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
			return false
		}
	}

	seq := rtAtomicLoad32(&gMainM.parkFutex)
	mp.activePanic = ehActivePanicPtr()
	savedInStep := rtPreemptPauseDispatch(mp)
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	rtAtomicFence()
	nextDeadline = rtNextTimerDeadlineNs()
	waitNs := rtDelayUntil(nextDeadline)
	stillActive := rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers) ||
		rtAtomicLoad32(&rtNetpollOwner) != 0 || nextDeadline > 0 || rtPollWaiterCount() > 0
	if waitNs != 0 && stillActive && (done == nil || rtAtomicLoad32(done) == 0) &&
		rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
		rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		osFutexWait(&gMainM.parkFutex, seq, waitNs)
	}
	rtExitIdleM(mp)
	rtPreemptResumeDispatch(mp, savedInStep)
	mp.activePanic = nil
	if rtTimerCount() > 0 {
		rtTimersPoll(osNanotime())
	}
	return true
}

//go:nosplit
func rtDelayUntil(deadline int64) int64 {
	if deadline <= 0 {
		return -1
	}
	now := osNanotime()
	if deadline <= now {
		return 0
	}
	return deadline - now
}

// rtMainWaitFlag drives the scheduler on M0 while waiting for *done != 0,
// anchoring done (an interior pointer into the heap-allocated waiter) on
// mp.mainWaitRoot so STW GC never sweeps the waiter after a concurrent wakeup
// unlinks it from its sync/chan/timer queue before M0 observes *done != 0.
//
//go:nosplit
func rtMainWaitFlag(done *uint32) {
	mp := rtCurrentM()
	prev := mp.mainWaitRoot
	mp.mainWaitRoot = unsafe.Pointer(done)
	for rtAtomicLoad32(done) == 0 {
		if !rtScheduleStepWait(true, done) && rtAtomicLoad32(done) == 0 {
			mp.mainWaitRoot = prev
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	mp.mainWaitRoot = prev
}

// rtScheduleLoop drives all runnable goroutines, timers, and netpoll waiters
// to completion.
//
//go:nosplit
func rtScheduleLoop() {
	_ = rtCurrentG()
	mp := rtCurrentM()
	prev := mp.activeLoop
	mp.activeLoop = true
	dispTracked := rtPreemptEnterDispatch(mp)
	for !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 ||
		(rtMultiM != 0 && rtAtomicLoad64(&rtNumG) > 1) {
		if !rtScheduleStep(true) {
			break
		}
	}
	rtPreemptLeaveDispatch(mp, dispTracked)
	mp.activeLoop = prev
}

//go:noinline
//go:nosplit
func chanCopyElemSlow(dst, src unsafe.Pointer, size uintptr) {
	if size == 16 && ((uintptr(dst)|uintptr(src))&7) == 0 {
		*(*uint64)(dst) = *(*uint64)(src)
		*(*uint64)(unsafe.Add(dst, 8)) = *(*uint64)(unsafe.Add(src, 8))
		return
	}
	if size == 4 && ((uintptr(dst)|uintptr(src))&3) == 0 {
		*(*uint32)(dst) = *(*uint32)(src)
		return
	}
	memmove(dst, src, size)
}

//go:nosplit
func chanCopyElem(dst, src unsafe.Pointer, size uintptr) {
	if size == 8 && ((uintptr(dst)|uintptr(src))&7) == 0 {
		*(*uint64)(dst) = *(*uint64)(src)
		return
	}
	chanCopyElemSlow(dst, src, size)
}

//go:nosplit
func chanZeroElem(dst unsafe.Pointer, size uintptr) {
	if size == 8 && (uintptr(dst)&7) == 0 {
		*(*uint64)(dst) = 0
		return
	}
	if size == 16 && (uintptr(dst)&7) == 0 {
		*(*uint64)(dst), *(*uint64)(unsafe.Add(dst, 8)) = 0, 0
		return
	}
	memclrNoHeapPointers(dst, size)
}
