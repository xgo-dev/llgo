//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Multi-core M:N scheduler: decoupled G/M/P worker lifecycle, dynamic extra-M
// spawning, bounded adaptive spinning, and zero-lost-wakeup parking.

const (
	rtMaxM               = 512
	rtLocalQSize         = 256
	rtLocalQMask         = rtLocalQSize - 1
	rtWatchdogTimeoutNs  = 1_000_000
	rtExtWaitersTimerInc = int64(1)
	rtExtWaitersPollInc  = int64(1) << 32
)

type pState struct {
	id                int32
	_padID            uint32
	m                 unsafe.Pointer // *mState (atomic owner while running; isolated from runqTail/runnext line)
	_pad0             [112]byte
	runqHead          uint32
	_padHead          [124]byte
	runqTail          uint32
	runnextStreak     int32
	schedTick         uint32
	directHandoffs    uint32
	runnextGen        uint32
	_padAlign         uint32
	runnext           unsafe.Pointer
	_padM             [8]byte
	runnextSliceStart int64
	_padTail          [80]byte
	runq              [rtLocalQSize]*g
	coroDelta         uint64 // Owner-written two's-complement live goroutine delta (isolated 128B line)
	coroCreated       uint64 // Owner-written created goroutine counter
	_padPin           uint32 // Preserves gFreeCnt@2452 / gFreeHead@2456 alignment
	gFreeCnt          uint32 // Owner-private per-P warm g freelist count
	gFreeHead         *g     // Owner-private per-P warm g freelist head
	_pad1             [96]byte
	timers            pTimers // Isolated 128B cache line for per-P 4-ary timer heap
}

var (
	rtAllP                 [rtMaxP]pState
	rtAllM                 unsafe.Pointer // Lock-free append-only *mState list head
	rtMainInited           uint32
	rtSingleMainM          uint32 // 1 while single-M fast path is active (no sysmon, workers, or foreign Ms)
	rtAsymCBarrier         uint32 // 1 when OS process-wide asymmetric barrier (membarrier/FlushProcessWriteBuffers) is active
	rtNoGoSpawn            uint32 // 1 when executable has no reachable go statement (set by entry_lir)
	rtHasLockedThread      uint32 // 1 if mainG called LockOSThread while single-goroutine
	rtNumCPUVal            uint32 // Cached host CPU count populated once at runtime init
	rtMaxProcsVal          uint32
	rtHighWaterP           uint32         = 1 // Monotonic high-water count of Ps ever acquired
	rtActiveWorkers        uint32             // Total spawned worker Ms (excluding gMainM and sysmon)
	rtSpawningMs           uint32             // In-flight worker spawns not yet entered rtWorkerLoop
	rtDetachedMs           uint32             // Ms detached from P during blocking syscalls/C-calls
	rtLockedMs             uint32             // Go-managed Ms (id >= 0) parked synchronously for LockOSThread
	rtLockedWorkerMs       uint32             // Runtime-spawned worker Ms (id > 0) parked synchronously for LockOSThread
	rtRunnableExtCallbacks uint32             // Foreign C threads (mp.id < 0) in a C-to-Go callback and not parked on a Go wait
	rtMainLockedParkG      unsafe.Pointer     // *g currently parked synchronously on gMainM (for all-idle deadlock wakeups)
	rtExtWaiters           uint64             // Atomic packed (pollWaiters << 32) | timerWaiters for parked foreign C threads
	rtTimedParkers         uint32             // Exact count of idle Ms in osFutexWait with a finite timer deadline
	rtNeedWorkerMs         uint32             // Child goroutines migrating off gMainM for LockOSThread
	rtPWaiters             uint32             // Syscall/main Ms waiting to reacquire a P
	rtPYieldTickets        uint32             // Yield tickets bounding yields to <= 1 P-holding M per waiter
	rtPWaitersSeq          uint32             // Futex incremented when a P waiter acquires a P
	rtMainParked           uint32             // 1 while gMainM is parked in rtWorkerLoop on gMainM.parkFutex
	rtWatchdogArmed        uint32             // 1 while one parked worker sleeps with bounded watchdog timeout
	rtNetpollOwner         uint32             // 0=none, 1=worker M, 2=main M0
	rtNetpollOwnerM        unsafe.Pointer     // *mState currently holding rtNetpollOwner (atomic)
	rtWorkerEntryPC        unsafe.Pointer
	rtSysmonEntryPC        unsafe.Pointer
	_rtPadMask             [128]byte
	rtRunningPMask         uint64 // Authoritative atomic bitmask of currently owned Ps
	rtActivePMask          uint64 // Bitmask of running Ps and idle Ps with local runnable work
	_rtPadSpin             [112]byte
	rtSpinningMs           uint32
	_rtPadPark             [124]byte
	rtWorkerPark           uint64 // Packed (waiters << 32) | tokens, invariant: tokens <= waiters
	rtWorkerWakeSeq        uint32 // Futex word incremented strictly when issuing a wake token
	_rtPadParkEnd          [116]byte
)

