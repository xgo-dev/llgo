//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Multi-core M:N scheduler: OS worker M lifecycle, lazy spawning, bounded
// adaptive spinning, dynamic GOMAXPROCS, and zero-lost-wakeup parking.

const (
	rtMaxP              = 64
	rtLocalQSize        = 256
	rtLocalQMask        = rtLocalQSize - 1
	rtMaxSpinningM      = 2
	rtWatchdogTimeoutNs = 1_000_000
)

type pState struct {
	id             int32
	_pad0          [60]byte
	runqHead       uint32
	runqTail       uint32
	runnext        unsafe.Pointer
	runnextStreak  int32
	schedTick      uint32
	directHandoffs uint32
	runnextGen     uint32
	m              *mState
	runq           [rtLocalQSize]*g
	_pad1          [48]byte
}

var (
	rtAllP           [rtMaxP]pState
	rtWorkerMs       [rtMaxP]mState
	rtAllM           unsafe.Pointer // Lock-free append-only *mState list head
	rtMainInited     uint32
	rtSingleMainM    uint32 // 1 while only gMainM exists (no workers, no foreign Ms)
	rtMaxProcsVal    uint32
	rtActiveWorkers  uint32
	rtWorkerPark     uint64 // Packed (waiters << 32) | tokens, invariant: tokens <= waiters
	rtWorkerWakeSeq  uint32 // Futex word incremented strictly when issuing a wake token
	rtRetiredWorkers uint32 // Workers parked due to dynamic GOMAXPROCS shrink
	rtRetiredSeq     uint32 // Futex word for retired workers (0 Hz idle)
	rtSpinningMs     uint32
	rtWatchdogArmed  uint32 // 1 while one parked worker sleeps with bounded watchdog timeout
	rtNetpollOwner   uint32 // 0=none, 1=worker M, 2=main M0
)

//go:nosplit
func rtIdleWorkerCount() uint32 {
	return uint32(rtAtomicLoad64(&rtWorkerPark) >> 32)
}

//go:nosplit
func rtTotalParkedWorkers() uint32 {
	return rtIdleWorkerCount() + rtAtomicLoad32(&rtRetiredWorkers)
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
		if rtAtomicCas64(&rtWorkerPark, st, (newW<<32)|newTok) {
			return
		}
	}
}

//go:nosplit
func rtNotifyMainIfAllIdle() {
	if rtTotalParkedWorkers() >= rtAtomicLoad32(&rtActiveWorkers) &&
		rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() &&
		rtTimerCount() == 0 && rtPollWaiterCount() == 0 {
		rtWakeMainM()
	}
}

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

// rtAttachForeignM binds an OS thread not created by the Go runtime (e.g. a
// C pthread invoking a //export callback) to a dedicated unmanaged mState so
// STW GC tracks its TLS roots and it never aliases gMainM under multi-M.
//
//go:noinline
//go:nosplit
func rtAttachForeignM() *mState {
	if gTLS.m != nil {
		return gTLS.m
	}
	if rtAtomicLoad32(&rtMainInited) == 0 {
		rtInitMainThread()
		return gTLS.m
	}
	rtAtomicStoreSeq32(&rtSingleMainM, 0)
	raw := osAllocPages(unsafe.Sizeof(mState{}))
	if raw == nil {
		rtOOM()
	}
	mp := (*mState)(raw)
	mp.id = -1
	mp.cState = mCStateIdle
	mp.tls = &gTLS
	mp.randState = uint64(osNanotime()) ^ 0x9e3779b97f4a7c15
	if mp.randState == 0 {
		mp.randState = 0x2545f4914f6cdd1d
	}
	gTLS.m = mp
	rtRegisterM(mp)
	rtExitIdleM(mp)
	return mp
}

// cgocallbackEnter is the pure-Go entry guard for C-to-Go //export functions
// and //llgo:cdecl / //llgo:stdcall callback trampolines. Marked //go:nosplit
// so AttachRuntimeInlineHooks never strips the lazy TLS initialization for
// foreign C threads (gTLS.m == nil). Returns an opaque token encoding the
// caller's previous m.cState and activeLoop flag so nested C->Go->C->Go
// callbacks restore exact per-M scheduler state under M:N concurrency.
//
//go:nosplit
func cgocallbackEnter() int32 {
	mp := gTLS.m
	if mp == nil {
		mp = rtAttachForeignM()
		mp.cbUnwindRoot = nil
		if mp.id < 0 {
			return mCStateIdle
		}
		return mCStateGo
	}
	var activeFlag int32
	if mp.activeLoop {
		activeFlag = cbSavedActiveBit
		mp.activeLoop = false
	}
	prev := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&mp.cState))))
	if prev != mCStateGo {
		if prev == mCStateInC {
			if !rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC), uint32(mCStateGo)) {
				exitsyscall(unsafe.Pointer(&gTLS), unsafe.Pointer(mp))
			}
		} else {
			exitsyscall(unsafe.Pointer(&gTLS), unsafe.Pointer(mp))
		}
		mp.activePanic = nil
		mp.cbUnwindRoot = nil
		if mp.id < 0 {
			return mCStateIdle | activeFlag
		}
		return mCStateInC | activeFlag
	}
	mp.cbUnwindRoot = nil
	return mCStateGo | activeFlag
}

