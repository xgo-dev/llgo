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
	rtZeroChildResumePC      uintptr
	rtZeroAfterChildResumePC uintptr
	rtRethrowChildResumePC   uintptr
)

//go:nosplit
func rtInitCursorTrampolines() {
	rtCompletedChildResumePC = rtResumeCodePtr(rtCompletedChildResume)
	rtZeroChildResumePC = rtResumeCodePtr(rtZeroChildResume)
	rtZeroAfterChildResumePC = rtResumeCodePtr(rtZeroAfterChildResume)
	rtRethrowChildResumePC = rtResumeCodePtr(rtRethrowChildResume)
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
	for {
		af := gp.activeFrame
		if af == nil {
			af = gp.rootFrame
			gp.activeFrame = af
		}
		isRoot := af == gp.rootFrame
		hdr := (*coroFrameHeader)(af)

		var retOut unsafe.Pointer
		var retSize uintptr
		if !isRoot {
			retSize = cframeRetSizeFromFlags(hdr.flags)
			if (hdr.flags&cframeFlagCursorOK) != 0 && retSize > 0 {
				retOut = unsafe.Pointer(&mp.coroRetBuf[0])
			}
		}

		mp.scratchResumeIsRoot = isRoot
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), af, retOut)
		mp.scratchResumeStatus = status
		if status != coroDone || isRoot || gp.goexitForceKill || t.suspFrame != nil {
			return
		}
		if (hdr.flags & cframeFlagCursorOK) != 0 {
			mp.completedRetSize = retSize
			hdr.resume = rtCompletedChildResumePC
		} else {
			hdr.resume = rtZeroChildResumePC
		}
		gp.activeFrame = rtPopResumableAncestor(gp, af)
	}
}

//go:nosplit
func cframeRetSizeFromFlags(flags uint32) uintptr {
	return uintptr((flags & cframeRetSizeMask) >> cframeRetSizeShift)
}

//go:nosplit
func rtClearRetBuf(mp *mState) {
	if mp != nil && mp.completedRetSize > 0 {
		memclrNoHeapPointers(unsafe.Pointer(&mp.coroRetBuf[0]), mp.completedRetSize)
		mp.completedRetSize = 0
	}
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
	if sz > 0 {
		if sz == 8 && (uintptr(retOut)&7) == 0 {
			if retOut != nil {
				*(*uint64)(retOut) = mp.coroRetBuf[0]
			}
			mp.coroRetBuf[0] = 0
		} else if sz == 16 && (uintptr(retOut)&7) == 0 {
			if retOut != nil {
				*(*uint64)(retOut) = mp.coroRetBuf[0]
				*(*uint64)(unsafe.Add(retOut, 8)) = mp.coroRetBuf[1]
			}
			mp.coroRetBuf[0] = 0
			mp.coroRetBuf[1] = 0
		} else {
			if retOut != nil {
				memmove(retOut, unsafe.Pointer(&mp.coroRetBuf[0]), sz)
			}
			memclrNoHeapPointers(unsafe.Pointer(&mp.coroRetBuf[0]), sz)
		}
		mp.completedRetSize = 0
	}
	return coroDone
}

// rtZeroChildResume is installed on a recovered !CursorOK (>64B return) frame
// so its parent's stack retSlot is cleanly zero-initialized before unlinking.
//
//go:nosplit
func rtZeroChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	if retOut != nil && frame != nil {
		if sz := cframeRetSizeFromFlags((*coroFrameHeader)(frame).flags); sz > 0 {
			memclrNoHeapPointers(retOut, sz)
		}
	}
	return coroDone
}

