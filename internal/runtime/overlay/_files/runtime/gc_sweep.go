//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Pure-Go sweep, span reclamation, adaptive GOGC trigger pacing, and
// multi-M cooperative STW GC entrypoints.

const (
	gcMinTargetNative       uint64 = 4 << 20  // 4 MiB minimum trigger on native (matches Go runtime floor)
	gcMinTargetFreestanding uint64 = 64 << 10 // 64 KiB minimum trigger on Wasm/freestanding

	gcIdleWarmMinBytes  uint64 = 4 << 20   // 4 MiB hot churn headroom on native OS
	gcIdleWarmMaxBytes  uint64 = 64 << 20  // 64 MiB warm cap (scales with live * GOGC; drops on burst collapse)
	gcIdleAgedFloorByte uint64 = 512 << 10 // 512 KiB steady-state floor after >=2 idle cycles
	gcScavBatchCap      uint32 = 32        // Cap per-cycle madvise batch so STW #2 never stalls
)

var (
	// Frequently updated allocation counters (isolated on their own cache line
	// from read-mostly GC control state to avoid cross-core false sharing).
	gcLiveBytes       uint64 // Live allocated heap bytes
	gcTotalAlloc      uint64 // Cumulative allocated bytes
	gcTotalAllocs     uint64 // Cumulative allocated objects
	_gcCounterPad     [128]byte
	gcStatsLock       rtMutex // Leaf lock serializing per-M counter flushes, TLAB rollbacks, and MemStats reads
	gcFreedObjects    uint64  // Cumulative reclaimed objects
	gcNumCycles       uint64  // Completed GC cycles
	gcNumForcedCycles uint64  // Completed forced GC cycles (runtime.GC / debug.FreeOSMemory)
	gcOSHeapBytes     uint64  // Mapped OS bytes across active GC spans
	gcLiveSpans       uint64  // Active small + large spans
	gcFreedSpans      uint64  // Cumulative empty spans reclaimed
	gcNextTarget      uint64  // Next automatic GC trigger threshold in bytes
	gcPercentVal      int64
	gcPercentSet      bool
	gcInProgress      uint32
	gcDeadSpans       *gcSpan
	gcDeadSpanBytes   uint64
)

//go:nosplit
func gcUpdateTrigger() {
	const maxU64 = ^uint64(0)
	live := rtAtomicLoad64(&gcLiveBytes)
	curPct := gcEffectivePercent()
	var target uint64
	if curPct < 0 {
		target = maxU64
	} else if curPct == 0 {
		if live < maxU64 {
			target = live + 1
		} else {
			target = maxU64
		}
	} else {
		pct := uint64(curPct)
		var growth uint64
		if live > maxU64/pct {
			growth = maxU64
		} else {
			growth = (live * pct) / 100
		}
		if live > maxU64-growth {
			target = maxU64
		} else {
			target = live + growth
		}
		minT := gcMinTarget()
		if target < minT {
			target = minT
		}
	}
	gcApplyMemLimitTriggerLocked(live, target)
}

