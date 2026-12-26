//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// Cooperative Stop-The-World (STW) GC handshake for the M:N runtime.
// Uses the single-state-word atomic CAS protocol across mCStateIdle,
// mCStateInC, mCStateDetachedSTW, mCStateDetachedSysmon, and
// mCStateDetachedBoth, synchronizing with lazy sysmon via rtSysmonInRetake
// and per-M retakePending so STW never waits on blocked/idle threads and no
// mutator can enter Go code while STW is scanning roots or sweeping spans.

var (
	gcSTWRequested uint32  // Atomic: 0=normal, 1=STW active
	gcSTWSeq       uint32  // Atomic futex sequence incremented on STW exit
	gcCollectorM   *mState // Exclusive M running the active STW cycle
)

// gcSTWCheck is the fast-path mutator safepoint poll. Zero overhead when
// rtMultiM == 0 or no STW is requested.
//
//go:nosplit
func gcSTWCheck() {
	if rtMultiM == 0 || rtAtomicLoadRelaxed32(&gcSTWRequested) == 0 {
		return
	}
	if mp := gTLS.m; mp != nil && mp.locks > 0 {
		return
	}
	gcSTWPark()
}

// gcSTWPark parks the current mutator M until the active STW cycle finishes.
// Callers MUST NOT hold any rtMutex when calling gcSTWPark.
//
//go:noinline
//go:nosplit
func gcSTWPark() {
	t := (*tlsState)(tlsPtr())
	mp := t.m
	if mp == nil || mp == gcCollectorM {
		return
	}
	mp.activePanic = ehActivePanicPtr()
	for {
		seq := rtAtomicLoad32(&gcSTWSeq)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
		for rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			osFutexWait(&gcSTWSeq, seq, 1_000_000)
			seq = rtAtomicLoad32(&gcSTWSeq)
		}
		// Dekker re-check (SeqCst store + SeqCst load = STLR + LDAR on arm64):
		// publish mCStateGo before re-reading gcSTWRequested so back-to-back
		// STW #2 cannot observe mCStateSTWParked while this M returns to Go.
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateGo))
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			break
		}
	}
	mp.activePanic = nil
}

// gcStopTheWorld requests STW and waits until every other registered M is
// either parked at mCStateSTWParked or atomically detached at mCStateDetachedSTW.
//
//go:nosplit
func gcStopTheWorld(self *mState) {
	if rtMultiM == 0 {
		return
	}
	gcCollectorM = self
	rtAtomicStoreSeq32(&gcSTWRequested, 1)

	spins := 0
	for {
		allStopped := rtAtomicLoadSeq32(&rtSysmonInRetake) == 0
		if allStopped {
			for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
				if mp == self {
					continue
				}
				st := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
				switch st {
				case mCStateSTWParked, mCStateDetachedSTW, mCStateDetachedBoth:
					continue
				case mCStateIdle:
					if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle), uint32(mCStateDetachedSTW)) {
						continue
					}
					allStopped = false
				case mCStateInC:
					if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC), uint32(mCStateDetachedSTW)) {
						continue
					}
					allStopped = false
				case mCStateDetachedSysmon:
					if rtAtomicLoadSeq32(&mp.retakePending) == 0 &&
						rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateDetachedSysmon), uint32(mCStateDetachedBoth)) {
						continue
					}
					allStopped = false
				default:
					allStopped = false
				}
			}
		}
		if allStopped {
			break
		}
		spins++
		if spins < 64 {
			rtProcPause()
		} else {
			osYield()
		}
	}
	// Acquire fence ensuring all prior mutator memory writes are visible to STW.
	rtAtomicFence()
}

// gcStartTheWorld releases STW and wakes all mutators parked at gcSTWPark,
// rtExitIdleM, or exitsyscall.
//
//go:nosplit
func gcStartTheWorld(self *mState) {
	_ = self
	if rtMultiM == 0 {
		return
	}
	gcCollectorM = nil
	rtAtomicStoreSeq32(&gcSTWRequested, 0)
	rtAtomicXadd32(&gcSTWSeq, 1)
	osFutexWake(&gcSTWSeq, 0x7fffffff)
}

//go:nosplit
func gcScanOneM(mp *mState) {
	if mp == nil {
		return
	}
	if t := mp.tls; t != nil {
		gcScanShadowStack(t.gcFrame)
		if t.suspFrame != nil {
			gcScanCoroFrameChain(t.suspFrame)
		}
		if t.curG != nil {
			gp := (*gcGPrefix)(t.curG)
			if gp.gcFrame != nil && gp.gcFrame != t.gcFrame {
				gcScanShadowStack(gp.gcFrame)
			}
			if gp.rootFrame != nil {
				gcScanCoroFrameChain(gp.rootFrame)
			}
		}
		if t.closureCtx != nil {
			gcShade(t.closureCtx)
		}
	}
	if mp.activePanic != nil {
		ehScanPanicPtr(mp.activePanic)
	}
	if mp.pendingUnwindEx != nil {
		ehScanPanicPtr(mp.pendingUnwindEx)
	}
	if mp.completedRetSize > 0 {
		sz := mp.completedRetSize
		if sz > cframeRetBufBytes {
			sz = cframeRetBufBytes
		}
		gcShadeRangeWords(unsafe.Pointer(&mp.coroRetBuf[0]), sz)
	}
	if mp.cbUnwindRoot != nil {
		gcShade(mp.cbUnwindRoot)
	}
	if mp.mainWaitRoot != nil {
		gcShade(mp.mainWaitRoot)
	}
	if mp.sudogCache != nil {
		gcShade(mp.sudogCache)
	}
}

//go:nosplit
func gcFlushLocalCounters(mp *mState) {
	if mp == nil {
		return
	}
	if lb := mp.localLiveBytes; lb > 0 {
		mp.localLiveBytes = 0
		rtAtomicXadd64(&gcLiveBytes, int64(lb))
	}
	if ta := mp.localTotalAlloc; ta > 0 {
		mp.localTotalAlloc = 0
		rtAtomicXadd64(&gcTotalAlloc, int64(ta))
	}
	if ao := mp.localAllocs; ao > 0 {
		mp.localAllocs = 0
		rtAtomicXadd64(&gcTotalAllocs, int64(ao))
	}
}

//go:nosplit
func gcFlushAllLocalCounters() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if lb := mp.localLiveBytes; lb > 0 {
			mp.localLiveBytes = 0
			gcLiveBytes += lb
		}
		if ta := mp.localTotalAlloc; ta > 0 {
			mp.localTotalAlloc = 0
			gcTotalAlloc += ta
		}
		if ao := mp.localAllocs; ao > 0 {
			mp.localAllocs = 0
			gcTotalAllocs += ao
		}
	}
}
