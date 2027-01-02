//go:build llgo && !(embedded && gc_nogc)

package runtime

// Unified sweepGen sweep control, idle-span pool management, adaptive GOGC
// trigger pacing, and GC cycle entrypoints.

const (
	gcMinTargetNative       uint64 = 4 << 20  // 4 MiB minimum trigger on native (matches Go runtime floor)
	gcMinTargetFreestanding uint64 = 64 << 10 // 64 KiB minimum trigger on Wasm/freestanding

	gcIdleWarmMinBytes          uint64 = 4 << 20       // 4 MiB hot churn headroom on native OS
	gcIdleWarmMaxBytes          uint64 = 64 << 20      // 64 MiB warm cap (scales with live * GOGC; drops on burst collapse)
	gcIdleAgedFloorByte         uint64 = 512 << 10     // 512 KiB steady-state floor after sustained idle period
	gcIdleAgeMinNs              int64  = 2_000_000_000 // Retain warm idle spans within budget for 2s unless forced/pressured
	gcIdleWarmMinFreestanding   uint64 = 32 << 10      // 32 KiB bounded idle headroom on compact bare metal
	gcIdleWarmMaxFreestanding   uint64 = 32 << 10      // 32 KiB hard warm cap
	gcIdleAgedFloorFreestanding uint64 = 8 << 10       // 8 KiB steady-state floor after >=2 idle cycles
	gcScavGroupCap              uint32 = 32            // Cap per-cycle madvise count to keep latency smooth
	gcDeadDetachSpans           uint32 = 64            // Compact gcSpanIdx and unmap dead spans in groups of 64 spans
	gcDeadDetachBytes           uint64 = 4 << 20       // Or every 4 MiB of dead spans
	gcAssistFullSpanCap         int    = 64            // Max consecutive full spans swept per single refill call
	gcBgSweepSliceCap           int    = 16            // Spans swept per background worker slice before re-checking runq
)

var (
	// Frequently updated allocation counters (isolated on their own cache line
	// from read-mostly GC control state to avoid cross-core false sharing).
	gcLiveBytes       uint64 // Live allocated heap bytes
	gcTotalAlloc      uint64 // Cumulative allocated bytes
	gcTotalAllocs     uint64 // Cumulative allocated objects
	_gcCounterPad     [128]byte
	gcStatsLock       rtMutex // Leaf lock serializing per-M counter flushes, TLAB rollbacks, and MemStats reads
	gcFreedObjects    uint64  // Atomic cumulative reclaimed objects
	gcNumCycles       uint64  // Atomic completed GC cycles
	gcNumForcedCycles uint64  // Atomic completed forced GC cycles (runtime.GC / debug.FreeOSMemory)
	gcOSHeapBytes     uint64  // Mapped OS bytes across active GC spans
	gcLiveSpans       uint64  // Active small + large spans
	gcFreedSpans      uint64  // Cumulative empty spans reclaimed
	gcNextTarget      uint64  // Next automatic GC trigger threshold in bytes
	gcPercentVal      int64
	gcPercentSet      bool
	gcInProgress      uint32
	gcHeapCapacity    uintptr // bare-metal heap window; 0 on hosts/unbounded
	gcDeadSpans       *gcSpan
	gcDeadSpanBytes   uint64
	gcDeadSpanCount   uint32
	gcSweepTrimForced uint64 // Last gcNumForcedCycles observed by idle-span trim (protected by gcHeapLock)

	// Unified sweepGen concurrent sweep state machine.
	gcSweepGen            uint32 = 2 // Atomic even generation; flipped += 2 in O(1) inside STW
	gcUnsweptSmallMask    uint64     // Atomic bitmask over 48 small bins with unswept spans in old parity
	gcUnsweptLargeFlag    uint32     // Atomic: 1 iff gcLargeAll[oldIdx] is non-empty
	gcSweepInFlight       uint32     // Atomic count of spans currently being swept outside gcHeapLock
	gcSweepIdleTrimNeeded uint32     // Atomic: 1 once STW flips sweepGen until end-of-cycle idle trim runs
	gcSweepBgActive       uint32     // Atomic: 1 while a background sweep worker holds a slice
	gcMarksClean          uint32     // Atomic: 1 once all spans are swept with markBits == 0
	gcCycleMarkedBytes    uint64     // Atomic exact marked live bytes accumulated during active mark cycle
)

//go:nosplit
func gcSweepCurIdx(sg uint32) int { return int((sg >> 1) & 1) }

