//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Multi-core M:N scheduler: decoupled G/M/P worker lifecycle, dynamic extra-M
// spawning, bounded adaptive spinning, and zero-lost-wakeup parking.

const (
	rtMaxP              = 64
	rtMaxM              = 512
	rtLocalQSize        = 256
	rtLocalQMask        = rtLocalQSize - 1
	rtWatchdogTimeoutNs = 1_000_000
)

type pState struct {
	id             int32
	_pad0          [124]byte
	runqHead       uint32
	_padHead       [124]byte
	runqTail       uint32
	runnextStreak  int32
	schedTick      uint32
	directHandoffs uint32
	runnextGen     uint32
	_padAlign      uint32
	runnext        unsafe.Pointer
	m              unsafe.Pointer // *mState (atomic owner while running)
	_padTail       [88]byte
	runq           [rtLocalQSize]*g
	coroDelta      uint64 // Owner-written two's-complement live goroutine delta (isolated 128B line)
	coroCreated    uint64 // Owner-written created goroutine counter
	poolPinned     uint32
	_pad1          [108]byte
	timers         pTimers // Isolated 128B cache line for per-P 4-ary timer heap
}

var (
	rtAllP                 [rtMaxP]pState
	rtAllM                 unsafe.Pointer // Lock-free append-only *mState list head
	rtMainInited           uint32
	rtSingleMainM          uint32 // 1 while single-M fast path is active (no sysmon, workers, or foreign Ms)
	rtNumCPUVal            uint32 // Cached host CPU count populated once at runtime init
	rtMaxProcsVal          uint32
	rtHighWaterP           uint32         = 1 // Monotonic high-water count of Ps ever acquired
	rtProcsShrinking       uint32             // Non-zero while GOMAXPROCS shrink drains active sync.Pool pins
	rtActiveWorkers        uint32             // Total spawned worker Ms (excluding gMainM and sysmon)
	rtSpawningMs           uint32             // In-flight worker spawns not yet entered rtWorkerLoop
	rtDetachedMs           uint32             // Ms detached from P during blocking syscalls/C-calls
	rtLockedMs             uint32             // Go-managed Ms (id >= 0) parked synchronously for LockOSThread
	rtLockedWorkerMs       uint32             // Runtime-spawned worker Ms (id > 0) parked synchronously for LockOSThread
	rtRunnableExtCallbacks uint32             // Foreign C threads (mp.id < 0) in a C-to-Go callback and not parked on a Go wait
	rtMainLockedParkG      unsafe.Pointer     // *g currently parked synchronously on gMainM (for all-idle deadlock wakeups)
	rtExtTimerWaiters      uint32             // Foreign C threads (mp.id < 0) parked in rtLockedMParkWaitFlag
	rtExtPollWaiters       uint32             // Foreign C threads (mp.id < 0) parked in rtLockedMParkPoll
	rtNeedWorkerMs         uint32             // Child goroutines migrating off gMainM for LockOSThread
	rtRunningPMask         uint64             // Authoritative atomic bitmask of currently owned Ps
	rtActivePMask          uint64             // Bitmask of running Ps and idle Ps with local runnable work
	rtPWaiters             uint32             // Syscall/main Ms waiting to reacquire a P
	rtPYieldTickets        uint32             // Yield tickets bounding yields to <= 1 P-holding M per waiter
	rtPIdleSeq             uint32             // Futex incremented when a P is released while rtPWaiters > 0
	rtPWaitersSeq          uint32             // Futex incremented when a P waiter acquires a P
	rtMainParked           uint32             // 1 while gMainM is parked on gMainM.parkFutex
	rtMainWaiting          uint32             // >0 while gMainM is waiting in rtMainWaitFlag under rtMultiM
	rtWorkerPark           uint64             // Packed (waiters << 32) | tokens, invariant: tokens <= waiters
	rtWorkerWakeSeq        uint32             // Futex word incremented strictly when issuing a wake token
	rtSpinningMs           uint32
	rtWatchdogArmed        uint32 // 1 while one parked worker sleeps with bounded watchdog timeout
	rtNetpollOwner         uint32 // 0=none, 1=worker M, 2=main M0
	rtWorkerEntryPC        unsafe.Pointer
	rtSysmonEntryPC        unsafe.Pointer
)

