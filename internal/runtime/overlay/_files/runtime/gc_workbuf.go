//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Lock-free unmanaged grey work buffer pool, per-M write-barrier pointer
// buffers, atomic object mark-bit helpers, and concurrent-mark new-span
// registration for multi-core tri-color GC marking.
//
// All package globals carry the `gc` prefix so lower's isGCTrackedGlobal
// excludes unmanaged OS-page metadata from strong root scanning. All helpers
// are //go:nosplit, division-free, and zero-Go-heap-allocation so write
// barriers never recurse or nest runtime mutexes.

const (
	// gcWorkBuf holds 254 grey (span, slot) entries (~4 KiB on 64-bit, 4 per 16 KiB slab).
	gcWorkBufCap    = 254
	gcWorkSlabShift = 2
	gcWorkSlabMask  = (1 << gcWorkSlabShift) - 1
	gcWorkSlabBufs  = 1 << gcWorkSlabShift
	gcWorkMaxSlabs  = 256 // Up to 1024 workbufs (260,096 simultaneous grey entries)
	gcWorkWarmSlabs = 8   // Retain up to 8 slabs (128 KiB) warm across cycles
	gcWorkInitSlabs = 4   // Pre-allocate 4 slabs (16 workbufs) ahead of STW1
	// Bloom filter on (addr >> gcPageCacheShift) for spans mapped during
	// concurrent marking; false positives only cost a linear new-span scan.
	gcNewSpanBloomWords = 128
	gcNewSpanBloomBits  = gcNewSpanBloomWords * 64
	gcNewSpanBloomMask  = gcNewSpanBloomBits - 1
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

	// Unmanaged slab directory for gcWorkBuf (2 KiB static BSS on 64-bit).
	gcWorkSlabLock  rtMutex
	gcWorkSlabs     [gcWorkMaxSlabs]unsafe.Pointer
	gcWorkSlabCount uint32

	// Newly mapped OS spans created while gcSpanIdx is frozen during concurrent mark.
	gcMarkNewSpans     unsafe.Pointer              // *gcSpan (atomic; linked via gcSpan.newMarkNext)
	gcMarkNewSpanCount uint32                      // Atomic count of spans queued on gcMarkNewSpans
	gcNewSpanMinAddr   uint64                      // Atomic min start addr across gcMarkNewSpans
	gcNewSpanMaxAddr   uint64                      // Atomic max limit addr across gcMarkNewSpans
	gcNewSpanBloom     [gcNewSpanBloomWords]uint64 // atomic bloom filter on (addr >> gcPageCacheShift)
)

// --- Atomic mark-bit & span-lookup helpers ---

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

// gcSetSingleBitAtomic sets one bit in a span bitmap word atomically.
//
//go:nosplit
func gcSetSingleBitAtomic(bits *[gcBitmapWords]uint64, slot uint16) {
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	p := (*uint64)(unsafe.Add(unsafe.Pointer(&bits[0]), uintptr(w)*unsafe.Sizeof(uint64(0))))
	rtAtomicOr64(p, bit)
}

// --- New-span registration while gcSpanIdx is frozen during concurrent mark ---

//go:nosplit
func gcNewSpanBloomWord(idx uintptr) *uint64 {
	return (*uint64)(unsafe.Add(unsafe.Pointer(&gcNewSpanBloom[0]), (idx&(gcNewSpanBloomWords-1))*unsafe.Sizeof(uint64(0))))
}

