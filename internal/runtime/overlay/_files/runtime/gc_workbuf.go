//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Lock-free unmanaged grey work buffer pool backed by a 2-level dynamically
// growable OS-page slab directory (supporting >500M simultaneous grey entries
// with zero fixed-cap overflow), atomic mark-bit helpers, and oblet-chunked
// concurrent object scanning.
//
// All package globals carry the `gc` prefix and are classified unmanaged in
// runtimeGCRootRegistry. All helpers are //go:nosplit, division-free, and
// zero-Go-heap-allocation so write barriers never recurse or nest mutexes.

const (
	// gcWorkBuf holds 254 grey (span, slot) entries (~4 KiB on 64-bit, 4 per 16 KiB slab).
	gcWorkBufCap    = 254
	gcWorkSlabShift = 2
	gcWorkSlabMask  = (1 << gcWorkSlabShift) - 1
	gcWorkSlabBufs  = 1 << gcWorkSlabShift

	// 2-level unmanaged slab directory: L1[256] -> 16 KiB L2 pages of slab ptrs.
	// On 64-bit: 256 * 2048 = 524,288 slabs = 2,097,152 workbufs (532M+ entries).
	gcWorkPtrShift  uint = uint(2 + (^uintptr(0) >> 63)) // 3 on 64-bit, 2 on 32-bit
	gcWorkL2Shift   uint = 14 - gcWorkPtrShift           // 11 on 64-bit (2048/page), 12 on 32-bit (4096/page)
	gcWorkL2Entries      = 1 << gcWorkL2Shift
	gcWorkL2Mask         = gcWorkL2Entries - 1
	gcWorkMaxSlabs       = gcWorkL1Cap * gcWorkL2Entries

	gcWorkWarmSlabs = 16 // Retain up to 16 slabs (256 KiB) warm across cycles
	gcWorkInitSlabs = 16 // Pre-allocate 16 slabs (64 workbufs, 16,256 entries) ahead of STW1

	// Large-object oblet chunking: 32 KiB (4096 pointers on 64-bit) per chunk so
	// huge pointer arrays/slices scan in parallel and never stall STW2.
	gcObletShift = 15
	gcObletBytes = uintptr(1) << gcObletShift
)

type gcWorkBuf struct {
	poolIdx  uint32
	stackNxt uint32
	count    uint32
	_pad     uint32
	entries  [gcWorkBufCap]gcMarkEntry
}

var (
	// Lock-free ABA-safe tagged stacks: upper 32 bits = monotonic seq, lower 32 bits = poolIdx+1 (0 = empty).
	gcWorkFullTop      uint64
	gcWorkFreeTop      uint64
	gcWorkFullCnt      uint32
	gcMarkOverflowFlag uint32

	// 2-level unmanaged slab directory for gcWorkBuf (2 KiB static BSS on 64-bit).
	gcWorkSlabLock  rtMutex
	gcWorkSlabDir   [gcWorkL1Cap]unsafe.Pointer
	gcWorkSlabCount uint32
)

// --- Atomic mark-bit helpers ---

// gcTryMarkBit atomically sets sp.markBits for slot and reports whether this
// caller transitioned the object from White (0) to marked (1).
//
//go:nosplit
func gcTryMarkBit(sp *gcSpan, slot uint16) bool {
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	p := (*uint64)(unsafe.Add(unsafe.Pointer(&sp.markBits[0]), uintptr(w)*unsafe.Sizeof(uint64(0))))
	for {
		old := rtAtomicLoad64(p)
		if (old & bit) != 0 {
			return false
		}
		if rtAtomicCas64(p, old, old|bit) {
			return true
		}
	}
}