//go:nosplit
func rtRegisterM(mp *mState) {
	for {
		head := rtAtomicLoadPtr(&rtAllM)
		mp.allNext = (*mState)(head)
		if rtAtomicCasPtr(&rtAllM, head, unsafe.Pointer(mp)) {
			return
		}
	}
}

//go:noinline
//go:nosplit
func rtInitMainThread() {
	if gTLS.m != nil {
		return
	}
	gMainM.id = 0
	gMainM.isMain = true
	gMainM.cState = mCStateGo
	gMainM.tls = &gTLS
	gMainM.p = unsafe.Pointer(&rtAllP[0])
	gMainM.oldP = unsafe.Pointer(&rtAllP[0])
	gMainM.randState = 0x9e3779b97f4a7c15
	rtAllP[0].m = unsafe.Pointer(&gMainM)
	gTLS.m = &gMainM

	if rtAtomicCas32(&rtMainInited, 0, 1) {
		for i := int32(0); i < rtMaxP; i++ {
			rtAllP[i].id = i
			rtAllP[i].timers.id = i
		}
		rtAtomicStore64(&rtRunningPMask, 1)
		rtAtomicStore64(&rtActivePMask, 1)
		rtRegisterM(&gMainM)
		rtInitCursorTrampolines()

		gMainM.scratchWorkerFn = rtWorkerEntry
		fv := *(*unsafe.Pointer)(unsafe.Pointer(&gMainM.scratchWorkerFn))
		gMainM.scratchWorkerFn = nil
		if fv != nil {
			rtWorkerEntryPC = *(*unsafe.Pointer)(fv)
		}
		gMainM.scratchWorkerFn = rtSysmonEntry
		fv = *(*unsafe.Pointer)(unsafe.Pointer(&gMainM.scratchWorkerFn))
		gMainM.scratchWorkerFn = nil
		if fv != nil {
			rtSysmonEntryPC = *(*unsafe.Pointer)(fv)
		}

		rtSched.mainInited = true
		rtSched.nextGoid = 2
		rtSched.mainG.goid = 1
		rtSched.mainG.status = gRunning
		rtSched.mainG.isMain = true
		rtSched.mainG.m = &gMainM
		ncpu := max(osNumCPU(), 1)
		rtAtomicStore32(&rtNumCPUVal, uint32(ncpu))
		if rtAtomicLoad32(&rtMaxProcsVal) == 0 {
			rtAtomicStore32(&rtMaxProcsVal, uint32(min(ncpu, rtMaxP)))
		}
		if rtMultiM == 0 {
			rtAtomicStoreSeq32(&rtSingleMainM, 1)
		}
	}
	gTLS.curG = unsafe.Pointer(&rtSched.mainG)
}

// rtEnableMultiM enables multi-M scheduling when GOMAXPROCS > 1. Under
// GOMAXPROCS == 1, pure-Go programs remain on the single-M fast path
// (rtMultiM == 0, rtSingleMainM == 1) until a blocking syscall with another
// live goroutine, LockOSThread, external C callback, or GOMAXPROCS(>1) calls
// rtEnableMultiMForce.
//
//go:nosplit
func rtEnableMultiM() {
	if rtAtomicLoadRelaxed32(&rtMaxProcsVal) <= 1 {
		return
	}
	rtEnableMultiMForce()
}

