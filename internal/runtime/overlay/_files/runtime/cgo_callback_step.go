//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// rtCgoCallbackStep performs one non-blocking scheduler step for Go code
// entered synchronously from C. A stackless coroutine cannot suspend across
// the C caller because the C frame cannot resume the Go continuation; running
// another runnable G synchronously preserves the C stack and returns here.
//
//go:nosplit
func rtCgoCallbackStep() bool {
	if rtMultiM != 0 || gTLS.m == nil || gTLS.curG == nil || gTLS.suspFrame != nil {
		return false
	}
	mp := gTLS.m
	prevActive := mp.activeLoop
	mp.activeLoop = true
	ok := rtScheduleStep(false)
	mp.activeLoop = prevActive
	return ok
}

// rtSleepNsNoSuspend is the non-suspendable branch of rtSleepNs. It is
// shared by rtCgoCallbackSleep so a synchronous C->Go callback cannot publish
// a stackless continuation that its C caller cannot resume.
//
//go:nosplit
func rtSleepNsNoSuspend(ns, deadline int64) {
	if ns <= 0 {
		return
	}
	if gp := rtCurrentG(); gp != nil && (rtMultiM != 0 || !runqEmpty() || rtTimerCount() > 0 || rtPollHasWaiters()) {
		mp := rtTimerCurM()
		t := gp.timer
		reused := true
		if t == nil {
			t = (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
			t.wakeG = gp
			gp.timer = t
			reused = false
		}
		rtSleepArmTimer(mp, gp, t, deadline, reused, false)
		rtMainWaitFlag(&t.fired)
		rtWaitDirectWakeDone(&t.fired, rtDirectWakeDone)
		return
	}
	osSleepNs(ns)
}

// rtCgoCallbackSleep waits without publishing a stackless suspend frame. The
// direct-wait path still polls timers and other Gs through the scheduler.
//
//go:nosplit
func rtCgoCallbackSleep(ns int64) {
	if ns <= 0 {
		return
	}
	deadline := osNanotime() + ns
	if deadline <= 0 {
		deadline = rtMaxWhen
	}
	mp := gTLS.m
	if mp == nil || !mp.activeLoop {
		rtSleepNsNoSuspend(ns, deadline)
		return
	}
	mp.activeLoop = false
	rtSleepNsNoSuspend(ns, deadline)
	mp.activeLoop = true
}
