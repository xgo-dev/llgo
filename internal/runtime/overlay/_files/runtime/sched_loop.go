//go:build llgo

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
// only gp cleanly, returning coroDone.
//
//go:noinline
//go:nosplit
func rtStepGResume(resumePC uintptr, tls, frame unsafe.Pointer) (status int32) {
	status = coroDone
	defer ehCatchGoexit()
	return rtCallResume(resumePC, tls, frame, nil)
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
	t := (*tlsState)(tlsPtr())
	prevG := t.curG
	prevGC := t.gcFrame
	prevClosureCtx := t.closureCtx
	prevActive := rtSched.activeLoop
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
	rtSched.activeLoop = true

	gp.status = gRunning
	gp.parked = false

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
			if gp.parked {
				gp.status = gWaiting
			} else {
				gp.status = gRunnable
				runqPut(gp, false)
			}
		} else {
			gp.gcFrame = nil
			rtFinishG(gp)
		}
	} else if gp.rootFrame != nil {
		hdr := (*coroFrameHeader)(gp.rootFrame)
		status := rtStepGResume(hdr.resume, unsafe.Pointer(t), gp.rootFrame)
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
			// A defer invoked during Goexit unwind inside $resume suspended
			// (wrapped in goexitDeferResume). Anchor susp first, free old root second.
			oldRoot := gp.rootFrame
			gp.rootFrame = susp
			rtFreeCoroChain(oldRoot)
			gp.gcFrame = t.gcFrame
			if gp.parked {
				gp.status = gWaiting
			} else {
				gp.status = gRunnable
				runqPut(gp, false)
			}
		} else if status == coroDone {
			// Proposal 03 section 3.1: unlink g.rootFrame = nil FIRST, free SECOND.
			root := gp.rootFrame
			gp.rootFrame = nil
			rtFreeCoroChain(root)
			gp.gcFrame = nil
			rtFinishG(gp)
		} else {
			gp.gcFrame = t.gcFrame
			if gp.parked {
				gp.status = gWaiting
			} else {
				gp.status = gRunnable
				runqPut(gp, false)
			}
		}
	} else {
		gp.gcFrame = nil
		rtFinishG(gp)
	}

	rtSched.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG = prevG
	t.gcFrame = prevGC
	t.closureCtx = prevClosureCtx
	ehRestore(prevEHPanic, prevEHSlot)
}

var rtSchedPollTicks uint32

// rtScheduleStep advances timers, netpoll, and runs at most one runnable G.
// When runq is non-empty, timers and non-blocking netpoll are checked once
// every 64 steps so idle network connections do not add a syscall per handoff.
// When allowBlock is true and runq is empty, it blocks in netpoll/sleep until
// the next timer deadline or I/O readiness event. Returns false when idle with
// no runnable goroutines, no active timers, and no netpoll waiters.
//
//go:nosplit
func rtScheduleStep(allowBlock bool) bool {
	if !runqEmpty() {
		rtSchedPollTicks++
		if (rtSchedPollTicks & 63) == 0 {
			if rtTimerCount() > 0 {
				rtTimersPoll(osNanotime())
			}
			if rtPollWaiterCount() > 0 {
				netpollPoll(0)
			}
		}
		if gp := runqGet(); gp != nil {
			rtStepG(gp)
			return true
		}
	}
	if rtTimerCount() > 0 {
		rtTimersPoll(osNanotime())
	}
	if rtPollWaiterCount() > 0 {
		netpollPoll(0)
	}
	if gp := runqGet(); gp != nil {
		rtStepG(gp)
		return true
	}
	if !allowBlock {
		return false
	}

	nextDeadline := rtNextTimerDeadlineNs()
	hasPollers := rtPollWaiterCount() > 0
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

// rtScheduleLoop drives all runnable goroutines, timers, and netpoll waiters
// to completion.
//
//go:nosplit
func rtScheduleLoop() {
	_ = rtCurrentG()
	prev := rtSched.activeLoop
	rtSched.activeLoop = true
	for !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		if !rtScheduleStep(true) {
			break
		}
	}
	rtSched.activeLoop = prev
}
