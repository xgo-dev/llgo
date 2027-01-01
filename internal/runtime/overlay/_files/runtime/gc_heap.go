//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Pure-Go size-classed GC heap allocator and span directory with lock-free
// per-M small-span caches (m.mcache) and an rtMutex-protected central span
// manager. All metadata lives exclusively in static BSS bootstrap arrays or
// unmanaged pages from osAllocPages so gcAlloc never recurses on the Go heap.

const (
	gcNumSizeClasses = 24
	gcMaxSmallSize   = 32768
	gcSmallSpan4K    = 4096  // Bare-metal compact classes 0..13 (<=4 KiB slots)
	gcSmallSpan16K   = 16384 // Native classes 0..2 and non-compact classes 0..17 (max 2048 slots)
	gcSmallSpan64K   = 65536 // Native classes 3..17 and all targets' classes 18..23

	// Compact 4 KiB spans are used only for classes that keep at least four
	// slots per span (class 13 = 1024 B -> 4 slots). Larger small classes keep
	// 16 KiB spans so class 14..17 do not get 1-2 slot spans and repeated
	// gcAcquireSmallSpan contention.
	gcCompactSmallSpanMaxClass = 13
	gcIdleLargeBucketShift     = 14 // 16 KiB granularity for large idle buckets

	// 512 direct-mapped entries cover the ESP SRAM/PSRAM address windows
	// while keeping static .bss small; a cache collision falls through to the
	// span directory search, so this is only a lookup-speed tradeoff.
	gcPageCacheSize = 512

	gcSpanSmall uint8 = 0
	gcSpanLarge uint8 = 1

	gcNativeIdle16KCap        = 1024     // Up to 16 MiB hard cap for 16 KiB span recycle pool on native OS
	gcNativeIdle64KCap        = 256      // Up to 16 MiB hard cap for 64 KiB span recycle pool on native OS
	gcBaremetalIdle4KCap      = 8        // 32 KiB hard cap; trimmed spans return to the bare-metal free list
	gcBaremetalIdle16KCap     = 2        // 32 KiB hard cap
	gcBaremetalIdle64KCap     = 1        // 64 KiB hard cap; warm budget trims it on aged cycles
	gcNativeIdleLargeMaxSpan  = 1 << 20  // Recycle large spans up to 1 MiB (64 x 16 KiB page buckets)
	gcIdleLargeBuckets        = 64       // 16 KiB .. 1024 KiB exact-size buckets (bitmask fits in uint64)
	gcNativeIdleLargeMaxBytes = 64 << 20 // Hard cap on pooled idle large spans on native OS

	// Constant lookup tables (zero runtime.init dependency).
	// Covers 1..512 B in a single 64-byte cache-line lookup (classes 0..11).
	gcSmallClassTable = "\x00\x01\x02\x03\x04\x04\x05\x05\x06\x06\x06\x06\x07\x07\x07\x07" +
		"\x08\x08\x08\x08\x08\x08\x08\x08\x09\x09\x09\x09\x09\x09\x09\x09" +
		"\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a\x0a" +
		"\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b\x0b"
	gcDeBruijn64    uint64 = 0x03f79d71b4ca8b09
	gcDeBruijn64Tab        = "\x00\x01\x38\x02\x39\x31\x1c\x03\x3d\x3a\x2a\x32\x26\x1d\x11\x04" +
		"\x3e\x2f\x3b\x24\x2d\x2b\x33\x16\x35\x27\x21\x1e\x18\x12\x0c\x05" +
		"\x3f\x37\x30\x1b\x3c\x29\x25\x10\x2e\x23\x2c\x15\x34\x20\x17\x0b" +
		"\x36\x1a\x28\x0f\x22\x14\x1f\x0a\x19\x0e\x13\x09\x0d\x08\x07\x06"
)

var gcClassSizeTab = [gcNumSizeClasses]uint16{
	8, 16, 24, 32, 48, 64, 96, 128, 192, 256, 384, 512,
	768, 1024, 1536, 2048, 3072, 4096, 6144, 8192, 12288, 16384, 24576, 32768,
}

