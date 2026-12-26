//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Coroutine entry driver for main.main: runs main.main as a stackless
// goroutine (rtSched.mainG) while C main drives the M:N scheduler on gMainM.
// Because mainG suspends cleanly off gMainM's OS stack unless pinned by
// runtime.LockOSThread, mainG <-> child ping-pong stays in L1 cache while
// blocking child C/syscalls on gMainM can never starve or trap mainG.

var (
	rtMainDone     uint32
	rtMainExited   uint32
	rtMainGoexited uint32
)

const (
	gLockedParkNone       uint32 = 0
	gLockedParkEntering   uint32 = 1 // Worker/ext M checking done/seq before committing parked count
	gLockedParkCommitting uint32 = 2 // Incrementing parked counter; concurrent waker pauses briefly
	gLockedParkParked     uint32 = 3 // Counted in rtLockedWorkerMs or rtParkedExtCallbacks
	gLockedParkWoken      uint32 = 4 // goreadyMode already ran for this wait; abort commit
	gLockedParkLeaving    uint32 = 5 // Decrementing parked counter; concurrent waker/leaver pauses briefly
	gLockedParkStateMask  uint32 = 7 // Low 3 bits hold state
	gLockedParkExtBit     uint32 = 8 // Bit 3: 0=rtLockedWorkerMs (mp.id>0), 1=rtParkedExtCallbacks (mp.id<0)
	gLockedParkGenShift          = 4 // Upper 28 bits hold wait seq generation
)

//go:nosplit
func rtLockedGenAtOrAfter(parkGen, wakeSeq uint32) bool {
	return int32((parkGen-wakeSeq)<<gLockedParkGenShift) >= 0
}

//go:nosplit
func rtLockedParkCountAdd(flags uint32, delta int32) {
	if (flags & gLockedParkExtBit) != 0 {
		rtAtomicXadd32(&rtParkedExtCallbacks, delta)
		return
	}
	rtAtomicXadd32(&rtLockedWorkerMs, delta)
}

// rtLockedParkBegin reserves mp's replacement-worker spawn budget in
// rtLockedMs (for Go-managed Ms with mp.id >= 0) and, when mp is gMainM,
// registers gp in rtMainLockedParkG (owned exclusively by gMainM so a delayed
// waker can never clear a subsequent registration).
//
//go:nosplit
func rtLockedParkBegin(mp *mState, gp *g) (counted bool, prevMainParkG unsafe.Pointer) {
	if mp == nil || mp.id < 0 {
		return false, nil
	}
	if mp.isMain {
		prevMainParkG = rtAtomicLoadPtr(&rtMainLockedParkG)
		rtAtomicStorePtr(&rtMainLockedParkG, unsafe.Pointer(gp))
	}
	rtAtomicXadd32(&rtLockedMs, 1)
	return true, prevMainParkG
}

//go:nosplit
func rtLockedParkEnd(mp *mState, counted bool, prevMainParkG unsafe.Pointer) {
	if mp != nil && mp.isMain {
		rtAtomicStorePtr(&rtMainLockedParkG, prevMainParkG)
	}
	if counted {
		rtAtomicXadd32(&rtLockedMs, -1)
	}
}

// rtLockedWorkerTryCommit counts a runtime-spawned worker M (mp.id > 0) in
// rtLockedWorkerMs, or an active foreign C-to-Go callback (mp.id < 0) in
// rtParkedExtCallbacks, only when neither done nor mParkFutex changed and no
// concurrent goreadyMode transitioned gp.lockedParked to gLockedParkWoken.
// Returns true iff mp should proceed to osFutexWait.
//
//go:nosplit
func rtLockedWorkerTryCommit(mp *mState, gp *g, done *uint32, seq uint32) bool {
	var extBit uint32
	if mp != nil && mp.id < 0 && mp.extNode != nil && (*gcExtThreadNode)(mp.extNode).cbActive {
		extBit = gLockedParkExtBit
	} else if mp == nil || mp.id <= 0 {
		rtAtomicFence()
		return (done == nil || rtAtomicLoadSeq32(done) == 0) &&
			rtAtomicLoadSeq32(&gp.mParkFutex) == seq
	}
	tag := (seq << gLockedParkGenShift) | extBit
	rtAtomicStoreSeq32(&gp.lockedParked, tag|gLockedParkEntering)
	rtAtomicFence()
	if (done != nil && rtAtomicLoadSeq32(done) != 0) || rtAtomicLoadSeq32(&gp.mParkFutex) != seq {
		rtLockedWorkerLeave(gp)
		return false
	}
	if !rtAtomicCas32(&gp.lockedParked, tag|gLockedParkEntering, tag|gLockedParkCommitting) {
		rtLockedWorkerLeave(gp)
		return false
	}
	rtLockedParkCountAdd(extBit, 1)
	rtAtomicStoreSeq32(&gp.lockedParked, tag|gLockedParkParked)
	rtAtomicFence()
	if (done != nil && rtAtomicLoadSeq32(done) != 0) || rtAtomicLoadSeq32(&gp.mParkFutex) != seq {
		rtLockedWorkerLeave(gp)
		return false
	}
	return true
}