//go:nosplit
//go:nowritebarrierrec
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
//go:nowritebarrierrec
func rtInitMainThread() {
	if gTLS.m != nil {
		return
	}
	gMainM.id, gMainM.isMain, gMainM.cState = 0, true, mCStateGo
	gMainM.tls, gMainM.p, gMainM.oldP = &gTLS, unsafe.Pointer(&rtAllP[0]), unsafe.Pointer(&rtAllP[0])
	gMainM.randState = 0x9e3779b97f4a7c15
	rtAllP[0].m = unsafe.Pointer(&gMainM)
	gTLS.m, gTLS.p, gTLS.mcache, gTLS.preemptFlag = &gMainM, unsafe.Pointer(&rtAllP[0]), unsafe.Pointer(&gMainM.tlab[0]), 0

	if rtAtomicCas32(&rtMainInited, 0, 1) {
		for i := int32(0); i < rtMaxP; i++ {
			rtAllP[i].id = i
			rtAllP[i].timers.id = i
		}
		rtAtomicStore64(&rtRunningPMask, 1)
		rtAtomicStore64(&rtActivePMask, 1)
		rtRegisterM(&gMainM)

		rtSched.mainInited = true
		rtSched.nextGoid = 2
		rtSched.mainG.goid = 1
		rtSched.mainG.status = gRunning
		rtSched.mainG.role = gRoleMain
		rtAtomicStoreRelaxed32(&rtSched.mainG.execKind, gExecDirectThread)
		rtSched.mainG.m = &gMainM
		ncpu := max(osNumCPU(), 1)
		rtAtomicStore32(&rtNumCPUVal, uint32(ncpu))
		if rtAtomicLoad32(&rtMaxProcsVal) == 0 {
			rtAtomicStore32(&rtMaxProcsVal, uint32(min(ncpu, rtMaxP)))
		}
		if rtMultiM == 0 {
			rtAtomicStoreSeq32(&rtSingleMainM, 1)
		}
		if !rtSanitizerEnabled && osSupportsThreads() && osAsymBarrier(true) {
			rtAtomicStoreRelaxed32(&rtAsymCBarrier, 1)
		}
	}
	gTLS.curG = unsafe.Pointer(&rtSched.mainG)
}

// rtEnableMultiMForce enables multi-M atomically with single-M GC and starts sysmon.
//
//go:nosplit
func rtEnableMultiMForce() {
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		if rtAtomicLoadRelaxed32(&rtSysmonStarted) == 0 && osSupportsThreads() {
			rtSysmonEnsureStarted()
		}
		return
	}
	if !osSupportsThreads() {
		return
	}
	rtRegisterMultiMHooks()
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
func rtWakeP() {
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		return
	}
	// Dekker StoreLoad barrier against consumer rtReleasePIdle / rtStopSpinning.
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
	if rtSchedStatsOn {
		rtSchedStatIncWakeP()
	}
	if np == 1 && rtAtomicLoadRelaxed32(&rtActiveWorkers) == 0 &&
		rtAtomicLoadSeq32(&rtMainParked) != 0 &&
		rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 {
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
		rtWakeMainM()
		return
	}
	var hadTok bool
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		if tok > 0 && uint64(rtAtomicLoadRelaxed32(&rtSched.globLen)) <= tok {
			return
		}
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
			if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
				rtSysmonWake()
			}
			return
		}
	}
	if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if int32(rtAtomicLoadRelaxed32(&rtActiveWorkers)) < np-1 ||
		(rtAtomicLoadRelaxed32(&rtDetachedMs)|rtAtomicLoadRelaxed32(&rtLockedMs)|rtAtomicLoadRelaxed32(&rtNeedWorkerMs)) != 0 {
		rtSpawnWorkerMIfAllowed(np - rtPopcount64(running))
	}
	if hadTok {
		return
	}
	if rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 &&
		rtAtomicLoadRelaxed32(&rtMainParked) != 0 && rtAtomicCas32(&rtMainParked, 1, 0) {
		rtWakeMainM()
	}
	if rtAtomicLoadRelaxed32(&rtNetpollOwner) != 0 {
		owner := rtAtomicLoad32(&rtNetpollOwner)
		if owner == 2 && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0 {
			rtWakeMainM()
		} else if owner == 1 && rtAtomicLoadPtr(&rtNetpollOwnerM) != unsafe.Pointer(gTLS.m) {
			rtNetpollBreak()
		}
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
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&gMainM.parkFutex, 1)
	}
	if rtAtomicLoad32(&rtNetpollOwner) == 2 {
		rtNetpollBreak()
	}
}

