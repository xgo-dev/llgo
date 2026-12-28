//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Go 1.23+ symmetric pull-iterator coroutine primitives (newcoro/coroswitch)
// and rtGAlloc metadata accessors. Producer suspensions on scheduler ops
// (<-ch, time.Sleep, select, mutex, netpoll, Gosched, preemptCheck) suspend
// or park the consumer symmetrically instead of returning prematurely.

//go:nosplit
//go:nowritebarrierrec
func rtSetGCreator(gp *g, pc uintptr, goid uint64) {
	if gp == nil || gp.role != gRoleNormal {
		return
	}
	a := (*rtGAlloc)(unsafe.Pointer(gp))
	a.creatorPC = pc
	a.creatorGoid = goid
}

//go:nosplit
//go:nowritebarrierrec
func rtGetGCreator(gp *g) (uintptr, uint64) {
	if gp == nil || gp.role != gRoleNormal {
		return 0, 0
	}
	a := (*rtGAlloc)(unsafe.Pointer(gp))
	return a.creatorPC, a.creatorGoid
}

//go:nosplit
func rtClearGAllocMeta(gp *g) {
	if gp == nil || gp.role != gRoleNormal {
		return
	}
	a := (*rtGAlloc)(unsafe.Pointer(gp))
	a.creatorPC = 0
	a.creatorGoid = 0
	a.coroOwner = nil
}

type coro struct {
	fn       func(*coro)
	gp       *g
	caller   *g
	waitDone uint32
	done     bool
	switched bool
}

type coroSwitchWaitFrame struct {
	hdr coroFrameHeader
	c   *coro
}

func newcoro(f func(*coro)) *coro {
	c := (*coro)(rtAllocZeroed(unsafe.Sizeof(coro{})))
	c.fn = f
	gp := rtAllocG()
	gp.isCoro = true
	gp.status = gWaiting
	gp.setFlag(gFlagParked)
	gp.waitReason = waitReasonCoroutine
	(*rtGAlloc)(unsafe.Pointer(gp)).coroOwner = c
	c.gp = gp
	return c
}

//go:nosplit
func leafCoroSwitchResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return coroDone
}

//go:noinline
//go:nosplit
func rtGoreadyCoro(gp *g, next bool) {
	gp.clearFlag(gFlagParked)
	gp.waitReason, gp.status = waitReasonZero, gRunnable
	c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner
	if c == nil {
		return
	}
	rtAtomicStoreSeq32(&c.waitDone, 1)
	if caller := (*g)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&c.caller)))); caller != nil {
		goreadyMode(caller, next)
	}
}

//go:noinline
//go:nosplit
func rtGoreadyCoroNoWake(gp *g, next bool) bool {
	gp.clearFlag(gFlagParked)
	gp.waitReason, gp.status = waitReasonZero, gRunnable
	c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner
	if c == nil {
		return false
	}
	rtAtomicStoreSeq32(&c.waitDone, 1)
	if caller := (*g)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&c.caller)))); caller != nil {
		return goreadyNoWake(caller, next)
	}
	return false
}

//go:noinline
//go:nosplit
func rtGoreadyCoroSingleM(gp *g, next bool) {
	st := gp.parkState
	if st == gParkNone {
		return
	}
	if st == gParkParking {
		gp.parkState = gParkWoken
		return
	}
	gp.clearFlag(gFlagParked)
	gp.parkState, gp.waitReason, gp.status = gParkNone, waitReasonZero, gRunnable
	c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner
	if c == nil {
		return
	}
	rtAtomicStoreSeq32(&c.waitDone, 1)
	if caller := c.caller; caller != nil {
		goreadyMode(caller, next)
	}
}