// rtLockedWorkerLeave clears gp.lockedParked after osFutexWait returns and
// finishes decrementing its parked counter BEFORE publishing gLockedParkNone so
// a concurrent goreadyMode never observes None with a stale parked count.
//
//go:nosplit
func rtLockedWorkerLeave(gp *g) {
	for {
		v := rtAtomicLoadSeq32(&gp.lockedParked)
		st := v & gLockedParkStateMask
		tag := v &^ gLockedParkStateMask
		switch st {
		case gLockedParkNone:
			return
		case gLockedParkParked:
			if rtAtomicCas32(&gp.lockedParked, v, tag|gLockedParkLeaving) {
				rtLockedParkCountAdd(v, -1)
				rtAtomicStoreSeq32(&gp.lockedParked, gLockedParkNone)
				return
			}
		case gLockedParkLeaving:
			rtProcPause()
		case gLockedParkWoken, gLockedParkEntering:
			if rtAtomicCas32(&gp.lockedParked, v, gLockedParkNone) {
				return
			}
		default:
			return
		}
	}
}

// rtLockedWorkerWake runs from goreadyMode AFTER incrementing gp.mParkFutex to
// wakeSeq and issuing a full Dekker fence. Ignores any newer wait generation
// (parkGen >= wakeSeq) so a delayed wake from wait #1 can never strip wait #2
// from its parked counter.
//
//go:nosplit
func rtLockedWorkerWake(gp *g, wakeSeq uint32) {
	for {
		v := rtAtomicLoadSeq32(&gp.lockedParked)
		st := v & gLockedParkStateMask
		if st == gLockedParkNone || st == gLockedParkWoken {
			return
		}
		if rtLockedGenAtOrAfter(v>>gLockedParkGenShift, wakeSeq) {
			return
		}
		tag := v &^ gLockedParkStateMask
		switch st {
		case gLockedParkEntering:
			if rtAtomicCas32(&gp.lockedParked, v, tag|gLockedParkWoken) {
				return
			}
		case gLockedParkCommitting, gLockedParkLeaving:
			rtProcPause()
		case gLockedParkParked:
			if rtAtomicCas32(&gp.lockedParked, v, tag|gLockedParkLeaving) {
				rtLockedParkCountAdd(v, -1)
				rtAtomicStoreSeq32(&gp.lockedParked, tag|gLockedParkWoken)
				return
			}
		}
	}
}

//go:nosplit
func rtIdleWorkerCount() uint32 {
	return uint32(rtAtomicLoad64(&rtWorkerPark) >> 32)
}

//go:nosplit
func rtTotalParkedWorkers() uint32 {
	return rtIdleWorkerCount() + rtAtomicLoad32(&rtLockedWorkerMs)
}

//go:nosplit
func rtWorkerParkEnter() {
	rtAtomicXadd64(&rtWorkerPark, 1<<32)
}

//go:nosplit
func rtWorkerParkExit() {
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		newW := w - 1
		newTok := tok
		if newTok > 0 {
			newTok--
		}
		if newTok > newW {
			newTok = newW
		}
		if rtAtomicCas64(&rtWorkerPark, st, (newW<<32)|newTok) {
			return
		}
	}
}

// rtHasActiveNonMainWork reports whether any worker M, P owner, pending
// spawn/waiter, syscall-detached M, worker netpoll poller (owner==1), or
// unparked external C-to-Go callback is active and could still wake main.
//
//go:nosplit
func rtHasActiveNonMainWork() bool {
	return rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers) ||
		rtAtomicLoad64(&rtRunningPMask) != 0 ||
		rtAtomicLoad32(&rtSpawningMs) != 0 ||
		rtAtomicLoad32(&rtDetachedMs) != 0 ||
		rtAtomicLoad32(&rtPWaiters) != 0 ||
		rtAtomicLoad32(&rtNeedWorkerMs) != 0 ||
		rtAtomicLoad32(&rtNetpollOwner) == 1 ||
		rtAtomicLoad32(&rtParkedExtCallbacks) < rtAtomicLoad32(&rtActiveExtCallbacks)
}

//go:nosplit
func rtNotifyMainIfAllIdle() {
	if !rtHasActiveNonMainWork() &&
		rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
		rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
		rtWakeMainM()
		rtWakeMainLockedParkG()
	}
}

//go:nosplit
func rtMaxSpinningMs(np int32) uint32 {
	if np <= 1 {
		return 0
	}
	if np == 2 {
		return 1
	}
	return 2
}