// rtEnableMultiMForce transitions rtMultiM from 0 to 1 atomically with
// single-M GC on any thread-capable OS (including GOMAXPROCS=1 so blocking
// syscalls or LockOSThread can hand off P to a replacement M) and starts
// sysmon lazily.
//
//go:nosplit
func rtEnableMultiMForce() {
	if !osSupportsThreads() {
		return
	}
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		if rtAtomicLoadRelaxed32(&rtSysmonStarted) == 0 {
			rtSysmonEnsureStarted()
		}
		return
	}
	for {
		if rtAtomicLoadSeq32(&rtMultiM) != 0 {
			rtSysmonEnsureStarted()
			return
		}
		if rtAtomicCas32(&gcInProgress, 0, 2) {
			break
		}
		rtProcPause()
	}
	rtAtomicStoreSeq32(&rtSingleMainM, 0)
	rtAtomicStoreSeq32(&rtMultiM, 1)
	rtAtomicFence()
	rtAtomicStoreSeq32(&gcInProgress, 0)
	rtSysmonEnsureStarted()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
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
	if idle <= 0 {
		return
	}
	np := rtNumProcs()
	mainWait := int32(rtAtomicLoadRelaxed32(&rtMainWaiting))
	detached := int32(rtAtomicLoadRelaxed32(&rtDetachedMs))
	locked := int32(rtAtomicLoadRelaxed32(&rtLockedMs))
	needWorker := int32(rtAtomicLoadRelaxed32(&rtNeedWorkerMs))
	// gMainM is thread #1 while active, so worker Ms are bounded by
	// (GOMAXPROCS-1) + mainWait + detached + locked + needWorker.
	maxWorkers := (np - 1) + mainWait + detached + locked + needWorker
	if maxWorkers <= 0 {
		return
	}
	if maxWorkers > rtMaxM-1 {
		maxWorkers = rtMaxM - 1
	}
	activeWorkers := int32(rtAtomicLoadRelaxed32(&rtActiveWorkers))
	if activeWorkers >= maxWorkers {
		return
	}
	if detached == 0 && locked == 0 && needWorker == 0 {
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
				return
			}
		}
	}
	for {
		sp := int32(rtAtomicLoad32(&rtSpawningMs))
		curIdle := rtIdlePCount()
		if curIdle <= 0 || sp >= curIdle {
			return
		}
		if rtAtomicCas32(&rtSpawningMs, uint32(sp), uint32(sp+1)) {
			break
		}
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
func rtWakeP() {
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return
	}
	// Full Dekker StoreLoad barrier against consumer's rtReleasePIdle /
	// rtStopSpinning + runqueue recheck: must execute BEFORE reading
	// rtRunningPMask or rtSpinningMs so a prior Release store to
	// pp.runqTail cannot reorder past these early-exit loads on ARM64 or
	// x86-64 TSO.
	rtAtomicFence()
	np := rtNumProcs()
	valid := rtValidPMask(np)
	running := rtAtomicLoad64(&rtRunningPMask) & valid
	if running == valid {
		return
	}
	if rtAtomicLoad32(&rtSpinningMs) > 0 {
		return
	}
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	mainWait := rtAtomicLoadRelaxed32(&rtMainWaiting)
	if np == 1 && rtAtomicLoadRelaxed32(&rtActiveWorkers) == 0 &&
		rtAtomicLoadSeq32(&rtMainParked) != 0 && mainWait == 0 &&
		rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 {
		rtWakeMainM()
		return
	}
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		if tok > 0 && rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
			return
		}
		if w <= tok {
			break
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|(tok+1)) {
			rtAtomicXadd32(&rtWorkerWakeSeq, 1)
			osFutexWake(&rtWorkerWakeSeq, 1)
			return
		}
	}
	rtSpawnWorkerMIfAllowed(np - rtPopcount64(running))
	if mainWait == 0 && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 {
		if (rtAtomicLoadRelaxed32(&rtMainParked) != 0 && rtAtomicCas32(&rtMainParked, 1, 0)) ||
			rtAtomicLoad32(&rtNetpollOwner) == 2 {
			rtWakeMainM()
		}
	}
	if rtAtomicLoad32(&rtNetpollOwner) == 1 {
		netpollBreak()
	}
}

//go:nosplit
func rtWakeMainM() {
	if rtMultiM == 0 || gTLS.m == &gMainM {
		return
	}
	rtAtomicXadd32(&gMainM.parkFutex, 1)
	rtAtomicFence()
	st := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&gMainM.cState))))
	if st == mCStateIdle || st == mCStateDetachedSTW {
		osFutexWake(&gMainM.parkFutex, 1)
	}
	if rtAtomicLoad32(&rtNetpollOwner) == 2 {
		netpollBreak()
	}
}