// gcSetBitRangeAtomic atomically sets [start, start+count) in bits and returns
// the exact count of bits transitioned from 0 to 1.
//
//go:nosplit
func gcSetBitRangeAtomic(bits *[gcBitmapWords]uint64, start, count uint16) uint16 {
	var newlySet uint16
	for s, rem := start, count; rem > 0; {
		w := s >> 6
		lo := s & 63
		take := min(rem, 64-lo)
		mask := ^uint64(0)
		if take < 64 {
			mask = ((uint64(1) << uint64(take)) - 1) << uint64(lo)
		}
		p := (*uint64)(unsafe.Add(unsafe.Pointer(&bits[0]), uintptr(w)*unsafe.Sizeof(uint64(0))))
		for {
			old := rtAtomicLoad64(p)
			if (old & mask) == mask {
				break
			}
			if rtAtomicCas64(p, old, old|mask) {
				newlySet += uint16(rtPopcount64(mask &^ old))
				break
			}
		}
		s += take
		rem -= take
	}
	return newlySet
}

// gcClearBitRangeAtomic atomically clears [start, start+count) in bits and
// returns the exact count of bits transitioned from 1 to 0.
//
//go:nosplit
func gcClearBitRangeAtomic(bits *[gcBitmapWords]uint64, start, count uint16) uint16 {
	var cleared uint16
	for s, rem := start, count; rem > 0; {
		w := s >> 6
		lo := s & 63
		take := min(rem, 64-lo)
		mask := ^uint64(0)
		if take < 64 {
			mask = ((uint64(1) << uint64(take)) - 1) << uint64(lo)
		}
		p := (*uint64)(unsafe.Add(unsafe.Pointer(&bits[0]), uintptr(w)*unsafe.Sizeof(uint64(0))))
		for {
			old := rtAtomicLoad64(p)
			if (old & mask) == 0 {
				break
			}
			if rtAtomicCas64(p, old, old&^mask) {
				cleared += uint16(rtPopcount64(old & mask))
				break
			}
		}
		s += take
		rem -= take
	}
	return cleared
}

// gcSetSingleBitAtomic sets one bit in a span bitmap word atomically.
//
//go:nosplit
func gcSetSingleBitAtomic(bits *[gcBitmapWords]uint64, slot uint16) {
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	p := (*uint64)(unsafe.Add(unsafe.Pointer(&bits[0]), uintptr(w)*unsafe.Sizeof(uint64(0))))
	rtAtomicOr64(p, bit)
}

// --- Lock-free gcWorkBuf pool (2-level dynamic slab directory) ---

//go:nosplit
func gcWorkL1Slot(l1 uintptr) *unsafe.Pointer {
	return (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&gcWorkSlabDir[0]), l1*unsafe.Sizeof(unsafe.Pointer(nil))))
}

// gcExpandHeapBoundsLocked monotonically widens [gcHeapMinAddr, gcHeapMaxAddr)
// using release stores BEFORE publishing any pointer into [start, limit).
// Caller holds gcHeapLock (or STW).
//
//go:nosplit
//go:nowritebarrierrec
func gcExpandHeapBoundsLocked(start, limit uintptr) {
	s64, l64 := uint64(start), uint64(limit)
	if s64 < rtAtomicLoadRelaxed64(&gcHeapMinAddr) {
		rtAtomicStore64(&gcHeapMinAddr, s64)
	}
	if l64 > rtAtomicLoadRelaxed64(&gcHeapMaxAddr) {
		rtAtomicStore64(&gcHeapMaxAddr, l64)
	}
}

// gcSTWRangeBounds loads the current heap and stack-object [min, min+len)
// intervals for fast register-only non-heap rejection during STW scanning.
//
//go:nosplit
//go:nowritebarrierrec
func gcSTWRangeBounds() (minAddr, rangeLen uint64, soMin, soLen uintptr) {
	minAddr = rtAtomicLoadRelaxed64(&gcHeapMinAddr)
	if maxAddr := rtAtomicLoadRelaxed64(&gcHeapMaxAddr); maxAddr > minAddr {
		rangeLen = maxAddr - minAddr
	}
	soMin = gcStackObjMinAddr
	if soMax := gcStackObjMaxAddr; soMax > soMin {
		soLen = soMax - soMin
	}
	return minAddr, rangeLen, soMin, soLen
}

