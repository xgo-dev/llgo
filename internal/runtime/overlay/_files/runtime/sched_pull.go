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
	if gp == nil || gp.role != gRoleNormal || gp.isCoro {
		return
	}
	a := (*rtGAlloc)(unsafe.Pointer(gp))
	a.creatorPC = pc
	a.creatorGoid = goid
}

//go:nosplit
//go:nowritebarrierrec
func rtGetGCreator(gp *g) (uintptr, uint64) {
	if gp == nil || gp.role != gRoleNormal || gp.isCoro {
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

const (
	coroWaitNone      uint32 = 0
	coroWaitStackless uint32 = 1
	coroWaitDirect    uint32 = 2
)

type coro struct {
	fn             func(*coro)
	gp             *g
	caller         *g
	logicalRoot    *g // O(1) active logical root goroutine (updated dynamically per step, nil when idle)
	lockM          *mState
	lockInt        uintptr
	lockThread     int32
	waitDone       uint32
	coroWaitActive uint32
	done           bool
	switched       bool
}

type coroSwitchWaitFrame struct {
	hdr coroFrameHeader
	c   *coro
}

//go:nosplit
func rtCoroLogicalRootG(gp *g) *g {
	if gp == nil || !gp.isCoro {
		return gp
	}
	if c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner; c != nil && c.logicalRoot != nil {
		return c.logicalRoot
	}
	return gp
}

//go:nosplit
func rtCoroCallbackDepth(mp *mState, rootG *g) uintptr {
	if mp == nil || mp.cbStack == nil || rootG == nil {
		return 0
	}
	st := (*rtCBStack)(mp.cbStack)
	var depth uintptr
	for i := st.depth; i > 0; i-- {
		f := cbStackAt(st, i-1)
		fg := (*g)(f.curG)
		if fg != nil && rtCoroLogicalRootG(fg) != rootG {
			break
		}
		if fg == nil && rootG.role != gRoleForeignExt {
			break
		}
		depth++
	}
	return depth
}

//go:nosplit
func rtCoroThreadLockState(mp *mState, cur *g) (lockM *mState, lockExt int32, lockInt uintptr) {
	if mp == nil || cur == nil {
		return nil, 0, 0
	}
	rootG := rtCoroLogicalRootG(cur)
	cbDepth := rtCoroCallbackDepth(mp, rootG)
	if rootG.role == gRoleForeignExt && cbDepth == 0 {
		cbDepth = 1
	}
	lockExt = mp.lockedThread
	if lockExt == 0 && cbDepth == 0 {
		return nil, 0, 0
	}
	return mp, lockExt, cbDepth
}

//go:nosplit
func rtCoroCheckLock(c *coro, mp *mState, cur *g) {
	lockM, lockExt, lockInt := rtCoroThreadLockState(mp, cur)
	if c.lockM != nil || lockM != nil {
		if lockM != c.lockM || lockExt != c.lockThread || lockInt != c.lockInt {
			rtFatalWrite("fatal error: coro: OS thread locking must match locking at coroutine creation\n")
			osExit(2)
		}
	}
}

func newcoro(f func(*coro)) *coro {
	c := (*coro)(rtAllocZeroed(unsafe.Sizeof(coro{})))
	c.fn = f
	t := &gTLS
	if mp := t.m; mp != nil {
		c.lockM, c.lockThread, c.lockInt = rtCoroThreadLockState(mp, rtResolveCurrentG(t, mp))
	}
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
		rtWakeDirectParkedG(gp)
		return
	}
	mode := rtAtomicLoadRelaxed32(&c.coroWaitActive)
	if mode == coroWaitNone {
		rtWakeDirectParkedG(gp)
		return
	}
	caller := (*g)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&c.caller))))
	rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
	if mode == coroWaitStackless {
		rtAtomicStoreSeq32(&c.waitDone, 1)
		if caller != nil {
			goreadyMode(caller, next)
		}
		return
	}
	rtWakeDirectFlag(caller, &c.waitDone, 1, rtDirectWakeDone)
}