//go:nosplit
func gcMaybeTrigger(allocBytes uintptr) {
	if rtAtomicLoad32(&gcPhase) != gcPhaseOff {
		gcSTWCheck()
		return
	}
	target := rtAtomicLoad64(&gcNextTarget)
	if target == 0 {
		gcHeapLock.lock()
		if gcNextTarget == 0 {
			gcUpdateTrigger()
		}
		target = gcNextTarget
		gcHeapLock.unlock()
	}
	const maxU64 = ^uint64(0)
	if target == maxU64 {
		return
	}
	live := rtAtomicLoad64(&gcLiveBytes)
	add := uint64(allocBytes)
	if live > maxU64-add || live+add >= target {
		if gcLimiterShouldDefer(live, add) {
			return
		}
		gcCollect()
	} else if rtAtomicLoadRelaxed32(&gcInProgress) != 0 {
		gcSTWCheck()
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcQueueDeadSpan(sp *gcSpan) {
	sp.dead = 1
	sp.poolNext = gcDeadSpans
	gcDeadSpans = sp
	gcDeadSpanBytes += uint64(sp.spanBytes)
}

//go:nosplit
//go:nowritebarrierrec
func gcReleaseSmallSpan(sp *gcSpan) {
	rtAtomicStore32(&sp.active, 0)
	sp.nalloc = 0
	sp.freeCur = 0
	sp.dirty = 1
	sp.idleCycles = 0
	sp.scavenged = 0
	if !gcIsNativeOS() {
		if sp.spanBytes == gcSmallSpan16K {
			sp.poolNext = gcIdleSmall16K
			gcIdleSmall16K = sp
			gcIdleSmall16KCount++
		} else {
			sp.poolNext = gcIdleSmall64K
			gcIdleSmall64K = sp
			gcIdleSmall64KCount++
		}
		return
	}
	if sp.spanBytes == gcSmallSpan16K && gcIdleSmall16KCount < gcNativeIdle16KCap {
		sp.poolNext = gcIdleSmall16K
		gcIdleSmall16K = sp
		gcIdleSmall16KCount++
		return
	}
	if sp.spanBytes == gcSmallSpan64K && gcIdleSmall64KCount < gcNativeIdle64KCap {
		sp.poolNext = gcIdleSmall64K
		gcIdleSmall64K = sp
		gcIdleSmall64KCount++
		return
	}
	gcQueueDeadSpan(sp)
}

//go:nosplit
//go:nowritebarrierrec
func gcDrainIdleSpanList(head **gcSpan) {
	for *head != nil {
		sp := *head
		*head = sp.poolNext
		sp.poolNext = nil
		gcQueueDeadSpan(sp)
	}
}

// gcDetachDeadSpansLocked compacts gcSpanIdx, decrements gcOSHeapBytes for all
// queued dead spans, and returns the detached span list so osFreePages runs
// strictly OUTSIDE gcHeapLock and OUTSIDE STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcDetachDeadSpansLocked() *gcSpan {
	deadList := gcDeadSpans
	if deadList == nil {
		gcDeadSpanBytes = 0
		return nil
	}
	gcDeadSpans = nil
	gcDeadSpanBytes = 0
	gcCompactSpanIdx()
	for sp := deadList; sp != nil; sp = sp.poolNext {
		bytes := uint64(sp.spanBytes)
		if gcOSHeapBytes >= bytes {
			gcOSHeapBytes -= bytes
		} else {
			gcOSHeapBytes = 0
		}
	}
	return deadList
}

// gcFreeDetachedSpansUnlocked returns detached dead spans to the OS strictly
// OUTSIDE gcHeapLock and OUTSIDE STW, then splices the freed gcSpan headers
// back onto gcFreeSpanHdrs under a brief gcHeapLock acquisition.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcFreeDetachedSpansUnlocked(deadList *gcSpan) {
	if deadList == nil {
		return
	}
	var tail *gcSpan
	for sp := deadList; sp != nil; sp = sp.poolNext {
		osFreePages(sp.base, sp.spanBytes)
		tail = sp
		if mp := gTLS.m; mp == nil || mp.locks == 0 {
			gcSTWCheck()
		}
	}
	gcHeapLock.lock()
	tail.poolNext = gcFreeSpanHdrs
	gcFreeSpanHdrs = deadList
	gcHeapLock.unlock()
}

// gcScavengeDetachedSpansUnlocked issues OS madvise/MEM_RESET reclamation on
// idle spans strictly OUTSIDE gcHeapLock and OUTSIDE STW, then returns them to
// gcIdleSmall16K/gcIdleSmall64K under a brief gcHeapLock acquisition. Does not
// park for STW while spans are detached so no subsequent STW/FreeOSMemory can
// observe missing idle spans.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcScavengeDetachedSpansUnlocked(scavList *gcSpan) {
	if scavList == nil {
		return
	}
	for sp := scavList; sp != nil; sp = sp.poolNext {
		osScavengePages(sp.base, sp.spanBytes)
		sp.scavenged = 1
		sp.dirty = 1
	}
	gcHeapLock.lock()
	for sp := scavList; sp != nil; {
		next := sp.poolNext
		sp.poolNext = nil
		if sp.kind == gcSpanLarge {
			gcPushIdleLargeLocked(sp)
		} else if sp.spanBytes == gcSmallSpan16K {
			sp.poolNext = gcIdleSmall16K
			gcIdleSmall16K = sp
			gcIdleSmall16KCount++
		} else {
			sp.poolNext = gcIdleSmall64K
			gcIdleSmall64K = sp
			gcIdleSmall64KCount++
		}
		sp = next
	}
	gcHeapLock.unlock()
}

