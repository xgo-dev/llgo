//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Worker OS thread exit (LockOSThread exit semantics), safe mState slot
// recycling, and time-slice-bounded runnext inheritance.

var (
	gcWorkerMExitedHead uintptr // Recycled *mState already linked in rtAllM (protected by gcWorkerMLock)
	rtSpawnHandoffLock  rtMutex // Protects rtSpawnHandoffHead
	rtSpawnHandoffHead  uintptr // Unstarted *mState awaiting clean OS spawn on sysmon (linked via mp.pWaitNext)
	rtSpawnHandoffCount uint32  // Atomic count of queued clean-spawn handoffs
)

// rtCallerMustHandoffSpawn reports whether the current OS thread may carry
// user-modified OS thread state (LockOSThread active, exiting a locked worker
// M, or foreign C thread) and must delegate worker creation to the clean
// sysmon template thread instead of cloning directly.
//
//go:nosplit
//go:nowritebarrierrec
func rtCallerMustHandoffSpawn() bool {
	curM := gTLS.m
	if curM == nil {
		return false
	}
	return curM.lockedThread != 0 || curM.exitAfterG != 0 || curM.id < 0
}

// rtSpawnHandoffPush queues an allocated, unstarted worker mState for the
// clean sysmon template thread to start via osThreadStart.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtSpawnHandoffPush(mp *mState) bool {
	// Require rtSysmonStarted == 2 (sysmon OS thread confirmed started) so an
	// in-flight/failed osThreadStart or test-suppressed sysmon (state 1) never
	// strands an unstarted worker mState in rtSpawnHandoffHead and leaks
	// rtSpawningMs.
	if mp == nil || rtAtomicLoadSeq32(&rtSysmonStarted) != 2 {
		return false
	}
	rtSpawnHandoffLock.lock()
	mp.pWaitNext = rtSpawnHandoffHead
	rtSpawnHandoffHead = uintptr(unsafe.Pointer(mp))
	rtAtomicXadd32(&rtSpawnHandoffCount, 1)
	rtSpawnHandoffLock.unlock()
	rtSysmonWakeSpawn()
	return true
}

// rtStartWorkerMThread starts a worker OS thread directly from a clean thread,
// or delegates through sysmon when the caller is locked, exiting a locked G,
// or a foreign C thread.
//
//go:nosplit
//go:nowritebarrierrec
func rtStartWorkerMThread(entry unsafe.Pointer, mp *mState) bool {
	if rtDSimOn {
		dsimPreSpawnWorker(mp)
	}
	var ok bool
	if rtCallerMustHandoffSpawn() {
		ok = rtSpawnHandoffPush(mp)
	} else {
		ok = osThreadStart(entry, unsafe.Pointer(mp))
	}
	if rtDSimOn {
		if ok {
			dsimWaitWorkerSpawned(mp)
		} else {
			dsimCancelSpawnWorker(mp)
		}
	}
	return ok
}

// rtDrainSpawnHandoffs runs exclusively on the clean sysmon template thread
// (gTLS.m == nil) so delegated worker threads never inherit tainted OS thread
// state (such as Linux unshare(CLONE_FS) / chdir) from locked or exiting Ms.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtDrainSpawnHandoffs() {
	entry := rtAtomicLoadPtr(&rtWorkerEntryPC)
	for {
		rtSpawnHandoffLock.lock()
		head := rtSpawnHandoffHead
		if head == 0 {
			rtSpawnHandoffLock.unlock()
			return
		}
		mp := (*mState)(unsafe.Pointer(head))
		rtSpawnHandoffHead = mp.pWaitNext
		mp.pWaitNext = 0
		rtAtomicXadd32(&rtSpawnHandoffCount, -1)
		rtSpawnHandoffLock.unlock()

		if entry == nil || !osThreadStart(entry, unsafe.Pointer(mp)) {
			if rtDSimOn {
				dsimCancelSpawnWorker(mp)
			}
			rtFreeUnstartedWorkerM(mp)
			rtAtomicXadd32(&rtActiveWorkers, -1)
			rtAtomicXadd32(&rtSpawningMs, -1)
		}
	}
}

// rtRunnextSliceAllows reports whether pp.runnext may inherit the current time
// slice while pp's FIFO runq is non-empty. Reads sysmon's lock-free monotonic
// clock rtSchedClockNs so pRunqGet makes zero function calls, falling back to
// hop-count capping before sysmon's first tick or on clockless targets.
//
//go:nosplit
func rtRunnextSliceAllows(pp *pState) bool {
	now := int64(rtAtomicLoadRelaxed64(&rtSchedClockNs))
	if now == 0 {
		return pp.runnextStreak < runnextStreakCap
	}
	start := pp.runnextSliceStart
	if start == 0 {
		pp.runnextSliceStart = now
		return true
	}
	if now-start < rtRunnextQuantumNs {
		return true
	}
	pp.runnextSliceStart = 0
	return false
}

// rtWorkerClearTLS closes mp.tlsGate (1->0, waiting out any pinned remote
// reader in state 2) and clears mp.tls before a worker OS thread terminates.
//
//go:nosplit
//go:nowritebarrierrec
func rtWorkerClearTLS(mp *mState) {
	if mp == nil || mp.id <= 0 {
		return
	}
	for {
		st := rtAtomicLoadSeq32(&mp.tlsGate)
		if st == 0 {
			break
		}
		if st == 2 {
			rtProcPause()
			continue
		}
		if rtAtomicCas32(&mp.tlsGate, 1, 0) {
			break
		}
	}
	rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)), nil)
}

