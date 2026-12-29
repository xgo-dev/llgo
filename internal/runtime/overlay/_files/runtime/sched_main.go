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

//go:nosplit
func rtResolveCurrentG(t *tlsState, mp *mState) *g {
	gp := (*g)(t.curG)
	if gp == nil && mp != nil && mp.isMain && rtAtomicLoadRelaxed32(&rtSched.mainG.execKind) != gExecStackless {
		gp = &rtSched.mainG
	}
	return gp
}

// rtCanSuspendOn reports whether gp on mp can suspend as a stackless coroutine.
// Checking gp.role != gRoleNormal skips an atomic load for normal goroutines.
//
//go:nosplit
func rtCanSuspendOn(mp *mState, gp *g) bool {
	if gp == nil || mp == nil || !mp.activeLoop {
		return false
	}
	if gp.role != gRoleNormal && rtAtomicLoadRelaxed32(&gp.execKind) != gExecStackless {
		return false
	}
	return gp.lockedCount == 0
}

//go:nosplit
func rtCanSuspend() bool {
	t := rtCurTLS()
	mp := t.m
	if mp == nil || !mp.activeLoop {
		return false
	}
	return rtCanSuspendOn(mp, rtResolveCurrentG(t, mp))
}

//go:nosplit
func rtIsExtG(gp *g) bool { return gp != nil && gp.role == gRoleForeignExt }

//go:nosplit
func rtNeedsDirectMPark(mp *mState, gp *g) bool { return gp != nil && !rtCanSuspendOn(mp, gp) }

