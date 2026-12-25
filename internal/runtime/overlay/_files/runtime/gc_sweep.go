//go:build llgo

package runtime

import "unsafe"

// Pure-Go sweep, span reclamation, adaptive GOGC trigger pacing, and GC
// statistics / collection entrypoints.

const (
	gcMinTargetNative       uint64 = 4 << 20  // 4 MiB minimum trigger on native (matches Go runtime floor)
	gcMinTargetFreestanding uint64 = 64 << 10 // 64 KiB minimum trigger on Wasm/freestanding
)

var (
	gcLiveBytes    uint64 // Live allocated heap bytes
	gcTotalAlloc   uint64 // Cumulative allocated bytes
	gcFreedObjects uint64 // Cumulative reclaimed objects
	gcTotalAllocs  uint64 // Cumulative allocated objects
	gcNumCycles    uint64 // Completed GC cycles
	gcOSHeapBytes  uint64 // Mapped OS bytes across active GC spans
	gcLiveSpans    uint64 // Active small + large spans
	gcFreedSpans   uint64 // Cumulative empty spans reclaimed
	gcNextTarget   uint64 // Next automatic GC trigger threshold in bytes
	gcPercentVal   int64
	gcPercentSet   bool
	gcInProgress   uint32
	gcDeadSpans    *gcSpan
)

//go:nosplit
func gcEffectivePercent() int64 {
	if !gcPercentSet {
		return 100
	}
	return gcPercentVal
}

//go:nosplit
func gcMinTarget() uint64 {
	if gcIsNativeOS() {
		return gcMinTargetNative
	}
	return gcMinTargetFreestanding
}

//go:nosplit
func gcUpdateTrigger() {
	const maxU64 = ^uint64(0)
	curPct := gcEffectivePercent()
	if curPct < 0 {
		gcNextTarget = maxU64
		return
	}
	if curPct == 0 {
		if gcLiveBytes < maxU64 {
			gcNextTarget = gcLiveBytes + 1
		} else {
			gcNextTarget = maxU64
		}
		return
	}
	pct := uint64(curPct)
	var growth uint64
	if gcLiveBytes > maxU64/pct {
		growth = maxU64
	} else {
		growth = (gcLiveBytes * pct) / 100
	}
	var target uint64
	if gcLiveBytes > maxU64-growth {
		target = maxU64
	} else {
		target = gcLiveBytes + growth
	}
	minT := gcMinTarget()
	if target < minT {
		target = minT
	}
	gcNextTarget = target
}

//go:nosplit
func gcMaybeTrigger(allocBytes uintptr) {
	if gcInProgress != 0 || gcPhase != gcPhaseOff {
		return
	}
	if gcNextTarget == 0 {
		gcUpdateTrigger()
	}
	const maxU64 = ^uint64(0)
	if gcNextTarget == maxU64 {
		return
	}
	add := uint64(allocBytes)
	if gcLiveBytes > maxU64-add || gcLiveBytes+add >= gcNextTarget {
		gcCollect()
	}
}

//go:nosplit
func gcQueueDeadSpan(sp *gcSpan) {
	sp.dead = 1
	sp.poolNext = gcDeadSpans
	gcDeadSpans = sp
}

