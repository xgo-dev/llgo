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
	gcSmallSpan16K   = 16384 // Classes 0..17 (8..4096 B), max 2048 slots
	gcSmallSpan64K   = 65536 // Classes 18..23 (6144..32768 B), 2..10 slots
	gcBitmapWords    = 32    // 32 * 64 = 2048 max slots per small span

	gcPageCacheShift = 14   // 16 KiB page granularity
	gcPageCacheSize  = 2048 // Power of two; covers 32 MiB working set

	gcSpanSmall uint8 = 0
	gcSpanLarge uint8 = 1

	gcNativeIdle16KCap = 1024 // Up to 16 MiB hot 16 KiB span recycle pool on native OS
	gcNativeIdle64KCap = 128  // Up to 8 MiB hot 64 KiB span recycle pool on native OS

	// Constant lookup tables (zero runtime.init dependency).
	gcSmallClassTable = "\x00\x01\x02\x03\x04\x04\x05\x05\x06\x06\x06\x06\x07\x07\x07\x07" +
		"\x08\x08\x08\x08\x08\x08\x08\x08\x09\x09\x09\x09\x09\x09\x09\x09"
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

// gcZeroBase is the stable non-nil sentinel returned for zero-byte allocations.
var gcZeroBase uintptr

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

	partPrev *gcSpan
	partNext *gcSpan
	allPrev  *gcSpan
	allNext  *gcSpan
	poolNext *gcSpan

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
	gcIdleSmall16K      *gcSpan
	gcIdleSmall64K      *gcSpan
	gcIdleSmall16KCount uint32
	gcIdleSmall64KCount uint32

	// Unmanaged gcSpan header pool (static bootstrap + osAllocPages slabs).
	gcSpanBoot     [32]gcSpan
	gcSpanBootUsed uintptr
	gcFreeSpanHdrs *gcSpan

	// Unmanaged sorted span directory + O(1) direct-mapped page cache.
	gcSpanIdxBoot [256]gcSpanRange
	gcSpanIdxPtr  *gcSpanRange
	gcSpanIdxLen  uintptr
	gcSpanIdxCap  uintptr
	gcSpanIdxOSB  uintptr
	gcHeapMinAddr uintptr
	gcHeapMaxAddr uintptr
	gcPageCache   [gcPageCacheSize]*gcSpan
)

//go:nosplit
func gcIsNativeOS() bool {
	return osAllocChunkSize() > 65536
}

//go:nosplit
func gcSmallSpanBytes(cls int) uintptr {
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
	if size <= 256 {
		return int(gcSmallClassTable[((size-1)>>3)&31])
	}
	if size > gcMaxSmallSize {
		return -1
	}
	lo := 10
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

//go:nosplit
func gcEnsureSpanIdxCap() {
	if gcSpanIdxPtr == nil {
		gcSpanIdxPtr = &gcSpanIdxBoot[0]
		gcSpanIdxCap = uintptr(len(gcSpanIdxBoot))
		return
	}
	if gcSpanIdxLen < gcSpanIdxCap {
		return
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
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	memmove(newBuf, unsafe.Pointer(gcSpanIdxPtr), gcSpanIdxLen*entrySz)
	if gcSpanIdxOSB > 0 {
		osFreePages(unsafe.Pointer(gcSpanIdxPtr), gcSpanIdxOSB)
	}
	gcSpanIdxPtr = (*gcSpanRange)(newBuf)
	gcSpanIdxCap = newBytes / entrySz
	gcSpanIdxOSB = newBytes
}

//go:nosplit
func gcRegisterSpan(sp *gcSpan) {
	gcEnsureSpanIdxCap()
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

	gcHeapMinAddr = gcSpanIdxEntry(0).start
	gcHeapMaxAddr = gcSpanIdxEntry(gcSpanIdxLen - 1).limit

	firstP := sp.start >> gcPageCacheShift
	lastP := (sp.limit - 1) >> gcPageCacheShift
	if lastP-firstP < 64 {
		for p := firstP; p <= lastP; p++ {
			gcPageCache[p&(gcPageCacheSize-1)] = sp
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
			if gcPageCache[idx] == sp {
				gcPageCache[idx] = nil
			}
		}
	} else {
		for i := 0; i < gcPageCacheSize; i++ {
			if gcPageCache[i] == sp {
				gcPageCache[i] = nil
			}
		}
	}
}

//go:nosplit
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
		gcHeapMinAddr = 0
		gcHeapMaxAddr = 0
	} else {
		gcHeapMinAddr = gcSpanIdxEntry(0).start
		gcHeapMaxAddr = gcSpanIdxEntry(gcSpanIdxLen - 1).limit
	}
}