// rtRecycleExitedWorkerM pushes an exited, STW-quiesced worker mState onto
// gcWorkerMExitedHead (linked via mp.pWaitNext, which is unused on exited Ms)
// without unlinking mp from rtAllM or modifying mp.allNext / mp.id / mp.tlabSeq.
//
//go:nosplit
//go:nowritebarrierrec
func rtRecycleExitedWorkerM(mp *mState) {
	if mp == nil || mp.id <= 0 || !mp.registered {
		return
	}
	lockM := gTLS.m
	if lockM == mp {
		lockM = nil
	}
	gcWorkerMLock.lockWithM(lockM)
	mp.pWaitNext = gcWorkerMExitedHead
	gcWorkerMExitedHead = uintptr(unsafe.Pointer(mp))
	gcWorkerMLock.unlockWithM(lockM)
}

// rtPopRecycledWorkerM pops a previously exited worker mState already linked
// in rtAllM, keeping id, allNext, registered, cState, and tlabSeq intact so
// concurrent rtAllM walkers and GC STW passes never race with non-atomic resets.
// All non-atomic per-M fields (including GC/STW-scanned fields such as stackLo,
// stackHi, tlabCharged, poolPinP, poolPinDepth, and completedRetSize) are
// cleared in rtExitWorkerMPrepare before publishing mCStateIdle (and oldP /
// exitAfterG in rtExitWorkerMFinish before recycling).
//
//go:nosplit
//go:nowritebarrierrec
func rtPopRecycledWorkerM() *mState {
	gcWorkerMLock.lock()
	if gcWorkerMExitedHead == 0 {
		gcWorkerMLock.unlock()
		return nil
	}
	mp := (*mState)(unsafe.Pointer(gcWorkerMExitedHead))
	gcWorkerMExitedHead = mp.pWaitNext
	mp.pWaitNext = 0
	mp.pWaitPrev = 0
	gcWorkerMLock.unlock()

	rtAtomicStoreRelaxed32(&mp.parkFutex, 0)
	rtAtomicStoreRelaxed32(&mp.syscallTick, 0)
	rtAtomicStoreSeq32(&mp.retakePending, 0)
	rtAtomicStoreSeq32(&mp.inSyscallDetached, 0)
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, 0)
	rtAtomicStoreSeq32(&mp.preemptState, rtPreemptStateClear)
	rtAtomicStoreRelaxed32(&mp.preemptInStepG, 0)
	rtAtomicAndNotBit32(&mp.cSlow, ^uint32(mCSlowSTW))
	rtAtomicStoreSeq32(&mp.tlsGate, 0)
	return mp
}

// rtExitWorkerMPrepare drains all per-M caches, zeroes non-atomic per-M fields
// before publishing mCStateIdle so subsequent STW passes and recycled-M pops
// cannot race, releases P, and closes mp.tlsGate.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtExitWorkerMPrepare(mp *mState) {
	if mp == nil || mp.isMain || mp.id <= 0 {
		return
	}
	rtStopSpinning(mp, false)
	rtPreemptClearM(mp)
	rtAtomicStoreRelaxed32(&mp.preemptInStepG, 0)
	mp.lockedThread = 0
	// Keep mp.exitAfterG == 1 through rtExitWorkerMFinish so any rtWakeP
	// spawn delegates to the clean sysmon template thread rather than cloning
	// from this exiting tainted OS thread.

	gcExtDrainMCaches(mp)
	ehWrapRelease(mp)
	mp.ehPanic = nil
	mp.ehSlot = nil
	mp.activePanic = nil
	mp.pendingUnwindEx = nil
	mp.cbUnwindRoot = nil
	mp.mainWaitRoot = nil
	mp.firingTimer = nil
	mp.completedRetSize = 0
	mp.stackLo = 0
	mp.stackHi = 0
	mp.tlabCharged = 0
	mp.poolPinP = 0
	mp.poolPinDepth = 0

	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	mp.spinning = false
	mp.activeLoop = false
	mp.inWorkerLoop = false
	mp.locks = 0
	mp.forkDepth = 0
	mp.forkHeapLocked = 0
	mp.preemptStepDepth = 0
	mp.schedPollTicks = 0
	mp.goidCache = 0
	mp.goidCacheEnd = 0
	rtWorkerClearTLS(mp)
}

// rtExitWorkerMFinish runs after rtWorkerEntry publishes mCStateIdle: waits
// out any in-flight STW/sysmon pass that could still hold the prior mp.tls,
// decrements rtActiveWorkers, wakes replacements, and recycles mp.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtExitWorkerMFinish(mp *mState) {
	if mp == nil || mp.isMain || mp.id <= 0 {
		return
	}
	rtAtomicFence()
	for rtAtomicLoadSeq32(&gcSTWRequested) != 0 ||
		rtAtomicLoadSeq32(&gcInProgress) != 0 ||
		rtAtomicLoadSeq32(&rtSysmonInRetake) != 0 {
		osYield()
	}

	mp.oldP = nil
	rtAtomicXadd32(&rtActiveWorkers, -1)
	rtAtomicFence()
	if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty() ||
		rtPollWaiterCount() > 0 || rtTimerCount() > 0 ||
		rtAtomicLoadRelaxed32(&rtNeedWorkerMs) > 0 ||
		rtAtomicLoadRelaxed32(&rtPWaiters) > 0 {
		rtWakeP()
	}
	rtNotifyMainIfAllIdle()
	mp.exitAfterG = 0
	rtRecycleExitedWorkerM(mp)
}
