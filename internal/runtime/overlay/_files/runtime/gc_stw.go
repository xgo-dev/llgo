//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// Cooperative Stop-The-World (STW) GC handshake for the M:N runtime.
// Uses the single-state-word atomic CAS protocol across mCStateIdle,
// mCStateInC, mCStateDetachedSTW, mCStateDetachedSysmon, and
// mCStateDetachedBoth, synchronizing with lazy sysmon via rtSysmonInRetake
// and per-M retakePending so STW never waits on blocked/idle threads and no
// mutator can enter Go code while STW is scanning roots or sweeping spans.

const gcForkSTWWant uint32 = 1 << 31 // Bit 31: STW wants/holds fork gate; bits 0..30: active forks

var (
	gcSTWRequested uint32         // Atomic: 0=normal, 1=STW active
	gcSTWSeq       uint32         // Atomic futex sequence incremented on STW exit
	gcSTWWaiters   uint32         // Atomic count of Ms currently sleeping on gcSTWSeq
	gcForkState    uint32         // Atomic fork/STW gate (bit 31: STW want, bits 0..30: active forks)
	gcForkWaiters  uint32         // Atomic count of Ms waiting on gcForkState in gcBeforeFork
	gcCollectorM   unsafe.Pointer // *mState: exclusive M running the active STW cycle
)

// gcForkEnterSTW atomically raises gcForkSTWWant and drains any in-flight
// BeforeFork..AfterFork calls before STW publishes gcSTWRequested = 1.
//
//go:nosplit
func gcForkEnterSTW() {
	for {
		fst := rtAtomicLoadSeq32(&gcForkState)
		if (fst & gcForkSTWWant) != 0 {
			break
		}
		if rtAtomicCas32(&gcForkState, fst, fst|gcForkSTWWant) {
			break
		}
	}
	for {
		fst := rtAtomicLoadSeq32(&gcForkState)
		if fst == gcForkSTWWant {
			return
		}
		osFutexWait(&gcForkState, fst, 1_000_000)
	}
}

// gcForkLeaveSTW clears gcForkSTWWant after STW releases gcSTWRequested and
// wakes any threads blocked in gcBeforeFork.
//
//go:nosplit
func gcForkLeaveSTW() {
	for {
		fst := rtAtomicLoadSeq32(&gcForkState)
		if (fst & gcForkSTWWant) == 0 {
			break
		}
		if rtAtomicCas32(&gcForkState, fst, fst&^gcForkSTWWant) {
			break
		}
	}
	if rtAtomicLoadSeq32(&gcForkWaiters) != 0 {
		osFutexWake(&gcForkState, 0x7fffffff)
	}
}

// gcBeforeFork serializes fork against GC STW via gcForkState before acquiring
// gcHeapLock and raising mp.locks, eliminating AB-BA overlap between fork and
// STW GC and blocking cooperative preemption across fork..execve.
//
//go:nosplit
func gcBeforeFork() {
	mp := rtCurrentM()
	for {
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			gcSTWPark()
			continue
		}
		fst := rtAtomicLoadSeq32(&gcForkState)
		if (fst & gcForkSTWWant) != 0 {
			// Dekker pair with gcStopTheWorld / gcForkLeaveSTW: publish waiter
			// count before re-checking gcSTWRequested and gcForkState so waking
			// never misses a sleeper while steady-state GCs avoid futex wakes.
			rtAtomicXadd32(&gcForkWaiters, 1)
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				rtAtomicXadd32(&gcForkWaiters, -1)
				gcSTWPark()
			} else {
				if cur := rtAtomicLoadSeq32(&gcForkState); (cur&gcForkSTWWant) != 0 && rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
					osFutexWait(&gcForkState, cur, 100_000)
				}
				rtAtomicXadd32(&gcForkWaiters, -1)
			}
			continue
		}
		if rtAtomicCas32(&gcForkState, fst, fst+1) {
			break
		}
	}
	if mp != nil {
		mp.forkDepth++
		if mp.forkDepth == 1 {
			gcHeapLock.lock()
			mp.forkHeapLocked = 1
		}
		mp.locks++
	}
}

