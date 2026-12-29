//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Worker OS thread exit (LockOSThread exit semantics), safe mState slot
// recycling, and time-slice-bounded runnext inheritance.

var gcWorkerMExitedHead uintptr // Recycled *mState already linked in rtAllM (protected by gcWorkerMLock)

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
	gcWorkerMLock.lock()
	mp.pWaitNext = gcWorkerMExitedHead
	gcWorkerMExitedHead = uintptr(unsafe.Pointer(mp))
	gcWorkerMLock.unlock()
}

// rtPopRecycledWorkerM pops and resets a previously exited worker mState
// already linked in rtAllM, keeping id, allNext, registered, cState, and
// tlabSeq intact so concurrent rtAllM walkers and GC stats readers stay safe.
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

	mp.isMain = false
	mp.spinning = false
	mp.activeLoop = false
	mp.inWorkerLoop = false
	mp.lockedThread = 0
	mp.locks = 0
	mp.forkDepth = 0
	mp.forkHeapLocked = 0
	mp.exitAfterG = 0
	mp.preemptStepDepth = 0
	mp.oldP = nil
	rtAtomicStoreRelaxed32(&mp.parkFutex, 0)
	mp.schedPollTicks = 0
	rtAtomicStoreRelaxed32(&mp.syscallTick, 0)
	mp.sysmonSyscallTick = 0
	rtAtomicStoreSeq32(&mp.retakePending, 0)
	rtAtomicStoreSeq32(&mp.inSyscallDetached, 0)
	mp.sysmonInCSince = 0
	rtAtomicStoreRelaxed32(&mp.preemptRunSeq, 0)
	rtAtomicStoreSeq32(&mp.preemptState, rtPreemptStateClear)
	rtAtomicStoreRelaxed32(&mp.preemptInStepG, 0)
	mp.preemptLastSeq = 0
	mp.preemptSinceNs = 0
	mp.goidCache = 0
	mp.goidCacheEnd = 0
	mp.stackLo = 0
	mp.stackHi = 0
	mp.tlabCharged = 0
	mp.poolPinP = 0
	mp.poolPinDepth = 0
	mp.completedRetSize = 0
	rtAtomicStoreSeq32(&mp.cSlow, 0)
	rtAtomicStoreSeq32(&mp.tlsGate, 0)
	return mp
}

// rtExitWorkerMPrepare drains all per-M caches, releases P, and closes
// mp.tlsGate before rtWorkerEntry publishes mCStateIdle.
//
//go:noinline
//go:nosplit
func rtExitWorkerMPrepare(mp *mState) {
	if mp == nil || mp.isMain || mp.id <= 0 {
		return
	}
	rtStopSpinning(mp, false)
	rtPreemptClearM(mp)
	mp.preemptInStepG = 0
	mp.preemptSinceNs = 0
	mp.lockedThread = 0
	mp.exitAfterG = 0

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

	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	rtWorkerClearTLS(mp)
}

// rtExitWorkerMFinish runs after rtWorkerEntry publishes mCStateIdle: waits
// out any in-flight STW/sysmon pass that could still hold the prior mp.tls,
// decrements rtActiveWorkers, wakes replacements, and recycles mp.
//
//go:noinline
//go:nosplit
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
	rtRecycleExitedWorkerM(mp)
}
