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

// rtStepGResume drives gp's coroutine $resume inside a DWARF EH catch boundary
// so runtime.Goexit() raised after a resume unwinds all defers and terminates
// only gp cleanly, leaving mp.scratchResumeStatus == coroDone.
// Uses mp.scratchResumeStatus instead of a named return value so the defer
// does not cause SSA to heap-allocate an unrooted return cell inside //go:nosplit.
//
//go:noinline
//go:nosplit
func rtStepGResume(mp *mState, resumePC uintptr, tls, frame unsafe.Pointer) {
	mp.scratchResumeStatus = coroDone
	defer ehCatchGoexit()
	mp.scratchResumeStatus = rtCallResume(resumePC, tls, frame, nil)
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
			t.suspFrame = nil
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(gp)
		} else {
			gp.gcFrame = nil
			rtFinishG(gp)
		}
	} else if gp.rootFrame != nil {
		hdr := (*coroFrameHeader)(gp.rootFrame)
		prevStatus := mp.scratchResumeStatus
		rtStepGResume(mp, hdr.resume, unsafe.Pointer(t), gp.rootFrame)
		status := mp.scratchResumeStatus
		mp.scratchResumeStatus = prevStatus
		susp := t.suspFrame
		t.suspFrame = nil
		if gp.goexitForceKill {
			// Proposal 03 section 3.1: unlink g.rootFrame = nil FIRST, free SECOND.
			root := gp.rootFrame
			gp.rootFrame = nil
			rtFreeCoroChain(root)
			rtFreeCoroChain(susp)
			gp.gcFrame = nil
			rtFinishG(gp)
		} else if status == coroDone && susp != nil && gp.goexitPending {
			oldRoot := gp.rootFrame
			gp.rootFrame = susp
			rtFreeCoroChain(oldRoot)
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(gp)
		} else if status == coroDone {
			// Proposal 03 section 3.1: unlink g.rootFrame = nil FIRST, free SECOND.
			root := gp.rootFrame
			gp.rootFrame = nil
			rtFreeCoroChain(root)
			gp.gcFrame = nil
			rtFinishG(gp)
		} else {
			gp.gcFrame = t.gcFrame
			rtCommitParkedG(gp)
		}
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