// cgocallbackExit restores per-M scheduler state and CStateInC/CStateIdle on
// normal return from a C-to-Go callback.
//
//go:nosplit
func cgocallbackExit(saved int32) {
	mp := gTLS.m
	if mp == nil {
		return
	}
	mp.activeLoop = (saved & cbSavedActiveBit) != 0
	restore := saved & 0xFF
	if restore == mCStateInC {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
	} else if restore == mCStateIdle {
		if mp.id < 0 && mp.locks == 0 {
			gcFlushAndReleaseMCache(mp)
			rtFlushMCFrameCache(mp)
		}
		mp.activePanic = nil
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

// cgocallbackUnwind clears any pending suspend frame, anchors the unwinding
// exception payload for STW GC, and restores per-M state before OpResume.
//
//go:nosplit
func cgocallbackUnwind(saved int32, exData unsafe.Pointer) {
	gTLS.suspFrame = nil
	mp := gTLS.m
	if mp == nil {
		return
	}
	mp.activeLoop = (saved & cbSavedActiveBit) != 0
	mp.cbUnwindRoot = exData
	restore := saved & 0xFF
	if restore == mCStateInC {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
	} else if restore == mCStateIdle {
		if mp.id < 0 && mp.locks == 0 {
			gcFlushAndReleaseMCache(mp)
			rtFlushMCFrameCache(mp)
		}
		mp.activePanic = nil
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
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
	gMainM.randState = 0x9e3779b97f4a7c15
	rtAllP[0].id = 0
	rtAllP[0].m = &gMainM
	gTLS.m = &gMainM

	if rtAtomicCas32(&rtMainInited, 0, 1) {
		rtRegisterM(&gMainM)
		rtInitCursorTrampolines()
		rtSched.mainInited = true
		rtSched.nextGoid = 2
		rtSched.mainG.goid = 1
		rtSched.mainG.status = gRunning
		rtSched.mainG.isMain = true
		rtSched.mainG.m = &gMainM
		if rtAtomicLoad32(&rtMaxProcsVal) == 0 {
			n := osNumCPU()
			if n < 1 {
				n = 1
			}
			if n > rtMaxP {
				n = rtMaxP
			}
			rtAtomicStore32(&rtMaxProcsVal, uint32(n))
		}
		if rtMultiM == 0 {
			rtAtomicStoreSeq32(&rtSingleMainM, 1)
		}
	}
	gTLS.curG = unsafe.Pointer(&rtSched.mainG)
}

func rtInitProcsFromEnv(envs []string) {
	rtInitMainThread()
	const prefix = "GOMAXPROCS="
	for i := 0; i < len(envs); i++ {
		s := envs[i]
		if len(s) <= len(prefix) {
			continue
		}
		match := true
		for j := 0; j < len(prefix); j++ {
			if s[j] != prefix[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		val := 0
		valid := true
		for j := len(prefix); j < len(s); j++ {
			c := s[j]
			if c < '0' || c > '9' {
				valid = false
				break
			}
			if val < 1000000 {
				val = val*10 + int(c-'0')
			}
		}
		if valid && val >= 1 {
			if val > rtMaxP {
				val = rtMaxP
			}
			rtAtomicStore32(&rtMaxProcsVal, uint32(val))
		}
	}
}

// rtEnableMultiM transitions rtMultiM from 0 to 1 strictly outside all runtime
// locks whenever GOMAXPROCS > 1 on a thread-capable OS.
//
//go:nosplit
func rtEnableMultiM() {
	if rtMultiM != 0 || !osSupportsThreads() {
		return
	}
	if rtAtomicLoad32(&rtMaxProcsVal) > 1 {
		rtAtomicStoreSeq32(&rtSingleMainM, 0)
		rtAtomicStoreSeq32(&rtMultiM, 1)
	}
}

//go:nosplit
func rtWorkerEntryCodePtr() unsafe.Pointer {
	mp := rtCurrentM()
	mp.scratchWorkerFn = rtWorkerEntry
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchWorkerFn))
	mp.scratchWorkerFn = nil
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

//go:nosplit
func rtSpawnWorkerM(id int32) bool {
	if id <= 0 || id >= rtMaxP {
		return false
	}
	mp := &rtWorkerMs[id]
	pp := &rtAllP[id]
	mp.id = id
	mp.isMain = false
	mp.cState = mCStateIdle
	mp.p = unsafe.Pointer(pp)
	pp.id = id
	pp.m = mp
	entry := rtWorkerEntryCodePtr()
	if entry == nil {
		return false
	}
	return osThreadStart(entry, unsafe.Pointer(mp))
}

//go:nosplit
func rtWakeP() {
	if rtMultiM == 0 {
		return
	}
	rtAtomicFence()
	if rtAtomicLoad32(&rtSpinningMs) > 0 {
		return
	}
	for {
		st := rtAtomicLoad64(&rtWorkerPark)
		w := st >> 32
		tok := st & 0xFFFFFFFF
		if w <= tok {
			break
		}
		if rtAtomicCas64(&rtWorkerPark, st, (w<<32)|(tok+1)) {
			rtAtomicXadd32(&rtWorkerWakeSeq, 1)
			osFutexWake(&rtWorkerWakeSeq, 1)
			return
		}
	}
	maxP := rtAtomicLoad32(&rtMaxProcsVal)
	if maxP <= 1 {
		return
	}
	// Bound worker count by min(GOMAXPROCS-1, rtNumG-1) so a 2-goroutine
	// ping-pong spawns at most 1 worker while a 4-goroutine parallel burst
	// immediately spawns all needed workers up to GOMAXPROCS-1.
	wantWorkers := maxP - 1
	if numG := rtAtomicLoad64(&rtNumG); numG > 1 && numG-1 < uint64(wantWorkers) {
		wantWorkers = uint32(numG - 1)
	}
	for {
		cur := rtAtomicLoad32(&rtActiveWorkers)
		if cur >= wantWorkers {
			break
		}
		if rtAtomicCas32(&rtActiveWorkers, cur, cur+1) {
			if !rtSpawnWorkerM(int32(cur + 1)) {
				rtAtomicXadd32(&rtActiveWorkers, -1)
			}
			return
		}
	}
	if rtAtomicLoad32(&rtNetpollOwner) == 1 {
		netpollBreak()
	}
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
	rtAtomicXadd32(&rtRetiredSeq, 1)
	osFutexWake(&rtRetiredSeq, 0x7fffffff)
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

// rtExitIdleM transitions mp from mCStateIdle / mCStateDetachedSTW back to
// mCStateGo using Dekker ordering against gcSTWRequested so mp can never run
// Go code while STW is scanning roots.
//
//go:nosplit
func rtExitIdleM(mp *mState) {
	for {
		st := int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st == mCStateGo {
			gcSTWCheck()
			return
		}
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			if st == mCStateIdle && rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle), uint32(mCStateGo)) {
				if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
					return
				}
				gcSTWPark()
				return
			}
			if st == mCStateDetachedSTW && rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateDetachedSTW), uint32(mCStateGo)) {
				if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
					return
				}
				gcSTWPark()
				return
			}
		}
		seq := rtAtomicLoad32(&gcSTWSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			osFutexWait(&gcSTWSeq, seq, 1_000_000)
		}
	}
}