// rtWakeMainLockedParkG wakes a LockOSThread-pinned goroutine parked on gMainM
// from the all-idle notification path so it can recheck for genuine deadlock,
// without spuriously waking pinned main on unrelated timer/scheduler events.
//
//go:nosplit
func rtWakeMainLockedParkG() {
	if rtMultiM == 0 || gTLS.m == &gMainM {
		return
	}
	if gp := (*g)(rtAtomicLoadPtr(&rtMainLockedParkG)); gp != nil {
		rtAtomicXadd32(&gp.mParkFutex, 1)
		osFutexWake(&gp.mParkFutex, 1)
	}
}

// rtExitIdleM transitions mp from an idle/detached state back to mCStateGo
// using RCsc Dekker ordering against gcSTWRequested so mp can never run Go
// code while STW is scanning roots, and defensively handles sysmon-retaken
// states so it can never livelock.
//
//go:nosplit
func rtExitIdleM(mp *mState) {
	for {
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st == mCStateGo {
			gcSTWCheck()
			return
		}
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			switch st {
			case mCStateIdle, mCStateDetachedSTW:
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(st), uint32(mCStateGo)) {
					if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
						return
					}
					gcSTWPark()
					return
				}
				continue
			case mCStateDetachedSysmon, mCStateDetachedBoth:
				for rtAtomicLoadSeq32(&mp.retakePending) != 0 {
					rtProcPause()
				}
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(st), uint32(mCStateGo)) {
					if rtAtomicXchg32(&mp.inSyscallDetached, 0) != 0 {
						rtAtomicXadd32(&rtDetachedMs, -1)
					}
					if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
						return
					}
					gcSTWPark()
					return
				}
				continue
			}
		}
		seq := rtAtomicLoad32(&gcSTWSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			gcSTWWait(seq)
		} else {
			rtProcPause()
		}
	}
}

// rtWorkerEntry is the OS thread start routine for dynamic worker Ms.
//
//go:noinline
//go:nosplit
func rtWorkerEntry(arg unsafe.Pointer) unsafe.Pointer {
	mp := (*mState)(arg)
	gTLS.m = mp
	gTLS.curG = nil
	gTLS.gcFrame = nil
	gTLS.suspFrame = nil
	gTLS.closureCtx = nil
	mp.randState = uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15)
	if mp.randState == 0 {
		mp.randState = uint64(mp.id+1) * 0x2545f4914f6cdd1d
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	rtRegisterM(mp)
	rtExitIdleM(mp)
	mp.tls = &gTLS
	rtAtomicXadd32(&rtSpawningMs, -1)
	rtWorkerLoop(mp)
	return nil
}

//go:nosplit
func rtFindRunnableWorker(mp *mState, pollSys, stealRunNext bool) *g {
	pp := (*pState)(mp.p)
	if pp == nil {
		return nil
	}
	pp.schedTick++
	if (pp.schedTick & 63) == 0 {
		if rtTimerCount() > 0 {
			rtTimersPoll(osNanotime())
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
		}
	}
	if (pp.schedTick % 61) == 0 {
		if gp := globRunqPop(pp, 1); gp != nil {
			return gp
		}
	}
	if gp := pRunqGet(pp); gp != nil {
		return gp
	}
	if gp := globRunqPop(pp, rtLocalQSize/2); gp != nil {
		return gp
	}
	if pollSys {
		if rtTimerCount() > 0 {
			rtTimersPoll(osNanotime())
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
		}
		if gp := pRunqGet(pp); gp != nil {
			return gp
		}
	}
	if gp := rtStealWork(mp, stealRunNext); gp != nil {
		return gp
	}
	return globRunqPop(pp, rtLocalQSize/2)
}

