//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Lazy sysmon OS thread, blocking syscall P handoff (entersyscallblock),
// and single-word atomic syscall exit slow path (exitsyscallSlow).
//
// sysmon starts lazily on a thread-capable OS either when rtMultiM transitions
// to 1 or at rtMultiM == 0 once rtLiveGoroutines() > 1, backs off to 10ms while
// Ps or pollers are active, stays awake whenever rtSysmonNeedsPoller() reports
// unpolled netpoll waiters or pending timers with no active poller, parks at
// 0 Hz when all Ps and pollers are idle, and retakes Ps from Ms blocked in
// mCStateInC for >= 5ms whenever runnable work, netpoll waiters, timers, or P
// waiters require progress. Modular rtSysmonTick also provides the hook point
// for cooperative preemption.

const (
	rtSysmonMinSleepNs int64 = 2_000_000  // 2ms active polling quantum
	rtSysmonMaxSleepNs int64 = 10_000_000 // 10ms idle-active backoff cap
	rtSysmonRetakeNs   int64 = 5_000_000  // 5ms (>= 2 ticks) syscall retake threshold

	// Per-M cSlow bitmask flags for asymmetric C-call barriers.
	mCSlowSysmon      uint32 = 1 << 0 // sysmon P-retake in progress or completed
	mCSlowSTW         uint32 = 1 << 1 // STW GC active (owned exclusively by collector)
	mCSlowNeedAcquire uint32 = 1 << 2 // STW ran while M was in C; M must run SeqCst CAS
)

var (
	rtSysmonStarted         uint32 // Atomic: 0=not started, 1=starting/disabled, 2=running
	rtSysmonParked          uint32 // Atomic: 1 while sysmon sleeps at 0 Hz
	rtSysmonFutex           uint32 // Atomic futex wake sequence for sysmon
	rtSysmonInRetake        uint32 // Atomic: 1 while sysmon is inspecting/retaking Ms
	rtSchedClockNs          uint64 // Monotonic timestamp refreshed by sysmon (0-call read for pRunqGet)
	rtSysmonLastRunnext     [rtMaxP]unsafe.Pointer
	rtSysmonLastRunnextGen  [rtMaxP]uint32
	rtSysmonLastNetpollGen  uint32
	rtSysmonNetpollObserved bool
)

//go:nosplit
func rtSysmonEnsureStarted() {
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 && rtAtomicLoadRelaxed32(&rtSysmonStarted) != 0 {
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
		return
	}
	if !osSupportsThreads() {
		return
	}
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		live := rtLiveGoroutines()
		if live <= 1 {
			return
		}
		if live == 2 && rtAtomicLoadRelaxed32(&rtSysmonStarted) != 0 {
			// Full Dekker fence pairing with sysmon's rtSysmonParked=1 +
			// rtSysmonCanParkIdle(rtLiveGoroutines() <= 1) check.
			rtAtomicFence()
		}
	}
	if rtAtomicLoadRelaxed32(&rtSysmonStarted) != 0 {
		if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
		return
	}
	if rtAtomicCas32(&rtSysmonStarted, 0, 1) {
		entry := rtAtomicLoadPtr(&rtSysmonEntryPC)
		if entry == nil || !osThreadStart(entry, nil) {
			rtAtomicStoreSeq32(&rtSysmonStarted, 0)
		} else {
			rtAtomicStoreSeq32(&rtSysmonStarted, 2)
		}
	}
}

//go:nosplit
func rtSysmonQuiesceForGC() {
	for rtAtomicLoadSeq32(&rtSysmonInRetake) != 0 {
		rtProcPause()
	}
}

//go:noinline
//go:nosplit
func rtSysmonWake() {
	if !rtAtomicCas32(&rtSysmonParked, 1, 0) {
		return
	}
	rtAtomicXadd32(&rtSysmonFutex, 1)
	if rtSchedStatsOn {
		rtSchedStatIncFutexWake()
	}
	osFutexWake(&rtSysmonFutex, 1)
}

// rtSysmonWakeSpawn wakes sysmon unconditionally (whether parked at 0 Hz or
// sleeping on its active tick timer) to drain delegated clean worker spawns.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtSysmonWakeSpawn() {
	_ = rtAtomicCas32(&rtSysmonParked, 1, 0)
	rtAtomicXadd32(&rtSysmonFutex, 1)
	if rtSchedStatsOn {
		rtSchedStatIncFutexWake()
	}
	osFutexWake(&rtSysmonFutex, 1)
}