//go:noinline
//go:nosplit
func rtGoreadyCoroNoWake(gp *g, next bool) bool {
	gp.clearFlag(gFlagParked)
	gp.waitReason, gp.status = waitReasonZero, gRunnable
	c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner
	if c == nil {
		rtWakeDirectParkedG(gp)
		return false
	}
	mode := rtAtomicLoadRelaxed32(&c.coroWaitActive)
	if mode == coroWaitNone {
		rtWakeDirectParkedG(gp)
		return false
	}
	caller := (*g)(rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&c.caller))))
	rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
	if mode == coroWaitStackless {
		rtAtomicStoreSeq32(&c.waitDone, 1)
		if caller == nil {
			return false
		}
		return goreadyNoWake(caller, next)
	}
	rtWakeDirectFlag(caller, &c.waitDone, 1, rtDirectWakeDone)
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
	mode := rtAtomicLoadRelaxed32(&c.coroWaitActive)
	if mode == coroWaitNone {
		return
	}
	caller := c.caller
	rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
	if mode == coroWaitDirect {
		rtAtomicStoreSeq32(&c.waitDone, rtDirectWakeDone)
		return
	}
	rtAtomicStoreSeq32(&c.waitDone, 1)
	if caller != nil && mode == coroWaitStackless {
		goreadyMode(caller, next)
	}
}

// rtCoroRunInitial runs an iter.Pull producer entry function directly inside an
// independent EH catch boundary (zero intermediate bridge frame at -O0/-O2) so
// producer runtime.Goexit() terminates only c.gp and Callers/Caller stops
// exactly at rtCoroRunInitialPC under every optimization and symbol mode.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtCoroRunInitial(c *coro) {
	_ = ehEnterWrap(ehWrapKindCoroStop)
	defer ehCatchGoexit()
	if fn := c.fn; fn != nil {
		fn(c)
	}
}

// rtCoroRunResume resumes a yielded iter.Pull producer root frame directly
// inside an independent EH catch boundary (zero rtCallResume bridge frame at
// -O0/-O2). Uses mp.scratchResumeStatus instead of a return value so defer does
// not heap-allocate an unrooted return cell inside //go:nosplit.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtCoroRunResume(mp *mState, t *tlsState, gp *g) {
	_ = ehEnterWrap(ehWrapKindCoroStop)
	mp.scratchResumeStatus = coroDone
	mp.scratchResumeIsRoot = true
	defer ehCatchGoexit()
	root := (&gp.coro).rootFrame
	hdr := (*coroFrameHeader)(root)
	if hdr.resume == 0 {
		return
	}
	fvp := unsafe.Pointer(&hdr.resume)
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
	mp.scratchResumeStatus = f(unsafe.Pointer(t), root, nil)
}