//go:nosplit
func gcFindSpan(addr uintptr) *gcSpan {
	if gcSpanIdxLen == 0 || addr < gcHeapMinAddr || addr >= gcHeapMaxAddr {
		return nil
	}
	slot := (addr >> gcPageCacheShift) & (gcPageCacheSize - 1)
	if sp := gcPageCache[slot]; sp != nil && addr >= sp.start && addr < sp.limit {
		return sp
	}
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
			gcPageCache[slot] = r.sp
			return r.sp
		}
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
	if sp == nil || sp.nalloc == 0 {
		return nil, 0, nil, false
	}
	if sp.kind == gcSpanLarge {
		if (sp.allocBits[0] & 1) == 0 {
			return nil, 0, nil, false
		}
		return sp, 0, sp.base, true
	}
	off := addr - sp.start
	idx := off / sp.elemSize
	if idx >= uintptr(sp.nelems) {
		return nil, 0, nil, false
	}
	slot = uint16(idx)
	if (sp.allocBits[slot>>6] & (uint64(1) << uint64(slot&63))) == 0 {
		return nil, 0, nil, false
	}
	objBase = unsafe.Add(sp.base, uintptr(slot)*sp.elemSize)
	return sp, slot, objBase, true
}

// --- Span list helpers (caller holds gcHeapLock or STW) ---

//go:nosplit
func gcLinkSpan(head **gcSpan, sp *gcSpan) {
	sp.allPrev = nil
	sp.allNext = *head
	if *head != nil {
		(*head).allPrev = sp
	}
	*head = sp
}

//go:nosplit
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

// --- Per-M Counter Accounting & Small/Large Allocation ---

//go:nosplit
func gcAccountAlloc(mp *mState, elemSize uintptr) {
	if rtMultiM == 0 {
		gcLiveBytes += uint64(elemSize)
		gcTotalAlloc += uint64(elemSize)
		gcTotalAllocs++
		return
	}
	mp.localLiveBytes += uint64(elemSize)
	mp.localTotalAlloc += uint64(elemSize)
	mp.localAllocs++
	if mp.localLiveBytes >= 8192 {
		gcFlushLocalCounters(mp)
	}
}

//go:nosplit
func gcSpanFindFreeSlot(sp *gcSpan) (uint16, bool) {
	if sp.nalloc >= sp.nelems {
		return 0, false
	}
	cur := sp.freeCur
	if cur < sp.nelems && (sp.allocBits[cur>>6]&(uint64(1)<<uint64(cur&63))) == 0 {
		return cur, true
	}
	words := uint16(sp.bitmapW)
	startW := cur >> 6
	startBit := cur & 63
	for w := startW; w < words; w++ {
		free := ^sp.allocBits[w]
		if w == startW && startBit != 0 {
			free &^= (uint64(1) << uint64(startBit)) - 1
		}
		if free != 0 {
			idx := (w << 6) + gcTrailingZeros64(free)
			if idx < sp.nelems {
				return idx, true
			}
		}
	}
	for w := uint16(0); w <= startW && w < words; w++ {
		free := ^sp.allocBits[w]
		if free != 0 {
			idx := (w << 6) + gcTrailingZeros64(free)
			if idx < sp.nelems {
				return idx, true
			}
		}
	}
	return 0, false
}