// rtSysmonNeedsPoller reports whether netpoll waiters or pending timers lack
// an active poller (netpoll owner or idle M sleeping with a finite timer
// deadline), keeping sysmon awake so rtSysmonKickIdleLocked / rtSysmonTick
// can wake or spawn one.
//
//go:nosplit
func rtSysmonNeedsPoller() bool {
	if rtPollWaiterCount() > 0 && rtAtomicLoadSeq32(&rtNetpollOwner) == 0 {
		return true
	}
	return rtTimerCount() > 0 &&
		rtAtomicLoadSeq32(&rtTimedParkers) == 0 &&
		rtAtomicLoadSeq32(&rtNetpollOwner) == 0
}

// rtSysmonNetpollStalled reports whether netpoll waiters have made zero poll
// progress across a full sysmon tick while no blocking netpoll owner exists.
// Prevents sysmon from waking parked idle workers every 2ms during active
// low-latency socket ping-pong while preserving 2ms stall recovery if all
// running Ms enter long CPU loops or blocking syscalls.
//
//go:nosplit
func rtSysmonNetpollStalled() bool {
	if rtPollWaiterCount() == 0 || rtAtomicLoadSeq32(&rtNetpollOwner) != 0 {
		rtSysmonNetpollObserved = false
		return false
	}
	gen := rtAtomicLoadRelaxed32(&rtNetpollGen)
	if !rtSysmonNetpollObserved || gen != rtSysmonLastNetpollGen {
		rtSysmonLastNetpollGen = gen
		rtSysmonNetpollObserved = true
		return false
	}
	return true
}

// rtSysmonPollerStalled reports whether timers lack any active poller or
// netpoll waiters have stalled without poll progress across a full tick.
//
//go:nosplit
func rtSysmonPollerStalled() bool {
	if rtSysmonNetpollStalled() {
		return true
	}
	return rtTimerCount() > 0 &&
		rtAtomicLoadSeq32(&rtTimedParkers) == 0 &&
		rtAtomicLoadSeq32(&rtNetpollOwner) == 0
}

//go:nosplit
func rtSysmonCanParkIdle() bool {
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 || rtAtomicLoadSeq32(&rtSpawnHandoffCount) != 0 {
		return false
	}
	if rtAtomicLoadSeq32(&rtMultiM) == 0 {
		if rtLiveGoroutines() <= 1 {
			return true
		}
		return !rtPreemptAnyInStepG() && !rtPreemptAnyRunnable() &&
			rtTimerCount() == 0 && rtPollWaiterCount() == 0
	}
	if rtSysmonNeedsPoller() {
		return false
	}
	return rtAtomicLoad64(&rtRunningPMask) == 0 &&
		rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 &&
		!rtAnyPNonEmpty() &&
		rtAtomicLoadRelaxed32(&rtPWaiters) == 0
}

// rtSysmonEntry is the OS thread start routine for the background sysmon thread.
// It intentionally runs without a Go mState (gTLS.m == nil) so it never blocks
// STW GC and never returns on Linux raw-clone threads.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtSysmonEntry(arg unsafe.Pointer) unsafe.Pointer {
	_ = arg
	gTLS.m = nil
	gTLS.curG = nil
	gTLS.gcFrame = nil
	gTLS.suspFrame = nil
	gTLS.closureCtx = nil
	gTLS.p = nil
	gTLS.mcache = nil
	gTLS.preemptFlag = 0
	rtSysmonLoop()
	return nil
}