// rtExitIdleM returns mp from idle/detached to mCStateGo with RCsc Dekker STW ordering.
//
//go:nosplit
func rtExitIdleM(mp *mState) {
	for {
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st == mCStateGo {
			gcSTWCheck()
			return
		}
		rePark := false
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			switch st {
			case mCStateIdle, mCStateDetachedSTW, mCStateSTWParked:
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(st), uint32(mCStateGo)) {
					if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
						if (rtAtomicLoadSeq32(&mp.cSlow) & mCSlowNeedAcquire) != 0 {
							rtAtomicAndNotBit32(&mp.cSlow, mCSlowNeedAcquire)
						}
						return
					}
					rePark = true
				} else {
					continue
				}
			case mCStateDetachedSysmon, mCStateDetachedBoth:
				for rtAtomicLoadSeq32(&mp.retakePending) != 0 {
					rtProcPause()
				}
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(st), uint32(mCStateGo)) {
					if rtAtomicXchg32(&mp.inSyscallDetached, 0) != 0 {
						rtAtomicXadd32(&rtDetachedMs, -1)
					}
					if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
						if (rtAtomicLoadSeq32(&mp.cSlow) & mCSlowNeedAcquire) != 0 {
							rtAtomicAndNotBit32(&mp.cSlow, mCSlowNeedAcquire)
						}
						return
					}
					rePark = true
				} else {
					continue
				}
			}
		}
		seq := rtAtomicLoadSeq32(&gcSTWSeq)
		if rePark {
			// STW may already have observed mCStateDetachedSTW/mCStateSTWParked and
			// be scanning mp; re-park without mutating mp.activePanic or stwFP.
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
			for rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWWait(seq)
				seq = rtAtomicLoadSeq32(&gcSTWSeq)
			}
			continue
		}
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
//go:nowritebarrier
func rtWorkerEntry(arg unsafe.Pointer) unsafe.Pointer {
	mp := (*mState)(arg)
	gTLS.m, gTLS.curG, gTLS.gcFrame, gTLS.suspFrame, gTLS.closureCtx, gTLS.p = mp, nil, nil, nil, nil, nil
	gTLS.mcache, gTLS.preemptFlag = unsafe.Pointer(&mp.tlab[0]), 0
	mp.randState = uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15)
	if mp.randState == 0 {
		mp.randState = uint64(mp.id+1) * 0x2545f4914f6cdd1d
	}
	if !mp.registered {
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		mp.registered = true
		rtRegisterM(mp)
	}
	rtExitIdleM(mp)
	rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)), unsafe.Pointer(&gTLS))
	rtAtomicStoreSeq32(&mp.tlsGate, 1)
	if rtDSimOn {
		dsimOnWorkerStarted(mp)
	}
	if pp := rtAcquireIdlePForWorker(nil); pp != nil {
		rtAttachP(mp, pp)
	}
	rtAtomicXadd32(&rtSpawningMs, -1)
	_ = rtWorkerLoop(mp, nil)
	rtExitWorkerMPrepare(mp)
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	rtExitWorkerMFinish(mp)
	if rtDSimOn {
		dsimOnWorkerExit(mp)
	}
	osThreadExit()
	return nil
}

