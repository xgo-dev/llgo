//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Lock-free bucketed registry for OS spans newly mapped while gcSpanIdx is
// frozen during concurrent marking, plus O(N + K log K) STW merge into the
// sorted span directory without O(K*N) element shifts.
//
// All package globals carry the `gc` prefix and are classified unmanaged in
// runtimeGCRootRegistry. All arithmetic is shift/mask-only (zero division).

const (
	gcNewSpanBucketMask    = gcNewSpanBucketCount - 1
	gcNewSpanBucketShift   = 20 // 1 MiB region granularity (<=16 x 64 KiB spans per bucket)
	gcNewSpanBloomWordMask = gcNewSpanBloomWords - 1
	gcNewSpanBloomBits     = gcNewSpanBloomWords * 64
	gcNewSpanBloomBitMask  = gcNewSpanBloomBits - 1
)

var (
	gcNewSpanBuckets   [gcNewSpanBucketCount]unsafe.Pointer // Atomic *gcSpan bucket heads (linked via newMarkNext)
	gcNewSpanCross     unsafe.Pointer                       // Atomic *gcSpan head for spans straddling a 1 MiB boundary
	gcMarkNewSpanCount uint32                               // Atomic count of spans mapped during concurrent mark
	gcNewSpanMinAddr   uint64                               // Atomic min start address across new mark spans
	gcNewSpanMaxAddr   uint64                               // Atomic max limit address across new mark spans
	gcNewSpanBloom     [gcNewSpanBloomWords]uint64          // Atomic bloom filter on (addr >> gcPageCacheShift)
)

//go:nosplit
func gcNewSpanBloomWord(idx uintptr) *uint64 {
	return (*uint64)(unsafe.Add(unsafe.Pointer(&gcNewSpanBloom[0]), (idx&gcNewSpanBloomWordMask)*unsafe.Sizeof(uint64(0))))
}

//go:nosplit
func gcNewSpanBloomHas(addr uintptr) bool {
	p := (addr >> gcPageCacheShift) & gcNewSpanBloomBitMask
	w := rtAtomicLoadRelaxed64(gcNewSpanBloomWord(p >> 6))
	return (w & (uint64(1) << uint64(p&63))) != 0
}

//go:nosplit
func gcNewSpanBucketSlot(idx uintptr) *unsafe.Pointer {
	return (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&gcNewSpanBuckets[0]), (idx&gcNewSpanBucketMask)*unsafe.Sizeof(unsafe.Pointer(nil))))
}

// gcRegisterNewSpanDuringMarkLocked publishes a freshly mapped OS span into the
// lock-free bucketed new-span table while concurrent mark workers read gcSpanIdx.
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
			b := p & gcNewSpanBloomBitMask
			rtAtomicOr64(gcNewSpanBloomWord(b>>6), uint64(1)<<uint64(b&63))
		}
	}

	b0 := sp.start >> gcNewSpanBucketShift
	b1 := (sp.limit - 1) >> gcNewSpanBucketShift
	if b0 == b1 {
		headSlot := gcNewSpanBucketSlot(b0)
		sp.newMarkNext = (*gcSpan)(rtAtomicLoadPtr(headSlot))
		rtAtomicFence()
		rtAtomicStorePtr(headSlot, unsafe.Pointer(sp))
	} else {
		sp.newMarkNext = (*gcSpan)(rtAtomicLoadPtr(&gcNewSpanCross))
		rtAtomicFence()
		rtAtomicStorePtr(&gcNewSpanCross, unsafe.Pointer(sp))
	}
	rtAtomicXadd32(&gcMarkNewSpanCount, 1)

	if lastP-firstP < 64 {
		for p := firstP; p <= lastP; p++ {
			rtAtomicStoreRelaxedPtr(&gcPageCache[p&(gcPageCacheSize-1)], unsafe.Pointer(sp))
		}
	}
}

// gcFindNewMarkSpan resolves an address belonging to a span mapped during the
// active concurrent mark window in O(1) expected time via bounds, bloom filter,
// and 1 MiB region bucketing.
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
	bSlot := gcNewSpanBucketSlot(addr >> gcNewSpanBucketShift)
	for sp := (*gcSpan)(rtAtomicLoadPtr(bSlot)); sp != nil; sp = sp.newMarkNext {
		if addr >= sp.start && addr < sp.limit {
			rtAtomicStoreRelaxedPtr(&gcPageCache[cacheSlot], unsafe.Pointer(sp))
			return sp
		}
	}
	for sp := (*gcSpan)(rtAtomicLoadPtr(&gcNewSpanCross)); sp != nil; sp = sp.newMarkNext {
		if addr >= sp.start && addr < sp.limit {
			rtAtomicStoreRelaxedPtr(&gcPageCache[cacheSlot], unsafe.Pointer(sp))
			return sp
		}
	}
	return nil
}

//go:nosplit
//go:nowritebarrierrec
func gcSpanIdxSwap(i, j uintptr) {
	a := gcSpanIdxEntry(i)
	b := gcSpanIdxEntry(j)
	tmp := *a
	*a = *b
	*b = tmp
}