//go:nosplit
func rtSysmonLoop() {
	sleepNs := rtSysmonMinSleepNs
	idleTicks := 0
	for {
		if rtDSimOn {
			if dsimSysmonShouldPark() {
				if rtAtomicLoadSeq32(&rtSpawnHandoffCount) != 0 {
					rtDrainSpawnHandoffs()
					continue
				}
				seq := rtAtomicLoadSeq32(&rtSysmonFutex)
				if rtAtomicLoadSeq32(&rtSpawnHandoffCount) == 0 && dsimSysmonShouldPark() {
					osFutexWait(&rtSysmonFutex, seq, -1)
				}
				continue
			}
		}
		if rtAtomicLoadSeq32(&rtSpawnHandoffCount) != 0 {
			rtDrainSpawnHandoffs()
			idleTicks = 0
			sleepNs = rtSysmonMinSleepNs
			continue
		}
		if rtSysmonCanParkIdle() {
			if rtAtomicLoadRelaxed32(&rtMultiM) == 0 && idleTicks < 2 {
				idleTicks++
				seq := rtAtomicLoad32(&rtSysmonFutex)
				osFutexWait(&rtSysmonFutex, seq, rtSysmonMinSleepNs)
				continue
			}
			rtAtomicStoreSeq32(&rtSysmonInRetake, 1)
			if rtAtomicLoadSeq32(&gcSTWRequested) == 0 && rtAtomicLoadSeq32(&gcInProgress) == 0 {
				rtPreemptClearAllMs()
			}
			rtAtomicStoreSeq32(&rtSysmonInRetake, 0)
			seq := rtAtomicLoad32(&rtSysmonFutex)
			rtAtomicStoreSeq32(&rtSysmonParked, 1)
			rtAtomicFence()
			if rtSysmonCanParkIdle() && rtAtomicLoad32(&rtSysmonFutex) == seq {
				if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
					osFutexWait(&rtSysmonFutex, seq, rtSysmonMinSleepNs)
					if !rtSysmonCanParkIdle() || rtAtomicLoad32(&rtSysmonFutex) != seq {
						rtAtomicStoreSeq32(&rtSysmonParked, 0)
						idleTicks = 0
						sleepNs = rtSysmonMinSleepNs
						continue
					}
				}
				osFutexWait(&rtSysmonFutex, seq, -1)
			}
			rtAtomicStoreSeq32(&rtSysmonParked, 0)
			idleTicks = 0
			sleepNs = rtSysmonMinSleepNs
			continue
		}
		idleTicks = 0

		seq := rtAtomicLoadSeq32(&rtSysmonFutex)
		if rtAtomicLoadSeq32(&rtSpawnHandoffCount) != 0 {
			rtDrainSpawnHandoffs()
			continue
		}
		osFutexWait(&rtSysmonFutex, seq, sleepNs)
		if rtAtomicLoadSeq32(&rtSpawnHandoffCount) != 0 {
			rtDrainSpawnHandoffs()
		}

		now := osNanotime()
		retook, hasWork := rtSysmonTick(now)
		if retook || hasWork {
			sleepNs = rtSysmonMinSleepNs
		} else if sleepNs < rtSysmonMaxSleepNs {
			sleepNs *= 2
			if sleepNs > rtSysmonMaxSleepNs {
				sleepNs = rtSysmonMaxSleepNs
			}
		}
	}
}

// rtSysmonTick executes one sysmon pass: retakes Ps from long-blocked syscall
// Ms, kicks idle Ps if stranded work or overdue timers exist, and arms
// cooperative loop preemption on Ms stalled in mCStateGo.
//
//go:nosplit
func rtSysmonTick(now int64) (retook, hasWork bool) {
	rtAtomicStoreRelaxed64(&rtSchedClockNs, uint64(now))
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 || rtAtomicLoadSeq32(&gcInProgress) != 0 {
		return false, false
	}
	rtAtomicStoreSeq32(&rtSysmonInRetake, 1)
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 || rtAtomicLoadSeq32(&gcInProgress) != 0 {
		rtAtomicStoreSeq32(&rtSysmonInRetake, 0)
		return false, false
	}
	var kickWake, kickBreak bool
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		retook = rtSysmonScanMs(now)
		kickWake, kickBreak = rtSysmonKickIdleLocked(now)
	}
	if rtPreemptSysmonTick(now) {
		hasWork = true
	}
	rtAtomicStoreSeq32(&rtSysmonInRetake, 0)

	if retook || kickWake {
		if kickWake {
			// Reset stale wake tokens without losing waiters so rtWakeP can issue a fresh wakeup.
			rtAtomicAnd64(&rtWorkerPark, 0xFFFFFFFF00000000)
		}
		rtWakeP()
		hasWork = true
	}
	if kickBreak && rtAtomicLoad32(&rtNetpollOwner) != 0 {
		rtNetpollBreak()
	}
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 && rtAtomicLoadSeq64(&rtExtWaiters) != 0 {
		needExt := rtSysmonNeedsPoller()
		overdueExt := false
		if !needExt && rtExtTimerWaiterCount() > 0 && rtTimerCount() > 0 {
			if next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= now {
				needExt = true
				overdueExt = true
			}
		}
		if needExt {
			if overdueExt {
				rtAtomicAnd64(&rtWorkerPark, 0xFFFFFFFF00000000)
			}
			rtWakeExtPoller()
			hasWork = true
		}
	}
	return retook, hasWork
}

