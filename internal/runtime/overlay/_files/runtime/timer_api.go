//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Timer lifecycle helpers (create, stop, reset) and goroutine-aware time.Sleep
// backed by the binary min-heap in sync_time.go.

//go:nosplit
func rtTimerPushNew(t *rtTimer) {
	if t.when > 0 {
		rtTimerLockForPush()
		t.active = true
		rtTimerHeapPushLocked(t)
		rtTimerLock.unlock()
		rtTimerNotifySched()
	}
}

//go:nosplit
func rtTimerNew(when, period int64, wakeG *g) *rtTimer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.wakeG = wakeG
	t.heapIdx = -1
	rtTimerPushNew(t)
	return t
}

//go:nosplit
func rtTimerNewWithFunc(when, period int64, f func(any, uintptr, int64), arg any, seq uintptr) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.initTimer = true
	t.when = when
	t.period = period
	t.f = f
	t.arg = arg
	t.seq = seq
	t.heapIdx = -1
	rtTimerPushNew(t)
	return unsafe.Pointer(t)
}

//go:nosplit
func rtTimerNewRaw(when, period int64, cb, arg unsafe.Pointer) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.rawCb = cb
	t.rawArg = arg
	t.heapIdx = -1
	rtTimerPushNew(t)
	return unsafe.Pointer(t)
}

// rtTimerAllocPoll allocates an unarmed netpoll deadline timer strictly outside
// rtPollLock and rtTimerLock. rawArg points to t itself so GC keeps both t and
// t.pollPD rooted while in rtTimerFireBatch.
//
//go:nosplit
func rtTimerAllocPoll(cb, pd unsafe.Pointer) *rtTimer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.rawCb = cb
	t.rawArg = unsafe.Pointer(t)
	t.pollPD = pd
	t.heapIdx = -1
	return t
}

// rtTimerArmCancelable pushes a pre-allocated poll timer onto the live timer
// heap unless rtTimerCancel already marked it canceled before arm ran.
//
//go:nosplit
func rtTimerArmCancelable(t *rtTimer) {
	if t == nil || t.when <= 0 {
		return
	}
	rtTimerLockForPush()
	if !t.canceled {
		t.active = true
		rtTimerHeapPushLocked(t)
		rtTimerLock.unlock()
		rtTimerNotifySched()
		return
	}
	rtTimerLock.unlock()
}

// rtTimerCancel permanently cancels a one-shot poll timer, removing it from
// the timer heap if active and blocking any racing rtTimerArmCancelable call.
// t.canceled is a permanent one-way latch for poll-owned timers and is never
// cleared (rtTimerReset refuses to re-arm a canceled timer).
//
//go:nosplit
func rtTimerCancel(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	rtTimerLock.lock()
	t.canceled = true
	was := t.active
	if was {
		rtTimerHeapRemoveLocked(t)
		t.active = false
	}
	rtTimerLock.unlock()
	return was
}

//go:nosplit
func rtTimerStop(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	rtTimerLock.lock()
	was := t.active
	if was {
		rtTimerHeapRemoveLocked(t)
		t.active = false
	}
	rtTimerLock.unlock()
	return was
}

//go:nosplit
func rtTimerReset(p unsafe.Pointer, when, period int64) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	if when > 0 {
		rtTimerLockForPush()
	} else {
		rtTimerLock.lock()
	}
	if t.canceled {
		rtTimerLock.unlock()
		return false
	}
	was := t.active
	if was {
		rtTimerHeapRemoveLocked(t)
	}
	t.when = when
	t.period = period
	rtAtomicStore32(&t.fired, 0)
	if when > 0 {
		t.active = true
		rtTimerHeapPushLocked(t)
	} else {
		t.active = false
	}
	rtTimerLock.unlock()
	if when > 0 {
		rtTimerNotifySched()
	}
	return was
}

//go:nosplit
func leafSleepResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSleepFrame)(frame)
	if f.tm == nil || rtAtomicLoad32(&f.tm.fired) == 0 {
		gopark(waitReasonSleep)
		return coroSuspended
	}
	f.tm = nil
	return coroDone
}

//go:nosplit
func rtSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	deadline := osNanotime() + ns
	if rtCanSuspend() {
		gp := rtCurrentG()
		t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
		t.when = deadline
		t.wakeG = gp
		t.heapIdx = -1
		frame := (*leafSleepFrame)(coroPoolAlloc(unsafe.Sizeof(leafSleepFrame{})))
		frame.tm = t
		rtTimerLockForPush()
		t.active = true
		rtTimerHeapPushLocked(t)
		gopark(waitReasonSleep)
		rtTimerLock.unlock()
		rtTimerNotifySched()
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSleepResume))
		return
	}
	if rtMultiM != 0 || !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		t := rtTimerNew(deadline, 0, rtCurrentG())
		rtMainWaitFlag(&t.fired)
		return
	}
	osSleepNs(ns)
}