// gcAfterFork releases fork and heap locks in the parent process after fork
// and wakes any STW collector waiting for active forks to drain. Unpaired or
// duplicate calls are safe no-ops and never underflow gcForkState.
//
//go:nosplit
func gcAfterFork() {
	mp := rtCurrentM()
	if mp != nil {
		if mp.forkDepth == 0 {
			return
		}
		mp.forkDepth--
		if mp.forkDepth == 0 && mp.forkHeapLocked != 0 {
			mp.forkHeapLocked = 0
			gcHeapLock.unlock()
		}
		if mp.locks > 0 {
			mp.locks--
		}
	}
	for {
		fst := rtAtomicLoadSeq32(&gcForkState)
		if (fst &^ gcForkSTWWant) == 0 {
			return
		}
		next := fst - 1
		if rtAtomicCas32(&gcForkState, fst, next) {
			if next == gcForkSTWWant {
				osFutexWake(&gcForkState, 0x7fffffff)
			}
			return
		}
	}
}

// gcAfterForkInChild backs syscall.runtime_AfterForkInChild.
// Because the Go linkname contract permits calls from a real CLONE_VM vfork
// child temporarily sharing address space with the parent, this function MUST
// NOT mutate shared runtime globals or parent mState fields, and MUST NOT call
// osFutexWake. gcBeforeFork already guarantees gcSTWRequested == 0 and
// mp.locks >= 1 until execve. For provably isolated Linux COW clones, the
// rawVforkSyscall wrapper invokes gcAfterCOWForkInChild separately.
//
//go:nosplit
//go:norace
func gcAfterForkInChild() {
	_ = rtAtomicLoadRelaxed32(&gcForkState)
}

// gcAfterCOWForkInChild resets STW, fork, preemption, and multi-M runtime state
// in a provably isolated copy-on-write child process (invoked only from Linux
// rawVforkSyscall after stripping CLONE_VFORK|CLONE_VM, including callers such
// as doCheckClonePidfd where BeforeFork did not run). Must not wake parent
// futex queues.
//
// Contract: only gcHeapLock is cleared here; peer parent threads may have held
// other runtime mutexes (rtPollLock, per-P timer locks, sudog/G pool locks) at clone
// time, so child code between clone and execve/exit must remain raw-syscall
// only and never acquire those locks.
//
//go:nosplit
//go:norace
func gcAfterCOWForkInChild() {
	// Capture current M directly from TLS BEFORE clearing rtSingleMainM so
	// single-main-M parents still resolve &gMainM and preserve mp.locks >= 1
	// in the child without invoking rtCurrentMSlow/rtInitMainThread.
	mp := gTLS.m
	if mp == nil && rtAtomicLoadRelaxed32(&rtSingleMainM) != 0 {
		mp = &gMainM
	}
	rtAtomicStoreSeq32(&rtMultiM, 0)
	rtAtomicStoreSeq32(&rtSingleMainM, 0)
	rtAtomicStoreSeq32(&gcForkState, 0)
	rtAtomicStoreSeq32(&gcForkWaiters, 0)
	rtAtomicStoreSeq32(&gcSTWRequested, 0)
	rtAtomicStoreSeq32(&gcInProgress, 0)
	rtAtomicStoreSeq32(&gcPhase, gcPhaseOff)
	gcConcResetAfterCOWFork()
	rtAtomicStorePtr(&gcCollectorM, nil)
	rtAtomicStoreSeq32(&rtPreemptFlag, 0)
	rtAtomicStoreSeq32(&rtSysmonStarted, 0)
	rtAtomicStoreSeq32(&rtSysmonParked, 0)
	rtAtomicStoreSeq32(&rtSysmonInRetake, 0)
	rtAtomicStoreSeq32(&gcHeapLock.state, 0)
	if mp != nil {
		mp.forkDepth = 0
		mp.forkHeapLocked = 0
		if mp.locks <= 0 {
			mp.locks = 1
		}
		rtAtomicStoreSeq32(&mp.cSlow, 0)
		rtAtomicStoreSeq32(&mp.preemptState, rtPreemptStateClear)
		if t := mp.tls; t != nil {
			rtAtomicStoreSeq32(&t.preemptFlag, 0)
		}
	}
}