//go:nosplit
func rtSysmonScanMs(now int64) bool {
	np := rtNumProcs()
	retook := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		pp := (*pState)(rtAtomicLoadPtr(&mp.p))
		if (st != mCStateInC && st != mCStateDetachedSTW) || pp == nil {
			mp.sysmonInCSince = 0
			continue
		}
		tick := rtAtomicLoadRelaxed32(&mp.syscallTick)
		if mp.sysmonInCSince == 0 || mp.sysmonSyscallTick != tick {
			mp.sysmonInCSince = now
			mp.sysmonSyscallTick = tick
			continue
		}
		if now-mp.sysmonInCSince < rtSysmonRetakeNs {
			continue
		}
		needRetake := !pRunqEmpty(pp) ||
			rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 ||
			rtAnyPNonEmpty() ||
			rtPollWaiterCount() > 0 ||
			rtTimerCount() > 0 ||
			rtAtomicLoadRelaxed32(&rtPWaiters) > 0 ||
			pp.id >= np
		if needRetake && rtSysmonRetakeOne(mp, st) {
			retook = true
		}
	}
	return retook
}

// rtSysmonRetakeOne atomically transitions mp from mCStateInC (or post-STW
// mCStateDetachedSTW) to mCStateDetachedSysmon BEFORE detaching mp.p
// (single-word atomic protocol), then releases P to idle without blocking on
// STW or thread spawns.
//
//go:nosplit
func rtSysmonRetakeOne(mp *mState, expected int32) bool {
	if expected != mCStateInC && expected != mCStateDetachedSTW {
		return false
	}
	if expected == mCStateInC && rtAtomicLoadRelaxed32(&rtAsymCBarrier) != 0 {
		rtAtomicXadd32(&mp.retakePending, 1)
		rtAtomicOrBit32(&mp.cSlow, mCSlowSysmon)
		if !osAsymBarrier(false) ||
			int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState)))) != mCStateInC {
			rtAtomicAndNotBit32(&mp.cSlow, mCSlowSysmon)
			rtAtomicXadd32(&mp.retakePending, -1)
			return false
		}
		pp := rtClearMP(mp)
		mp.sysmonInCSince = 0
		mp.preemptSinceNs = 0
		rtPreemptClearM(mp)
		if pp != nil {
			if mp.id >= 0 {
				rtAtomicStore32(&mp.inSyscallDetached, 1)
				rtAtomicXadd32(&rtDetachedMs, 1)
			}
			if rtSchedStatsOn {
				rtSchedStatIncSyscallRetake()
			}
			rtReleasePSysmonRetake(mp, pp)
		} else {
			rtAtomicAndNotBit32(&mp.cSlow, mCSlowSysmon)
		}
		rtAtomicXadd32(&mp.retakePending, -1)
		return pp != nil
	}
	rtAtomicXadd32(&mp.retakePending, 1)
	if !rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(expected), uint32(mCStateDetachedSysmon)) {
		rtAtomicXadd32(&mp.retakePending, -1)
		return false
	}
	pp := rtClearMP(mp)
	mp.sysmonInCSince = 0
	mp.preemptSinceNs = 0
	rtPreemptClearM(mp)
	if pp != nil {
		if mp.id >= 0 {
			rtAtomicStore32(&mp.inSyscallDetached, 1)
			rtAtomicXadd32(&rtDetachedMs, 1)
		}
		if rtSchedStatsOn {
			rtSchedStatIncSyscallRetake()
		}
		rtReleasePSysmonRetake(mp, pp)
	}
	rtAtomicXadd32(&mp.retakePending, -1)
	return pp != nil
}