// rtCoroStepOnce switches TLS and EH isolation onto c.gp, advances the
// coroutine for one step, and restores the caller's TLS, shadow-stack anchor,
// EH wrapper fence, and active panic state cleanly.
//
//go:nosplit
func rtCoroStepOnce(mp *mState, t *tlsState, c *coro, caller *g) {
	if rtLoadPC(&rtCoroRunInitialPC) == 0 {
		fnCoroInit := rtCoroRunInitial
		if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fnCoroInit)); fv != nil {
			rtStorePC(&rtCoroRunInitialPC, *(*uintptr)(fv))
		}
		fnCoroRes := rtCoroRunResume
		if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fnCoroRes)); fv != nil {
			rtStorePC(&rtCoroRunResumePC, *(*uintptr)(fv))
		}
	}
	c.caller = caller
	c.logicalRoot = rtCoroLogicalRootG(caller)
	c.switched = false
	rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
	prevG := t.curG
	prevGC := t.gcFrame
	prevSusp := t.suspFrame
	prevClosureCtx := t.closureCtx
	prevActive := mp.activeLoop
	prevEHPanic, prevEHSlot := ehSaveAndClear()
	prevWrapFence := ehWrapSaveFence(mp)
	prevStatus, prevIsRoot := mp.scratchResumeStatus, mp.scratchResumeIsRoot
	prevDirectNoRet, prevPendingEx := mp.scratchDirectNoRetFrame, mp.pendingUnwindEx
	mp.pendingUnwindEx = nil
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
		rtCoroRunInitial(c)
		susp := t.suspFrame
		t.suspFrame = nil
		if gp.hasFlag(gFlagGoexitForceKill) || susp == nil {
			rtFreeCoroChain(susp)
			c.done = true
			doneGP = gp
			c.gp = nil
			doneGP.gcFrame = nil
			doneGP.status = gDead
		} else {
			gp.coro.rootFrame = susp
			if cframeHasHeader() {
				cframeSetParent(susp, nil)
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
	} else if (&gp.coro).rootFrame != nil {
		rtCoroRunResume(mp, t, gp)
		status := mp.scratchResumeStatus
		susp := t.suspFrame
		t.suspFrame = nil
		if gp.hasFlag(gFlagGoexitForceKill) || (status == coroDone && susp == nil) {
			root := (&gp.coro).rootFrame
			gp.coro.rootFrame = nil
			rtFreeCoroChain(root)
			rtFreeCoroChain(susp)
			c.done = true
			doneGP = gp
			c.gp = nil
			doneGP.gcFrame = nil
			doneGP.status = gDead
		} else {
			if status == coroDone && susp != nil {
				oldRoot := (&gp.coro).rootFrame
				gp.coro.rootFrame = susp
				if cframeHasHeader() {
					cframeSetParent(susp, nil)
				}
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
	mp.scratchResumeStatus, mp.scratchResumeIsRoot = prevStatus, prevIsRoot
	mp.scratchDirectNoRetFrame, mp.pendingUnwindEx = prevDirectNoRet, prevPendingEx
	mp.activeLoop = prevActive
	if prevG != nil {
		(*g)(prevG).gcFrame = prevSavedGC
	}
	t.curG = prevG
	t.gcFrame = prevGC
	t.suspFrame = prevSusp
	t.closureCtx = prevClosureCtx
	ehWrapRestoreFence(mp, prevWrapFence)
	ehRestore(prevEHPanic, prevEHSlot)
	if doneGP != nil {
		// rtCoroCheckLock already verified mp.lockedThread == c.lockThread (net
		// zero lock delta across producer execution); never subtract doneGP.lockedCount
		// from mp.lockedThread or a caller's donated LockOSThread would be clobbered.
		rtCoroCheckLock(c, mp, doneGP)
		doneGP.lockedCount = 0
		rtFreeGOnM(mp, doneGP)
	}
	c.logicalRoot = nil
}

// rtCoroDrive drives c until c.gp either finishes or executes an explicit
// producer coroswitch(c). If c.gp suspends on a scheduler operation instead
// (<-ch, time.Sleep, mutex, netpoll, Gosched, preemptCheck), rtCoroDrive
// prepares the caller before committing c.gp.parkState so no wakeup is lost,
// returning coroSuspended for stackless callers (outside native panic unwind)
// or blocking/yielding inline for direct-thread and unwinding callers.
//
//go:nosplit
func rtCoroDrive(c *coro, caller *g, mp *mState, t *tlsState) int32 {
	for {
		if c.done || c.gp == nil {
			c.caller = nil
			c.logicalRoot = nil
			return coroDone
		}
		rtCoroStepOnce(mp, t, c, caller)
		if c.done || c.switched || c.gp == nil {
			c.caller = nil
			c.logicalRoot = nil
			return coroDone
		}
		gp := c.gp
		canSuspCaller := rtCanSuspendOn(mp, caller) && !ehInUnwind()
		if gp.hasFlag(gFlagParked) {
			if canSuspCaller {
				rtAtomicStoreSeq32(&c.waitDone, 0)
				rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitStackless)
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
				rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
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
			rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitDirect)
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
				rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
				if rtMultiM == 0 {
					gp.parkState = gParkNone
				} else {
					rtAtomicStoreSeq32(&gp.parkState, gParkNone)
				}
				gp.clearFlag(gFlagParked)
				gp.waitReason = waitReasonZero
				continue
			}
			rtMainWaitFlag(&c.waitDone)
			rtWaitDirectWakeDone(&c.waitDone, rtDirectWakeDone)
			rtAtomicStoreRelaxed32(&c.coroWaitActive, coroWaitNone)
			continue
		}
		// Non-parked scheduler suspension (Gosched / preemptCheck yield).
		if canSuspCaller {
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
		rtCoroCheckLock(c, mp, cur)
		c.switched = true
		gopark(waitReasonCoroutine)
		frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
		rtPublishLeafFrame(frame, rtResumeCodePtr(leafCoroSwitchResume))
		return
	}

	if c.done {
		return
	}
	rtCoroCheckLock(c, mp, cur)
	if rtCoroDrive(c, cur, mp, t) == coroSuspended {
		pc := rtLoadPC(&rtCoroSwitchWaitResumePC)
		if pc == 0 {
			pc = rtResumeCodePtr(coroSwitchWaitResume)
			rtStorePC(&rtCoroSwitchWaitResumePC, pc)
		}
		wf := (*coroSwitchWaitFrame)(coroPoolAlloc(unsafe.Sizeof(coroSwitchWaitFrame{})))
		wf.c = c
		rtPublishLeafFrame(unsafe.Pointer(wf), pc)
	}
}