// rtWorkerLoop runs the unified M:N scheduling loop for both worker Ms
// (done == nil) and M0 (mp.isMain, done == &rtMainDone or nil). Returns true
// when *done becomes non-zero, or false on M0 when all goroutines, timers,
// and pollers are idle (deadlock or drain completion).
//
//go:nosplit
//go:nowritebarrier
func rtWorkerLoop(mp *mState, done *uint32) bool {
	prevInWorker := mp.inWorkerLoop
	mp.inWorkerLoop = true
	dispTracked := rtPreemptEnterDispatch(mp)

	// Single-M fast loop (zero worker atomics, P-masks, spinning, or futex).
	// Falls seamlessly into the multi-M loop below if rtMultiM flips to 1.
	for rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
			rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
			return true
		}
		if !rtStepSingleM(mp, true, done) {
			if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
				break
			}
			rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
			return done != nil && rtAtomicLoadSeq32(done) != 0
		}
	}

	rechecked, wokenFromPark, cachesFlushed, workerWaking := false, false, false, false
	firstSpawnTurn := !mp.isMain && mp.p != nil
	for {
		if mp.exitAfterG != 0 {
			rtStopSpinning(mp, false)
			rtWorkerWakingClear(&workerWaking)
			rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
			return false
		}
		if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
			rtStopSpinning(mp, false)
			rtWorkerWakingClear(&workerWaking)
			rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
			return true
		}
		gcSTWCheck()
		if rtDSimOn {
			dsimWorkerTurn(mp, dsimPtLoopTop)
		}

		curP := (*pState)(mp.p)
		if curP != nil && curP.id >= rtNumProcs() {
			rtWorkerWakingMarkIfWorker(mp, &workerWaking)
			rtReleasePIdle(mp)
			if !mp.isMain && !cachesFlushed {
				gcFlushAndReleaseMCache(mp)
				rtFlushMCFrameCache(mp)
				cachesFlushed = true
			}
			curP = nil
		}

		if curP != nil && !firstSpawnTurn && rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 &&
			(done == nil || rtAtomicLoadSeq32(done) == 0) && rtTryYieldPForWaiter(mp) {
			rtWorkerWakingMarkIfWorker(mp, &workerWaking)
			curP = nil
			continue
		}
		firstSpawnTurn = false

		if curP == nil && (!mp.isMain || rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0) {
			curP = rtAcquireIdlePForWorker((*pState)(mp.oldP))
			if curP != nil {
				rtAttachP(mp, curP)
				rtWorkerWakingClear(&workerWaking)
			}
			if done != nil && rtAtomicLoadSeq32(done) != 0 {
				rtStopSpinning(mp, false)
				rtWorkerWakingClear(&workerWaking)
				rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
				return true
			}
		} else if curP != nil {
			rtWorkerWakingClear(&workerWaking)
		}

		if curP != nil {
			if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 && gcWorkerRunDedicatedMark(mp, curP, done) {
				rtStopSpinning(mp, false)
				rechecked = false
				cachesFlushed = false
				continue
			}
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
				} else if !pRunqEmpty(curP) && rtAtomicLoadRelaxed32(&rtMaxProcsVal) > 1 {
					rtWakeP()
				}
				if !dispTracked {
					dispTracked = rtPreemptEnterDispatch(mp)
				}
				if rtRunCoroChain(mp, gp, done) {
					continue
				}
				rtWorkerWakingMarkIfWorker(mp, &workerWaking)
				curP = nil
			}
		}

		if curP != nil {
			if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 && gcWorkerRunIdleMark(mp, curP, done) {
				rtStopSpinning(mp, false)
				rechecked = false
				cachesFlushed = false
				continue
			}
			if gcWorkerRunBgSweep(mp, curP, done) {
				rtStopSpinning(mp, false)
				rechecked = false
				continue
			}
			hasPollWaiters := rtPollWaiterCount() > 0
			wantNetpollBlock := hasPollWaiters && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0
			selfBit := uint64(1) << uint32(curP.id)
			canSpin := !wantNetpollBlock &&
				((rtAtomicLoad64(&rtRunningPMask)&^selfBit) != 0 ||
					rtAtomicLoadRelaxed32(&rtDetachedMs) != 0 ||
					rtAtomicLoadRelaxed32(&rtRunnableExtCallbacks) != 0)
			if mp.spinning && !canSpin {
				rtStopSpinning(mp, false)
			}
			if canSpin && !mp.spinning {
				maxSpin := rtMaxSpinningMs(rtNumProcs())
				for s := rtAtomicLoadRelaxed32(&rtSpinningMs); s < maxSpin; s = rtAtomicLoadRelaxed32(&rtSpinningMs) {
					if rtAtomicCas32(&rtSpinningMs, s, s+1) {
						mp.spinning = true
						break
					}
				}
			}
			if mp.spinning {
				gp := rtWorkerSpinSearch(mp, curP, done)
				if gp != nil {
					cachesFlushed, rechecked, wokenFromPark = false, false, false
					rtStopSpinning(mp, true)
					if !dispTracked {
						dispTracked = rtPreemptEnterDispatch(mp)
					}
					if rtRunCoroChain(mp, gp, done) {
						continue
					}
					rtWorkerWakingMarkIfWorker(mp, &workerWaking)
					curP = nil
				} else {
					rtStopSpinning(mp, false)
					if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
						rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
						return true
					}
					if (*pState)(mp.p) != curP || rtAtomicLoadRelaxed32(&rtPYieldTickets) > 0 || curP.id >= rtNumProcs() {
						continue
					}
				}
			}
		}

		if mp.spinning {
			rtStopSpinning(mp, false)
		}
		if curP != nil {
			wokenFromPark = false
			if !mp.isMain {
				rtWorkerWakingMark(&workerWaking)
			}
			rtReleasePIdle(mp)
			curP = nil
			rtAtomicFence()
			if done != nil && rtAtomicLoadSeq32(done) != 0 {
				rtWorkerWakingClear(&workerWaking)
				rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
				return true
			}
			if (!mp.isMain || rtAtomicLoadRelaxed32(&rtNeedWorkerMs) == 0) &&
				rtHasIdlePForWorker() && (rtAtomicLoad32(&rtSched.globLen) > 0 ||
				rtAnyIdlePHasWork() ||
				(!rechecked && rtAtomicLoad32(&rtSpinningMs) == 0 && rtAnyStealableWork())) {
				if gotP := rtAcquireIdlePForWorker((*pState)(mp.oldP)); gotP != nil {
					rechecked, firstSpawnTurn = true, true
					rtAttachP(mp, gotP)
					rtWorkerWakingClear(&workerWaking)
					continue
				}
			}
		} else if !mp.isMain && !cachesFlushed {
			// Excess worker without P: flush local caches once before parking.
			gcFlushAndReleaseMCache(mp)
			rtFlushMCFrameCache(mp)
			cachesFlushed = true
		}

		rechecked = false

		ownerID := uint32(1)
		if mp.isMain {
			ownerID = 2
		}
		hasPollers := rtPollWaiterCount() > 0
		if hasPollers && rtAtomicCas32(&rtNetpollOwner, 0, ownerID) {
			rtWorkerWakingClear(&workerWaking)
			if !mp.isMain && rtAtomicLoadSeq32(&rtPWorkHandWaiters) != 0 && rtHasIdleP() {
				rtWorkerWakingMark(&workerWaking)
				rtNetpollReleaseOwner(true)
				continue
			}
			rtPreemptLeaveDispatch(mp, dispTracked)
			firstG, clearFlushed := rtWorkerNetpollBlock(mp, done)
			if clearFlushed {
				cachesFlushed = false
			}
			dispTracked = rtPreemptEnterDispatch(mp)
			if firstG != nil {
				rechecked, cachesFlushed, wokenFromPark = false, false, false
				_ = rtRunCoroChain(mp, firstG, done)
			} else if mp.p != nil {
				firstSpawnTurn = true
			}
			continue
		}

		if mp.isMain {
			if done != nil && rtAtomicLoadSeq32(done) != 0 {
				rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
				return true
			}
			if !rtHasActiveNonMainWork() && (rtAtomicLoadRelaxed64(&rtTimerActiveMask) == 0 || rtNextTimerDeadlineNs() == 0) && !hasPollers {
				rtAtomicFence()
				if done != nil && rtAtomicLoadSeq32(done) != 0 {
					rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
					return true
				}
				if rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
					!rtHasActiveNonMainWork() &&
					rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
					rtLeaveWorkerLoop(mp, dispTracked, prevInWorker)
					return false
				}
			}
		}

		// Waiter-first parking protocol: publish idle state before rechecking
		// queues/deadlines/STW so idle Ms sleep at 0 Hz with zero lost wakeups.
		rtPreemptLeaveDispatch(mp, dispTracked)
		dispTracked = false
		var seq uint32
		if mp.isMain {
			seq = rtAtomicLoad32(&gMainM.parkFutex)
			rtAtomicStoreSeq32(&rtMainParked, 1)
			if p := ehActivePanicPtr(); p != nil {
				mp.activePanic = p
			}
		} else {
			seq = rtWorkerParkEnterFromWaking(&workerWaking)
		}
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		rtAtomicFence()
		if !mp.isMain {
			rtNotifyMainIfAllIdle()
		}

		workerHasIdleP := rtHasIdlePForWorker()
		extTimers := !workerHasIdleP && rtExtTimerWaiterCount() > 0
		var nextDeadline int64
		var waitNs int64 = -1
		if (workerHasIdleP || extTimers) && rtAtomicLoad64(&rtTimerActiveMask) != 0 {
			nextDeadline = rtNextTimerDeadlineNs()
			waitNs = rtDelayUntil(nextDeadline)
		}
		needWork := mp.isMain && rtAtomicLoadRelaxed32(&rtNeedWorkerMs) != 0
		if needWork && (rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty()) {
			rtWakeP()
		}
		watchdog := false
		canSleep := waitNs != 0 &&
			rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
			(rtPollWaiterCount() == 0 || rtAtomicLoad32(&rtNetpollOwner) != 0) &&
			(needWork || !workerHasIdleP || (rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyIdlePHasWork() && (rtAtomicLoadSeq32(&rtSpinningMs) > 0 || !rtAnyStealableWork()) && !gcHasPendingMarkWork() && !gcHasPendingBgSweep()))
		if canSleep {
			if mp.isMain {
				stillActive := rtHasActiveNonMainWork() || needWork || nextDeadline > 0 || rtPollWaiterCount() > 0
				canSleep = stillActive && (done == nil || rtAtomicLoadSeq32(done) == 0)
			} else {
				canSleep = (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&
					(!workerHasIdleP || rtAtomicLoadSeq32(&rtPWorkHandWaiters) == 0)
			}
		}
		if canSleep && workerHasIdleP && !needWork && rtAnyPDirectHandoff() {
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
			if rtSchedStatsOn {
				rtSchedStatIncParkM()
			}
			timedSleep := nextDeadline > 0 && waitNs > 0
			if timedSleep {
				rtAtomicXadd32(&rtTimedParkers, 1)
			}
			if mp.isMain {
				osFutexWait(&gMainM.parkFutex, seq, waitNs)
				if rtSchedStatsOn && watchdog && rtAtomicLoad32(&gMainM.parkFutex) == seq {
					rtSchedStatIncWatchdogWake()
				}
			} else {
				osFutexWait(&rtWorkerWakeSeq, seq, waitNs)
				if rtSchedStatsOn && watchdog && rtAtomicLoad32(&rtWorkerWakeSeq) == seq {
					rtSchedStatIncWatchdogWake()
				}
			}
			if timedSleep {
				rtAtomicXadd32(&rtTimedParkers, -1)
			}
		}

		if mp.isMain {
			rtAtomicStoreSeq32(&rtMainParked, 0)
		} else {
			if (canSleep || (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) != 0) && !mp.spinning &&
				rtAtomicLoadRelaxed32(&rtSpinningMs) == 0 &&
				rtAtomicCas32(&rtSpinningMs, 0, 1) {
				mp.spinning = true
			}
			rtWorkerParkExitToWaking(&workerWaking)
		}
		rtExitIdleM(mp)
		if mp.isMain && mp.activePanic != nil {
			mp.activePanic = nil
		}
		wokenFromPark = true
		if watchdog {
			rtAtomicStoreSeq32(&rtWatchdogArmed, 0)
			rtAtomicFence()
		}
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			if gotP := rtAcquireIdlePForWorker((*pState)(mp.oldP)); gotP != nil {
				rtAttachP(mp, gotP)
				rtWorkerWakingClear(&workerWaking)
				firstSpawnTurn = true
				rtTimersPoll(osNanotime())
			} else if rtExtTimerWaiterCount() > 0 {
				if rtTimersPoll(osNanotime()) > 0 {
					cachesFlushed = false
				} else if waitNs == 0 {
					osYield()
				}
			} else if waitNs == 0 {
				osYield()
			}
		}
		dispTracked = rtPreemptEnterDispatch(mp)
	}
}