// rtSysmonKickIdleLocked inspects global/idle-P work, stalled running-P work,
// and overdue timers while rtSysmonInRetake is held (preventing concurrent
// GC root scans from racing with rtSysmonLastRunnext writes), returning
// whether the caller should wake idle Ps and/or break netpoll.
//
//go:nosplit
//go:nowritebarrierrec
func rtSysmonKickIdleLocked(now int64) (needWake, overdueTimer bool) {
	if !rtHasIdleP() {
		return false, false
	}
	if rtTimerCount() > 0 {
		if next := rtNextTimerDeadlinePeekNs(); next > 0 && next <= now {
			overdueTimer = true
		}
	}
	staleRunning := false
	rm := rtAtomicLoad64(&rtRunningPMask)
	for m := rm; m != 0; {
		i := rtTrailingZeros64(m)
		m &= m - 1
		if i >= rtMaxP {
			break
		}
		pp := &rtAllP[i]
		rn := rtAtomicLoadPtr(&pp.runnext)
		gen := rtAtomicLoadRelaxed32(&pp.runnextGen)
		qLen := rtAtomicLoad32(&pp.runqTail) - rtAtomicLoad32(&pp.runqHead)
		stuckRunnext := rn != nil && rn == rtSysmonLastRunnext[i] && gen == rtSysmonLastRunnextGen[i]
		rtSysmonLastRunnext[i] = rn
		rtSysmonLastRunnextGen[i] = gen
		if qLen > 0 || stuckRunnext {
			staleRunning = true
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
		}
	}
	hasWork := rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 ||
		rtAnyIdlePHasWork() ||
		staleRunning ||
		rtSysmonPollerStalled()
	if !hasWork && !overdueTimer {
		return false, false
	}
	return true, overdueTimer
}

// rtEnterSyscallEnableMultiMSlow is the cold one-time bootstrap path for
// entersyscall when rtMultiM == 0. Kept noinline so entersyscall stays small
// enough to inline into syscall wrappers and spill minimal registers.
//
//go:noinline
//go:nosplit
func rtEnterSyscallEnableMultiMSlow() {
	if rtLiveGoroutines() > 1 {
		rtEnableMultiMForceIfHooked()
	}
}

// entersyscallblock eagerly detaches mp's P before a known blocking OS wait
// using the single-word atomic mCStateDetachedSysmon + retakePending protocol,
// immediately waking/spawning a replacement M to take over P.
//
//go:nosplit
//go:nowritebarrier
func entersyscallblock() {
	mp := gTLS.m
	if mp == nil {
		return
	}
	if rtMultiM == 0 && rtLiveGoroutines() > 1 {
		rtEnableMultiMForceIfHooked()
	}
	if p := ehActivePanicPtr(); p != nil {
		mp.activePanic = p
	}
	rtAtomicStoreRelaxed32(&mp.syscallTick, rtAtomicLoadRelaxed32(&mp.syscallTick)+1)
	if rtMultiM == 0 {
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
		return
	}
	if mp.id < 0 {
		if rtAtomicLoadPtr(&mp.p) == nil {
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
			return
		}
		rtAtomicXadd32(&mp.retakePending, 1)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateDetachedSysmon))
		pp := rtClearMP(mp)
		if pp != nil {
			rtReleasePDetach(mp, pp)
		}
		rtAtomicXadd32(&mp.retakePending, -1)
		return
	}
	rtAtomicXadd32(&mp.retakePending, 1)
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateDetachedSysmon))
	pp := rtClearMP(mp)
	rtPreemptClearM(mp)
	if pp != nil {
		if mp.id >= 0 {
			rtAtomicStore32(&mp.inSyscallDetached, 1)
			rtAtomicXadd32(&rtDetachedMs, 1)
		}
		rtReleasePDetach(mp, pp)
	}
	rtAtomicXadd32(&mp.retakePending, -1)
}

// rtExitsyscallShouldParkSTW reports whether mp must park for an active STW.
// The STW collector M itself must never park waiting on its own STW cycle.
//
//go:nosplit
//go:nowritebarrierrec
func rtExitsyscallShouldParkSTW(mp *mState) bool {
	return rtAtomicLoadSeq32(&gcSTWRequested) != 0 &&
		unsafe.Pointer(mp) != rtAtomicLoadPtr(&gcCollectorM)
}