// Caller holds gcHeapLock.
//
//go:nosplit
func gcAllocFreshSmallSpanLocked(cls int, ns uint8) *gcSpan {
	spanBytes := gcSmallSpanBytes(cls)
	var sp *gcSpan
	if spanBytes == gcSmallSpan16K && gcIdleSmall16K != nil {
		sp = gcIdleSmall16K
		gcIdleSmall16K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall16KCount > 0 {
			gcIdleSmall16KCount--
		}
		memclrNoHeapPointers(sp.base, spanBytes)
	} else if spanBytes == gcSmallSpan64K && gcIdleSmall64K != nil {
		sp = gcIdleSmall64K
		gcIdleSmall64K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall64KCount > 0 {
			gcIdleSmall64KCount--
		}
		memclrNoHeapPointers(sp.base, spanBytes)
	}
	if sp == nil {
		raw := osAllocPages(spanBytes)
		if raw == nil {
			rtOOM()
		}
		sp = gcAllocSpanHdr()
		sp.base = raw
		sp.start = uintptr(raw)
		sp.limit = sp.start + spanBytes
		sp.spanBytes = spanBytes
		gcOSHeapBytes += uint64(spanBytes)
	}
	elemSize := gcClassSize(cls)
	nelems := uint16(spanBytes / elemSize)
	bw := uint8((nelems + 63) >> 6)
	sp.elemSize = elemSize
	sp.reqSize = elemSize
	sp.nelems = nelems
	sp.nalloc = 0
	sp.freeCur = 0
	sp.bumpCur = sp.base
	sp.bumpEnd = unsafe.Add(sp.base, uintptr(nelems)*elemSize)
	sp.bitmapW = bw
	sp.kind = gcSpanSmall
	sp.class = uint8(cls)
	sp.noscan = ns
	sp.inPartial = 0
	for w := uint8(0); w < bw; w++ {
		sp.allocBits[w] = 0
		sp.markBits[w] = 0
	}
	gcLinkSpan(&gcSmallSpans, sp)
	if sp.registered == 0 {
		gcRegisterSpan(sp)
	}
	gcLiveSpans++
	return sp
}

//go:nosplit
func gcAllocBumpSlot(mp *mState, sp *gcSpan, cls int, ns uint8) unsafe.Pointer {
	ptr := sp.bumpCur
	sp.bumpCur = unsafe.Add(ptr, sp.elemSize)
	slot := sp.freeCur
	sp.freeCur = slot + 1
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	sp.allocBits[w] |= bit
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		sp.markBits[w] |= bit
	}
	sp.nalloc++
	if sp.nalloc >= sp.nelems {
		mp.mcache[cls][ns] = nil
	}
	gcAccountAlloc(mp, sp.elemSize)
	return ptr
}

//go:nosplit
func gcAllocSmall(mp *mState, cls int, ns uint8) unsafe.Pointer {
	sp := (*gcSpan)(mp.mcache[cls][ns])
	if sp != nil && uintptr(sp.bumpCur) < uintptr(sp.bumpEnd) {
		return gcAllocBumpSlot(mp, sp, cls, ns)
	}
	if sp == nil || sp.nalloc >= sp.nelems {
		gcHeapLock.lock()
		sp = gcPopPartialSpan(cls, ns)
		if sp == nil {
			sp = gcAllocFreshSmallSpanLocked(cls, ns)
		}
		gcHeapLock.unlock()
		mp.mcache[cls][ns] = unsafe.Pointer(sp)
	}
	if uintptr(sp.bumpCur) < uintptr(sp.bumpEnd) {
		return gcAllocBumpSlot(mp, sp, cls, ns)
	}
	slot, ok := gcSpanFindFreeSlot(sp)
	if !ok {
		gcHeapLock.lock()
		sp = gcAllocFreshSmallSpanLocked(cls, ns)
		gcHeapLock.unlock()
		mp.mcache[cls][ns] = unsafe.Pointer(sp)
		return gcAllocBumpSlot(mp, sp, cls, ns)
	}
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	sp.allocBits[w] |= bit
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		sp.markBits[w] |= bit
	}
	sp.nalloc++
	sp.freeCur = slot + 1
	if sp.freeCur >= sp.nelems {
		sp.freeCur = 0
	}
	if sp.nalloc >= sp.nelems {
		mp.mcache[cls][ns] = nil
	}
	gcAccountAlloc(mp, sp.elemSize)
	return unsafe.Add(sp.base, uintptr(slot)*sp.elemSize)
}