// gcSTWWait sleeps on gcSTWSeq while STW is active and tracks active STW
// waiters so back-to-back STW cycles yield briefly until waking mutators from
// gcSTWPark, exitsyscall, and rtExitIdleM resume.
//
//go:nosplit
func gcSTWWait(seq uint32) {
	rtAtomicXadd32(&gcSTWWaiters, 1)
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		osFutexWait(&gcSTWSeq, seq, 1_000_000)
	}
	rtAtomicXadd32(&gcSTWWaiters, -1)
}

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
//go:nowritebarrierrec
func gcSTWPark() {
	t := (*tlsState)(tlsPtr())
	mp := t.m
	if mp == nil || unsafe.Pointer(mp) == rtAtomicLoadPtr(&gcCollectorM) {
		return
	}
	hadP := rtNeedsPForGo(mp) && t.curG != nil && rtAtomicLoadPtr(&mp.p) != nil
	mp.activePanic = ehActivePanicPtr()
	for {
		rtSaveSTWFrame(mp)
		seq := rtAtomicLoadSeq32(&gcSTWSeq)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateSTWParked))
		for rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			gcSTWWait(seq)
			seq = rtAtomicLoadSeq32(&gcSTWSeq)
		}
		// Dekker re-check (SeqCst store + SeqCst load = STLR + LDAR on arm64):
		// publish mCStateGo before re-reading gcSTWRequested so back-to-back
		// STW #2 cannot observe mCStateSTWParked while this M returns to Go.
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateGo))
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			break
		}
	}
	rtClearSTWFrame(mp)
	mp.activePanic = nil
	if hadP && mp.locks == 0 && rtAtomicLoadPtr(&mp.p) == nil {
		rtEnsurePForGo(mp)
	}
}

// gcHasWakingMutators reports whether any M other than self is still waking
// from a prior STW cycle (sleeping on gcSTWSeq or still in mCStateSTWParked).
//
//go:nosplit
func gcHasWakingMutators(self *mState) bool {
	if rtAtomicLoad32(&gcSTWWaiters) != 0 {
		return true
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp == self {
			continue
		}
		if rtDSimOn {
			if dsimIsYieldParked(mp) {
				continue
			}
		}
		if int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(&mp.cState)))) == mCStateSTWParked {
			return true
		}
	}
	return false
}