// gcDrainNativeIdleSpans moves all pooled idle spans onto gcDeadSpans.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcDrainNativeIdleSpans() {
	gcDrainIdleSpanList(&gcIdleSmall16K)
	gcIdleSmall16KCount = 0
	gcDrainIdleSpanList(&gcIdleSmall64K)
	gcIdleSmall64KCount = 0
	gcDrainIdleLargeLocked()
}

// gcScavengeAllIdleUnlocked drains all idle spans under gcHeapLock and returns
// their pages to the OS strictly OUTSIDE gcHeapLock (used by debug.FreeOSMemory).
//
//go:nosplit
func gcScavengeAllIdleUnlocked() {
	gcHeapLock.lock()
	var deadList *gcSpan
	if rtAtomicLoad32(&gcPhase) == gcPhaseOff {
		gcDrainNativeIdleSpans()
		deadList = gcDetachDeadSpansLocked()
	}
	gcHeapLock.unlock()
	gcFreeDetachedSpansUnlocked(deadList)
}

// gcTrimIdlePoolLocked applies adaptive warm-headroom trimming and idle-cycle
// aging to one idle span list during STW sweep. Excess or aged (>= 2 cycles)
// idle spans are queued onto gcDeadSpans for unlocked osFreePages; single-cycle
// idle spans beyond the steady-state floor are detached onto scavOut for
// unlocked osScavengePages. Parameters are passed and returned by value so
// zero stack variables escape inside //go:nosplit gcSweepAll.
//
//go:nosplit
//go:nowritebarrierrec
func gcTrimIdlePoolLocked(head **gcSpan, warmBudget, agedFloor uint64, scavOut *gcSpan, scavCount uint32) (uint32, uint64, uint64, *gcSpan, uint32) {
	var keepHead, keepTail *gcSpan
	var kept uint32
	for sp := *head; sp != nil; {
		next := sp.poolNext
		sp.poolNext = nil
		sz := uint64(sp.spanBytes)
		if warmBudget < sz {
			gcQueueDeadSpan(sp)
			sp = next
			continue
		}
		if sp.idleCycles >= 2 {
			if agedFloor < sz {
				gcQueueDeadSpan(sp)
				sp = next
				continue
			}
			agedFloor -= sz
			warmBudget -= sz
		} else if sp.idleCycles == 1 {
			if agedFloor >= sz {
				agedFloor -= sz
				warmBudget -= sz
				sp.idleCycles++
			} else if sp.scavenged == 0 && scavCount < gcScavBatchCap {
				warmBudget -= sz
				sp.idleCycles++
				sp.poolNext = scavOut
				scavOut = sp
				scavCount++
				sp = next
				continue
			} else {
				warmBudget -= sz
				sp.idleCycles++
			}
		} else {
			warmBudget -= sz
			sp.idleCycles = 1
		}
		if keepTail == nil {
			keepHead = sp
		} else {
			keepTail.poolNext = sp
		}
		keepTail = sp
		kept++
		sp = next
	}
	*head = keepHead
	return kept, warmBudget, agedFloor, scavOut, scavCount
}