// rtFinishMainG finalizes rtSched.mainG on normal return or runtime.Goexit().
//
//go:nosplit
func rtFinishMainG(gp *g) {
	if gp == nil || !gp.isMainCoro {
		return
	}
	if gp.lockedCount > 0 {
		if mp := gp.lockedM; mp != nil {
			mp.lockedThread = 0
		}
		gp.lockedCount = 0
		gp.lockedM = nil
	}
	isGoexit := gp.goexitPending || gp.goexitForceKill
	gp.status = gDead
	gp.parkState = gParkNone
	rtResetGInlineFields(gp)
	if isGoexit {
		rtDecNumG()
		rtAtomicStoreSeq32(&rtMainGoexited, 1)
		rtWakeMainM()
		return
	}
	rtAtomicStoreSeq32(&rtMainDone, 1)
	mp := rtCurrentM()
	if mp != nil && !mp.isMain {
		rtWakeMainM()
		// Release P and wait via bounded futex on rtMainExited so gMainM can
		// return cleanly from C main (atexit/ASan) without pegging a core or
		// stalling STW. If gMainM is blocked in a detached child's C/syscall,
		// exit directly once the 5ms deadline elapses.
		rtReleasePIdle(mp)
		deadline := osNanotime() + 5_000_000
		for rtAtomicLoadSeq32(&rtMainExited) == 0 {
			rem := deadline - osNanotime()
			if rem <= 0 {
				osExit(0)
			}
			savedInStep := rtPreemptPauseDispatch(mp)
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
			rtAtomicFence()
			if rtAtomicLoadSeq32(&rtMainExited) == 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
				osFutexWait(&rtMainExited, 0, rem)
			}
			rtExitIdleM(mp)
			rtPreemptResumeDispatch(mp, savedInStep)
		}
	}
}

// rtRunMain launches main.main as the root stackless goroutine (&rtSched.mainG)
// and drives the M:N scheduler on gMainM until main.main returns (or all
// remaining goroutines finish/deadlock after main called runtime.Goexit).
//
//go:nosplit
func rtRunMain(mainFn unsafe.Pointer) {
	rtInitMainThread()
	t := &gTLS
	mp := t.m
	gp := &rtSched.mainG
	gp.fn = mainFn
	gp.arg = nil
	gp.hasArg = false
	gp.isFuncVal = false
	gp.started = false
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.gcFrame = nil
	gp.goexitPending = false
	gp.goexitForceKill = false
	gp.isMainCoro = true
	gp.status = gRunnable
	rtAtomicStoreRelaxed32(&rtMainDone, 0)
	rtAtomicStoreRelaxed32(&rtMainExited, 0)
	rtAtomicStoreRelaxed32(&rtMainGoexited, 0)

	prevActive := mp.activeLoop
	mp.activeLoop = true
	dispTracked := rtPreemptEnterDispatch(mp)
	t.curG = nil

	rtStepG(gp)

	for rtAtomicLoadRelaxed32(&rtMainDone) == 0 {
		if pp := (*pState)(mp.p); pp != nil &&
			(rtMultiM == 0 || (pp.id < rtNumProcs() && rtAtomicLoadRelaxed32(&rtPYieldTickets) == 0)) {
			if nextG := rtFindRunnableFast(mp); nextG != nil {
				mp.schedPollTicks++
				if (mp.schedPollTicks & 63) == 0 {
					if rtTimerCount() > 0 {
						rtTimersPoll(osNanotime())
					}
					if rtPollWaiterCount() > 0 && (rtMultiM == 0 || rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0) {
						netpollPoll(0)
					}
				}
				if rtStepOrDeferMain(mp, nextG) {
					continue
				}
			}
		}
		if !rtScheduleStepWait(true, &rtMainDone, true) && rtAtomicLoad32(&rtMainDone) == 0 {
			if rtAtomicLoad32(&rtMainGoexited) != 0 {
				rtFatalWrite("fatal error: no goroutines (main called runtime.Goexit) - deadlock!\n")
				osExit(2)
			}
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}

	// Synchronize with rtFinishMainG on a worker M before clearing mainG state.
	_ = rtAtomicLoad32(&rtMainDone)
	rtPreemptLeaveDispatch(mp, dispTracked)
	mp.activeLoop = prevActive
	gp.isMainCoro = false
	t.curG = unsafe.Pointer(gp)
	rtAtomicStoreSeq32(&rtMainExited, 1)
	osFutexWake(&rtMainExited, 0x7fffffff)
	rtEnsurePForGo(mp)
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
		(rtMultiM != 0 && (rtHasMultipleGoroutines() || rtTotalParkedWorkers() < rtAtomicLoad32(&rtActiveWorkers))) {
		if !rtScheduleStep(true) {
			break
		}
	}
	rtPreemptLeaveDispatch(mp, dispTracked)
	mp.activeLoop = prev
	rtEnsurePForGo(mp)
}