//go:nosplit
func gcScanRootEntries(base unsafe.Pointer, count uintptr) {
	const rootPtrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	for i := uintptr(0); i < count; i++ {
		e := (*gcRootEntry)(unsafe.Add(base, i*unsafe.Sizeof(gcRootEntry{})))
		if e.addr == nil || e.size < rootPtrSz {
			continue
		}
		if e.ptrMask != nil {
			gcScanMaskWords(e.addr, e.size, e.ptrMask, 0)
		} else {
			gcShadeRangeWords(e.addr, e.size)
		}
	}
}

//go:nosplit
func gcWorkBufByIdx(idx uint32) *gcWorkBuf {
	slabIdx := uintptr(idx >> gcWorkSlabShift)
	inSlab := uintptr(idx & gcWorkSlabMask)
	l1 := slabIdx >> uint(gcWorkL2Shift)
	l2 := slabIdx & gcWorkL2Mask
	dirPage := rtAtomicLoadPtr(gcWorkL1Slot(l1))
	slab := rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Add(dirPage, l2*unsafe.Sizeof(unsafe.Pointer(nil)))))
	return (*gcWorkBuf)(unsafe.Add(slab, inSlab*unsafe.Sizeof(gcWorkBuf{})))
}

//go:nosplit
func gcWorkEntryAt(buf *gcWorkBuf, i uint32) *gcMarkEntry {
	return (*gcMarkEntry)(unsafe.Add(unsafe.Pointer(&buf.entries[0]), uintptr(i)*unsafe.Sizeof(gcMarkEntry{})))
}

//go:nosplit
func gcWorkPushFree(buf *gcWorkBuf) {
	idx1 := buf.poolIdx + 1
	for {
		old := rtAtomicLoad64(&gcWorkFreeTop)
		rtAtomicStoreRelaxed32(&buf.stackNxt, uint32(old))
		next := (((old >> 32) + 1) << 32) | uint64(idx1)
		if rtAtomicCas64(&gcWorkFreeTop, old, next) {
			return
		}
	}
}

//go:nosplit
func gcWorkPopFree() *gcWorkBuf {
	for {
		old := rtAtomicLoad64(&gcWorkFreeTop)
		idx1 := uint32(old)
		if idx1 == 0 {
			return nil
		}
		buf := gcWorkBufByIdx(idx1 - 1)
		nxt := rtAtomicLoadRelaxed32(&buf.stackNxt)
		next := (((old >> 32) + 1) << 32) | uint64(nxt)
		if rtAtomicCas64(&gcWorkFreeTop, old, next) {
			rtAtomicStoreRelaxed32(&buf.stackNxt, 0)
			return buf
		}
	}
}

//go:noinline
//go:nosplit
func gcWorkAllocSlab() *gcWorkBuf {
	raw := osAllocPages(gcSmallSpan16K)
	if raw == nil {
		return nil
	}
	for {
		gcWorkSlabLock.lock()
		slabIdx := rtAtomicLoadRelaxed32(&gcWorkSlabCount)
		l1 := uintptr(slabIdx) >> uint(gcWorkL2Shift)
		if l1 >= gcWorkL1Cap {
			gcWorkSlabLock.unlock()
			osFreePages(raw, gcSmallSpan16K)
			return nil
		}
		dirPage := rtAtomicLoadPtr(gcWorkL1Slot(l1))
		if dirPage == nil {
			gcWorkSlabLock.unlock()
			newDir := osAllocPages(gcSmallSpan16K)
			if newDir == nil {
				osFreePages(raw, gcSmallSpan16K)
				return nil
			}
			memclrNoHeapPointers(newDir, gcSmallSpan16K)
			gcWorkSlabLock.lock()
			if rtAtomicLoadPtr(gcWorkL1Slot(l1)) == nil {
				rtAtomicStorePtr(gcWorkL1Slot(l1), newDir)
				gcWorkSlabLock.unlock()
			} else {
				gcWorkSlabLock.unlock()
				osFreePages(newDir, gcSmallSpan16K)
			}
			continue
		}
		l2 := uintptr(slabIdx) & gcWorkL2Mask
		stride := unsafe.Sizeof(gcWorkBuf{})
		baseIdx := slabIdx << gcWorkSlabShift
		for j := uint32(0); j < gcWorkSlabBufs; j++ {
			b := (*gcWorkBuf)(unsafe.Add(raw, uintptr(j)*stride))
			b.poolIdx = baseIdx + j
			b.stackNxt = 0
			b.count = 0
		}
		rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Add(dirPage, l2*unsafe.Sizeof(unsafe.Pointer(nil)))), raw)
		rtAtomicStore32(&gcWorkSlabCount, slabIdx+1)
		gcWorkSlabLock.unlock()

		for j := uint32(1); j < gcWorkSlabBufs; j++ {
			gcWorkPushFree((*gcWorkBuf)(unsafe.Add(raw, uintptr(j)*stride)))
		}
		return (*gcWorkBuf)(raw)
	}
}