//go:nosplit
func gcNewSpanBloomHas(addr uintptr) bool {
	p := (addr >> gcPageCacheShift) & gcNewSpanBloomMask
	w := rtAtomicLoadRelaxed64(gcNewSpanBloomWord(p >> 6))
	return (w & (uint64(1) << uint64(p&63))) != 0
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

// gcRegisterNewSpanDuringMarkLocked publishes a freshly mapped OS span without
// mutating gcSpanIdx while concurrent mark workers read gcSpanIdx lock-free.
// Caller holds gcHeapLock.
//
//go:nosplit
//go:nowritebarrierrec
func gcRegisterNewSpanDuringMarkLocked(sp *gcSpan) {
	sp.registered = 0
	sp.dead = 0
	gcExpandHeapBoundsLocked(sp.start, sp.limit)
	s64, l64 := uint64(sp.start), uint64(sp.limit)
	if curMin := rtAtomicLoad64(&gcNewSpanMinAddr); curMin == 0 || s64 < curMin {
		rtAtomicStore64(&gcNewSpanMinAddr, s64)
	}
	if curMax := rtAtomicLoad64(&gcNewSpanMaxAddr); l64 > curMax {
		rtAtomicStore64(&gcNewSpanMaxAddr, l64)
	}
	firstP := sp.start >> gcPageCacheShift
	lastP := (sp.limit - 1) >> gcPageCacheShift
	if lastP-firstP >= gcNewSpanBloomBits {
		for i := uintptr(0); i < gcNewSpanBloomWords; i++ {
			rtAtomicStore64(gcNewSpanBloomWord(i), ^uint64(0))
		}
	} else {
		for p := firstP; p <= lastP; p++ {
			b := p & gcNewSpanBloomMask
			rtAtomicOr64(gcNewSpanBloomWord(b>>6), uint64(1)<<uint64(b&63))
		}
	}
	sp.newMarkNext = (*gcSpan)(rtAtomicLoadPtr(&gcMarkNewSpans))
	rtAtomicXadd32(&gcMarkNewSpanCount, 1)
	rtAtomicFence()
	rtAtomicStorePtr(&gcMarkNewSpans, unsafe.Pointer(sp))
	if lastP-firstP < 64 {
		for p := firstP; p <= lastP; p++ {
			rtAtomicStoreRelaxedPtr(&gcPageCache[p&(gcPageCacheSize-1)], unsafe.Pointer(sp))
		}
	}
}

// gcFindNewMarkSpan resolves an address belonging to a span mapped during the
// active concurrent mark window, gated by min/max bounds and the bloom filter.
//
//go:noinline
//go:nosplit
func gcFindNewMarkSpan(addr uintptr, cacheSlot uintptr) *gcSpan {
	minAddr := rtAtomicLoad64(&gcNewSpanMinAddr)
	maxAddr := rtAtomicLoad64(&gcNewSpanMaxAddr)
	a64 := uint64(addr)
	if minAddr == 0 || a64 < minAddr || a64 >= maxAddr || !gcNewSpanBloomHas(addr) {
		return nil
	}
	for sp := (*gcSpan)(rtAtomicLoadPtr(&gcMarkNewSpans)); sp != nil; sp = sp.newMarkNext {
		if addr >= sp.start && addr < sp.limit {
			rtAtomicStoreRelaxedPtr(&gcPageCache[cacheSlot], unsafe.Pointer(sp))
			return sp
		}
	}
	return nil
}

// gcMergeNewSpansSTW folds all spans mapped during concurrent marking into the
// sorted gcSpanIdx array during STW2. Any replaced gcSpanIdx OS buffer is
// returned so the caller calls osFreePages strictly outside STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcMergeNewSpansSTW() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	head := (*gcSpan)(rtAtomicLoadPtr(&gcMarkNewSpans))
	if head == nil {
		return nil, 0
	}
	var count uintptr
	for sp := head; sp != nil; sp = sp.newMarkNext {
		count++
	}
	if gcSpanIdxPtr == nil {
		gcSpanIdxPtr = &gcSpanIdxBoot[0]
		gcSpanIdxCap = uintptr(len(gcSpanIdxBoot))
	}
	if gcSpanIdxLen+count > gcSpanIdxCap {
		entrySz := unsafe.Sizeof(gcSpanRange{})
		newCap := gcSpanIdxCap
		if newCap == 0 {
			newCap = uintptr(len(gcSpanIdxBoot))
		}
		for newCap < gcSpanIdxLen+count {
			nextCap := newCap << 1
			if nextCap <= newCap {
				rtOOM()
			}
			newCap = nextCap
		}
		reqBytes, mulOK := gcMulNoOverflow(newCap, entrySz)
		if !mulOK {
			rtOOM()
		}
		newBytes, ok := gcAlignPage(reqBytes)
		if !ok {
			rtOOM()
		}
		newBuf := osAllocPages(newBytes)
		if newBuf == nil {
			rtOOM()
		}
		if gcSpanIdxLen > 0 {
			memmove(newBuf, unsafe.Pointer(gcSpanIdxPtr), gcSpanIdxLen*entrySz)
		}
		if gcSpanIdxOSB > 0 {
			oldBuf = unsafe.Pointer(gcSpanIdxPtr)
			oldBytes = gcSpanIdxOSB
		}
		gcSpanIdxPtr = (*gcSpanRange)(newBuf)
		actualCap := newCap
		for {
			nextCap := actualCap << 1
			if nextCap <= actualCap {
				break
			}
			nextBytes, fitOK := gcMulNoOverflow(nextCap, entrySz)
			if !fitOK || nextBytes > newBytes {
				break
			}
			actualCap = nextCap
		}
		gcSpanIdxCap = actualCap
		gcSpanIdxOSB = newBytes
		if uint64(oldBytes) <= gcOSHeapBytes {
			gcOSHeapBytes -= uint64(oldBytes)
		} else {
			gcOSHeapBytes = 0
		}
		gcOSHeapBytes += uint64(newBytes)
	}
	rtAtomicStorePtr(&gcMarkNewSpans, nil)
	rtAtomicStore32(&gcMarkNewSpanCount, 0)
	rtAtomicStore64(&gcNewSpanMinAddr, 0)
	rtAtomicStore64(&gcNewSpanMaxAddr, 0)
	for i := uintptr(0); i < gcNewSpanBloomWords; i++ {
		rtAtomicStore64(gcNewSpanBloomWord(i), 0)
	}
	for sp := head; sp != nil; {
		next := sp.newMarkNext
		sp.newMarkNext = nil
		gcRegisterSpanLocked(sp)
		sp = next
	}
	return oldBuf, oldBytes
}