// rtZeroAfterChildResume wraps a defer chain suspended after recover() inside a
// non-root non-void frame so parent's retSlot is zeroed once the defer finishes.
//
//go:nosplit
func rtZeroAfterChildResume(tls, frame, retOut unsafe.Pointer) int32 {
	hdr := (*coroFrameHeader)(frame)
	if hdr.child != nil {
		chdr := (*coroFrameHeader)(hdr.child)
		status := rtCallResume(chdr.resume, tls, hdr.child, nil)
		if status != coroDone {
			return coroSuspended
		}
		child := hdr.child
		hdr.child = nil
		rtFreeCoroChain(child)
	}
	if retOut != nil {
		if sz := cframeRetSizeFromFlags(hdr.flags); sz > 0 {
			memclrNoHeapPointers(retOut, sz)
		}
	}
	return coroDone
}

// rtWrapRecoveredSuspend wraps gTLS.suspFrame in rtZeroAfterChildResume when a
// defer suspended after recover() on an initial non-void call stack.
//
//go:nosplit
func rtWrapRecoveredSuspend(retSz uintptr) {
	if retSz == 0 || gTLS.suspFrame == nil || !cframeHasHeader() {
		return
	}
	wrap := (*coroFrameHeader)(coroAllocFrame(unsafe.Sizeof(coroFrameHeader{})))
	wrap.child = gTLS.suspFrame
	wrap.resume = rtZeroAfterChildResumePC
	wrap.state = 1
	wrap.flags = cframeFlagCFrame | (uint32(retSz) << cframeRetSizeShift)
	gTLS.suspFrame = unsafe.Pointer(wrap)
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
func rtCommitParkedG(gp *g) {
	if !gp.parked {
		gp.status = gRunnable
		runqPut(gp, false)
		rtWakeP()
		return
	}
	if rtMultiM == 0 {
		gp.status = gWaiting
		gp.parkState = gParkWaiting
		return
	}
	gp.status = gWaiting
	if rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting) {
		return
	}
	// Concurrent goready transitioned gParkParking -> gParkWoken while gp unwound.
	rtAtomicStore32(&gp.parkState, gParkNone)
	gp.parked = false
	gp.waitReason = waitReasonZero
	gp.status = gRunnable
	runqPut(gp, true)
	rtWakeP()
}

// rtStepG runs or resumes a single runnable goroutine for one cooperative step,
// enforcing Proposal 03's zero-gap GC root handoff (g.rootFrame = tls.suspFrame
// FIRST, tls.suspFrame = nil SECOND) and Holder-Unlinks-Before-Free contract.
//
//go:nosplit
func rtStepG(gp *g) {
	if gp == nil {
		return
	}
	gcSTWCheck()

	t := (*tlsState)(tlsPtr())
	mp := t.m
	prevG := t.curG
	prevGC := t.gcFrame
	prevClosureCtx := t.closureCtx
	prevActive := mp.activeLoop
	prevEHPanic, prevEHSlot := ehSaveAndClear()
	var prevSavedGC *shadowFrame
	if prevG != nil {
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
	}
	t.curG = unsafe.Pointer(gp)
	t.gcFrame = gp.gcFrame
	t.closureCtx = nil
	t.suspFrame = nil
	mp.activeLoop = true

	gp.m = mp
	gp.status = gRunning
	gp.parked = false
	gp.parkState = gParkNone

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
			rtCommitParkedG(gp)
		} else {
			gp.gcFrame = nil
			rtFinishG(gp)
		}
	} else if gp.rootFrame != nil {
		prevStatus := mp.scratchResumeStatus
		prevIsRoot := mp.scratchResumeIsRoot
		prevPendingEx := mp.pendingUnwindEx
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
						splice := susp
						if !gp.goexitPending {
							if afRetSz := cframeRetSizeFromFlags((*coroFrameHeader)(af).flags); afRetSz > 0 {
								wrap := (*coroFrameHeader)(coroAllocFrame(unsafe.Sizeof(coroFrameHeader{})))
								wrap.child = susp
								wrap.resume = rtZeroAfterChildResumePC
								wrap.state = 1
								wrap.flags = cframeFlagCFrame | (uint32(afRetSz) << cframeRetSizeShift)
								cframeSetParent(susp, unsafe.Pointer(wrap))
								splice = unsafe.Pointer(wrap)
							}
						}
						(*coroFrameHeader)(parent).child = splice
						cframeSetParent(splice, parent)
						gp.activeFrame = parent
						coroFreeFrame(af)
						rtAdvanceCursor(gp, splice)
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
				rtCommitParkedG(gp)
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
			rtCommitParkedG(gp)
			break
		}

		mp.scratchResumeStatus = prevStatus
		mp.scratchResumeIsRoot = prevIsRoot
		mp.pendingUnwindEx = prevPendingEx
	} else {
		gp.gcFrame = nil
		rtFinishG(gp)
	}

	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG = prevG
	t.gcFrame = prevGC
	t.closureCtx = prevClosureCtx
	ehRestore(prevEHPanic, prevEHSlot)

	gcSTWCheck()
}