//go:nosplit
func gcSweepOldIdx(sg uint32) int { return int(((sg >> 1) & 1) ^ 1) }

//go:nosplit
func gcHasPendingSweepWork() bool {
	return rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) != 0 ||
		rtAtomicLoadRelaxed32(&gcUnsweptLargeFlag) != 0 ||
		rtAtomicLoadRelaxed32(&gcSweepInFlight) != 0 ||
		rtAtomicLoadRelaxed32(&gcSweepIdleTrimNeeded) != 0
}

//go:nosplit
func gcHasPendingBgSweep() bool {
	if rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseOff {
		return false
	}
	if rtAtomicLoadRelaxed32(&gcSweepBgActive) != 0 {
		return false
	}
	return rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) != 0 ||
		rtAtomicLoadRelaxed32(&gcUnsweptLargeFlag) != 0 ||
		rtAtomicLoadRelaxed32(&gcSweepIdleTrimNeeded) != 0
}

//go:nosplit
func gcIdleWarmBudget() uint64 {
	pct := gcEffectivePercent()
	live := rtAtomicLoad64(&gcLiveBytes)
	var budget uint64
	if pct > 0 {
		const maxU64 = ^uint64(0)
		p := uint64(pct)
		if live > maxU64/p {
			budget = gcIdleWarmMaxBytes
		} else {
			budget = (live * p) / 100
		}
	} else {
		budget = live >> 1
	}
	minWarm, maxWarm := gcIdleWarmMinBytes, gcIdleWarmMaxBytes
	if gcCompactSmallSpanBytes != 0 {
		minWarm, maxWarm = gcIdleWarmMinFreestanding, gcIdleWarmMaxFreestanding
	}
	if budget < minWarm {
		budget = minWarm
	}
	if budget > maxWarm {
		budget = maxWarm
	}
	return gcMemLimitClampIdleBudgetLocked(budget)
}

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
		base := rtAtomicLoad64(&gcMarkedBytes)
		if base == 0 && rtAtomicLoad64(&gcNumCycles) == 0 {
			base = live
		}
		pct := uint64(curPct)
		var growth uint64
		if base > maxU64/pct {
			growth = maxU64
		} else {
			growth = (base * pct) / 100
		}
		if base > maxU64-growth {
			target = maxU64
		} else {
			target = base + growth
		}
		if minT := gcMinTarget(); target < minT {
			target = minT
		}
	}
	gcApplyMemLimitTriggerLocked(live, target)
}