// --- Lock-free gcWorkBuf pool ---

//go:nosplit
func gcWorkBufByIdx(idx uint32) *gcWorkBuf {
	slabIdx := uintptr(idx >> gcWorkSlabShift)
	inSlab := uintptr(idx & gcWorkSlabMask)
	slab := rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&gcWorkSlabs[0]), slabIdx*unsafe.Sizeof(unsafe.Pointer(nil)))))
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
	if rtAtomicLoadRelaxed32(&gcWorkSlabCount) >= gcWorkMaxSlabs {
		return nil
	}
	raw := osAllocPages(gcSmallSpan16K)
	if raw == nil {
		return nil
	}
	gcWorkSlabLock.lock()
	slabIdx := rtAtomicLoadRelaxed32(&gcWorkSlabCount)
	if slabIdx >= gcWorkMaxSlabs {
		gcWorkSlabLock.unlock()
		osFreePages(raw, gcSmallSpan16K)
		return nil
	}
	stride := unsafe.Sizeof(gcWorkBuf{})
	baseIdx := slabIdx << gcWorkSlabShift
	for j := uint32(0); j < gcWorkSlabBufs; j++ {
		b := (*gcWorkBuf)(unsafe.Add(raw, uintptr(j)*stride))
		b.poolIdx = baseIdx + j
		b.stackNxt = 0
		b.count = 0
	}
	rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&gcWorkSlabs[0]), uintptr(slabIdx)*unsafe.Sizeof(unsafe.Pointer(nil)))), raw)
	rtAtomicStore32(&gcWorkSlabCount, slabIdx+1)
	gcWorkSlabLock.unlock()

	for j := uint32(1); j < gcWorkSlabBufs; j++ {
		gcWorkPushFree((*gcWorkBuf)(unsafe.Add(raw, uintptr(j)*stride)))
	}
	return (*gcWorkBuf)(raw)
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
func gcWorkPushLocal(mp *mState, sp *gcSpan, slot uint16) {
	if mp != nil {
		buf := (*gcWorkBuf)(mp.gcWorkBuf)
		if buf != nil && buf.count < gcWorkBufCap {
			*gcWorkEntryAt(buf, buf.count) = gcMarkEntry{sp: sp, slot: uint32(slot)}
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
		*gcWorkEntryAt(nb, 0) = gcMarkEntry{sp: sp, slot: uint32(slot)}
		nb.count = 1
		mp.gcWorkBuf = unsafe.Pointer(nb)
		return
	}
	nb := gcWorkGetEmpty(nil)
	if nb == nil {
		rtAtomicStore32(&gcMarkOverflowFlag, 1)
		return
	}
	*gcWorkEntryAt(nb, 0) = gcMarkEntry{sp: sp, slot: uint32(slot)}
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
		*gcWorkEntryAt(cur, cur.count) = gcMarkEntry{sp: sp, slot: uint32(slot)}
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
			gcMarkPush(e.sp, uint16(e.slot))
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
			gcMarkPush(e.sp, uint16(e.slot))
		}
		gcWorkPutEmpty(buf)
	}
	rtAtomicStore32(&gcWorkFullCnt, 0)
}