//go:nosplit
func gcAllocLarge(mp *mState, reqSize uintptr, ns uint8) unsafe.Pointer {
	spanBytes, ok := gcAlignPage(reqSize)
	if !ok {
		rtOOM()
	}
	raw := osAllocPages(spanBytes)
	if raw == nil {
		rtOOM()
	}
	gcHeapLock.lock()
	sp := gcAllocSpanHdr()
	sp.base = raw
	sp.start = uintptr(raw)
	sp.limit = sp.start + spanBytes
	sp.spanBytes = spanBytes
	sp.elemSize = spanBytes
	sp.reqSize = reqSize
	sp.nelems = 1
	sp.nalloc = 1
	sp.freeCur = 0
	sp.bitmapW = 1
	sp.kind = gcSpanLarge
	sp.class = 0
	sp.noscan = ns
	sp.allocBits[0] = 1
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		sp.markBits[0] = 1
	} else {
		sp.markBits[0] = 0
	}
	gcLinkSpan(&gcLargeSpans, sp)
	gcRegisterSpan(sp)
	gcLiveSpans++
	gcOSHeapBytes += uint64(spanBytes)
	gcHeapLock.unlock()
	gcAccountAlloc(mp, spanBytes)
	return raw
}

// gcAllocObjectNoTrigger allocates a zeroed GC-managed object without
// triggering an in-place collection cycle or parking for STW.
//
//go:nosplit
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	mp := rtCurrentM()
	var ns uint8
	if noscan {
		ns = 1
	}
	if size <= gcMaxSmallSize {
		cls := gcSizeToClass(size)
		return gcAllocSmall(mp, cls, ns)
	}
	return gcAllocLarge(mp, size, ns)
}

//go:noinline
//go:nosplit
func gcAllocObjectSlow(mp *mState, size uintptr, ns uint8) unsafe.Pointer {
	canCollect := mp == nil || mp.locks == 0
	if canCollect {
		gcSTWCheck()
	}
	if rtMultiM != 0 {
		gcFlushLocalCounters(mp)
	}
	if size <= gcMaxSmallSize {
		cls := gcSizeToClass(size)
		if canCollect {
			gcMaybeTrigger(gcClassSize(cls))
		}
		return gcAllocSmall(mp, cls, ns)
	}
	spanBytes, ok := gcAlignPage(size)
	if !ok {
		rtOOM()
	}
	if canCollect {
		gcMaybeTrigger(spanBytes)
	}
	return gcAllocLarge(mp, size, ns)
}

//go:nosplit
func gcAllocObject(size uintptr, noscan bool) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	mp := gTLS.m
	if mp == nil {
		mp = rtCurrentM()
	}
	if rtMultiM != 0 && mp.locks == 0 && rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
		gcSTWPark()
	}
	var ns uint8
	if noscan {
		ns = 1
	}
	if size <= 256 {
		cls := int(gcSmallClassTable[((size-1)>>3)&31])
		sp := (*gcSpan)(mp.mcache[cls][ns])
		target := gcNextTarget
		if sp != nil && target != 0 && gcLiveBytes+mp.localLiveBytes+uint64(sp.elemSize) < target {
			if uintptr(sp.bumpCur) < uintptr(sp.bumpEnd) {
				return gcAllocBumpSlot(mp, sp, cls, ns)
			}
			cur := sp.freeCur
			if cur < sp.nelems {
				w := cur >> 6
				bit := uint64(1) << uint64(cur&63)
				if (sp.allocBits[w] & bit) == 0 {
					sp.allocBits[w] |= bit
					if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
						sp.markBits[w] |= bit
					}
					sp.nalloc++
					if next := cur + 1; next < sp.nelems {
						sp.freeCur = next
					} else {
						sp.freeCur = 0
					}
					if sp.nalloc >= sp.nelems {
						mp.mcache[cls][ns] = nil
					}
					gcAccountAlloc(mp, sp.elemSize)
					return unsafe.Add(sp.base, uintptr(cur)*sp.elemSize)
				}
			}
		}
	}
	return gcAllocObjectSlow(mp, size, ns)
}