//go:nosplit
func gcWorkGetEmpty(mp *mState) *gcWorkBuf {
	if buf := gcWorkPopFree(); buf != nil {
		buf.count = 0
		return buf
	}
	if mp == nil || mp.locks == 0 {
		return gcWorkAllocSlab()
	}
	return nil
}

//go:nosplit
func gcWorkPutEmpty(buf *gcWorkBuf) {
	if buf == nil {
		return
	}
	buf.count = 0
	gcWorkPushFree(buf)
}

//go:nosplit
func gcWorkPushFull(buf *gcWorkBuf) {
	if buf == nil || buf.count == 0 {
		if buf != nil {
			gcWorkPutEmpty(buf)
		}
		return
	}
	rtAtomicXadd32(&gcWorkFullCnt, 1)
	idx1 := buf.poolIdx + 1
	for {
		old := rtAtomicLoad64(&gcWorkFullTop)
		rtAtomicStoreRelaxed32(&buf.stackNxt, uint32(old))
		next := (((old >> 32) + 1) << 32) | uint64(idx1)
		if rtAtomicCas64(&gcWorkFullTop, old, next) {
			return
		}
	}
}

//go:nosplit
func gcWorkPopGlobal() *gcWorkBuf {
	for {
		old := rtAtomicLoad64(&gcWorkFullTop)
		idx1 := uint32(old)
		if idx1 == 0 {
			return nil
		}
		buf := gcWorkBufByIdx(idx1 - 1)
		nxt := rtAtomicLoadRelaxed32(&buf.stackNxt)
		next := (((old >> 32) + 1) << 32) | uint64(nxt)
		if rtAtomicCas64(&gcWorkFullTop, old, next) {
			rtAtomicStoreRelaxed32(&buf.stackNxt, 0)
			rtAtomicXadd32(&gcWorkFullCnt, -1)
			return buf
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcWorkPushLocal(mp *mState, sp *gcSpan, slot uint32) {
	if mp != nil {
		buf := (*gcWorkBuf)(mp.gcWorkBuf)
		if buf != nil && buf.count < gcWorkBufCap {
			*gcWorkEntryAt(buf, buf.count) = gcMarkEntry{sp: sp, slot: slot}
			buf.count++
			return
		}
		if buf != nil {
			mp.gcWorkBuf = nil
			gcWorkPushFull(buf)
		}
		nb := gcWorkGetEmpty(mp)
		if nb == nil {
			rtAtomicStore32(&gcMarkOverflowFlag, 1)
			return
		}
		*gcWorkEntryAt(nb, 0) = gcMarkEntry{sp: sp, slot: slot}
		nb.count = 1
		mp.gcWorkBuf = unsafe.Pointer(nb)
		return
	}
	nb := gcWorkGetEmpty(nil)
	if nb == nil {
		rtAtomicStore32(&gcMarkOverflowFlag, 1)
		return
	}
	*gcWorkEntryAt(nb, 0) = gcMarkEntry{sp: sp, slot: slot}
	nb.count = 1
	gcWorkPushFull(nb)
}

//go:nosplit
//go:nowritebarrierrec
func gcWorkFlushLocal(mp *mState) {
	if mp == nil || mp.gcWorkBuf == nil {
		return
	}
	buf := (*gcWorkBuf)(mp.gcWorkBuf)
	mp.gcWorkBuf = nil
	if buf.count > 0 {
		gcWorkPushFull(buf)
	} else {
		gcWorkPutEmpty(buf)
	}
}

// gcWorkEnsurePrealloc reserves warm workbuf slabs outside STW so STW1 root
// seeding and initial write-barrier flushes execute zero OS syscalls.
//
//go:nosplit
func gcWorkEnsurePrealloc() {
	for rtAtomicLoadRelaxed32(&gcWorkSlabCount) < gcWorkInitSlabs {
		buf := gcWorkAllocSlab()
		if buf == nil {
			return
		}
		gcWorkPutEmpty(buf)
	}
}

// gcWorkSeedFromMarkStackSTW transfers initial root-seeded grey objects from
// the STW mark stack into lock-free gcWorkBufs ready for concurrent workers.
// Uses only pre-allocated free buffers (zero osAllocPages inside STW1) and
// spreads initial roots across small seed buffers so multiple workers start
// marking in parallel immediately after STW1.
//
//go:nosplit
//go:nowritebarrierrec
func gcWorkSeedFromMarkStackSTW() {
	var cur *gcWorkBuf
	var seededBufs uint32
	for {
		sp, slot, ok := gcMarkPop()
		if !ok {
			break
		}
		if cur == nil {
			cur = gcWorkPopFree()
			if cur == nil {
				rtAtomicStore32(&gcMarkOverflowFlag, 1)
				break
			}
			cur.count = 0
		}
		*gcWorkEntryAt(cur, cur.count) = gcMarkEntry{sp: sp, slot: slot}
		cur.count++
		capLim := uint32(gcWorkBufCap)
		if seededBufs < 16 {
			capLim = 32
		}
		if cur.count >= capLim {
			gcWorkPushFull(cur)
			seededBufs++
			cur = nil
		}
	}
	if cur != nil {
		gcWorkPushFull(cur)
	}
}

// gcWorkDrainAllToMarkStackSTW moves any remaining concurrent workbufs (global
// and per-M) back into the STW mark stack during STW2 and recycles the buffers.
//
//go:nosplit
//go:nowritebarrierrec
func gcWorkDrainAllToMarkStackSTW() {
	for {
		buf := gcWorkPopGlobal()
		if buf == nil {
			break
		}
		for i := uint32(0); i < buf.count; i++ {
			e := gcWorkEntryAt(buf, i)
			gcMarkPush(e.sp, e.slot)
		}
		gcWorkPutEmpty(buf)
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.gcWorkBuf == nil {
			continue
		}
		buf := (*gcWorkBuf)(mp.gcWorkBuf)
		mp.gcWorkBuf = nil
		for i := uint32(0); i < buf.count; i++ {
			e := gcWorkEntryAt(buf, i)
			gcMarkPush(e.sp, e.slot)
		}
		gcWorkPutEmpty(buf)
	}
	rtAtomicStore32(&gcWorkFullCnt, 0)
}

// gcWorkTrimSlabsSTW detaches excess workbuf slabs above gcWorkWarmSlabs and
// any extra L2 directory pages during STW2, rebuilding gcWorkFreeTop over the
// kept warm slabs. Detached 16 KiB pages are chained via their first word for
// unlocked osFreePages outside STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcWorkTrimSlabsSTW() unsafe.Pointer {
	n := rtAtomicLoadRelaxed32(&gcWorkSlabCount)
	if n <= gcWorkWarmSlabs {
		return nil
	}
	var detachHead unsafe.Pointer
	for i := uint32(gcWorkWarmSlabs); i < n; i++ {
		l1 := uintptr(i) >> uint(gcWorkL2Shift)
		l2 := uintptr(i) & gcWorkL2Mask
		dirPage := rtAtomicLoadPtr(gcWorkL1Slot(l1))
		if dirPage == nil {
			continue
		}
		slot := (*unsafe.Pointer)(unsafe.Add(dirPage, l2*unsafe.Sizeof(unsafe.Pointer(nil))))
		raw := rtAtomicLoadPtr(slot)
		rtAtomicStorePtr(slot, nil)
		if raw != nil {
			*(*unsafe.Pointer)(raw) = detachHead
			detachHead = raw
		}
	}
	maxL1 := (uintptr(n - 1)) >> uint(gcWorkL2Shift)
	for l1 := uintptr(1); l1 <= maxL1 && l1 < gcWorkL1Cap; l1++ {
		dirPage := rtAtomicLoadPtr(gcWorkL1Slot(l1))
		if dirPage != nil {
			rtAtomicStorePtr(gcWorkL1Slot(l1), nil)
			*(*unsafe.Pointer)(dirPage) = detachHead
			detachHead = dirPage
		}
	}
	rtAtomicStore32(&gcWorkSlabCount, gcWorkWarmSlabs)
	rtAtomicStore64(&gcWorkFullTop, 0)
	rtAtomicStore64(&gcWorkFreeTop, 0)
	rtAtomicStore32(&gcWorkFullCnt, 0)
	dir0 := rtAtomicLoadPtr(gcWorkL1Slot(0))
	if dir0 == nil {
		return detachHead
	}
	stride := unsafe.Sizeof(gcWorkBuf{})
	for s := uint32(0); s < gcWorkWarmSlabs; s++ {
		raw := rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Add(dir0, uintptr(s)*unsafe.Sizeof(unsafe.Pointer(nil)))))
		if raw == nil {
			continue
		}
		baseIdx := s << gcWorkSlabShift
		for j := uint32(0); j < gcWorkSlabBufs; j++ {
			b := (*gcWorkBuf)(unsafe.Add(raw, uintptr(j)*stride))
			b.poolIdx = baseIdx + j
			b.stackNxt = 0
			b.count = 0
			gcWorkPushFree(b)
		}
	}
	return detachHead
}