// gcStopTheWorld requests STW and waits until every other registered M is
// either parked at mCStateSTWParked or atomically detached at mCStateDetachedSTW.
//
//go:nosplit
func gcStopTheWorld(self *mState) {
	if rtMultiM == 0 {
		return
	}
	gcForkEnterSTW()
	// If other Ms are still waking from the previous STW wakeup (in gcSTWPark,
	// exitsyscall, or rtExitIdleM), yield briefly before arming the next STW
	// so back-to-back runtime.GC() storms cannot trap mutators across cycles.
	if gcHasWakingMutators(self) {
		deadline := osNanotime() + 200_000
		for i := 0; i < 256 && gcHasWakingMutators(self); i++ {
			osYield()
			if (i&7) == 7 && osNanotime() >= deadline {
				break
			}
		}
	}
	asym := rtAtomicLoadRelaxed32(&rtAsymCBarrier) != 0
	rtAtomicStorePtr(&gcCollectorM, unsafe.Pointer(self))
	rtAtomicStoreSeq32(&gcSTWRequested, 1)
	rtPreemptSetSTW()
	if rtAtomicLoadSeq32(&gcForkWaiters) != 0 {
		osFutexWake(&gcForkState, 0x7fffffff)
	}
	if asym {
		for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
			if mp != self {
				rtAtomicOrBit32(&mp.cSlow, mCSlowSTW)
			}
		}
		_ = osAsymBarrier(false)
	}

	spins := 0
	for {
		allStopped := rtAtomicLoadSeq32(&rtSysmonInRetake) == 0
		needAsymBarrier := false
		if allStopped {
			for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
				if mp == self {
					continue
				}
				if asym && (rtAtomicLoadSeq32(&mp.cSlow)&mCSlowSTW) == 0 {
					rtAtomicOrBit32(&mp.cSlow, mCSlowSTW)
					needAsymBarrier = true
					allStopped = false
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
					if asym {
						if (rtAtomicLoadSeq32(&mp.cSlow) & mCSlowNeedAcquire) == 0 {
							rtAtomicOrBit32(&mp.cSlow, mCSlowNeedAcquire)
						}
						continue
					}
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
		if needAsymBarrier {
			_ = osAsymBarrier(false)
			continue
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
	if asym {
		_ = osAsymBarrier(false)
	}
	// Drain any active SIGPROF handlers before STW root scanning reads rtProfTagsBuf.
	gcProfDrainSTW()
	// Acquire fence ensuring all prior mutator memory writes are visible to STW.
	rtAtomicFence()
}

// gcStartTheWorld releases STW and wakes all mutators parked at gcSTWPark,
// rtExitIdleM, or exitsyscall.
//
//go:nosplit
func gcStartTheWorld(self *mState) {
	if rtMultiM == 0 {
		return
	}
	if rtAtomicLoadRelaxed32(&rtAsymCBarrier) != 0 {
		for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
			if mp != self {
				rtAtomicAndNotBit32(&mp.cSlow, mCSlowSTW)
			}
		}
	}
	rtPreemptClearSTW()
	rtAtomicStorePtr(&gcCollectorM, nil)
	rtAtomicStoreSeq32(&gcSTWRequested, 0)
	gcForkLeaveSTW()
	rtAtomicXadd32(&gcSTWSeq, 1)
	if rtAtomicLoadSeq32(&gcSTWWaiters) != 0 {
		osFutexWake(&gcSTWSeq, 0x7fffffff)
	}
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
		st := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
		if (st == mCStateGo || st == mCStateSTWParked) && t.closureCtx != nil {
			gcShade(t.closureCtx)
		}
	}
	ehScanM(mp)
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
	if mp.firingTimer != nil {
		gcShade(mp.firingTimer)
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
	if rtMultiM == 0 {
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
		return
	}
	if mp.localLiveBytes == 0 && mp.localTotalAlloc == 0 && mp.localAllocs == 0 {
		return
	}
	gcStatsLock.lock()
	seq := mp.tlabSeq
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+1)
	rtAtomicFence()
	if lb := mp.localLiveBytes; lb > 0 {
		gcStoreLocalU64(&mp.localLiveBytes, 0)
		rtAtomicXadd64(&gcLiveBytes, int64(lb))
	}
	if ta := mp.localTotalAlloc; ta > 0 {
		gcStoreLocalU64(&mp.localTotalAlloc, 0)
		rtAtomicXadd64(&gcTotalAlloc, int64(ta))
	}
	if ao := mp.localAllocs; ao > 0 {
		gcStoreLocalU64(&mp.localAllocs, 0)
		rtAtomicXadd64(&gcTotalAllocs, int64(ao))
	}
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
	gcStatsLock.unlock()
}

//go:nosplit
func gcFlushAllLocalCounters() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if lb := mp.localLiveBytes; lb > 0 {
			gcStoreLocalU64(&mp.localLiveBytes, 0)
			rtAtomicXadd64(&gcLiveBytes, int64(lb))
		}
		if ta := mp.localTotalAlloc; ta > 0 {
			gcStoreLocalU64(&mp.localTotalAlloc, 0)
			rtAtomicXadd64(&gcTotalAlloc, int64(ta))
		}
		if ao := mp.localAllocs; ao > 0 {
			gcStoreLocalU64(&mp.localAllocs, 0)
			rtAtomicXadd64(&gcTotalAllocs, int64(ao))
		}
	}
}