//go:nosplit
func rtStopSpinning(mp *mState, foundWork bool) {
	if !mp.spinning {
		return
	}
	mp.spinning = false
	if rtAtomicXadd32(&rtSpinningMs, -1) == 0 && foundWork {
		rtWakeP()
	}
}

//go:nosplit
func rtWorkerLoop(mp *mState) {
	dispTracked := rtPreemptEnterDispatch(mp)
	rechecked := false
	wokenFromPark := false
	cachesFlushed := false
	for {
		gcSTWCheck()

		curP := (*pState)(mp.p)
		if curP != nil && curP.id >= rtNumProcs() {
			rtReleasePIdle(mp)
			if !cachesFlushed {
				gcFlushAndReleaseMCache(mp)
				rtFlushMCFrameCache(mp)
				cachesFlushed = true
			}
			curP = nil
		}

		if curP != nil && rtTryYieldPForWaiter(mp) {
			curP = nil
			continue
		}

		if curP == nil {
			curP = rtAcquireIdleP((*pState)(mp.oldP))
			if curP != nil {
				rtAttachP(mp, curP)
			}
		}

		if curP != nil {
			gp := rtFindRunnableWorker(mp, true, false)
			if gp != nil {
				rechecked = false
				cachesFlushed = false
				rtStopSpinning(mp, true)
				if wokenFromPark {
					wokenFromPark = false
					if !pRunqEmpty(curP) || rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyIdlePHasWork() {
						rtWakeP()
					}
				} else if !pRunqEmpty(curP) {
					rtWakeP()
				}
				if !dispTracked {
					dispTracked = rtPreemptEnterDispatch(mp)
				}
				rtStepG(gp)
				continue
			}

			if !mp.spinning {
				maxSpin := rtMaxSpinningMs(rtNumProcs())
				for {
					s := rtAtomicLoadRelaxed32(&rtSpinningMs)
					if s >= maxSpin {
						break
					}
					if rtAtomicCas32(&rtSpinningMs, s, s+1) {
						mp.spinning = true
						break
					}
				}
			}
			if mp.spinning {
				var seenP int32 = -1
				var seenG unsafe.Pointer
				var seenGen uint32
				for spin := 0; spin < 48; spin++ {
					gcSTWCheck()
					if rtAtomicLoadRelaxed32(&rtPYieldTickets) > 0 || curP.id >= rtNumProcs() {
						break
					}
					if gp = pRunqGet(curP); gp != nil {
						cachesFlushed = false
						rtStopSpinning(mp, true)
						rtStepG(gp)
						break
					}
					if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
						if gp = globRunqPop(curP, rtLocalQSize/2); gp != nil {
							cachesFlushed = false
							rtStopSpinning(mp, true)
							rtStepG(gp)
							break
						}
					}
					if (spin & 15) == 15 {
						if rtTimerCount() > 0 {
							rtTimersPoll(osNanotime())
							if gp = pRunqGet(curP); gp != nil {
								cachesFlushed = false
								rtStopSpinning(mp, true)
								rtStepG(gp)
								break
							}
						}
						if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
							netpollPoll(0)
							if gp = pRunqGet(curP); gp != nil {
								cachesFlushed = false
								rtStopSpinning(mp, true)
								rtStepG(gp)
								break
							}
						}
						if gp = rtStealWorkHysteresis(mp, spin == 47, &seenP, &seenG, &seenGen); gp != nil {
							cachesFlushed = false
							rtStopSpinning(mp, true)
							rtStepG(gp)
							break
						}
					}
					rtProcPause()
				}
				if gp != nil {
					rechecked = false
					wokenFromPark = false
					continue
				}
				rtStopSpinning(mp, false)
				if rtAtomicLoadRelaxed32(&rtPYieldTickets) > 0 || curP.id >= rtNumProcs() {
					continue
				}
			}

			wokenFromPark = false
			rtReleasePIdle(mp)
			curP = nil
			rtAtomicFence()
			if rtHasIdleP() && (rtAtomicLoad32(&rtSched.globLen) > 0 ||
				rtAnyIdlePHasWork() ||
				(!rechecked && rtAtomicLoad32(&rtSpinningMs) == 0 && rtAnyStealableWork())) {
				if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
					rechecked = true
					rtAttachP(mp, gotP)
					continue
				}
			}
		} else if !cachesFlushed {
			// Excess worker without a P: flush local caches once so idle extra
			// Ms hold zero Go heap spans or cframes without repeating work on
			// spurious wakes.
			gcFlushAndReleaseMCache(mp)
			rtFlushMCFrameCache(mp)
			cachesFlushed = true
		}

		rechecked = false

		hasPollers := rtPollWaiterCount() > 0
		if hasPollers && rtAtomicCas32(&rtNetpollOwner, 0, 1) {
			rtPreemptLeaveDispatch(mp, dispTracked)
			dispTracked = false
			rtAtomicFence()
			delayNs := rtDelayUntil(rtNextTimerDeadlineNs())
			if delayNs == 0 {
				delayNs = rtNetpollZeroOwned
			}
			hasIdleP := rtHasIdleP()
			if rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
				(!hasIdleP || (rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty())) {
				netpollPoll(delayNs)
			}
			rtNetpollReleaseOwner(mp.p != nil || rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty())
			gcSTWCheck()
			if rtTimerCount() > 0 {
				if mp.p == nil {
					if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
						rtAttachP(mp, gotP)
					}
				}
				if mp.p != nil || rtAtomicLoadRelaxed32(&rtExtTimerWaiters) > 0 || rtAtomicLoadRelaxed32(&rtExtPollWaiters) > 0 {
					if rtTimersPoll(osNanotime()) > 0 {
						cachesFlushed = false
					}
				}
			}
			dispTracked = rtPreemptEnterDispatch(mp)
			continue
		}

		// Waiter-first packed parkState protocol: publish waiter before reading
		// seq / rechecking queues so idle workers sleep at 0 Hz with zero lost wakeups.
		rtPreemptLeaveDispatch(mp, dispTracked)
		dispTracked = false
		rtWorkerParkEnter()
		seq := rtAtomicLoad32(&rtWorkerWakeSeq)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		rtAtomicFence()
		rtNotifyMainIfAllIdle()

		hasIdleP := rtHasIdleP()
		extTimers := !hasIdleP && rtAtomicLoadRelaxed32(&rtExtTimerWaiters) > 0
		var waitNs int64 = -1
		if hasIdleP || extTimers {
			waitNs = rtDelayUntil(rtNextTimerDeadlineNs())
		}
		watchdog := false
		canSleep := waitNs != 0 && (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&
			rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
			(rtPollWaiterCount() == 0 || rtAtomicLoad32(&rtNetpollOwner) != 0) &&
			(!hasIdleP || (rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyIdlePHasWork() && !rtAnyStealableWork()))
		if canSleep && hasIdleP && rtAnyPDirectHandoff() {
			if rtAtomicCas32(&rtWatchdogArmed, 0, 1) {
				watchdog = true
				if waitNs < 0 || waitNs > rtWatchdogTimeoutNs {
					waitNs = rtWatchdogTimeoutNs
				}
			} else if rtAtomicLoadSeq32(&rtWatchdogArmed) == 0 {
				canSleep = false
			}
		}
		if canSleep {
			osFutexWait(&rtWorkerWakeSeq, seq, waitNs)
		}

		rtWorkerParkExit()
		rtExitIdleM(mp)
		wokenFromPark = true
		if watchdog {
			rtAtomicStoreSeq32(&rtWatchdogArmed, 0)
			rtAtomicFence()
		}
		if rtTimerCount() > 0 {
			if gotP := rtAcquireIdleP((*pState)(mp.oldP)); gotP != nil {
				rtAttachP(mp, gotP)
				rtTimersPoll(osNanotime())
			} else if rtAtomicLoadRelaxed32(&rtExtTimerWaiters) > 0 {
				if rtTimersPoll(osNanotime()) > 0 {
					cachesFlushed = false
				} else if waitNs == 0 {
					osYield()
				}
			}
		}
		dispTracked = rtPreemptEnterDispatch(mp)
	}
}