// rtCoroStepOnce switches TLS onto c.gp, advances the coroutine for one step,
// and restores the caller's TLS and shadow-stack anchor cleanly.
//
//go:nosplit
func rtCoroStepOnce(mp *mState, t *tlsState, c *coro, caller *g) {
	c.caller = caller
	c.switched = false
	prevG := t.curG
	prevGC := t.gcFrame
	prevSusp := t.suspFrame
	prevClosureCtx := t.closureCtx
	prevActive := mp.activeLoop
	var prevSavedGC *shadowFrame
	if prevG != nil {
		// Anchor the suspended caller's live shadow stack on prevG.gcFrame so
		// any GC cycle triggered while c.gp runs still scans prevG's full stack.
		prevSavedGC = (*g)(prevG).gcFrame
		(*g)(prevG).gcFrame = prevGC
	}

	gp := c.gp
	t.curG = unsafe.Pointer(gp)
	t.gcFrame = gp.gcFrame
	t.suspFrame = nil
	t.closureCtx = nil
	mp.activeLoop = true
	gp.m = mp
	gp.status = gRunning
	gp.clearFlag(gFlagParked)
	if rtMultiM == 0 {
		gp.parkState = gParkNone
	} else {
		rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
	}

	var doneGP *g
	if !gp.hasFlag(gFlagStarted) {
		gp.setFlag(gFlagStarted)
		rtCallCoroFn(c.fn, c)
		susp := t.suspFrame
		if susp != nil {
			gp.rootFrame = susp
			t.suspFrame = nil
			gp.gcFrame = t.gcFrame
			gp.status = gWaiting
			if c.switched {
				gp.setFlag(gFlagParked)
				if rtMultiM == 0 {
					gp.parkState = gParkNone
				} else {
					rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
				}
			}
		} else {
			c.done = true
			doneGP = gp
			c.gp = nil
			doneGP.gcFrame = nil
			doneGP.status = gDead
		}
	} else if gp.rootFrame != nil {
		hdr := (*coroFrameHeader)(gp.rootFrame)
		status := rtCallResume(hdr.resume, unsafe.Pointer(t), gp.rootFrame, nil)
		susp := t.suspFrame
		t.suspFrame = nil
		if status == coroDone && susp == nil {
			root := gp.rootFrame
			gp.rootFrame = nil
			rtFreeCoroChain(root)
			c.done = true
			doneGP = gp
			c.gp = nil
			doneGP.gcFrame = nil
			doneGP.status = gDead
		} else {
			if status == coroDone && susp != nil {
				oldRoot := gp.rootFrame
				gp.rootFrame = susp
				rtFreeCoroChain(oldRoot)
			}
			gp.gcFrame = t.gcFrame
			gp.status = gWaiting
			if c.switched {
				gp.setFlag(gFlagParked)
				if rtMultiM == 0 {
					gp.parkState = gParkNone
				} else {
					rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
				}
			}
		}
	} else {
		c.done = true
		doneGP = gp
		c.gp = nil
		doneGP.status = gDead
	}

	gp.m = nil
	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG = prevG
	t.gcFrame = prevGC
	t.suspFrame = prevSusp
	t.closureCtx = prevClosureCtx
	if doneGP != nil {
		rtFreeGOnM(mp, doneGP)
	}
}