// gcSweepAll sweeps all small and large spans during STW without performing
// any OS page-free or madvise syscalls. Returns detached (deadList, scavList)
// for unlocked OS memory reclamation after gcStartTheWorld.
//
//go:nosplit
//go:nowritebarrierrec
func gcSweepAll() (*gcSpan, *gcSpan) {
	gcFlushAllTLABs()
	for c := 0; c < gcNumSizeClasses; c++ {
		gcPartialSpans[c][0] = nil
		gcPartialSpans[c][1] = nil
	}

	// 1. Sweep all small spans: fast-reclaim 100%-dead spans without per-slot
	//    zeroing, scrub only dead slots of surviving partial spans, and push
	//    partial spans onto the class partial list.
	for sp := gcSmallSpans; sp != nil; {
		next := sp.allNext
		sp.partPrev = nil
		sp.partNext = nil
		sp.inPartial = 0

		var anyMarked uint64
		for w := uint8(0); w < sp.bitmapW; w++ {
			anyMarked |= sp.markBits[w]
		}
		if anyMarked == 0 {
			if sp.nalloc > 0 {
				freed := sp.nalloc
				gcFreedObjects += uint64(freed)
				freedBytes := uint64(freed) * uint64(sp.elemSize)
				if gcLiveBytes >= freedBytes {
					gcLiveBytes -= freedBytes
				} else {
					gcLiveBytes = 0
				}
				sp.nalloc = 0
			}
			for w := uint8(0); w < sp.bitmapW; w++ {
				sp.allocBits[w] = 0
			}
			gcUnlinkSpan(&gcSmallSpans, sp)
			gcReleaseSmallSpan(sp)
			if gcLiveSpans > 0 {
				gcLiveSpans--
			}
			gcFreedSpans++
			sp = next
			continue
		}

		var freed uint16
		firstFreed := sp.nelems
		for w := uint8(0); w < sp.bitmapW; w++ {
			marked := sp.markBits[w]
			dead := sp.allocBits[w] &^ marked
			sp.allocBits[w] = marked
			sp.markBits[w] = 0
			for dead != 0 {
				bit := gcTrailingZeros64(dead)
				dead &^= uint64(1) << uint64(bit)
				slotIdx := (uint16(w) << 6) + bit
				memclrNoHeapPointers(unsafe.Add(sp.base, uintptr(slotIdx)*sp.elemSize), sp.elemSize)
				freed++
				if slotIdx < firstFreed {
					firstFreed = slotIdx
				}
			}
		}

		if freed > 0 {
			if sp.nalloc >= freed {
				sp.nalloc -= freed
			} else {
				sp.nalloc = 0
			}
			gcFreedObjects += uint64(freed)
			freedBytes := uint64(freed) * uint64(sp.elemSize)
			if gcLiveBytes >= freedBytes {
				gcLiveBytes -= freedBytes
			} else {
				gcLiveBytes = 0
			}
		}

		if sp.nalloc == 0 {
			gcUnlinkSpan(&gcSmallSpans, sp)
			gcReleaseSmallSpan(sp)
			if gcLiveSpans > 0 {
				gcLiveSpans--
			}
			gcFreedSpans++
		} else if sp.nalloc < sp.nelems {
			if sp.dirty != 0 {
				if uintptr(sp.bumpCur) < uintptr(sp.bumpEnd) {
					memclrNoHeapPointers(sp.bumpCur, uintptr(sp.bumpEnd)-uintptr(sp.bumpCur))
				}
				sp.dirty = 0
			}
			sp.bumpCur = nil
			sp.bumpEnd = nil
			if freed > 0 && firstFreed < sp.freeCur {
				sp.freeCur = firstFreed
			} else if sp.freeCur >= sp.nelems {
				sp.freeCur = 0
			}
			gcPushPartialSpan(sp)
		}
		sp = next
	}

	// 2. Sweep all large spans: recycle eligible dead spans into gcIdleLarge
	//    and queue oversized/overflow spans for batch unregistration.
	for sp := gcLargeSpans; sp != nil; {
		next := sp.allNext
		marked := (sp.markBits[0] & 1) != 0
		sp.markBits[0] = 0
		if !marked {
			sp.allocBits[0] = 0
			sp.nalloc = 0
			gcFreedObjects++
			bytes := sp.spanBytes
			if gcLiveBytes >= uint64(bytes) {
				gcLiveBytes -= uint64(bytes)
			} else {
				gcLiveBytes = 0
			}
			gcUnlinkSpan(&gcLargeSpans, sp)
			gcReleaseLargeSpan(sp)
			if gcLiveSpans > 0 {
				gcLiveSpans--
			}
			gcFreedSpans++
		}
		sp = next
	}

	var scavList *gcSpan
	if gcIsNativeOS() {
		warmBudget := gcIdleWarmBudget()
		if gcLiveBytes == 0 || warmBudget == 0 {
			gcDrainNativeIdleSpans()
		} else {
			agedFloor := gcIdleAgedFloorByte
			if gcMemLimitUnderPressureLocked() {
				agedFloor = 0
			} else if agedFloor > warmBudget {
				agedFloor = warmBudget
			}
			var scavCount uint32
			warmBudget, agedFloor, scavList, scavCount = gcTrimIdleLargeLocked(warmBudget, agedFloor, scavList, scavCount)
			gcIdleSmall64KCount, warmBudget, agedFloor, scavList, scavCount = gcTrimIdlePoolLocked(&gcIdleSmall64K, warmBudget, agedFloor, scavList, scavCount)
			gcIdleSmall16KCount, _, _, scavList, _ = gcTrimIdlePoolLocked(&gcIdleSmall16K, warmBudget, agedFloor, scavList, scavCount)
		}
	}
	return gcDetachDeadSpansLocked(), scavList
}