// rtWorkerEntry is the OS thread start routine for worker Ms (1..rtMaxP-1).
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
	mp.tls = &gTLS
	mp.randState = uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15)
	if mp.randState == 0 {
		mp.randState = uint64(mp.id+1) * 0x2545f4914f6cdd1d
	}
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	rtRegisterM(mp)
	rtExitIdleM(mp)
	rtWorkerLoop(mp)
	return nil
}

//go:nosplit
func rtFindRunnableWorker(mp *mState, pollSys, stealRunNext bool) *g {
	pp := (*pState)(mp.p)
	pp.schedTick++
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
			if gp := pRunqGet(pp); gp != nil {
				return gp
			}
		}
		if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
			netpollPoll(0)
			if gp := pRunqGet(pp); gp != nil {
				return gp
			}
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
	for {
		gcSTWCheck()

		if mp.id >= int32(rtAtomicLoad32(&rtMaxProcsVal)) {
			pp := (*pState)(mp.p)
			if pp != nil && pp.directHandoffs != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			pRunqDrainToGlobal(pp)
			gcFlushAndReleaseMCache(mp)
			rtFlushMCFrameCache(mp)
			if rtAtomicLoad32(&rtSched.globLen) > 0 || rtAnyPNonEmpty() {
				rtWakeP()
			}
			seq := rtAtomicLoad32(&rtRetiredSeq)
			rtAtomicXadd32(&rtRetiredWorkers, 1)
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
			rtAtomicFence()
			rtNotifyMainIfAllIdle()
			if mp.id >= int32(rtAtomicLoad32(&rtMaxProcsVal)) && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
				osFutexWait(&rtRetiredSeq, seq, -1)
			}
			rtAtomicXadd32(&rtRetiredWorkers, -1)
			rtExitIdleM(mp)
			continue
		}

		gp := rtFindRunnableWorker(mp, true, false)
		if gp != nil {
			rtStopSpinning(mp, true)
			if !pRunqEmpty((*pState)(mp.p)) {
				rtWakeP()
			}
			rtStepG(gp)
			continue
		}

		if !mp.spinning {
			for {
				s := rtAtomicLoadRelaxed32(&rtSpinningMs)
				if s >= rtMaxSpinningM {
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
				if gp = pRunqGet((*pState)(mp.p)); gp != nil {
					rtStopSpinning(mp, true)
					rtStepG(gp)
					break
				}
				if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
					if gp = globRunqPop((*pState)(mp.p), rtLocalQSize/2); gp != nil {
						rtStopSpinning(mp, true)
						rtStepG(gp)
						break
					}
				}
				if (spin & 15) == 15 {
					if rtTimerCount() > 0 {
						rtTimersPoll(osNanotime())
						if gp = pRunqGet((*pState)(mp.p)); gp != nil {
							rtStopSpinning(mp, true)
							rtStepG(gp)
							break
						}
					}
					if rtPollWaiterCount() > 0 && rtAtomicLoadRelaxed32(&rtNetpollOwner) == 0 {
						netpollPoll(0)
						if gp = pRunqGet((*pState)(mp.p)); gp != nil {
							rtStopSpinning(mp, true)
							rtStepG(gp)
							break
						}
					}
					if gp = rtStealWorkHysteresis(mp, spin == 47, &seenP, &seenG, &seenGen); gp != nil {
						rtStopSpinning(mp, true)
						rtStepG(gp)
						break
					}
				}
				rtSpinPause(8)
			}
			if gp != nil {
				continue
			}
			rtStopSpinning(mp, false)
		}

		hasPollers := rtPollWaiterCount() > 0
		if hasPollers && rtAtomicCas32(&rtNetpollOwner, 0, 1) {
			rtAtomicFence()
			nextDeadline := rtNextTimerDeadlineNs()
			var delayNs int64 = -1
			if nextDeadline > 0 {
				now := osNanotime()
				if nextDeadline <= now {
					delayNs = 0
				} else {
					delayNs = nextDeadline - now
				}
			}
			if rtPollWaiterCount() > 0 && rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyPNonEmpty() && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
				netpollPoll(delayNs)
			}
			rtAtomicStore32(&rtNetpollOwner, 0)
			gcSTWCheck()
			if rtTimerCount() > 0 {
				rtTimersPoll(osNanotime())
			}
			continue
		}

		// Waiter-first packed parkState protocol (Proposal 03 section 4.4):
		// publish waiter before reading seq / rechecking queues so idle workers
		// sleep at 0 Hz (timeoutNs = -1 when no timers) with zero lost wakeups.
		// When any P is in direct-handoff mode, at most one parked worker arms
		// rtWatchdogArmed with a bounded timeout so non-parking producers cannot
		// strand a runnext goroutine while keeping ping-pong 100% in L1.
		rtWorkerParkEnter()
		seq := rtAtomicLoad32(&rtWorkerWakeSeq)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
		rtAtomicFence()
		rtNotifyMainIfAllIdle()

		nextDeadline := rtNextTimerDeadlineNs()
		var waitNs int64 = -1
		if nextDeadline > 0 {
			now := osNanotime()
			if nextDeadline <= now {
				waitNs = 0
			} else {
				waitNs = nextDeadline - now
			}
		}
		watchdog := false
		canSleep := waitNs != 0 && (rtAtomicLoad64(&rtWorkerPark)&0xFFFFFFFF) == 0 &&
			rtAtomicLoad32(&rtSched.globLen) == 0 && !rtAnyStealableWork() &&
			rtAtomicLoadSeq32(&gcSTWRequested) == 0 &&
			(rtPollWaiterCount() == 0 || rtAtomicLoad32(&rtNetpollOwner) != 0) &&
			mp.id < int32(rtAtomicLoad32(&rtMaxProcsVal))
		if canSleep && rtAnyPDirectHandoff() {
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
		if watchdog {
			rtAtomicStoreSeq32(&rtWatchdogArmed, 0)
			rtAtomicFence()
		}
		if rtTimerCount() > 0 {
			rtTimersPoll(osNanotime())
		}
	}
}