// Exact ceil(2^32 / gcClassSizeTab[cls]) reciprocal multipliers for division-free
// off/elemSize across all off in [0, 65536) and all 24 small size classes.
var gcClassDivMul = [gcNumSizeClasses]uint32{
	0x20000000, 0x10000000, 0x0aaaaaab, 0x08000000, 0x05555556, 0x04000000, 0x02aaaaab, 0x02000000,
	0x01555556, 0x01000000, 0x00aaaaab, 0x00800000, 0x00555556, 0x00400000, 0x002aaaab, 0x00200000,
	0x00155556, 0x00100000, 0x000aaaab, 0x00080000, 0x00055556, 0x00040000, 0x0002aaab, 0x00020000,
}

// gcZeroBase is the stable non-nil 64-byte-aligned sentinel returned for zero-byte allocations.
var gcZeroBase gcZeroSentinel

// gcSpan describes one contiguous small-object or large-object page run.
// Always passed by pointer (exceeds 64-byte scalar aggregate limit).
type gcSpan struct {
	base      unsafe.Pointer
	bumpCur   unsafe.Pointer
	bumpEnd   unsafe.Pointer
	start     uintptr
	limit     uintptr
	spanBytes uintptr
	elemSize  uintptr
	reqSize   uintptr

	nelems     uint16
	nalloc     uint16
	freeCur    uint16
	bitmapW    uint8
	kind       uint8
	class      uint8
	noscan     uint8
	inPartial  uint8
	registered uint8
	dead       uint8
	dirty      uint8
	idleCycles uint8
	scavenged  uint8
	active     uint32

	partPrev    *gcSpan
	partNext    *gcSpan
	allPrev     *gcSpan
	allNext     *gcSpan
	poolNext    *gcSpan
	newMarkNext *gcSpan

	allocBits [gcBitmapWords]uint64
	markBits  [gcBitmapWords]uint64
}

// gcSpanRange is one sorted interval entry in the unmanaged span directory.
type gcSpanRange struct {
	start uintptr
	limit uintptr
	sp    *gcSpan
}

var (
	gcHeapLock rtMutex

	// Partially-free swept small spans per [class][noscan] (protected by gcHeapLock).
	gcPartialSpans [gcNumSizeClasses][2]*gcSpan
	// All active small spans and all active large spans (protected by gcHeapLock).
	gcSmallSpans *gcSpan
	gcLargeSpans *gcSpan

	// Empty small-span recycle lists (protected by gcHeapLock).
	gcIdleSmall4K       *gcSpan
	gcIdleSmall16K      *gcSpan
	gcIdleSmall64K      *gcSpan
	gcIdleSmall4KCount  uint32
	gcIdleSmall16KCount uint32
	gcIdleSmall64KCount uint32

	// Empty large-span exact-size recycle buckets (protected by gcHeapLock).
	gcIdleLarge      [gcIdleLargeBuckets]*gcSpan
	gcIdleLargeMask  uint64
	gcIdleLargeBytes uint64

	// Unmanaged gcSpan header pool (static bootstrap + osAllocPages slabs).
	// The bare-metal bootstrap covers 16 spans (64 KiB of 4 KiB span data) with
	// compact 8-word bitmaps; native keeps a small 8-entry bootstrap.
	gcSpanBoot     [gcSpanBootLen]gcSpan
	gcSpanBootUsed uintptr
	gcFreeSpanHdrs *gcSpan

	// Unmanaged sorted span directory + O(1) direct-mapped page cache.
	gcSpanIdxBoot [gcSpanIdxBootLen]gcSpanRange
	gcSpanIdxPtr  *gcSpanRange
	gcSpanIdxLen  uintptr
	gcSpanIdxCap  uintptr
	gcSpanIdxOSB  uintptr
	gcHeapMinAddr uint64 = ^uint64(0)
	gcHeapMaxAddr uint64
	gcPageCache   [gcPageCacheSize]unsafe.Pointer
)

//go:nosplit
func gcIsNativeOS() bool {
	return osAllocChunkSize() > 65536
}

//go:nosplit
func gcSmallSpanBytes(cls int) uintptr {
	if gcIsNativeOS() {
		if cls <= 2 {
			return gcSmallSpan16K
		}
		return gcSmallSpan64K
	}
	if cls <= gcCompactSmallSpanMaxClass && gcCompactSmallSpanBytes != 0 {
		return gcCompactSmallSpanBytes
	}
	if cls <= 17 {
		return gcSmallSpan16K
	}
	return gcSmallSpan64K
}