// rtFindRunnableLocal finds a runnable G for the current M (local P, global,
// or work-stealing under multi-M).
//
//go:nosplit
func rtFindRunnableLocal(mp *mState) *g {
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
	if gp := globRunqPop(pp, rtLocalQSize/2); gp != nil {
		return gp
	}
	if rtMultiM != 0 {
		return rtStealWork(mp, false)
	}
	return nil
}

// rtScheduleStep advances timers, netpoll, and runs at most one runnable G.
// When runq is non-empty, timers and non-blocking netpoll are checked once
// every 64 steps so idle network connections do not add a syscall per handoff.
// When allowBlock is true and runq is empty, it blocks in netpoll/sleep/futex
// until the next timer deadline, I/O readiness event, or worker completion.
// Returns false only when the entire process has no runnable goroutines,
// no running workers, no active timers, and no netpoll waiters.
//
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
	if !pRunqEmpty((*pState)(mp.p)) || rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
		mp.schedPollTicks++
		if (mp.schedPollTicks & 63) == 0 {
			if rtTimerCount() > 0 {
				rtTimersPoll(osNanotime())
			}
			if rtPollWaiterCount() > 0 && (rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0) {
				netpollPoll(0)
			}
		}
		if gp := rtFindRunnableLocal(mp); gp != nil {
			rtStepG(gp)
			return true
		}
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
		var delayNs int64 = -1
		if nextDeadline > 0 {
			now := osNanotime()
			if nextDeadline <= now {
				rtTimersPoll(now)
				return !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0
			}
			delayNs = nextDeadline - now
		}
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
			if spin == 16 {
				if gp := rtStealWork(mp, true); gp != nil {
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
		nextDeadline = rtNextTimerDeadlineNs()
		var delayNs int64 = -1
		if nextDeadline > 0 {
			now := osNanotime()
			if nextDeadline <= now {
				delayNs = 0
			} else {
				delayNs = nextDeadline - now
			}
		}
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

	// Check whether any worker is still running (or timers/pollers remain).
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
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	rtAtomicFence()
	nextDeadline = rtNextTimerDeadlineNs()
	var waitNs int64 = -1
	if nextDeadline > 0 {
		now := osNanotime()
		if nextDeadline <= now {
			waitNs = 0
		} else {
			waitNs = nextDeadline - now
		}
	}
	stillActive := rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers) ||
		rtAtomicLoad32(&rtNetpollOwner) != 0 || nextDeadline > 0 || rtPollWaiterCount() > 0
	if waitNs != 0 && stillActive && (done == nil || rtAtomicLoad32(done) == 0) &&
		rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
		rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
		osFutexWait(&gMainM.parkFutex, seq, waitNs)
	}
	rtExitIdleM(mp)
	mp.activePanic = nil
	if rtTimerCount() > 0 {
		rtTimersPoll(osNanotime())
	}
	return true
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
	for !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 ||
		(rtMultiM != 0 && rtAtomicLoad64(&rtNumG) > 1) {
		if !rtScheduleStep(true) {
			break
		}
	}
	mp.activeLoop = prev
}