//go:noinline
//go:nosplit
func gcWorkFreeDetachedSlabs(head unsafe.Pointer) {
	for head != nil {
		next := *(*unsafe.Pointer)(head)
		osFreePages(head, gcSmallSpan16K)
		head = next
	}
}

// gcMarkScanOne scans one grey heap object (or one 32 KiB oblet of a large
// scan object) concurrently through the unified precise/untyped heap scanner.
//
//go:nosplit
func gcMarkScanOne(mp *mState, sp *gcSpan, slot uint32, markedOut *uint64) uintptr {
	return gcScanSpanObject(mp, sp, slot, true, markedOut)
}

// gcFlushAllTLABs flushes all local counters, rolls back every M's unused TLAB
// tails into exact span bitmaps/counters, and detaches all per-M mcache spans.
// Caller MUST be inside STW (or single-M).
//
//go:nosplit
//go:nowritebarrierrec
func gcFlushAllTLABs() {
	gcFlushAllLocalCounters()
	flushedAny := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		for bin := 0; bin < gcNumBins; bin++ {
			gcFlushTLABBin(mp, bin, true)
			mp.mcache[bin] = nil
		}
		flushedAny = true
	}
	if !flushedAny {
		if mp := gTLS.m; mp != nil {
			for bin := 0; bin < gcNumBins; bin++ {
				gcFlushTLABBin(mp, bin, true)
				mp.mcache[bin] = nil
			}
		}
	}
}

// gcFlushAndReleaseMCache rolls back mp's unused TLAB tails, returns all
// non-full spans in mp.mcache to per-bin gcCentral partial lists so zero spans
// leak on worker retirement or foreign-thread exit, and flushes mp's local
// allocation counters.
//
//go:nosplit
//go:nowritebarrierrec
func gcFlushAndReleaseMCache(mp *mState) {
	if mp == nil {
		return
	}
	for bin := 0; bin < gcNumBins; bin++ {
		if mp.tlab[0][bin] != nil || mp.mcache[bin] != nil {
			gcFlushTLABBin(mp, bin, false)
			if sp := (*gcSpan)(mp.mcache[bin]); sp != nil {
				mp.mcache[bin] = nil
				if sp.nalloc < sp.nelems {
					gcCentralPushPartial(bin, sp)
				}
			}
		}
	}
	if rtMultiM != 0 {
		gcFlushLocalCounters(mp)
	}
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
		gcWBFlushM(mp)
		gcWorkFlushLocal(mp)
	}
}