// gcHeapOverCapacity reports whether the bounded bare-metal window is close
// enough to exhaustion that a collection should run regardless of gcNextTarget.
//
//go:nosplit
func gcHeapOverCapacity() bool {
	return gcHeapCapacity != 0 && gcOSHeapBytes+cframeOSBytes+8*1024 > uint64(gcHeapCapacity)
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
	heapFull := gcHeapOverCapacity()
	if live > maxU64-add || live+add >= target || heapFull {
		if !heapFull && gcLimiterShouldDefer(live, add) {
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
	gcDeadSpanCount++
}

//go:nosplit
//go:nowritebarrierrec
func gcReleaseSmallSpan(sp *gcSpan) {
	rtAtomicStore32(&sp.active, 0)
	sp.nalloc = 0
	sp.freeCur = 0
	sp.dirty = 1
	sp.idleCycles = 0
	sp.idleSinceNs = 0
	sp.scavenged = 0
	if gcCompactSmallSpanBytes == 0 {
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
		return
	}
	if sp.spanBytes == gcSmallSpan4K && gcIdleSmall4KCount < gcBaremetalIdle4KCap {
		sp.poolNext = gcIdleSmall4K
		gcIdleSmall4K = sp
		gcIdleSmall4KCount++
		return
	}
	if sp.spanBytes == gcSmallSpan16K && gcIdleSmall16KCount < gcBaremetalIdle16KCap {
		sp.poolNext = gcIdleSmall16K
		gcIdleSmall16K = sp
		gcIdleSmall16KCount++
		return
	}
	if sp.spanBytes == gcSmallSpan64K && gcIdleSmall64KCount < gcBaremetalIdle64KCap {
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
		gcDeadSpanCount = 0
		return nil
	}
	gcDeadSpans = nil
	gcDeadSpanBytes = 0
	gcDeadSpanCount = 0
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

// gcFreeDetachedSpansNoSTW returns dead spans to the OS outside gcHeapLock
// without hitting STW safepoints (safe from rtAllocZeroed, ReadMemStats, and
// pre-handoff allocator paths).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcFreeDetachedSpansNoSTW(deadList *gcSpan) {
	if deadList == nil {
		return
	}
	var tail *gcSpan
	for sp := deadList; sp != nil; sp = sp.poolNext {
		osFreePages(sp.base, sp.spanBytes)
		tail = sp
	}
	gcHeapLock.lock()
	tail.poolNext = gcFreeSpanHdrs
	gcFreeSpanHdrs = deadList
	gcHeapLock.unlock()
}

// gcFreeDetachedSpansUnlocked returns dead spans to the OS outside gcHeapLock/STW.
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

// gcScavengeDetachedSpansUnlocked runs madvise/MEM_RESET outside gcHeapLock/STW
// without parking for STW so idle spans return before any subsequent STW/FreeOSMemory.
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
		} else if sp.spanBytes == gcSmallSpan4K {
			sp.poolNext = gcIdleSmall4K
			gcIdleSmall4K = sp
			gcIdleSmall4KCount++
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

// gcDrainIdleSpans moves all pooled idle spans onto gcDeadSpans.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcDrainIdleSpans() {
	gcDrainIdleSpanList(&gcIdleSmall4K)
	gcIdleSmall4KCount = 0
	gcDrainIdleSpanList(&gcIdleSmall16K)
	gcIdleSmall16KCount = 0
	gcDrainIdleSpanList(&gcIdleSmall64K)
	gcIdleSmall64KCount = 0
	gcDrainIdleLargeLocked()
}

// gcScavengeAllIdleUnlocked finishes any remaining unswept spans, drains all
// idle spans under gcHeapLock, and returns their pages to the OS strictly
// OUTSIDE gcHeapLock (used by debug.FreeOSMemory).
//
//go:nosplit
func gcScavengeAllIdleUnlocked() {
	gcSweepAllRemainingSTW()
	gcHeapLock.lock()
	var deadList *gcSpan
	if rtAtomicLoad32(&gcPhase) == gcPhaseOff {
		gcDrainIdleSpans()
		deadList = gcDetachDeadSpansLocked()
	}
	gcHeapLock.unlock()
	gcFreeDetachedSpansUnlocked(deadList)
	gcDrainSmallArenasUnlocked()
}

// gcTrimIdlePoolLocked applies adaptive warm-headroom trimming and time-aware
// idle-span aging to one idle span list once a sweep cycle completes. Spans
// exceeding warmBudget are always released immediately; spans within warmBudget
// remain warm during high-frequency automatic GC until idle for gcIdleAgeMinNs
// (or immediately on forced GC / GOMEMLIMIT pressure).
//
//go:nosplit
//go:nowritebarrierrec
func gcTrimIdlePoolLocked(head **gcSpan, warmBudget, agedFloor uint64, scavOut *gcSpan, scavCount uint32, now int64, ageNow bool) (uint32, uint64, uint64, *gcSpan, uint32) {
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
		aged := ageNow || now == 0 || (sp.idleSinceNs > 0 && now >= sp.idleSinceNs && now-sp.idleSinceNs >= gcIdleAgeMinNs)
		if sp.idleCycles == 0 {
			warmBudget -= sz
			sp.idleCycles = 1
			sp.idleSinceNs = now
		} else if !aged {
			warmBudget -= sz
		} else if sp.idleCycles >= 2 {
			if agedFloor < sz {
				gcQueueDeadSpan(sp)
				sp = next
				continue
			}
			agedFloor -= sz
			warmBudget -= sz
		} else {
			if agedFloor >= sz {
				agedFloor -= sz
				warmBudget -= sz
				sp.idleCycles++
			} else if gcIsNativeOS() && sp.scavenged == 0 && scavCount < gcScavGroupCap {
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

// gcStartSweepSTW flips gcSweepGen in O(1) inside STW so all spans from the
// completed mark cycle become lazily and concurrently sweepable immediately
// after gcStartTheWorld without scanning, zeroing, or freeing spans inside STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcStartSweepSTW() {
	gcFlushAllTLABs()
	for b := 0; b < gcNumBins; b++ {
		gcCentral[b].partial = nil
	}

	// Exact post-mark live bytes computed during marking.
	marked := rtAtomicLoad64(&gcCycleMarkedBytes)
	curLive := rtAtomicLoad64(&gcLiveBytes)
	if marked > curLive {
		marked = curLive
	}
	rtAtomicStore64(&gcLiveBytes, marked)
	rtAtomicStore64(&gcMarkedBytes, marked)

	nextSG := rtAtomicLoad32(&gcSweepGen) + 2
	oldIdx := gcSweepOldIdx(nextSG)
	var mask uint64
	for b := 0; b < gcNumBins; b++ {
		if gcCentral[b].all[oldIdx] != nil {
			mask |= uint64(1) << uint(b)
		}
	}
	rtAtomicStore64(&gcUnsweptSmallMask, mask)
	if gcLargeAll[oldIdx] != nil {
		rtAtomicStore32(&gcUnsweptLargeFlag, 1)
	} else {
		rtAtomicStore32(&gcUnsweptLargeFlag, 0)
	}
	rtAtomicStore32(&gcSweepInFlight, 0)
	rtAtomicStore32(&gcSweepIdleTrimNeeded, 1)
	rtAtomicStore32(&gcMarksClean, 0)
	// SeqCst publication establishes release/acquire happens-before from STW
	// (and all stopped mutators) to every concurrent sweeper loading gcSweepGen.
	rtAtomicStoreSeq32(&gcSweepGen, nextSG)
}

// rtGCBeginMarkLocked enters gcPhaseMark assuming gcInProgress == 1 is
// already held by the caller.
//
//go:nosplit
//go:nowritebarrierrec
func rtGCBeginMarkLocked() {
	gcSweepAllRemaining()
	rtSysmonQuiesceForGC()
	gcFlushAllTLABs()
	rtAtomicStore64(&gcCycleMarkedBytes, 0)
	rtAtomicStoreSeq32(&gcPhase, gcPhaseMark)
	if rtAtomicXchg32(&gcMarksClean, 0) == 0 {
		gcClearAllMarks()
	}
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

// rtGCEndMarkAndSweep drains write-barrier marks, processes finalizers, starts
// sweep, updates pacer thresholds, and completes sweep (used by standalone WB tests).
//
//go:nosplit
func rtGCEndMarkAndSweep() {
	rtGCEndMarkAndSweepImpl(false, 0)
	gcSweepAllRemaining()
}

// gcFinishMarkAndSweepHooks drains residual mark work and runs the ordered
// post-mark cleanup hooks inside STW right before entering sweep.
//
//go:nosplit
//go:nowritebarrierrec
func gcFinishMarkAndSweepHooks() {
	gcDrainMarkStack()
	if gcCheckmarkEnabled {
		gcCheckmarkVerifySTW()
	}
	weakSweepClear()
	gcProcessFinalizers()
	gcSynctestSweep()
	gcStackObjReset()
	gcMProfSweep()
}

//go:nosplit
//go:nowritebarrierrec
func rtGCEndMarkAndSweepImpl(forced bool, startNs int64) {
	if rtAtomicLoad32(&gcInProgress) == 0 || rtAtomicLoad32(&gcPhase) != gcPhaseMark {
		return
	}
	gcFinishMarkAndSweepHooks()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseSweep)
	gcStartSweepSTW()
	extraMarks := gcMarkDetachExtraChunks()
	allGPtr, allGOSB := rtAllGDetachOS()
	rtAtomicStoreSeq32(&gcPhase, gcPhaseOff)
	gcRecordCycleEnd(forced)
	if startNs > 0 {
		gcLimiterRecordCycle(startNs, osNanotime(), rtAtomicLoad64(&gcNumCycles), forced)
	}
	gcUpdateTrigger()
	rtAtomicStoreSeq32(&gcInProgress, 0)
	gcMarkFreeDetachedChunks(extraMarks)
	rtAllGFreeDetachedOS(allGPtr, allGOSB)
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
			if fromExplicit {
				gcSweepAllRemaining()
			}
			gcScheduleFinalizers()
			return
		} else {
			rtAtomicStoreSeq32(&gcInProgress, 0)
		}
	}

	rtInvokeOptionalBoolHook(&gcHookCollectMultiM, fromExplicit)
}

//go:nosplit
func gcCollect() { gcCollectImpl(false) }

//go:nosplit
func rtRunGC() {
	prevQueued := gcFinQueuedSnapshot()
	gcCollectImpl(true)
	gcSweepAllRemainingSTW()
	for rtAtomicLoadSeq32(&gcScavengeInFlight) != 0 {
		gcSTWCheck()
		gcConcYield(rtCurrentM())
	}
	gcWaitFinalizersAfterGC(prevQueued)
}