// exitsyscallSlow handles slow exits from C/syscalls when fast-path
// CAS(mCStateInC -> mCStateGo) failed due to STW GC or sysmon P retake.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func exitsyscallSlow(mp *mState) {
	for {
		for rtAtomicLoadSeq32(&mp.retakePending) != 0 {
			rtProcPause()
		}
		st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
		if st == mCStateInC {
			if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC), uint32(mCStateGo)) {
				if rtAtomicLoadSeq32(&mp.cSlow) != 0 || rtExitsyscallShouldParkSTW(mp) {
					continue
				}
				break
			}
			continue
		}
		if st == mCStateGo {
			if rtExitsyscallShouldParkSTW(mp) {
				// Park directly on gcSTWSeq without mutating activePanic/stwFP
				// because STW may already be scanning this M after observing InC.
				seq := rtAtomicLoadSeq32(&gcSTWSeq)
				rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
				for rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
					gcSTWWait(seq)
					seq = rtAtomicLoadSeq32(&gcSTWSeq)
				}
				rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateGo))
				continue
			}
			if (rtAtomicLoadSeq32(&mp.cSlow) & mCSlowNeedAcquire) != 0 {
				rtAtomicAndNotBit32(&mp.cSlow, mCSlowNeedAcquire)
			}
			if rtNeedsPForGo(mp) &&
				(rtAtomicLoadSeq32(&mp.inSyscallDetached) != 0 || rtAtomicLoadPtr(&mp.p) == nil) {
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateGo), uint32(mCStateIdle)) {
					rtAtomicAndNotBit32(&mp.cSlow, mCSlowSysmon)
					if rtAtomicXchg32(&mp.inSyscallDetached, 0) != 0 {
						rtAtomicXadd32(&rtDetachedMs, -1)
					}
					rtReacquirePFromSyscall(mp)
					goto haveStateGo
				}
				continue
			} else if !rtNeedsPForGo(mp) && (rtAtomicLoadSeq32(&mp.cSlow)&mCSlowSysmon) != 0 {
				rtAtomicAndNotBit32(&mp.cSlow, mCSlowSysmon)
			}
			// Publish mCStateGo with SeqCst and Dekker re-check gcSTWRequested
			// before returning to Go (covers monotonic asymmetric fast-path exit).
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateGo))
			if rtExitsyscallShouldParkSTW(mp) {
				continue
			}
			break
		}
		if rtExitsyscallShouldParkSTW(mp) {
			seq := rtAtomicLoadSeq32(&gcSTWSeq)
			if rtExitsyscallShouldParkSTW(mp) {
				gcSTWWait(seq)
			}
			continue
		}
		switch st {
		case mCStateDetachedSTW:
			if !rtNeedsPForGo(mp) || rtAtomicLoadPtr(&mp.p) != nil {
				if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateDetachedSTW), uint32(mCStateGo)) {
					if rtExitsyscallShouldParkSTW(mp) {
						continue
					}
					goto haveStateGo
				}
				continue
			}
			if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateDetachedSTW), uint32(mCStateIdle)) {
				if rtAtomicXchg32(&mp.inSyscallDetached, 0) != 0 {
					rtAtomicXadd32(&rtDetachedMs, -1)
				}
				rtReacquirePFromSyscall(mp)
				goto haveStateGo
			}
		case mCStateDetachedSysmon, mCStateDetachedBoth:
			if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(st), uint32(mCStateIdle)) {
				rtAtomicAndNotBit32(&mp.cSlow, mCSlowSysmon|mCSlowNeedAcquire)
				if rtAtomicXchg32(&mp.inSyscallDetached, 0) != 0 {
					rtAtomicXadd32(&rtDetachedMs, -1)
				}
				if rtNeedsPForGo(mp) {
					rtReacquirePFromSyscall(mp)
				} else {
					rtExitIdleM(mp)
				}
				goto haveStateGo
			}
		case mCStateIdle:
			rtAtomicAndNotBit32(&mp.cSlow, mCSlowSysmon|mCSlowNeedAcquire)
			if rtAtomicXchg32(&mp.inSyscallDetached, 0) != 0 {
				rtAtomicXadd32(&rtDetachedMs, -1)
			}
			if rtNeedsPForGo(mp) {
				rtReacquirePFromSyscall(mp)
			} else {
				rtExitIdleM(mp)
			}
			goto haveStateGo
		case mCStateSTWParked:
			seq := rtAtomicLoadSeq32(&gcSTWSeq)
			if rtExitsyscallShouldParkSTW(mp) {
				gcSTWWait(seq)
			}
		}
	}
haveStateGo:
	if rtNeedsPForGo(mp) {
		rtEnsurePForGo(mp)
	} else if mp.id < 0 && rtAtomicLoadPtr(&mp.p) == nil {
		rtAtomicStorePtr(&gTLS.p, nil)
	}
	mp.activePanic = nil
	mp.cbUnwindRoot = nil
}
