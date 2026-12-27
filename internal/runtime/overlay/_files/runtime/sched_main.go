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
	rtNeverDone    uint32
)

// rtIsExtG reports whether gp is an external C thread's dedicated root g.
//
//go:nosplit
func rtIsExtG(gp *g) bool {
	return gp != nil && gp.isMain && rtAtomicLoad32(&gp.isMainCoro) == 0 && gp.m != nil && gp.m.id < 0
}

// rtNeedsDirectMPark reports whether gp must park synchronously on its own
// OS thread's gp.mParkFutex (LockOSThread-pinned goroutine or external C
// thread root g) rather than driving the M0 scheduler loop.
//
//go:nosplit
func rtNeedsDirectMPark(mp *mState, gp *g) bool {
	return gp != nil && (gp.lockedCount > 0 || (rtIsExtG(gp) && (mp == nil || mp.id < 0)))
}

// rtBlockForeverDeadlock blocks the current goroutine forever (nil channel or
// empty select{}). Direct-parked goroutines (LockOSThread-pinned or foreign
// C callbacks) park via rtLockedMParkWaitFlag on rtNeverDone so they release P,
// update parked/runnable counters, and notify main for genuine deadlock checks.
//
//go:nosplit
func rtBlockForeverDeadlock() {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if rtMultiM != 0 && rtNeedsDirectMPark(mp, gp) {
		rtLockedMParkWaitFlag(mp, gp, &rtNeverDone)
	}
	for rtScheduleStep(true) {
	}
	rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
	osExit(2)
}

//go:nosplit
func rtDelayUntil(deadline int64) int64 {
	if deadline <= 0 {
		return -1
	}
	now := osNanotime()
	if deadline <= now {
		return 0
	}
	return deadline - now
}

//go:nosplit
func rtFreeUnstartedWorkerM(mp *mState) {
	if mp == nil || mp.id <= 0 {
		return
	}
	gcWorkerMLock.lock()
	mp.allNext = (*mState)(unsafe.Pointer(gcWorkerMFreeHead))
	gcWorkerMFreeHead = uintptr(unsafe.Pointer(mp))
	gcWorkerMLock.unlock()
}

// rtOnSetGOMAXPROCS drains any idle Ps retired by a GOMAXPROCS shrink and
// wakes workers so active Ms holding retired Ps migrate cleanly.
//
//go:nosplit
func rtOnSetGOMAXPROCS(prev, n int) {
	if rtMultiM == 0 {
		return
	}
	drained := false
	if n < prev {
		hi := int32(prev)
		if hi > rtMaxP {
			hi = rtMaxP
		}
		for i := int32(n); i < hi; i++ {
			bit := uint64(1) << uint32(i)
			for {
				old := rtAtomicLoad64(&rtRunningPMask)
				if (old & bit) != 0 {
					// Active M currently owns rtAllP[i]; it will drain on next loop check.
					break
				}
				if rtAtomicCas64(&rtRunningPMask, old, old|bit) {
					pp := &rtAllP[i]
					if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
						rtAtomicStore32(&pp.directHandoffs, 0)
					}
					for {
						stranded := pRunqGet(pp)
						if stranded == nil {
							break
						}
						globRunqPush(stranded)
						drained = true
					}
					rtAtomicAnd64(&rtActivePMask, ^bit)
					rtAtomicAnd64(&rtRunningPMask, ^bit)
					break
				}
			}
		}
	}
	if drained || (n > prev && (rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty())) {
		rtWakeP()
	}
	rtWakeAllWorkers()
	if n == 1 {
		rtWakeMainM()
	}
}

const (
	gLockedParkNone       uint32 = 0
	gLockedParkEntering   uint32 = 1 // Worker/ext M checking done/seq before committing park state
	gLockedParkCommitting uint32 = 2 // Updating parked/runnable counter; concurrent waker pauses briefly
	gLockedParkParked     uint32 = 3 // Counted as parked in rtLockedWorkerMs or deducted from rtRunnableExtCallbacks
	gLockedParkWoken      uint32 = 4 // goreadyMode already ran for this wait; abort commit
	gLockedParkLeaving    uint32 = 5 // Restoring parked/runnable counter; concurrent waker/leaver pauses briefly
	gLockedParkStateMask  uint32 = 7 // Low 3 bits hold state
	gLockedParkExtBit     uint32 = 8 // Bit 3: 0=rtLockedWorkerMs (+delta), 1=rtRunnableExtCallbacks (-delta)
	gLockedParkGenShift          = 4 // Upper 28 bits hold wait seq generation
)

//go:nosplit
func rtLockedGenAtOrAfter(parkGen, wakeSeq uint32) bool {
	return int32((parkGen-wakeSeq)<<gLockedParkGenShift) >= 0
}