// rtCoroDrive drives c until c.gp either finishes or executes an explicit
// producer coroswitch(c). If c.gp suspends on a scheduler operation instead
// (<-ch, time.Sleep, mutex, netpoll, Gosched, preemptCheck), rtCoroDrive
// prepares the caller before committing c.gp.parkState so no wakeup is lost,
// returning coroSuspended for stackless callers or blocking/yielding inline
// for direct-thread callers.
//
//go:nosplit
func rtCoroDrive(c *coro, caller *g, mp *mState, t *tlsState) int32 {
	for {
		if c.done || c.gp == nil {
			return coroDone
		}
		rtCoroStepOnce(mp, t, c, caller)
		if c.done || c.switched || c.gp == nil {
			return coroDone
		}
		gp := c.gp
		if gp.hasFlag(gFlagParked) {
			if rtCanSuspendOn(mp, caller) {
				rtAtomicStoreSeq32(&c.waitDone, 0)
				goparkOnG(caller, gp.waitReason)
				var committed bool
				if rtMultiM == 0 {
					if gp.parkState == gParkParking {
						gp.parkState = gParkWaiting
						committed = true
					}
				} else {
					committed = rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting)
				}
				if committed {
					return coroSuspended
				}
				// Concurrent goreadyMode(gp) already set gParkWoken before commit:
				// undo caller park state and immediately resume gp.
				caller.clearFlag(gFlagParked)
				caller.waitReason = waitReasonZero
				caller.status = gRunning
				if rtMultiM == 0 {
					caller.parkState = gParkNone
					gp.parkState = gParkNone
				} else {
					rtAtomicStoreSeq32(&caller.parkState, gParkNone)
					rtAtomicStoreSeq32(&gp.parkState, gParkNone)
				}
				gp.clearFlag(gFlagParked)
				gp.waitReason = waitReasonZero
				continue
			}
			rtAtomicStoreSeq32(&c.waitDone, 0)
			var committed bool
			if rtMultiM == 0 {
				if gp.parkState == gParkParking {
					gp.parkState = gParkWaiting
					committed = true
				}
			} else {
				committed = rtAtomicCas32(&gp.parkState, gParkParking, gParkWaiting)
			}
			if !committed {
				if rtMultiM == 0 {
					gp.parkState = gParkNone
				} else {
					rtAtomicStoreSeq32(&gp.parkState, gParkNone)
				}
				gp.clearFlag(gFlagParked)
				gp.waitReason = waitReasonZero
				continue
			}
			if rtMultiM == 0 {
				for rtAtomicLoadRelaxed32(&c.waitDone) == 0 {
					if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
						rtLockedMParkWaitFlag(mp, caller, &c.waitDone)
						break
					}
					if !rtScheduleStep(true) && rtAtomicLoadRelaxed32(&c.waitDone) == 0 && rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
						rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
						osExit(2)
					}
				}
			} else {
				rtLockedMParkWaitFlag(mp, caller, &c.waitDone)
			}
			continue
		}
		// Non-parked scheduler suspension (Gosched / preemptCheck yield).
		if rtCanSuspendOn(mp, caller) {
			caller.clearFlag(gFlagParked)
			caller.waitReason = waitReasonGosched
			return coroSuspended
		}
		if rtMultiM == 0 {
			rtScheduleStep(false)
		} else {
			rtLockedMYield(mp)
		}
	}
}

//go:nosplit
func coroSwitchWaitResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	wf := (*coroSwitchWaitFrame)(frame)
	c := wf.c
	if c == nil || c.done || c.gp == nil {
		wf.c = nil
		return coroDone
	}
	t := (*tlsState)(tls)
	if t == nil {
		t = &gTLS
	}
	mp := t.m
	if mp == nil {
		mp = rtCurrentM()
	}
	caller := rtResolveCurrentG(t, mp)
	status := rtCoroDrive(c, caller, mp, t)
	if status == coroDone {
		wf.c = nil
	}
	return status
}

//go:nosplit
func coroswitch(c *coro) {
	if c == nil || c.gp == nil {
		return
	}
	t := &gTLS
	mp := t.m
	cur := rtCurrentG()

	// Producer (inside c.gp) explicitly yielding back to caller.
	if cur == c.gp {
		c.switched = true
		gopark(waitReasonCoroutine)
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafCoroSwitchResume))
		return
	}

	if c.done {
		return
	}
	if rtCoroDrive(c, cur, mp, t) == coroSuspended {
		pc := rtCoroSwitchWaitResumePC
		if pc == 0 {
			pc = rtResumeCodePtr(coroSwitchWaitResume)
		}
		wf := (*coroSwitchWaitFrame)(coroPoolAlloc(unsafe.Sizeof(coroSwitchWaitFrame{})))
		wf.c = c
		rtPublishLeafFrame(unsafe.Pointer(wf), pc)
	}
}