// gcClassSize returns the slot size in bytes for each of the 24 fine-grained
// small size classes (8 B .. 32 KiB) with zero runtime.init dependency.
//
//go:nosplit
func gcClassSize(cls int) uintptr {
	if uint(cls) < gcNumSizeClasses {
		return uintptr(gcClassSizeTab[cls])
	}
	return 0
}

//go:nosplit
func gcSizeToClass(size uintptr) int {
	if size == 0 {
		return 0
	}
	if size <= 512 {
		return int(gcSmallClassTable[((size-1)>>3)&63])
	}
	if size > gcMaxSmallSize {
		return -1
	}
	lo := 12
	hi := gcNumSizeClasses - 1
	for lo < hi {
		mid := (lo + hi) >> 1
		if gcClassSize(mid) < size {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

//go:noinline
//go:nosplit
func gcTrailingZeros64(x uint64) uint16 {
	if x == 0 {
		return 64
	}
	return uint16(gcDeBruijn64Tab[(((x&-x)*gcDeBruijn64)>>58)&63])
}

// --- Unmanaged sorted span directory & O(1) page cache ---

//go:nosplit
func gcSpanIdxEntry(i uintptr) *gcSpanRange {
	return (*gcSpanRange)(unsafe.Add(unsafe.Pointer(gcSpanIdxPtr), i*unsafe.Sizeof(gcSpanRange{})))
}

// gcEnsureSpanIdxRoom guarantees space for at least one more gcSpanRange entry.
// Caller holds gcHeapLock; returns holding gcHeapLock. All OS page allocation
// and reclamation occurs strictly OUTSIDE gcHeapLock. Any replaced buffer is
// returned so the caller releases it after gcHeapLock.unlock().
//
//go:nosplit
//go:nowritebarrierrec
func gcEnsureSpanIdxRoom() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	for {
		if gcSpanIdxPtr == nil {
			gcSpanIdxPtr = &gcSpanIdxBoot[0]
			gcSpanIdxCap = uintptr(len(gcSpanIdxBoot))
			return nil, 0
		}
		if gcSpanIdxLen < gcSpanIdxCap {
			return nil, 0
		}
		entrySz := unsafe.Sizeof(gcSpanRange{})
		newCap := gcSpanIdxCap * 2
		if newCap < gcSpanIdxCap || newCap > (^uintptr(0))/entrySz {
			rtOOM()
		}
		newBytes, ok := gcAlignPage(newCap * entrySz)
		if !ok {
			rtOOM()
		}
		gcHeapLock.unlock()
		newBuf := osAllocPages(newBytes)
		if newBuf == nil {
			rtOOM()
		}
		gcHeapLock.lock()
		if gcSpanIdxLen < gcSpanIdxCap {
			gcHeapLock.unlock()
			osFreePages(newBuf, newBytes)
			gcHeapLock.lock()
			return nil, 0
		}
		if gcSpanIdxOSB > 0 {
			oldBuf = unsafe.Pointer(gcSpanIdxPtr)
			oldBytes = gcSpanIdxOSB
		}
		memmove(newBuf, unsafe.Pointer(gcSpanIdxPtr), gcSpanIdxLen*entrySz)
		gcSpanIdxPtr = (*gcSpanRange)(newBuf)
		gcSpanIdxCap = newBytes / entrySz
		gcSpanIdxOSB = newBytes
		if uint64(oldBytes) <= gcOSHeapBytes {
			gcOSHeapBytes -= uint64(oldBytes)
		} else {
			gcOSHeapBytes = 0
		}
		gcOSHeapBytes += uint64(newBytes)
		return oldBuf, oldBytes
	}
}

// Caller holds gcHeapLock and has already called gcEnsureSpanIdxRoom.
//
//go:nosplit
//go:nowritebarrierrec
func gcRegisterSpanLocked(sp *gcSpan) {
	lo := uintptr(0)
	hi := gcSpanIdxLen
	for lo < hi {
		mid := lo + ((hi - lo) >> 1)
		if gcSpanIdxEntry(mid).start < sp.start {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < gcSpanIdxLen {
		entrySz := unsafe.Sizeof(gcSpanRange{})
		src := unsafe.Add(unsafe.Pointer(gcSpanIdxPtr), lo*entrySz)
		dst := unsafe.Add(src, entrySz)
		memmove(dst, src, (gcSpanIdxLen-lo)*entrySz)
	}
	e := gcSpanIdxEntry(lo)
	e.start = sp.start
	e.limit = sp.limit
	e.sp = sp
	sp.registered = 1
	sp.dead = 0
	gcSpanIdxLen++

	gcExpandHeapBoundsLocked(sp.start, sp.limit)

	firstP := sp.start >> gcPageCacheShift
	lastP := (sp.limit - 1) >> gcPageCacheShift
	if lastP-firstP < 64 {
		for p := firstP; p <= lastP; p++ {
			rtAtomicStoreRelaxedPtr(&gcPageCache[p&(gcPageCacheSize-1)], unsafe.Pointer(sp))
		}
	}
}

//go:nosplit
func gcInvalidateSpanPageCache(sp *gcSpan) {
	firstP := sp.start >> gcPageCacheShift
	lastP := (sp.limit - 1) >> gcPageCacheShift
	if lastP-firstP < gcPageCacheSize {
		for p := firstP; p <= lastP; p++ {
			idx := p & (gcPageCacheSize - 1)
			if (*gcSpan)(rtAtomicLoadPtr(&gcPageCache[idx])) == sp {
				rtAtomicStoreRelaxedPtr(&gcPageCache[idx], nil)
			}
		}
	} else {
		for i := 0; i < gcPageCacheSize; i++ {
			if (*gcSpan)(rtAtomicLoadPtr(&gcPageCache[i])) == sp {
				rtAtomicStoreRelaxedPtr(&gcPageCache[i], nil)
			}
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCompactSpanIdx() {
	if gcSpanIdxLen == 0 {
		return
	}
	var out uintptr
	for i := uintptr(0); i < gcSpanIdxLen; i++ {
		src := gcSpanIdxEntry(i)
		sp := src.sp
		if sp == nil || sp.dead != 0 {
			if sp != nil {
				gcInvalidateSpanPageCache(sp)
				sp.registered = 0
			}
			continue
		}
		if out != i {
			*gcSpanIdxEntry(out) = *src
		}
		out++
	}
	gcSpanIdxLen = out
	if gcSpanIdxLen == 0 {
		rtAtomicStore64(&gcHeapMinAddr, ^uint64(0))
		rtAtomicStore64(&gcHeapMaxAddr, 0)
	} else {
		rtAtomicStore64(&gcHeapMinAddr, uint64(gcSpanIdxEntry(0).start))
		rtAtomicStore64(&gcHeapMaxAddr, uint64(gcSpanIdxEntry(gcSpanIdxLen-1).limit))
	}
}

//go:nosplit
func gcFindSpan(addr uintptr) *gcSpan {
	a64 := uint64(addr)
	if a64 < rtAtomicLoadRelaxed64(&gcHeapMinAddr) || a64 >= rtAtomicLoadRelaxed64(&gcHeapMaxAddr) {
		return nil
	}
	slot := (addr >> gcPageCacheShift) & (gcPageCacheSize - 1)
	if sp := (*gcSpan)(rtAtomicLoadPtr(&gcPageCache[slot])); sp != nil && addr >= sp.start && addr < sp.limit {
		return sp
	}
	if gcSpanIdxLen != 0 {
		lo := uintptr(0)
		hi := gcSpanIdxLen
		for lo < hi {
			mid := lo + ((hi - lo) >> 1)
			r := gcSpanIdxEntry(mid)
			if addr < r.start {
				hi = mid
			} else if addr >= r.limit {
				lo = mid + 1
			} else {
				rtAtomicStoreRelaxedPtr(&gcPageCache[slot], unsafe.Pointer(r.sp))
				return r.sp
			}
		}
	}
	if rtAtomicLoadPtr(&gcMarkNewSpans) != nil {
		return gcFindNewMarkSpan(addr, slot)
	}
	return nil
}

// gcFindObject resolves any heap pointer (including interior struct/slice
// pointers) to its owning span, slot index, and canonical slot base pointer.
//
//go:nosplit
func gcFindObject(ptr unsafe.Pointer) (sp *gcSpan, slot uint16, objBase unsafe.Pointer, ok bool) {
	if ptr == nil {
		return nil, 0, nil, false
	}
	addr := uintptr(ptr)
	sp = gcFindSpan(addr)
	if sp == nil || rtAtomicLoad32(&sp.active) == 0 {
		return nil, 0, nil, false
	}
	if sp.kind == gcSpanLarge {
		if (rtAtomicLoad64(&sp.allocBits[0]) & 1) == 0 {
			return nil, 0, nil, false
		}
		return sp, 0, sp.base, true
	}
	off := addr - sp.start
	elemSize := sp.elemSize
	cls := sp.class
	if elemSize == 0 || cls >= gcNumSizeClasses {
		return nil, 0, nil, false
	}
	idx := uintptr((uint64(off) * uint64(gcClassDivMul[cls])) >> 32)
	if idx >= uintptr(sp.nelems) {
		return nil, 0, nil, false
	}
	slot = uint16(idx)
	if (rtAtomicLoad64(&sp.allocBits[slot>>6]) & (uint64(1) << uint64(slot&63))) == 0 {
		return nil, 0, nil, false
	}
	objBase = unsafe.Add(sp.base, uintptr(slot)*elemSize)
	return sp, slot, objBase, true
}

// --- Span list helpers (caller holds gcHeapLock or STW) ---

//go:nosplit
//go:nowritebarrierrec
func gcLinkSpan(head **gcSpan, sp *gcSpan) {
	sp.allPrev = nil
	sp.allNext = *head
	if *head != nil {
		(*head).allPrev = sp
	}
	*head = sp
}

//go:nosplit
//go:nowritebarrierrec
func gcUnlinkSpan(head **gcSpan, sp *gcSpan) {
	if sp.allPrev != nil {
		sp.allPrev.allNext = sp.allNext
	} else {
		*head = sp.allNext
	}
	if sp.allNext != nil {
		sp.allNext.allPrev = sp.allPrev
	}
	sp.allPrev = nil
	sp.allNext = nil
}

//go:nosplit
//go:nowritebarrierrec
func gcPushPartialSpan(sp *gcSpan) {
	if sp.inPartial != 0 {
		return
	}
	c := sp.class
	ns := sp.noscan
	sp.partPrev = nil
	sp.partNext = gcPartialSpans[c][ns]
	if gcPartialSpans[c][ns] != nil {
		gcPartialSpans[c][ns].partPrev = sp
	}
	gcPartialSpans[c][ns] = sp
	sp.inPartial = 1
}

//go:nosplit
//go:nowritebarrierrec
func gcPopPartialSpan(cls int, ns uint8) *gcSpan {
	sp := gcPartialSpans[cls][ns]
	if sp == nil {
		return nil
	}
	gcPartialSpans[cls][ns] = sp.partNext
	if sp.partNext != nil {
		sp.partNext.partPrev = nil
	}
	sp.partPrev = nil
	sp.partNext = nil
	sp.inPartial = 0
	return sp
}

// --- Bounded Idle Large-Span Pool (protected by gcHeapLock or STW) ---

//go:nosplit
func gcIdleLargeBucket(spanBytes uintptr) int {
	if spanBytes <= gcMaxSmallSize || spanBytes > gcNativeIdleLargeMaxSpan || (spanBytes&(gcSmallSpan16K-1)) != 0 {
		return -1
	}
	return int((spanBytes >> gcIdleLargeBucketShift) - 1)
}

//go:nosplit
//go:nowritebarrierrec
func gcPushIdleLargeLocked(sp *gcSpan) {
	b := gcIdleLargeBucket(sp.spanBytes)
	if b < 0 {
		gcQueueDeadSpan(sp)
		return
	}
	sp.poolNext = gcIdleLarge[b]
	gcIdleLarge[b] = sp
	gcIdleLargeMask |= uint64(1) << uint(b)
	gcIdleLargeBytes += uint64(sp.spanBytes)
}

//go:nosplit
//go:nowritebarrierrec
func gcPopIdleLargeLocked(spanBytes uintptr) *gcSpan {
	b := gcIdleLargeBucket(spanBytes)
	if b < 0 {
		return nil
	}
	sp := gcIdleLarge[b]
	if sp == nil {
		return nil
	}
	gcIdleLarge[b] = sp.poolNext
	sp.poolNext = nil
	if gcIdleLarge[b] == nil {
		gcIdleLargeMask &^= uint64(1) << uint(b)
	}
	sz := uint64(sp.spanBytes)
	if gcIdleLargeBytes >= sz {
		gcIdleLargeBytes -= sz
	} else {
		gcIdleLargeBytes = 0
	}
	return sp
}

//go:nosplit
//go:nowritebarrierrec
func gcReleaseLargeSpan(sp *gcSpan) {
	rtAtomicStore32(&sp.active, 0)
	sp.nalloc = 0
	sp.allocBits[0] = 0
	sp.markBits[0] = 0
	sp.dead = 0
	sp.dirty = 1
	sp.idleCycles = 0
	sp.scavenged = 0
	if gcIdleLargeBucket(sp.spanBytes) < 0 {
		gcQueueDeadSpan(sp)
		return
	}
	if !gcIsNativeOS() || gcIdleLargeBytes+uint64(sp.spanBytes) <= gcNativeIdleLargeMaxBytes {
		gcPushIdleLargeLocked(sp)
		return
	}
	gcQueueDeadSpan(sp)
}

//go:nosplit
//go:nowritebarrierrec
func gcDrainIdleLargeLocked() {
	mask := gcIdleLargeMask
	for mask != 0 {
		b := gcTrailingZeros64(mask)
		mask &^= uint64(1) << uint64(b)
		gcDrainIdleSpanList(&gcIdleLarge[b])
	}
	gcIdleLargeMask = 0
	gcIdleLargeBytes = 0
}

//go:nosplit
func gcTrimIdleLargeLocked(warmBudget, agedFloor uint64, scavOut *gcSpan, scavCount uint32) (uint64, uint64, *gcSpan, uint32) {
	mask := gcIdleLargeMask
	if mask == 0 {
		gcIdleLargeBytes = 0
		return warmBudget, agedFloor, scavOut, scavCount
	}
	var newMask uint64
	var keptBytes uint64
	for mask != 0 {
		b := gcTrailingZeros64(mask)
		mask &^= uint64(1) << uint64(b)
		var kept uint32
		kept, warmBudget, agedFloor, scavOut, scavCount = gcTrimIdlePoolLocked(&gcIdleLarge[b], warmBudget, agedFloor, scavOut, scavCount)
		if kept > 0 {
			newMask |= uint64(1) << uint64(b)
			keptBytes += uint64(kept) * (uint64(b+1) << gcIdleLargeBucketShift)
		}
	}
	gcIdleLargeMask = newMask
	gcIdleLargeBytes = keptBytes
	return warmBudget, agedFloor, scavOut, scavCount
}

// gcShouldTrimIdleSpans reports whether GC sweep/maintenance should age and
// trim idle spans. Native heaps have full OS reclaim; compact bare-metal heaps
// have a coalescing page free list behind osFreePages, so trimming returns
// pages for reuse by any later span size.
//
//go:nosplit
func gcShouldTrimIdleSpans() bool {
	return gcIsNativeOS() || gcCompactSmallSpanBytes != 0
}

//go:nosplit
func gcIdleWarmBudget() uint64 {
	pct := gcEffectivePercent()
	var budget uint64
	if pct > 0 {
		const maxU64 = ^uint64(0)
		p := uint64(pct)
		if gcLiveBytes > maxU64/p {
			budget = gcIdleWarmMaxBytes
		} else {
			budget = (gcLiveBytes * p) / 100
		}
	} else {
		budget = gcLiveBytes >> 1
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

// --- Large Allocation (OS page mapping, zeroing & index cleanup strictly unlocked) ---

//go:nosplit
//go:nowritebarrierrec
func gcActivateLargeSpanLocked(sp *gcSpan, reqSize, spanBytes uintptr, ns uint8) {
	sp.spanBytes, sp.elemSize, sp.reqSize = spanBytes, spanBytes, reqSize
	sp.nelems, sp.nalloc, sp.freeCur, sp.bitmapW = 1, 1, 0, 1
	sp.kind, sp.class, sp.noscan = gcSpanLarge, 0, ns
	sp.dead, sp.dirty, sp.idleCycles, sp.scavenged = 0, 0, 0, 0
	var mark uint64
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		mark = 1
	}
	rtAtomicStore64(&sp.markBits[0], mark)
	rtAtomicStore64(&sp.allocBits[0], 1)
	rtAtomicStore32(&sp.active, 1)
	gcLinkSpan(&gcLargeSpans, sp)
	gcLiveSpans++
}

//go:nosplit
//go:nowritebarrierrec
func gcAllocLarge(mp *mState, reqSize uintptr, ns uint8, needZero bool) (unsafe.Pointer, bool) {
	spanBytes, ok := gcAlignPage(reqSize)
	if !ok {
		rtOOM()
	}
	// Reuse exact-size idle large spans unlocked; zero dirty memory outside gcHeapLock.
	var recycled *gcSpan
	var dirty bool
	if gcIdleLargeBucket(spanBytes) >= 0 {
		gcHeapLock.lock()
		if sp := gcPopIdleLargeLocked(spanBytes); sp != nil {
			dirty = sp.dirty != 0
			gcActivateLargeSpanLocked(sp, reqSize, spanBytes, ns)
			recycled = sp
		}
		gcHeapLock.unlock()
	}
	if recycled != nil {
		if dirty && (needZero || ns == 0) {
			zeroBytes := spanBytes
			if ns != 0 && reqSize < zeroBytes {
				zeroBytes = reqSize
			}
			memclrNoHeapPointers(recycled.base, zeroBytes)
			dirty = false
		}
		gcAccountBatch(mp, spanBytes, 1)
		return recycled.base, dirty
	}

	raw := osAllocPages(spanBytes)
	if raw == nil {
		rtOOM()
	}
	dirty = !gcIsNativeOS()
	if dirty && (needZero || ns == 0) {
		memclrNoHeapPointers(raw, spanBytes)
		dirty = false
	}
	gcHeapLock.lock()
	sp := gcAllocSpanHdrUnlockedRefill()
	inMark := rtAtomicLoad32(&gcPhase) == gcPhaseMark
	var oldIdxBuf unsafe.Pointer
	var oldIdxBytes uintptr
	if !inMark {
		oldIdxBuf, oldIdxBytes = gcEnsureSpanIdxRoom()
		inMark = rtAtomicLoad32(&gcPhase) == gcPhaseMark
	}
	sp.base = raw
	sp.start = uintptr(raw)
	sp.limit = sp.start + spanBytes
	gcActivateLargeSpanLocked(sp, reqSize, spanBytes, ns)
	if inMark {
		gcRegisterNewSpanDuringMarkLocked(sp)
	} else {
		gcRegisterSpanLocked(sp)
	}
	gcOSHeapBytes += uint64(spanBytes)
	gcHeapLock.unlock()

	if oldIdxBuf != nil {
		osFreePages(oldIdxBuf, oldIdxBytes)
	}
	gcAccountBatch(mp, spanBytes, 1)
	return raw, dirty
}

// --- Unmanaged gcSpan header pool & detached mark-chunk cleanup ---

// gcAllocSpanHdrUnlockedRefill allocates one zeroed unmanaged gcSpan header.
// Caller holds gcHeapLock; returns holding gcHeapLock. Any new OS page slab
// allocation executes strictly OUTSIDE gcHeapLock.
//
//go:nosplit
//go:nowritebarrierrec
func gcAllocSpanHdrUnlockedRefill() *gcSpan {
	for {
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
		slabBytes := gcSpanHdrSlabBytes
		gcHeapLock.unlock()
		raw := osAllocPages(slabBytes)
		if raw == nil {
			rtOOM()
		}
		gcHeapLock.lock()
		count := slabBytes / stride
		if count == 0 {
			rtOOM()
		}
		gcOSHeapBytes += uint64(slabBytes)
		for i := uintptr(1); i < count; i++ {
			hdr := (*gcSpan)(unsafe.Add(raw, i*stride))
			hdr.poolNext = gcFreeSpanHdrs
			gcFreeSpanHdrs = hdr
		}
		sp := (*gcSpan)(raw)
		memclrNoHeapPointers(unsafe.Pointer(sp), unsafe.Sizeof(gcSpan{}))
		return sp
	}
}