//go:nosplit
func rtLockedParkCountAdd(flags uint32, delta int32) {
	if (flags & gLockedParkExtBit) != 0 {
		rtAtomicXadd32(&rtRunnableExtCallbacks, -delta)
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
// rtLockedWorkerMs (+1), or deducts an active foreign C-to-Go callback
// (mp.id < 0) from rtRunnableExtCallbacks (-1), only when neither done nor
// mParkFutex changed and no concurrent goreadyMode transitioned gp.lockedParked
// to gLockedParkWoken. Returns true iff mp should proceed to osFutexWait.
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
// runnable external C-to-Go callback is active and could still wake main.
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
		rtAtomicLoad32(&rtRunnableExtCallbacks) != 0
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
	if gp == nil || rtAtomicLoad32(&gp.isMainCoro) == 0 {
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
	gp.status = gRunnable
	rtAtomicStoreRelaxed32(&rtMainDone, 0)
	rtAtomicStoreRelaxed32(&rtMainExited, 0)
	rtAtomicStoreRelaxed32(&rtMainGoexited, 0)
	rtAtomicStore32(&gp.isMainCoro, 1)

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
	rtAtomicStore32(&gp.isMainCoro, 0)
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

//go:nosplit
func rtWakeAllWorkers() {
	if rtMultiM == 0 {
		return
	}
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		if w == 0 {
			break
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|w) {
			break
		}
	}
	rtAtomicXadd32(&rtWorkerWakeSeq, 1)
	osFutexWake(&rtWorkerWakeSeq, 0x7fffffff)
}

// rtNetpollReleaseOwner clears rtNetpollOwner with Dekker ordering and hands
// netpoll ownership off immediately to an idle worker M when waiters remain.
//
//go:nosplit
func rtNetpollReleaseOwner(handoff bool) {
	rtAtomicStore32(&rtNetpollOwner, 0)
	if !handoff {
		return
	}
	rtAtomicFence()
	if rtPollWaiterCount() > 0 {
		rtWakeP()
		if rtAtomicLoadRelaxed32(&rtExtPollWaiters) > 0 {
			rtWakeExtPoller()
		}
	}
}

// rtWakeExtPoller wakes an idle worker M (or spawns at most one helper worker
// M above the GOMAXPROCS P budget) so parked foreign C threads waiting on
// timers or netpoll make progress even when all Ps are occupied.
//
//go:nosplit
func rtWakeExtPoller() {
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return
	}
	if rtAtomicLoadSeq32(&rtExtTimerWaiters) == 0 && rtAtomicLoadSeq32(&rtExtPollWaiters) == 0 {
		return
	}
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		netpollBreak()
		return
	}
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		if w <= tok {
			if tok > 0 {
				return
			}
			break
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|(tok+1)) {
			rtAtomicXadd32(&rtWorkerWakeSeq, 1)
			osFutexWake(&rtWorkerWakeSeq, 1)
			return
		}
	}
	if rtAtomicLoad32(&rtSpawningMs) > 0 {
		return
	}
	np := rtNumProcs()
	maxWorkers := (np - 1) +
		int32(rtAtomicLoadRelaxed32(&rtMainWaiting)) +
		int32(rtAtomicLoadRelaxed32(&rtDetachedMs)) +
		int32(rtAtomicLoadRelaxed32(&rtLockedMs)) +
		int32(rtAtomicLoadRelaxed32(&rtNeedWorkerMs)) + 1
	if maxWorkers > rtMaxM-1 {
		maxWorkers = rtMaxM - 1
	}
	if !rtAtomicCas32(&rtSpawningMs, 0, 1) {
		return
	}
	for {
		cur := int32(rtAtomicLoad32(&rtActiveWorkers))
		if cur >= maxWorkers {
			rtAtomicXadd32(&rtSpawningMs, -1)
			return
		}
		if rtAtomicCas32(&rtActiveWorkers, uint32(cur), uint32(cur+1)) {
			if !rtSpawnWorkerM() {
				rtAtomicXadd32(&rtActiveWorkers, -1)
				rtAtomicXadd32(&rtSpawningMs, -1)
			}
			return
		}
	}
}

//go:nosplit
func rtReadExtTimerWaiterCount() uint32 {
	return rtAtomicLoadSeq32(&rtExtTimerWaiters)
}

//go:nosplit
func rtReadExtPollState(owner, waiters *uint32) {
	if owner != nil {
		*owner = rtAtomicLoadSeq32(&rtNetpollOwner)
	}
	if waiters != nil {
		*waiters = rtAtomicLoadSeq32(&rtExtPollWaiters)
	}
}
