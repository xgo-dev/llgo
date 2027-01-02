//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// rtCgoStepDepth counts synchronous C->Go callback scheduler steps active on
// the current machine stack. rtCgoCallbackStep returns early when multi-M is
// active, so this counter is only used on the single-M bare-metal path.
var rtCgoStepDepth uint32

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
	rtCgoStepDepth++
	var ok bool
	if rtCgoStepDepth > 1 {
		ok = rtCgoProxyStepOnce(mp, nil)
	} else {
		ok = rtScheduleStep(false)
	}
	rtCgoStepDepth--
	mp.activeLoop = prevActive
	return ok
}

// rtMarkVendorProxy / rtClearVendorProxy are called by vendortask.Run around
// its stackful task loop. Only marked proxy goroutines run inside nested
// synchronous callback steps; their C work switches to a vendor stack.
//
//go:nosplit
func rtMarkVendorProxy() {
	if gp := rtCurrentG(); gp != nil {
		gp.setFlag(gFlagVendorProxy)
	}
}

//go:nosplit
func rtClearVendorProxy() {
	if gp := rtCurrentG(); gp != nil {
		gp.clearFlag(gFlagVendorProxy)
	}
}

//go:nosplit
func pRunqTakeProxy(pp *pState) *g {
	if pp == nil {
		return nil
	}
	if rn := (*g)(pp.runnext); rn != nil && rn.hasFlag(gFlagVendorProxy) {
		rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
		pp.runnextStreak, pp.runnextSliceStart = 0, 0
		return rn
	}
	h := pp.runqHead
	t := pp.runqTail
	if h == t {
		return nil
	}
	n := t - h
	for i := uint32(0); i < n; i++ {
		gp := pRunqSlotLoad(pp, h+i)
		if gp == nil || !gp.hasFlag(gFlagVendorProxy) {
			continue
		}
		for j := i; j+1 < n; j++ {
			pRunqSlotStore(pp, h+j, pRunqSlotLoad(pp, h+j+1))
		}
		pRunqSlotStore(pp, t-1, nil)
		rtAtomicStoreRelaxed32(&pp.runqTail, t-1)
		pp.runnextStreak, pp.runnextSliceStart = 0, 0
		return gp
	}
	return nil
}

//go:nosplit
func globRunqTakeProxy() *g {
	if rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
		return nil
	}
	rtSchedLock.lock()
	var prev *g
	for gp := rtSched.globHead; gp != nil; gp = gp.schedNext {
		if !gp.hasFlag(gFlagVendorProxy) {
			prev = gp
			continue
		}
		if prev == nil {
			rtSched.globHead = gp.schedNext
		} else {
			prev.schedNext = gp.schedNext
		}
		if rtSched.globTail == gp {
			rtSched.globTail = prev
		}
		gp.schedNext = nil
		rtAtomicXadd32(&rtSched.globLen, -1)
		rtSchedLock.unlock()
		return gp
	}
	rtSchedLock.unlock()
	return nil
}

// rtCgoProxyStepOnce runs one runnable vendor-proxy goroutine without
// entering the general runnable queue. Timers are polled first so a proxy
// parked in time.Sleep becomes runnable before selection.
//
//go:nosplit
func rtCgoProxyStepOnce(mp *mState, done *uint32) bool {
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		return false
	}
	if done != nil && rtAtomicLoad32(done) != 0 {
		return true
	}
	if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
		rtInvokeTimersPollHook(osNanotime())
	}
	if done != nil && rtAtomicLoad32(done) != 0 {
		return true
	}
	gp := pRunqTakeProxy((*pState)(mp.p))
	if gp == nil {
		gp = globRunqTakeProxy()
	}
	if gp == nil {
		return false
	}
	mp.schedPollTicks++
	disp := rtPreemptEnsureDispatch(mp)
	rtStepG(gp)
	rtPreemptLeaveDispatch(mp, disp)
	return true
}

//go:nosplit
func rtCgoSleepProxy(mp *mState, deadline int64) {
	gp := rtCurrentG()
	if gp == nil {
		for osNanotime() < deadline {
			if !rtCgoProxyStepOnce(mp, nil) {
				osIdleWaitNs(1000)
			}
		}
		return
	}
	tsMp := rtTimerCurM()
	t := gp.timer
	reused := true
	if t == nil {
		t = (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
		t.wakeG = gp
		gp.timer = t
		reused = false
	}
	rtSleepArmTimer(tsMp, gp, t, deadline, reused, false)
	for rtAtomicLoad32(&t.fired) == 0 {
		if rtCgoProxyStepOnce(mp, &t.fired) {
			continue
		}
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			if next := rtInvokeNextTimerDeadlineHook(); next > 0 {
				d := rtDelayUntil(next)
				if d > 100_000 {
					d = 100_000
				}
				if d > 0 {
					osIdleWaitNs(d)
					continue
				}
			}
		}
		rtProcPause()
	}
	rtWaitDirectWakeDone(&t.fired, rtDirectWakeDone)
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
	if rtCgoStepDepth > 0 {
		rtCgoSleepProxy(mp, deadline)
		return
	}
	mp.activeLoop = false
	rtCgoStepDepth++
	rtSleepNsNoSuspend(ns, deadline)
	rtCgoStepDepth--
	mp.activeLoop = true
}