// rtGCBeginMarkLocked enters gcPhaseMark assuming gcInProgress == 1 is
// already held by the caller.
//
//go:nosplit
//go:nowritebarrierrec
func rtGCBeginMarkLocked() {
	rtSysmonQuiesceForGC()
	gcFlushAllTLABs()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseMark)
	gcClearAllMarks()
	gcMarkReset()
	gcScanAllRoots()
	gcDrainMarkStack()
}

// rtGCBeginMark enters gcPhaseMark, flushes all TLAB tails, scans all roots,
// and drains the initial gray mark stack (used by standalone WB tests).
//
//go:nosplit
func rtGCBeginMark() {
	if rtMultiM == 0 && gcInProgress != 0 {
		return
	}
	rtAtomicStoreSeq32(&gcInProgress, 1)
	rtGCBeginMarkLocked()
}

// rtGCEndMarkAndSweep drains any objects shaded by write barriers during the
// mark window, processes unreachable SetFinalizer/AddCleanup registrations via
// gcProcessFinalizers (resurrecting SetFinalizer targets before sweep), sweeps
// all spans, updates pacer thresholds, and releases detached OS pages outside
// gcHeapLock.
//
//go:nosplit
func rtGCEndMarkAndSweep() {
	rtGCEndMarkAndSweepImpl(false, 0)
}

//go:nosplit
//go:nowritebarrierrec
func rtGCEndMarkAndSweepImpl(forced bool, startNs int64) {
	if rtAtomicLoad32(&gcInProgress) == 0 || rtAtomicLoad32(&gcPhase) != gcPhaseMark {
		return
	}
	gcDrainMarkStack()
	weakSweepClear()
	gcProcessFinalizers()
	gcStackObjReset()
	gcMProfSweep()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)
	deadList, scavList := gcSweepAll()
	extraMarks := gcMarkDetachExtraChunks()
	allGPtr, allGOSB := rtAllGDetachOS()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseOff)
	gcNumCycles++
	if forced {
		rtAtomicXadd64(&gcNumForcedCycles, 1)
	}
	if startNs > 0 {
		gcLimiterRecordCycle(startNs, osNanotime(), gcNumCycles, forced)
	}
	gcUpdateTrigger()
	rtAtomicStoreSeq32(&gcInProgress, 0)
	gcMarkFreeDetachedChunks(extraMarks)
	rtAllGFreeDetachedOS(allGPtr, allGOSB)
	gcFreeDetachedSpansUnlocked(deadList)
	gcScavengeDetachedSpansUnlocked(scavList)
}

var (
	gcPoolCleanup func()
)