// rtBlockForeverDeadlock blocks the current goroutine forever (nil channel or
// empty select{}). Direct-parked goroutines (LockOSThread-pinned, foreign C
// callbacks, or stack-pinned mainG under multi-M) park via rtLockedMParkWaitFlag
// on rtNeverDone so they release P and update parked/runnable counters.
//
//go:nosplit
func rtBlockForeverDeadlock() {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 && rtNeedsDirectMPark(mp, gp) {
		rtLockedMParkWaitFlag(mp, gp, &rtNeverDone)
	}
	rtScheduleLoop()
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
//go:nowritebarrierrec
func rtFreeUnstartedWorkerM(mp *mState) {
	if mp == nil || mp.id <= 0 {
		return
	}
	if mp.registered {
		rtRecycleExitedWorkerM(mp)
		return
	}
	gcWorkerMLock.lock()
	mp.allNext = (*mState)(unsafe.Pointer(gcWorkerMFreeHead))
	gcWorkerMFreeHead = uintptr(unsafe.Pointer(mp))
	gcWorkerMLock.unlock()
}

//go:nosplit
func rtSpawnWorkerM() bool {
	entry := rtWorkerEntryPC
	if entry == nil {
		return false
	}
	mp := rtAllocWorkerM()
	if mp == nil {
		return false
	}
	if !osThreadStart(entry, unsafe.Pointer(mp)) {
		rtFreeUnstartedWorkerM(mp)
		return false
	}
	return true
}

//go:nosplit
func rtSpawnWorkerMIfAllowed(idle int32) {
	_ = rtSpawnWorkerMIfAllowedReport(idle)
}

//go:nosplit
//go:nowritebarrierrec
func rtSpawnWorkerMIfAllowedReport(idle int32) bool {
	if idle <= 0 {
		return false
	}
	np := rtNumProcs()
	detached := int32(rtAtomicLoadRelaxed32(&rtDetachedMs))
	locked := int32(rtAtomicLoadRelaxed32(&rtLockedMs))
	needWorker := int32(rtAtomicLoadRelaxed32(&rtNeedWorkerMs))
	// gMainM is thread #1 while active, so worker Ms are bounded by
	// (GOMAXPROCS-1) + detached + locked + needWorker.
	maxWorkers := (np - 1) + detached + locked + needWorker
	if maxWorkers <= 0 {
		return false
	}
	if maxWorkers > rtMaxM-1 {
		maxWorkers = rtMaxM - 1
	}
	activeWorkers := int32(rtAtomicLoadRelaxed32(&rtActiveWorkers))
	if activeWorkers >= maxWorkers {
		return false
	}
	if detached == 0 && locked == 0 && needWorker == 0 && rtAtomicLoadRelaxed32(&gcConcMarkingFlag) == 0 {
		globLen := int32(rtAtomicLoadRelaxed32(&rtSched.globLen))
		if globLen <= activeWorkers {
			numG := rtLiveGoroutines()
			if numG <= 1 && (globLen > 0 || rtAnyPNonEmpty() ||
				rtTimerCount() > 0 || rtPollWaiterCount() > 0) {
				numG = 2
			}
			if numG >= 1 && numG-1 < uint64(maxWorkers) {
				maxWorkers = int32(numG - 1)
			}
			if maxWorkers <= 0 || activeWorkers >= maxWorkers {
				return false
			}
		}
	}
	for {
		sp := int32(rtAtomicLoad32(&rtSpawningMs))
		curIdle := rtIdlePCount()
		if curIdle <= 0 {
			return true
		}
		if sp >= curIdle {
			return sp > 0
		}
		if rtAtomicCas32(&rtSpawningMs, uint32(sp), uint32(sp+1)) {
			break
		}
	}
	for {
		cur := int32(rtAtomicLoad32(&rtActiveWorkers))
		if cur >= maxWorkers {
			rtAtomicXadd32(&rtSpawningMs, -1)
			return false
		}
		if rtAtomicCas32(&rtActiveWorkers, uint32(cur), uint32(cur+1)) {
			if !rtSpawnWorkerM() {
				rtAtomicXadd32(&rtActiveWorkers, -1)
				rtAtomicXadd32(&rtSpawningMs, -1)
				return false
			}
			return true
		}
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
func rtLockedWorkerWake(gp *g, wakeSeq uint32) bool {
	for {
		v := rtAtomicLoadSeq32(&gp.lockedParked)
		st := v & gLockedParkStateMask
		if st == gLockedParkNone || st == gLockedParkWoken {
			return false
		}
		if rtLockedGenAtOrAfter(v>>gLockedParkGenShift, wakeSeq) {
			return false
		}
		tag := v &^ gLockedParkStateMask
		switch st {
		case gLockedParkEntering:
			if rtAtomicCas32(&gp.lockedParked, v, tag|gLockedParkWoken) {
				return true
			}
		case gLockedParkCommitting, gLockedParkLeaving:
			rtProcPause()
		case gLockedParkParked:
			if rtAtomicCas32(&gp.lockedParked, v, tag|gLockedParkLeaving) {
				rtLockedParkCountAdd(v, -1)
				rtAtomicStoreSeq32(&gp.lockedParked, tag|gLockedParkWoken)
				return true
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

// rtWakeMainLockedParkG wakes a direct-parked goroutine on gMainM from the
// all-idle notification path so it can recheck for genuine deadlock, without
// spuriously waking pinned main on unrelated timer/scheduler events.
//
//go:nosplit
func rtWakeMainLockedParkG() {
	if rtMultiM == 0 || gTLS.m == &gMainM {
		return
	}
	if gp := (*g)(rtAtomicLoadPtr(&rtMainLockedParkG)); gp != nil {
		rtAtomicXadd32(&gp.mParkFutex, 1)
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&gp.mParkFutex, 1)
	}
}

//go:nosplit
func rtNetpollBreak() {
	if rtSchedStatsOn {
		rtSchedStatIncNetpollBreak()
	}
	netpollBreak()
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
//go:nowritebarrier
func rtFinishMainG(gp *g) {
	if gp == nil || gp.role != gRoleMain || rtAtomicLoad32(&gp.execKind) != gExecStackless {
		return
	}
	if gp.lockedCount > 0 {
		if lmp := gp.m; lmp != nil {
			lmp.lockedThread = 0
		}
		gp.lockedCount = 0
	}
	isGoexit := gp.hasFlag(gFlagGoexitPending | gFlagGoexitForceKill)
	gp.status = gDead
	gp.parkState = gParkNone
	rtResetGInlineFields(gp)
	gp.clearFlag(gFlagGoexitPending | gFlagGoexitForceKill)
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

// rtMainWaitFlag waits until *done != 0 on a non-suspendable execution path,
// anchoring done on mp.mainWaitRoot across STW GC. Under multi-M, parks
// directly via rtLockedMParkWaitFlag (releasing P so workers make progress
// without pinning mainG underneath child C calls).
//
//go:nosplit
//go:nowritebarrier
func rtMainWaitFlag(done *uint32) {
	mp := rtCurrentM()
	gp := rtCurrentG()
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		rtLockedMParkWaitFlag(mp, gp, done)
		return
	}
	prev := mp.mainWaitRoot
	mp.mainWaitRoot = unsafe.Pointer(done)
	disp := rtPreemptEnsureDispatch(mp)
	for rtAtomicLoad32(done) == 0 {
		if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
			rtPreemptLeaveDispatch(mp, disp)
			mp.mainWaitRoot = prev
			rtLockedMParkWaitFlag(mp, gp, done)
			return
		}
		if !rtStepSingleM(mp, true, done) && rtAtomicLoad32(done) == 0 && rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
			rtPreemptLeaveDispatch(mp, disp)
			mp.mainWaitRoot = prev
			rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
			osExit(2)
		}
	}
	rtPreemptLeaveDispatch(mp, disp)
	mp.mainWaitRoot = prev
	rtEnsurePForGo(mp)
}

// rtRunMain launches main.main as the root stackless goroutine (&rtSched.mainG)
// and drives the unified M:N scheduler loop (rtWorkerLoop) on gMainM until
// main.main returns (or all remaining goroutines finish/deadlock after Goexit).
//
//go:nosplit
//go:nowritebarrier
func rtRunMain(mainFn unsafe.Pointer) {
	rtInitMainThread()
	t := &gTLS
	mp := t.m
	gp := &rtSched.mainG
	if gp.hasFlag(gFlagHasCachedSelect) && gp.fn != nil {
		if st := (*selectWaitState)(gp.fn); st.extraOSBytes != 0 {
			selectReleaseExtraOS(st, nil)
		}
	}
	gp.fn = mainFn
	gp.isFuncVal = false
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.gcFrame = nil
	gp.flags = 0
	gp.status = gRunnable
	rtAtomicStoreRelaxed32(&rtMainDone, 0)
	rtAtomicStoreRelaxed32(&rtMainExited, 0)
	rtAtomicStoreRelaxed32(&rtMainGoexited, 0)
	rtAtomicStore32(&gp.execKind, gExecStackless)

	prevActive := mp.activeLoop
	mp.activeLoop = true
	t.curG = nil

	rtStepG(gp)

	if rtAtomicLoadRelaxed32(&rtMainDone) == 0 {
		if !rtWorkerLoop(mp, &rtMainDone) && rtAtomicLoad32(&rtMainDone) == 0 {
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
	mp.activeLoop = prevActive
	rtAtomicStore32(&gp.execKind, gExecDirectThread)
	t.curG = unsafe.Pointer(gp)
	rtAtomicStoreSeq32(&rtMainExited, 1)
	if rtSchedStatsOn {
		rtSchedStatIncFutexWake()
	}
	osFutexWake(&rtMainExited, 0x7fffffff)
	rtEnsurePForGo(mp)
}

// rtScheduleLoop drives all runnable goroutines, timers, and netpoll waiters
// to completion using the unified scheduler loop.
//
//go:nosplit
func rtScheduleLoop() {
	_ = rtCurrentG()
	mp := rtCurrentM()
	prev := mp.activeLoop
	mp.activeLoop = true
	_ = rtWorkerLoop(mp, nil)
	mp.activeLoop = prev
	rtEnsurePForGo(mp)
}

//go:nosplit
func rtWakeAllWorkers() {
	if rtMultiM == 0 {
		return
	}
	woke := false
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		if w == 0 {
			break
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|w) {
			woke = true
			break
		}
	}
	rtAtomicXadd32(&rtWorkerWakeSeq, 1)
	if woke {
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&rtWorkerWakeSeq, 0x7fffffff)
	}
}

//go:nosplit
func rtExtTimerWaiterCount() uint32 { return uint32(rtAtomicLoad64(&rtExtWaiters)) }

//go:nosplit
func rtExtPollWaiterCount() uint32 { return uint32(rtAtomicLoad64(&rtExtWaiters) >> 32) }

// rtNetpollReleaseOwner clears rtNetpollOwner with Dekker ordering and hands
// netpoll/timer ownership off immediately when waiters remain.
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
	}
	if ext := rtAtomicLoadRelaxed64(&rtExtWaiters); ext != 0 {
		if uint32(ext>>32) > 0 || (uint32(ext) > 0 && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0) {
			rtWakeExtPoller()
		}
	}
}

// rtWakeExtPoller wakes an idle worker M, wakes parked gMainM (e.g. when mainG
// migrated onto a worker M under GOMAXPROCS=1), or spawns at most one helper
// worker M above the GOMAXPROCS P budget so parked foreign C threads waiting
// on timers or netpoll make progress even when all Ps are occupied.
//
//go:nosplit
func rtWakeExtPoller() {
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return
	}
	if rtAtomicLoadSeq64(&rtExtWaiters) == 0 {
		return
	}
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		rtNetpollBreak()
		return
	}
	var hadTok bool
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		if w <= tok {
			hadTok = tok > 0
			break
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|(tok+1)) {
			rtAtomicXadd32(&rtWorkerWakeSeq, 1)
			if rtSchedStatsOn {
				rtSchedStatIncFutexWake()
			}
			osFutexWake(&rtWorkerWakeSeq, 1)
			return
		}
	}
	if rtAtomicLoadSeq32(&rtMainParked) != 0 {
		rtWakeMainM()
		return
	}
	if hadTok {
		return
	}
	if rtAtomicLoad32(&rtSpawningMs) > 0 {
		return
	}
	np := rtNumProcs()
	maxWorkers := (np - 1) +
		int32(rtAtomicLoadRelaxed32(&rtDetachedMs)) +
		int32(rtAtomicLoadRelaxed32(&rtLockedMs)) +
		int32(rtAtomicLoadRelaxed32(&rtNeedWorkerMs)) +
		int32(rtAtomicLoadRelaxed32(&rtPWaiters)) + 1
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
	return uint32(rtAtomicLoadSeq64(&rtExtWaiters))
}

//go:nosplit
func rtReadExtPollState(owner, waiters *uint32) {
	if owner != nil {
		*owner = rtAtomicLoadSeq32(&rtNetpollOwner)
	}
	if waiters != nil {
		*waiters = uint32(rtAtomicLoadSeq64(&rtExtWaiters) >> 32)
	}
}
