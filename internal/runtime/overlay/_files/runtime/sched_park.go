//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Centralized blocking-primitive parking boundary across all execution models
// (stackless g.coro/g.inlineLeaf, direct OS threads, and future stackful /
// pthread goroutines).
//
// All blocking subsystems (chan, select, sync_sema, netpoll, timer_poll,
// preempt, signal, trace, synctest, and Gosched) route park preparation,
// flag-based waiting, poll-based waiting, indefinite parking, and cooperative
// yielding through this single static/inline boundary so adding stackful or
// pthread execution touches one file without duplicating dual-path boilerplate
// across primitives.

// rtParkPrepare prepares gp's scheduler park state BEFORE releasing a blocking
// primitive's lock or publishing a waiter so concurrent goready calls never
// race ahead of gParkParking (zero lost wakeup).
//
//go:nosplit
func rtParkPrepare(gp *g, reason uint8, canSusp bool) {
	if canSusp {
		goparkOnG(gp, reason)
	}
}

// rtParkPreparePoll captures gp.mParkFutex with RCsc SeqCst ordering BEFORE
// arming or unlocking a poll-based waiter (netpoll, signal_recv, ReadTrace),
// preserving full Dekker ordering against concurrent rtWakeDirectParkedG.
// Callers pass canSusp computed from rtCanSuspendOn(mp, gp), so !canSusp &&
// gp != nil is exact rtNeedsDirectMPark(mp, gp) without re-evaluating it.
//
//go:nosplit
func rtParkPreparePoll(gp *g, canSusp bool) (directPark bool, parkSeq uint32) {
	if !canSusp && gp != nil && rtMultiM != 0 {
		return true, rtAtomicLoadSeq32(&gp.mParkFutex)
	}
	return false, 0
}

// rtParkWaitFlagDirect blocks a non-suspendable (direct-thread) goroutine
// until *done != 0 via rtMainWaitFlag and completes the direct-wake barrier
// bit (when wakeDoneBit != 0) before waiter reuse or UnlockOSThread.
// Kept //go:noinline so hot blocking primitives stay compact in I-cache.
//
//go:noinline
//go:nosplit
func rtParkWaitFlagDirect(done *uint32, wakeDoneBit uint32) {
	rtMainWaitFlag(done)
	if wakeDoneBit != 0 {
		rtWaitDirectWakeBit(done, wakeDoneBit)
	}
}

// rtParkPollDirect blocks a non-suspendable (direct-thread) goroutine for one
// poll cycle via rtLockedMParkPoll (multi-M direct park) or rtScheduleStep.
//
//go:noinline
//go:nosplit
func rtParkPollDirect(mp *mState, gp *g, directPark bool, parkSeq uint32, pollNet bool) {
	if directPark {
		rtLockedMParkPoll(mp, gp, parkSeq, pollNet)
		return
	}
	rtScheduleStep(true)
}

// rtParkYieldDirect cooperatively yields a non-suspendable (direct-thread)
// goroutine across LockOSThread, multi-M, and single-M execution modes.
//
//go:noinline
//go:nosplit
func rtParkYieldDirect(mp *mState, gp *g) {
	if gp != nil && gp.lockedCount > 0 {
		rtLockedMYield(mp)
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

// rtParkCurrent parks the current goroutine on a completion flag after the
// caller has enqueued its waiter (calling rtParkPrepare before unlock) and
// released any primitive lock.
//   - Stackless (canSusp == true): publishes the leaf frame (with optional
//     extraFlags) to gTLS.suspFrame via rtPublishLeafFrame and returns true so
//     the caller unwinds immediately to rtStepG/rtRunCoroChain.
//   - Direct OS thread (canSusp == false): parks synchronously via
//     rtParkWaitFlagDirect(done, wakeDoneBit) and returns false once woken.
//   - Future stackful / pthread execution models plug in here.
//
//go:nosplit
func rtParkCurrent(
	canSusp bool,
	frame unsafe.Pointer,
	resumePC uintptr,
	extraFlags uint32,
	done *uint32,
	wakeDoneBit uint32,
) bool {
	if canSusp {
		rtPublishLeafFrame(frame, resumePC)
		if extraFlags != 0 {
			(*coroFrameHeader)(frame).flags |= extraFlags
		}
		return true
	}
	rtParkWaitFlagDirect(done, wakeDoneBit)
	return false
}

// rtParkCurrentPoll parks the current goroutine on a poll/event-driven source
// (netpoll, signal_recv, ReadTrace) after calling rtParkPreparePoll before
// arming/unlocking. Returns true iff the goroutine suspended as a stackless
// leaf frame, or false once a synchronous poll step/wakeup returns.
//
//go:nosplit
func rtParkCurrentPoll(
	mp *mState, gp *g, canSusp bool,
	frame unsafe.Pointer, resumePC uintptr, extraFlags uint32,
	directPark bool, parkSeq uint32, pollNet bool,
) bool {
	if canSusp {
		rtPublishLeafFrame(frame, resumePC)
		if extraFlags != 0 {
			(*coroFrameHeader)(frame).flags |= extraFlags
		}
		return true
	}
	rtParkPollDirect(mp, gp, directPark, parkSeq, pollNet)
	return false
}

// rtParkCurrentForever parks the current goroutine indefinitely (nil channel
// send/recv, empty or all-nil select{}, or unpollable signal_recv).
//
//go:noinline
//go:nosplit
func rtParkCurrentForever(reason uint8, resumePC uintptr) {
	t := &gTLS
	mp := t.m
	gp := rtResolveCurrentG(t, mp)
	if rtCanSuspendOn(mp, gp) {
		goparkOnG(gp, reason)
		rtPublishLeafFrame(coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), resumePC)
		return
	}
	rtBlockForeverDeadlock()
}

// rtParkCurrentYield cooperatively yields the current goroutine (Gosched,
// preemptCheck). Stackless callers publish their yield leaf frame; direct
// callers yield via rtParkYieldDirect.
//
//go:nosplit
//go:nowritebarrier
func rtParkCurrentYield(mp *mState, gp *g, canSusp bool, frame unsafe.Pointer, resumePC uintptr) {
	if canSusp {
		rtPublishLeafFrame(frame, resumePC)
		return
	}
	rtParkYieldDirect(mp, gp)
}