//go:nosplit
//go:nowritebarrierrec
func gcCollectImpl(fromExplicit bool) {
	if mp := gTLS.m; mp != nil && mp.locks > 0 {
		return
	}
	if rtAtomicLoadSeq32(&rtMultiM) == 0 {
		// Atomically claim gcInProgress (0 -> 1) and Dekker re-check rtMultiM
		// so gcExtEnableMultiM (which claims 0 -> 2) cannot flip rtMultiM
		// concurrently with a non-STW single-M GC cycle.
		if !rtAtomicCas32(&gcInProgress, 0, 1) {
			for rtAtomicLoadSeq32(&gcInProgress) == 2 {
				rtProcPause()
			}
			if rtAtomicLoadSeq32(&rtMultiM) == 0 {
				return
			}
		} else if rtAtomicLoadSeq32(&rtMultiM) == 0 {
			if gcPoolCleanup != nil && !rtHasAnyProcPin() {
				prevCtx := gTLS.closureCtx
				gcPoolCleanup()
				gTLS.closureCtx = prevCtx
			}
			startNs := osNanotime()
			rtGCBeginMarkLocked()
			rtGCEndMarkAndSweepImpl(fromExplicit, startNs)
			gcScheduleFinalizers()
			return
		} else {
			rtAtomicStoreSeq32(&gcInProgress, 0)
		}
	}

	// Multi-M concurrent tri-color mark cycle (short STW1 -> concurrent mark ->
	// short STW2 + sweep) on multi-core hosted targets (GOMAXPROCS > 1).
	self := rtCurrentM()
	for {
		if st := rtAtomicLoadSeq32(&gcConcState); st != gcConcIdle {
			if !fromExplicit {
				gcConcWaitSTWWindow()
				return
			}
			seq := rtAtomicLoadSeq32(&gcConcCycleSeq)
			if rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
				gcDriveAndWaitConcurrentCycle(self, seq)
			}
			continue
		}
		if !gcCanRunConcurrentMark() {
			break
		}
		if !rtAtomicCas32(&gcConcState, gcConcIdle, gcConcSetup) {
			if !fromExplicit {
				gcConcWaitSTWWindow()
				return
			}
			continue
		}
		cycleSeq := rtAtomicLoadSeq32(&gcConcCycleSeq)
		gcConcPrepareBeforeSTW1()
		for !rtAtomicCas32(&gcInProgress, 0, 1) {
			if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
				gcSTWPark()
			} else {
				osYield()
			}
		}
		startNs := osNanotime()
		prevPanic := self.activePanic
		self.activePanic = ehActivePanicPtr()
		gcStopTheWorld(self)
		gcFlushAllTLABs()
		if gcPoolCleanup != nil && !rtHasAnyProcPin() {
			prevCtx := gTLS.closureCtx
			gcPoolCleanup()
			gTLS.closureCtx = prevCtx
		}
		extraMarks := gcConcSetupMarkSTW(self, startNs, fromExplicit)
		gcStartTheWorld(self)
		self.activePanic = prevPanic
		rtAtomicStoreSeq32(&gcInProgress, 0)
		gcConcPostSTW1(self, extraMarks, cycleSeq, fromExplicit)
		return
	}

	// Multi-M cooperative STW fallback (GOMAXPROCS == 1 or non-concurrent target).
	for !rtAtomicCas32(&gcInProgress, 0, 1) {
		parked := false
		spins := 0
		for rtAtomicLoad32(&gcInProgress) != 0 {
			if rtAtomicLoad32(&gcSTWRequested) != 0 {
				gcSTWPark()
				parked = true
				break
			}
			spins++
			if spins&63 == 0 {
				osYield()
			} else {
				rtProcPause()
			}
		}
		if !fromExplicit {
			if parked || rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
				return
			}
			// Another collector cleared gcInProgress without us parking (e.g.
			// right after gcStartTheWorld or a multi-M transition). Only retry
			// collecting if the live heap still meets the active trigger.
			target := rtAtomicLoad64(&gcNextTarget)
			if target == ^uint64(0) || rtAtomicLoad64(&gcLiveBytes) < target {
				return
			}
		}
	}
	if rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
		rtAtomicStoreSeq32(&gcInProgress, 0)
		if fromExplicit {
			gcCollectImpl(true)
		}
		return
	}

	startNs := osNanotime()
	self.activePanic = ehActivePanicPtr()
	gcStopTheWorld(self)

	// All other Ms are stopped outside all runtime locks.
	gcFlushAllTLABs()
	if gcPoolCleanup != nil && !rtHasAnyProcPin() {
		prevCtx := gTLS.closureCtx
		gcPoolCleanup()
		gTLS.closureCtx = prevCtx
	}
	rtAtomicStoreSeq32(&gcPhase, gcPhaseMark)
	gcClearAllMarks()
	gcMarkReset()
	gcScanAllRoots()
	gcDrainMarkStack()
	weakSweepClear()
	gcProcessFinalizers()
	gcStackObjReset()
	gcMProfSweep()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)
	deadList, scavList := gcSweepAll()
	extraMarks := gcMarkDetachExtraChunks()
	allGPtr, allGOSB := rtAllGDetachOS()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseOff)
	gcNumCycles++
	if fromExplicit {
		rtAtomicXadd64(&gcNumForcedCycles, 1)
	}
	gcLimiterRecordCycle(startNs, osNanotime(), gcNumCycles, fromExplicit)
	gcUpdateTrigger()

	gcStartTheWorld(self)
	self.activePanic = nil
	rtAtomicStore32(&gcInProgress, 0)

	// Return dead spans, mark chunks, allG buffers, and scavenged spans outside STW.
	gcMarkFreeDetachedChunks(extraMarks)
	rtAllGFreeDetachedOS(allGPtr, allGOSB)
	gcFreeDetachedSpansUnlocked(deadList)
	gcScavengeDetachedSpansUnlocked(scavList)
	gcScheduleFinalizers()
}

//go:nosplit
func gcCollect() { gcCollectImpl(false) }

//go:nosplit
func rtRunGC() {
	prevQueued := gcFinQueuedSnapshot()
	gcCollectImpl(true)
	gcWaitFinalizersAfterGC(prevQueued)
}