//go:nosplit
//go:nowritebarrierrec
func gcSpanIdxSiftDown(base, root, count uintptr) {
	for {
		child := (root << 1) + 1
		if child >= count {
			return
		}
		if child+1 < count && gcSpanIdxEntry(base+child).start < gcSpanIdxEntry(base+child+1).start {
			child++
		}
		if gcSpanIdxEntry(base+root).start >= gcSpanIdxEntry(base+child).start {
			return
		}
		gcSpanIdxSwap(base+root, base+child)
		root = child
	}
}

// gcSpanIdxSortRange sorts gcSpanIdx[base : base+count] in-place by start
// address using division-free heapsort (O(count log count), zero allocation).
//
//go:nosplit
//go:nowritebarrierrec
func gcSpanIdxSortRange(base, count uintptr) {
	if count <= 1 {
		return
	}
	for start := count >> 1; start > 0; {
		start--
		gcSpanIdxSiftDown(base, start, count)
	}
	for end := count; end > 1; {
		end--
		gcSpanIdxSwap(base, base+end)
		gcSpanIdxSiftDown(base, 0, end)
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcMergeNewSpanChainSTW(head *gcSpan, newMin uintptr) (uintptr, uintptr) {
	if head == nil {
		return 0, newMin
	}
	var appended uintptr
	for sp := head; sp != nil; {
		next := sp.newMarkNext
		sp.newMarkNext = nil
		e := gcSpanIdxEntry(gcSpanIdxLen)
		e.start = sp.start
		e.limit = sp.limit
		e.sp = sp
		sp.registered = 1
		sp.dead = 0
		gcSpanIdxLen++
		appended++
		if sp.start < newMin {
			newMin = sp.start
		}
		firstP := sp.start >> gcPageCacheShift
		lastP := (sp.limit - 1) >> gcPageCacheShift
		if lastP-firstP < 64 {
			for p := firstP; p <= lastP; p++ {
				rtAtomicStoreRelaxedPtr(&gcPageCache[p&(gcPageCacheSize-1)], unsafe.Pointer(sp))
			}
		}
		sp = next
	}
	return appended, newMin
}

// gcMergeNewSpansSTW folds all spans mapped during concurrent marking into the
// sorted gcSpanIdx array during STW2 in O(N + K log K) time. Any replaced
// gcSpanIdx OS buffer is returned so the caller calls osFreePages outside STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcMergeNewSpansSTW() (oldBuf unsafe.Pointer, oldBytes uintptr) {
	count := uintptr(rtAtomicLoad32(&gcMarkNewSpanCount))
	if count == 0 {
		return nil, 0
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
	}

	oldLen := gcSpanIdxLen
	var prevMax uintptr
	if oldLen > 0 {
		prevMax = gcSpanIdxEntry(oldLen - 1).start
	}
	newMin := ^uintptr(0)
	var appended uintptr

	for i := uintptr(0); i < gcNewSpanBucketCount; i++ {
		slot := gcNewSpanBucketSlot(i)
		if head := (*gcSpan)(rtAtomicLoadPtr(slot)); head != nil {
			rtAtomicStorePtr(slot, nil)
			var n uintptr
			n, newMin = gcMergeNewSpanChainSTW(head, newMin)
			appended += n
		}
	}
	if crossHead := (*gcSpan)(rtAtomicLoadPtr(&gcNewSpanCross)); crossHead != nil {
		rtAtomicStorePtr(&gcNewSpanCross, nil)
		var crossN uintptr
		crossN, newMin = gcMergeNewSpanChainSTW(crossHead, newMin)
		appended += crossN
	}

	rtAtomicStore32(&gcMarkNewSpanCount, 0)
	rtAtomicStore64(&gcNewSpanMinAddr, 0)
	rtAtomicStore64(&gcNewSpanMaxAddr, 0)
	for i := uintptr(0); i < gcNewSpanBloomWords; i++ {
		rtAtomicStore64(gcNewSpanBloomWord(i), 0)
	}

	if appended > 0 {
		if oldLen == 0 || newMin >= prevMax {
			gcSpanIdxSortRange(oldLen, appended)
		} else {
			gcSpanIdxSortRange(0, gcSpanIdxLen)
		}
		rtAtomicStore64(&gcHeapMinAddr, uint64(gcSpanIdxEntry(0).start))
		rtAtomicStore64(&gcHeapMaxAddr, uint64(gcSpanIdxEntry(gcSpanIdxLen-1).limit))
	}
	return oldBuf, oldBytes
}

// gcNewSpanResetAfterCOWFork clears new-span state in a COW fork child.
//
//go:nosplit
//go:norace
func gcNewSpanResetAfterCOWFork() {
	rtAtomicStore32(&gcMarkNewSpanCount, 0)
	rtAtomicStore64(&gcNewSpanMinAddr, 0)
	rtAtomicStore64(&gcNewSpanMaxAddr, 0)
	rtAtomicStorePtr(&gcNewSpanCross, nil)
	for i := uintptr(0); i < gcNewSpanBucketCount; i++ {
		rtAtomicStorePtr(gcNewSpanBucketSlot(i), nil)
	}
}