//go:nosplit
func gcReleaseSmallSpan(sp *gcSpan) {
	sp.nalloc = 0
	sp.freeCur = 0
	if !gcIsNativeOS() {
		// Freestanding/Wasm: always recycle (stays registered with allocBits == 0).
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
func gcDrainIdleSpanList(head **gcSpan) {
	for *head != nil {
		sp := *head
		*head = sp.poolNext
		sp.poolNext = nil
		gcQueueDeadSpan(sp)
	}
}

//go:nosplit
func gcFreeDeadSpans() {
	deadList := gcDeadSpans
	if deadList == nil {
		return
	}
	gcDeadSpans = nil
	gcCompactSpanIdx()
	for sp := deadList; sp != nil; {
		next := sp.poolNext
		sp.poolNext = nil
		bytes := sp.spanBytes
		osFreePages(sp.base, bytes)
		if gcOSHeapBytes >= uint64(bytes) {
			gcOSHeapBytes -= uint64(bytes)
		} else {
			gcOSHeapBytes = 0
		}
		gcFreeSpanHdr(sp)
		sp = next
	}
}

//go:nosplit
func gcDrainNativeIdleSpans() {
	gcDrainIdleSpanList(&gcIdleSmall16K)
	gcIdleSmall16KCount = 0
	gcDrainIdleSpanList(&gcIdleSmall64K)
	gcIdleSmall64KCount = 0
}

//go:nosplit
func gcSweepAll() {
	for c := 0; c < gcNumSizeClasses; c++ {
		gcActiveSpan[c][0] = nil
		gcActiveSpan[c][1] = nil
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

	// 2. Sweep all large spans: queue unmarked large spans for batch unregistration.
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
			gcQueueDeadSpan(sp)
			if gcLiveSpans > 0 {
				gcLiveSpans--
			}
			gcFreedSpans++
		}
		sp = next
	}

	if gcIsNativeOS() && gcLiveBytes == 0 {
		gcDrainNativeIdleSpans()
	}
	gcFreeDeadSpans()
}

// rtGCBeginMark enters gcPhaseMark, scans all roots, and drains the initial
// gray mark stack. Pair with rtGCEndMarkAndSweep (used internally by gcCollect
// and available for testing hybrid write barriers during the mark window).
//
//go:nosplit
func rtGCBeginMark() {
	if gcInProgress != 0 {
		return
	}
	gcInProgress = 1
	gcPhase = gcPhaseMark
	gcClearAllMarks()
	gcMarkReset()
	gcScanAllRoots()
	gcDrainMarkStack()
}

// rtGCEndMarkAndSweep drains any objects shaded by write barriers during the
// mark window, processes unreachable SetFinalizer/AddCleanup registrations via
// gcProcessFinalizers (resurrecting SetFinalizer targets before sweep), sweeps
// all spans, releases overflow mark chunks, and updates pacer thresholds.
//
//go:nosplit
func rtGCEndMarkAndSweep() {
	if gcInProgress == 0 || gcPhase != gcPhaseMark {
		return
	}
	gcDrainMarkStack()
	gcProcessFinalizers()
	gcPhase = gcPhaseSweep
	gcSweepAll()
	gcPhase = gcPhaseOff
	gcMarkReleaseExtraChunks()
	gcNumCycles++
	gcUpdateTrigger()
	gcInProgress = 0
}

var (
	gcPoolCleanup func()
	syncPinDepth  int
)

//go:nosplit
func gcCollectImpl(fromExplicit bool) {
	if gcInProgress != 0 {
		return
	}
	// Run sync.Pool cleanup before mark begins when no goroutine is inside a
	// pinned sync.Pool section; gcInProgress=1 blocks any re-entrant trigger,
	// and preserving gTLS.closureCtx prevents indirect func() invocation from
	// clobbering an in-flight closure entry's TLS context slot.
	if gcPoolCleanup != nil && syncPinDepth == 0 {
		gcInProgress = 1
		prevCtx := gTLS.closureCtx
		gcPoolCleanup()
		gTLS.closureCtx = prevCtx
		gcInProgress = 0
	}
	rtGCBeginMark()
	rtGCEndMarkAndSweep()
	_ = fromExplicit
	gcScheduleFinalizers()
}

//go:nosplit
func gcCollect() {
	gcCollectImpl(false)
}

//go:nosplit
func rtRunGC() {
	gcCollectImpl(true)
}

//go:linkname debugSetGCPercent runtime/debug.setGCPercent
//go:nosplit
func debugSetGCPercent(in int32) int32 {
	return int32(rtSetGCPercent(int64(in)))
}

//go:nosplit
func rtSetGCPercent(pct int64) int64 {
	prev := gcEffectivePercent()
	gcPercentVal = pct
	gcPercentSet = true
	gcUpdateTrigger()
	return prev
}

//go:nosplit
func rtReadGCStats(live, totalAlloc, cycles, freed *uint64) {
	if live != nil {
		*live = gcLiveBytes
	}
	if totalAlloc != nil {
		*totalAlloc = gcTotalAlloc
	}
	if cycles != nil {
		*cycles = gcNumCycles
	}
	if freed != nil {
		*freed = gcFreedObjects
	}
}

//go:nosplit
func rtReadGCExtraStats(osBytes, liveSpans, freedSpans, nextTarget *uint64) {
	if osBytes != nil {
		*osBytes = gcOSHeapBytes
	}
	if liveSpans != nil {
		*liveSpans = gcLiveSpans
	}
	if freedSpans != nil {
		*freedSpans = gcFreedSpans
	}
	if nextTarget != nil {
		*nextTarget = gcNextTarget
	}
}

// --- Unmanaged gcSpan header pool ---

//go:nosplit
func gcAllocSpanHdr() *gcSpan {
	if sp := gcFreeSpanHdrs; sp != nil {
		gcFreeSpanHdrs = sp.poolNext
		memclrNoHeapPointers(unsafe.Pointer(sp), unsafe.Sizeof(gcSpan{}))
		return sp
	}
	if gcSpanBootUsed < uintptr(len(gcSpanBoot)) {
		sp := &gcSpanBoot[gcSpanBootUsed]
		gcSpanBootUsed++
		return sp
	}
	stride, ok := gcAlignUp(unsafe.Sizeof(gcSpan{}), 16)
	if !ok || stride == 0 {
		rtOOM()
	}
	raw := osAllocPages(gcSmallSpan16K)
	if raw == nil {
		rtOOM()
	}
	count := gcSmallSpan16K / stride
	if count == 0 {
		rtOOM()
	}
	for i := uintptr(1); i < count; i++ {
		hdr := (*gcSpan)(unsafe.Add(raw, i*stride))
		hdr.poolNext = gcFreeSpanHdrs
		gcFreeSpanHdrs = hdr
	}
	return (*gcSpan)(raw)
}

//go:nosplit
func gcFreeSpanHdr(sp *gcSpan) {
	if sp == nil {
		return
	}
	sp.poolNext = gcFreeSpanHdrs
	gcFreeSpanHdrs = sp
}