// gcEstimateUnusedTLAB returns the total uncommitted bytes and objects sitting
// in mp's active TLAB tails. Callers sampling another live M must synchronize
// through gcReadMStats.
//
//go:nosplit
func gcEstimateUnusedTLAB(mp *mState) (bytes, objs uint64) {
	if mp == nil {
		return 0, 0
	}
	for bin := 0; bin < gcNumBins; bin++ {
		cur := rtAtomicLoadPtr(&mp.tlab[0][bin])
		end := rtAtomicLoadPtr(&mp.tlab[1][bin])
		if cur == nil || end == nil {
			continue
		}
		c := uintptr(cur)
		e := uintptr(end) &^ 1
		if c < e && e-c <= gcSmallSpan64K {
			rem := uint64(e - c)
			elemSz := uint64(gcClassSize(bin >> 1))
			if elemSz > 0 {
				bytes += rem
				objs += rem / elemSz
			}
		}
	}
	return bytes, objs
}

// gcReadMStats samples mp's local allocation counters and uncommitted TLAB
// tails as a single torn-free snapshot via mp.tlabSeq. Caller holds gcStatsLock
// (or runs with rtMultiM == 0).
//
//go:nosplit
func gcReadMStats(mp *mState) (live, totalBytes, totalObjs, unusedBytes, unusedObjs uint64) {
	if mp == nil {
		return 0, 0, 0, 0, 0
	}
	if rtMultiM == 0 {
		ub, uo := gcEstimateUnusedTLAB(mp)
		return mp.localLiveBytes, mp.localTotalAlloc, mp.localAllocs, ub, uo
	}
	for {
		s1 := rtAtomicLoadSeq32(&mp.tlabSeq)
		if s1&1 != 0 {
			rtProcPause()
			continue
		}
		lb := rtAtomicLoad64(&mp.localLiveBytes)
		ta := rtAtomicLoad64(&mp.localTotalAlloc)
		ao := rtAtomicLoad64(&mp.localAllocs)
		ub, uo := gcEstimateUnusedTLAB(mp)
		rtAtomicFence()
		if rtAtomicLoadSeq32(&mp.tlabSeq) == s1 {
			return lb, ta, ao, ub, uo
		}
		rtProcPause()
	}
}

// rtReadGCAllStats captures a single coherent, monotonic snapshot of GC byte
// and object counters across global totals and every registered M under
// gcStatsLock, using each M's tlabSeq to avoid torn TLAB/counter reads.
//
//go:nosplit
func rtReadGCAllStats(live, totalAlloc, totalAllocs, cycles, forced, freed *uint64) {
	gcStatsLock.lock()
	var localLive, localTotal, localAllocs, unusedBytes, unusedObjs uint64
	seenAny := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		lb, ta, ao, ub, uo := gcReadMStats(mp)
		localLive += lb
		localTotal += ta
		localAllocs += ao
		unusedBytes += ub
		unusedObjs += uo
		seenAny = true
	}
	if !seenAny {
		if mp := gTLS.m; mp != nil {
			lb, ta, ao, ub, uo := gcReadMStats(mp)
			localLive += lb
			localTotal += ta
			localAllocs += ao
			unusedBytes += ub
			unusedObjs += uo
		}
	}
	if live != nil {
		tot := rtAtomicLoad64(&gcLiveBytes) + localLive
		if tot >= unusedBytes {
			*live = tot - unusedBytes
		} else {
			*live = 0
		}
	}
	if totalAlloc != nil {
		tot := rtAtomicLoad64(&gcTotalAlloc) + localTotal
		if tot >= unusedBytes {
			*totalAlloc = tot - unusedBytes
		} else {
			*totalAlloc = 0
		}
	}
	if totalAllocs != nil {
		tot := rtAtomicLoad64(&gcTotalAllocs) + localAllocs
		if tot >= unusedObjs {
			*totalAllocs = tot - unusedObjs
		} else {
			*totalAllocs = 0
		}
	}
	if cycles != nil {
		*cycles = rtAtomicLoad64(&gcNumCycles)
	}
	if forced != nil {
		*forced = rtAtomicLoad64(&gcNumForcedCycles)
	}
	if freed != nil {
		*freed = rtAtomicLoad64(&gcFreedObjects)
	}
	gcStatsLock.unlock()
}

//go:nosplit
func rtReadGCStats(live, totalAlloc, cycles, freed *uint64) {
	rtReadGCAllStats(live, totalAlloc, nil, cycles, nil, freed)
}