// gcWorkTrimSlabsSTW detaches excess workbuf slabs above gcWorkWarmSlabs during
// STW2 and rebuilds gcWorkFreeTop over the kept warm slabs. Detached slabs are
// returned as a linked list via their first pointer word for unlocked osFreePages.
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
		slot := (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&gcWorkSlabs[0]), uintptr(i)*unsafe.Sizeof(unsafe.Pointer(nil))))
		raw := rtAtomicLoadPtr(slot)
		rtAtomicStorePtr(slot, nil)
		if raw != nil {
			*(*unsafe.Pointer)(raw) = detachHead
			detachHead = raw
		}
	}
	rtAtomicStore32(&gcWorkSlabCount, gcWorkWarmSlabs)
	rtAtomicStore64(&gcWorkFullTop, 0)
	rtAtomicStore64(&gcWorkFreeTop, 0)
	rtAtomicStore32(&gcWorkFullCnt, 0)
	stride := unsafe.Sizeof(gcWorkBuf{})
	for s := uint32(0); s < gcWorkWarmSlabs; s++ {
		raw := rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&gcWorkSlabs[0]), uintptr(s)*unsafe.Sizeof(unsafe.Pointer(nil)))))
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

// gcMarkScanOne scans one grey heap object concurrently, loading each aligned
// pointer word atomically and shading non-nil targets via lock-free gcMarkShadeOne.
//
//go:nosplit
func gcMarkScanOne(mp *mState, sp *gcSpan, slot uint16) uintptr {
	if sp.noscan != 0 {
		return 0
	}
	base := unsafe.Add(sp.base, uintptr(slot)*sp.elemSize)
	scanSize := sp.elemSize
	if sp.kind == gcSpanLarge && sp.reqSize > 0 && sp.reqSize < scanSize {
		scanSize = sp.reqSize
	}
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	for off := uintptr(0); off+ptrSz <= scanSize; off += ptrSz {
		p := rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Add(base, off)))
		if p != nil {
			gcMarkShadeOne(mp, p)
		}
	}
	return scanSize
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
// non-full spans in mp.mcache to gcPartialSpans so zero spans leak on worker
// retirement or foreign-thread exit, and flushes mp's local allocation counters.
//
//go:nosplit
//go:nowritebarrierrec
func gcFlushAndReleaseMCache(mp *mState) {
	if mp == nil {
		return
	}
	hasAny := false
	for bin := 0; bin < gcNumBins; bin++ {
		if mp.tlab[bin][0] != nil || mp.mcache[bin] != nil {
			gcFlushTLABBin(mp, bin, false)
			if mp.mcache[bin] != nil {
				hasAny = true
			}
		}
	}
	if hasAny {
		gcHeapLock.lock()
		for bin := 0; bin < gcNumBins; bin++ {
			sp := (*gcSpan)(mp.mcache[bin])
			if sp == nil {
				continue
			}
			mp.mcache[bin] = nil
			if sp.nalloc < sp.nelems {
				gcPushPartialSpan(sp)
			}
		}
		gcHeapLock.unlock()
	}
	if rtMultiM != 0 {
		gcFlushLocalCounters(mp)
	}
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
		gcWBFlushM(mp)
		gcWorkFlushLocal(mp)
	}
}
