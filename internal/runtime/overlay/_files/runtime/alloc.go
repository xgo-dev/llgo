//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Pure-Go memory allocator entrypoints, unified O(1) per-M lock-free
// size-classed coroutine frame (cframe) reuse pool, and low-level byte
// primitives backed directly by osAllocPages / osFreePages (zero libc
// malloc/calloc/free dependency).

const (
	cframeMagicMask    uint32  = 0xFFFFFFFC
	cframeMagicBase    uint32  = 0x4346524C // "CFRL" live cframe magic prefix
	cframeMagicPool    uint32  = 0x4346524D // "CFRM" (live pool frame, base | 1)
	cframeMagicLarge   uint32  = 0x4346524E // "CFRN" (live oversized frame, base | 2)
	cframeMagicInline  uint32  = 0x4346524F // "CFRO" (live inline g leaf frame, base | 3)
	cframeMagicFree    uint32  = 0x43464652 // "CFFR" (free pool frame; guards double-free)
	cframeHdrSize      uintptr = 16         // 16B on both 32-bit and 64-bit targets
	cframeLargeHdrSize uintptr = 48         // 32B cframeLargeNode prefix + 16B cframeHeader (16B aligned)
	cframeSlabSize     uintptr = 16384
	cframeSlabShift    uintptr = 14
	cframeSlabCacheLen         = 512 // O(1) direct-mapped slab cache covering 8 MiB of cframe slabs
	cframeSlabHdrSize  uintptr = 32
	cframeMinPayload   uintptr = 32
	cframeMaxPayload   uintptr = 4096
	cframeNumClasses           = 8 // 32, 64, 128, 256, 512, 1024, 2048, 4096 B
	cframeClassMask    uint32  = 0x0F
	cframeClassLarge   uint32  = 0x0F
	cframeCacheCap             = 64
	cframeCacheBatch           = 32
)

// cframeHeader sits strictly at offset -cframeHdrSize (16 bytes) before every
// coroutine frame returned by coroAllocFrame / coroPoolAlloc. Keeps exact 16B
// alignment on both 32-bit and 64-bit targets while storing the parent link
// for O(1) activeFrame cursor unwinds with zero change to CoroFrameHeader ABI.
type cframeHeader struct {
	magic  uint32
	meta   uint32 // bits 0..3: class (0..7 pool, 0xF large); bit 4: hasDesc; bit 5: isExt; bits 6..31: 26-bit inline spill mask or wide desc idx
	parent unsafe.Pointer
}

// cframeSlab is an unmanaged OS page slab carved into fixed-size cframe blocks.
type cframeSlab struct {
	_     rtNotInHeap
	next  *cframeSlab
	base  unsafe.Pointer
	limit uintptr
	used  uintptr
}

// cframeLargeNode prefixes oversized (>4096 B) coroutine frames allocated via
// dedicated osAllocPages mappings. cframeHeader sits at offset +32 inside the
// 48-byte prefix so frame - 16 always points to cframeHeader.
type cframeLargeNode struct {
	_     rtNotInHeap
	prev  *cframeLargeNode
	next  *cframeLargeNode
	total uintptr
}

var (
	cframeLock         rtMutex
	cframeFree         [cframeNumClasses]unsafe.Pointer
	cframeFreeCount    [cframeNumClasses]uint64
	cframeSlabs        *cframeSlab
	cframeCurSlab      *cframeSlab
	cframeSlabCache    [cframeSlabCacheLen]unsafe.Pointer
	cframeLargeHead    *cframeLargeNode
	cframeMinAddr      unsafe.Pointer
	cframeMaxAddr      unsafe.Pointer
	cframeInUseCount   uint64
	cframeAllocCnt     uint64
	cframeFreeTotalCnt uint64
	cframeReusedCnt    uint64
	cframeSlabCount    uint64
	cframeOSBytes      uint64
)

//go:nosplit
func gcAlignUp(n, align uintptr) (uintptr, bool) {
	if align <= 1 {
		return n, true
	}
	mask := align - 1
	if n > (^uintptr(0))-mask {
		return 0, false
	}
	return (n + mask) &^ mask, true
}

//go:nosplit
func gcAlignPage(n uintptr) (uintptr, bool) {
	if n == 0 {
		return gcSmallSpan16K, true
	}
	return gcAlignUp(n, gcSmallSpan16K)
}

//go:nosplit
func rtFatalWrite(msg string) {
	if len(msg) > 0 {
		osWriteFD(2, unsafe.Pointer(unsafe.StringData(msg)), int32(len(msg)))
	}
}

//go:nosplit
func rtOOM() {
	rtFatalWrite("llgo runtime: out of memory\n")
	osExit(2)
}

//go:nosplit
func cframeHasHeader() bool { return true }

//go:nosplit
//go:nowritebarrierrec
func rtAllocZeroed(size uintptr) unsafe.Pointer { return gcAllocObjectNoTrigger(size, false) }

//go:nosplit
//go:nowritebarrierrec
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if rtti != nil {
		rt := (*rtABIType)(rtti)
		if rt.ptrBytes == 0 {
			return gcAllocObject(size, true)
		}
		if size <= gcMaxSmallSize {
			p := gcAllocObject(size, false)
			if rtTypeNeedsSmallHeapBits(rt) && size >= rt.size {
				gcSetSmallHeapBits(p, size, rt)
			}
			return p
		}
		return gcAllocLargeWithTrigger(gTLS.m, size, false, 0, rtti)
	}
	return gcAllocObject(size, false)
}

//go:nosplit
func gcAllocNoScan(size uintptr) unsafe.Pointer { return gcAllocObject(size, true) }

//go:nosplit
func cframeInSlabFast(addr uintptr) bool {
	slot := (addr >> cframeSlabShift) & (cframeSlabCacheLen - 1)
	s := (*cframeSlab)(rtAtomicLoadPtr(&cframeSlabCache[slot]))
	return s != nil && addr >= uintptr(s.base)+cframeSlabHdrSize+cframeHdrSize && addr < s.limit
}

//go:nosplit
func cframeIsInline(frame unsafe.Pointer) bool {
	curG := gTLS.curG
	return curG != nil && frame == unsafe.Pointer(&(*g)(curG).inlineLeaf.frame.hdr)
}

//go:noinline
//go:nosplit
func cframeIsOwnedSlow(frame unsafe.Pointer) bool {
	addr := uintptr(frame)
	minAddr := uintptr(rtAtomicLoadPtr(&cframeMinAddr))
	if minAddr == 0 || addr < minAddr+cframeHdrSize || addr >= uintptr(rtAtomicLoadPtr(&cframeMaxAddr)) {
		return false
	}
	slot := (addr >> cframeSlabShift) & (cframeSlabCacheLen - 1)
	cframeLock.lock()
	for s := cframeSlabs; s != nil; s = s.next {
		minPayload := uintptr(s.base) + cframeSlabHdrSize + cframeHdrSize
		if addr >= minPayload && addr < s.limit {
			rtAtomicStorePtr(&cframeSlabCache[slot], unsafe.Pointer(s))
			cframeLock.unlock()
			return true
		}
	}
	for n := cframeLargeHead; n != nil; n = n.next {
		if unsafe.Add(unsafe.Pointer(n), cframeLargeHdrSize) == frame {
			cframeLock.unlock()
			return true
		}
	}
	cframeLock.unlock()
	return false
}

//go:nosplit
func cframeIsOwned(frame unsafe.Pointer) bool {
	if frame == nil {
		return false
	}
	if cframeInSlabFast(uintptr(frame)) || cframeIsInline(frame) {
		return true
	}
	return cframeIsOwnedSlow(frame)
}

//go:nosplit
func cframeSetParent(frame, parent unsafe.Pointer) {
	if !cframeIsOwned(frame) {
		return
	}
	hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
	if (hdr.magic & cframeMagicMask) == cframeMagicBase {
		hdr.parent = parent
	}
}

//go:nosplit
func cframeGetParent(frame unsafe.Pointer) unsafe.Pointer {
	if !cframeIsOwned(frame) {
		return nil
	}
	hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
	if (hdr.magic & cframeMagicMask) == cframeMagicBase {
		return hdr.parent
	}
	return nil
}

//go:nosplit
func cframeSizeToClass(size uintptr) int {
	for cls := 0; cls < cframeNumClasses; cls++ {
		if size <= (cframeMinPayload << uintptr(cls)) {
			return cls
		}
	}
	return -1
}

//go:nosplit
func cframeTrackRange(start, limit uintptr) {
	curMin := uintptr(rtAtomicLoadPtr(&cframeMinAddr))
	if curMin == 0 || start < curMin {
		rtAtomicStorePtr(&cframeMinAddr, unsafe.Pointer(start))
	}
	curMax := uintptr(rtAtomicLoadPtr(&cframeMaxAddr))
	if limit > curMax {
		rtAtomicStorePtr(&cframeMaxAddr, unsafe.Pointer(limit))
	}
}

//go:nosplit
func cframeClassPayload(cls int) uintptr { return cframeMinPayload << uintptr(cls) }

//go:nosplit
//go:nowritebarrierrec
func cframeCarveSlab(blockBytes uintptr) unsafe.Pointer {
	slab := cframeCurSlab
	if slab == nil || slab.used+blockBytes > cframeSlabSize {
		raw := osAllocPages(cframeSlabSize)
		if raw == nil {
			rtOOM()
		}
		start := uintptr(raw)
		limit := start + cframeSlabSize
		slab = (*cframeSlab)(raw)
		slab.next, slab.base, slab.limit, slab.used = cframeSlabs, raw, limit, cframeSlabHdrSize
		cframeSlabs, cframeCurSlab = slab, slab
		rtAtomicStorePtr(&cframeSlabCache[(start>>cframeSlabShift)&(cframeSlabCacheLen-1)], unsafe.Pointer(slab))
		rtAtomicStorePtr(&cframeSlabCache[((limit-1)>>cframeSlabShift)&(cframeSlabCacheLen-1)], unsafe.Pointer(slab))
		cframeSlabCount++
		cframeOSBytes += uint64(cframeSlabSize)
		cframeTrackRange(start, limit)
	}
	blk := unsafe.Add(slab.base, slab.used)
	slab.used += blockBytes
	return blk
}

//go:nosplit
//go:nowritebarrierrec
func coroAllocFrame(size uintptr) unsafe.Pointer {
	mp := gTLS.m
	if mp != nil && size <= 32 {
		if head := mp.cframeCache[0]; head != nil {
			mp.cframeCache[0] = *(*unsafe.Pointer)(head)
			*(*unsafe.Pointer)(head) = nil
			rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[0], rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[0])-1)
			rtAtomicStoreRelaxed64(&mp.cframeAllocs, rtAtomicLoadRelaxed64(&mp.cframeAllocs)+1)
			rtAtomicStoreRelaxed64(&mp.cframeReuses, rtAtomicLoadRelaxed64(&mp.cframeReuses)+1)
			(*cframeHeader)(unsafe.Add(head, -int(cframeHdrSize))).magic = cframeMagicPool
			return head
		}
	}
	return coroAllocFrameOnM(mp, size)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroAllocFrameOnM(mp *mState, size uintptr) unsafe.Pointer {
	if size == 0 {
		size = cframeMinPayload
	}
	cls := cframeSizeToClass(size)
	if cls >= 0 {
		if mp != nil {
			if head := mp.cframeCache[cls]; head != nil {
				next := *(*unsafe.Pointer)(head)
				mp.cframeCache[cls] = next
				*(*unsafe.Pointer)(head) = nil
				rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[cls], rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[cls])-1)
				rtAtomicStoreRelaxed64(&mp.cframeAllocs, rtAtomicLoadRelaxed64(&mp.cframeAllocs)+1)
				rtAtomicStoreRelaxed64(&mp.cframeReuses, rtAtomicLoadRelaxed64(&mp.cframeReuses)+1)
				(*cframeHeader)(unsafe.Add(head, -int(cframeHdrSize))).magic = cframeMagicPool
				return head
			}
		}
		return coroAllocFrameSlow(mp, cls)
	}
	return coroAllocFrameLarge(size)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroAllocFrameSlow(mp *mState, cls int) unsafe.Pointer {
	cframeLock.lock()
	if head := cframeFree[cls]; head != nil {
		next := *(*unsafe.Pointer)(head)
		cframeFree[cls] = next
		*(*unsafe.Pointer)(head) = nil
		cframeFreeCount[cls]--
		cframeInUseCount++
		cframeAllocCnt++
		cframeReusedCnt++
		// Batch-refill per-M cache to amortize cframeLock across future allocs.
		if mp != nil {
			cnt := rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[cls])
			for i := 1; i < cframeCacheBatch && cframeFree[cls] != nil && cnt < cframeCacheCap; i++ {
				node := cframeFree[cls]
				cframeFree[cls] = *(*unsafe.Pointer)(node)
				cframeFreeCount[cls]--
				*(*unsafe.Pointer)(node) = mp.cframeCache[cls]
				mp.cframeCache[cls] = node
				cnt++
				cframeInUseCount++
			}
			rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[cls], cnt)
		}
		cframeLock.unlock()
		hdr := (*cframeHeader)(unsafe.Add(head, -int(cframeHdrSize)))
		hdr.magic, hdr.meta, hdr.parent = cframeMagicPool, uint32(cls), nil
		return head
	}
	payload := cframeClassPayload(cls)
	blk := cframeCarveSlab(cframeHdrSize + payload)
	hdr := (*cframeHeader)(blk)
	hdr.magic, hdr.meta, hdr.parent = cframeMagicPool, uint32(cls), nil
	cframeInUseCount++
	cframeAllocCnt++
	cframeLock.unlock()
	return unsafe.Add(blk, cframeHdrSize)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroAllocFrameLarge(size uintptr) unsafe.Pointer {
	if size > (^uintptr(0))-cframeLargeHdrSize {
		rtOOM()
	}
	total, ok := gcAlignPage(size + cframeLargeHdrSize)
	if !ok {
		rtOOM()
	}
	raw := osAllocPages(total)
	if raw == nil {
		rtOOM()
	}
	cframeLock.lock()
	node := (*cframeLargeNode)(raw)
	node.prev, node.next, node.total = nil, cframeLargeHead, total
	if cframeLargeHead != nil {
		cframeLargeHead.prev = node
	}
	cframeLargeHead = node
	hdr := (*cframeHeader)(unsafe.Add(raw, cframeLargeHdrSize-cframeHdrSize))
	hdr.magic, hdr.meta, hdr.parent = cframeMagicLarge, cframeClassLarge, nil
	start := uintptr(raw)
	cframeTrackRange(start, start+total)
	cframeInUseCount++
	cframeAllocCnt++
	cframeOSBytes += uint64(total)
	cframeLock.unlock()
	return unsafe.Add(raw, cframeLargeHdrSize)
}

//go:noinline
//go:nosplit
func cframeZeroPayloadSlow(frame unsafe.Pointer, cls int) {
	if cls == 2 {
		p := (*[16]uint64)(frame)
		for i := 0; i < 16; i += 4 {
			p[i], p[i+1], p[i+2], p[i+3] = 0, 0, 0, 0
		}
		return
	}
	memclrNoHeapPointers(frame, cframeClassPayload(cls))
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroFreePoolFrameSlow(mp *mState, frame unsafe.Pointer, hdr *cframeHeader) {
	cls := int(hdr.meta & cframeClassMask)
	if cls >= cframeNumClasses {
		return
	}
	hdr.magic, hdr.meta, hdr.parent = cframeMagicFree, uint32(cls), nil
	if cls == 0 {
		p := (*[4]uint64)(frame)
		p[0], p[1], p[2], p[3] = 0, 0, 0, 0
	} else if cls == 1 {
		p := (*[8]uint64)(frame)
		p[0], p[1], p[2], p[3], p[4], p[5], p[6], p[7] = 0, 0, 0, 0, 0, 0, 0, 0
	} else {
		cframeZeroPayloadSlow(frame, cls)
	}
	if mp != nil {
		*(*unsafe.Pointer)(frame) = mp.cframeCache[cls]
		mp.cframeCache[cls] = frame
		cnt := rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[cls]) + 1
		rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[cls], cnt)
		rtAtomicStoreRelaxed64(&mp.cframeFrees, rtAtomicLoadRelaxed64(&mp.cframeFrees)+1)
		if cnt >= cframeCacheCap {
			coroFreeFrameSpill(mp, cls)
		}
		return
	}
	coroFreeFrameCentral(frame, cls)
}

//go:nosplit
//go:nowritebarrierrec
func coroFreeFrame(frame unsafe.Pointer) {
	if frame == nil || cframeIsInline(frame) {
		return
	}
	if cframeInSlabFast(uintptr(frame)) {
		hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
		if hdr.magic != cframeMagicPool {
			return
		}
		mp := gTLS.m
		if mp != nil && (hdr.meta&cframeClassMask) == 0 && rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[0]) < cframeCacheCap-1 {
			hdr.magic, hdr.meta, hdr.parent = cframeMagicFree, 0, nil
			p := (*[4]uint64)(frame)
			p[0], p[1], p[2], p[3] = 0, 0, 0, 0
			*(*unsafe.Pointer)(frame) = mp.cframeCache[0]
			mp.cframeCache[0] = frame
			rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[0], rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[0])+1)
			rtAtomicStoreRelaxed64(&mp.cframeFrees, rtAtomicLoadRelaxed64(&mp.cframeFrees)+1)
			return
		}
		coroFreePoolFrameSlow(mp, frame, hdr)
		return
	}
	coroFreeFrameSlow(frame)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroFreeFrameSlow(frame unsafe.Pointer) {
	addr := uintptr(frame)
	minAddr := uintptr(rtAtomicLoadPtr(&cframeMinAddr))
	if minAddr == 0 || addr < minAddr+cframeHdrSize || addr >= uintptr(rtAtomicLoadPtr(&cframeMaxAddr)) {
		return
	}
	slot := (addr >> cframeSlabShift) & (cframeSlabCacheLen - 1)
	cframeLock.lock()
	for s := cframeSlabs; s != nil; s = s.next {
		minPayload := uintptr(s.base) + cframeSlabHdrSize + cframeHdrSize
		if addr >= minPayload && addr < s.limit {
			rtAtomicStorePtr(&cframeSlabCache[slot], unsafe.Pointer(s))
			cframeLock.unlock()
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicPool {
				coroFreePoolFrameSlow(gTLS.m, frame, hdr)
			}
			return
		}
	}
	for n := cframeLargeHead; n != nil; n = n.next {
		if unsafe.Add(unsafe.Pointer(n), cframeLargeHdrSize) == frame {
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic != cframeMagicLarge {
				cframeLock.unlock()
				return
			}
			hdr.magic, hdr.meta, hdr.parent = 0, 0, nil
			total := n.total
			if n.prev != nil {
				n.prev.next = n.next
			} else {
				cframeLargeHead = n.next
			}
			if n.next != nil {
				n.next.prev = n.prev
			}
			n.prev, n.next = nil, nil
			cframeFreeTotalCnt++
			if cframeInUseCount > 0 {
				cframeInUseCount--
			}
			if cframeOSBytes >= uint64(total) {
				cframeOSBytes -= uint64(total)
			} else {
				cframeOSBytes = 0
			}
			cframeLock.unlock()
			if total > 0 {
				osFreePages(unsafe.Pointer(n), total)
			}
			return
		}
	}
	cframeLock.unlock()
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroFreeFrameSpill(mp *mState, cls int) {
	var head, tail unsafe.Pointer
	var n uint64
	for n < cframeCacheBatch && mp.cframeCache[cls] != nil {
		node := mp.cframeCache[cls]
		mp.cframeCache[cls] = *(*unsafe.Pointer)(node)
		*(*unsafe.Pointer)(node) = head
		if tail == nil {
			tail = node
		}
		head = node
		n++
	}
	if head == nil {
		return
	}
	cframeLock.lock()
	if curCnt := rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[cls]); uint64(curCnt) >= n {
		rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[cls], curCnt-uint32(n))
	} else {
		rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[cls], 0)
	}
	*(*unsafe.Pointer)(tail) = cframeFree[cls]
	cframeFree[cls] = head
	cframeFreeCount[cls] += n
	if cframeInUseCount >= n {
		cframeInUseCount -= n
	} else {
		cframeInUseCount = 0
	}
	cframeLock.unlock()
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroFreeFrameCentral(frame unsafe.Pointer, cls int) {
	cframeLock.lock()
	*(*unsafe.Pointer)(frame) = cframeFree[cls]
	cframeFree[cls] = frame
	cframeFreeCount[cls]++
	cframeFreeTotalCnt++
	if cframeInUseCount > 0 {
		cframeInUseCount--
	}
	cframeLock.unlock()
}

// rtFlushMCFrameCache returns all cached cframes on mp back to the central
// free lists when mp retires (dynamic GOMAXPROCS shrink) or a foreign thread
// detaches so zero frames are stranded in inactive caches.
//
//go:nosplit
func rtFlushMCFrameCache(mp *mState) {
	if mp == nil {
		return
	}
	any := false
	for cls := 0; cls < cframeNumClasses; cls++ {
		if mp.cframeCache[cls] != nil {
			any = true
			break
		}
	}
	if !any {
		return
	}
	cframeLock.lock()
	for cls := 0; cls < cframeNumClasses; cls++ {
		head := mp.cframeCache[cls]
		if head == nil {
			continue
		}
		tail := head
		var n uint64 = 1
		for next := *(*unsafe.Pointer)(tail); next != nil; next = *(*unsafe.Pointer)(tail) {
			tail = next
			n++
		}
		mp.cframeCache[cls] = nil
		rtAtomicStoreRelaxed32(&mp.cframeCacheCnt[cls], 0)
		*(*unsafe.Pointer)(tail) = cframeFree[cls]
		cframeFree[cls] = head
		cframeFreeCount[cls] += n
		if cframeInUseCount >= n {
			cframeInUseCount -= n
		} else {
			cframeInUseCount = 0
		}
	}
	cframeLock.unlock()
}

// cframeLookupSize returns the payload byte size of frame if it was allocated
// by coroAllocFrame / coroPoolAlloc, or 0 otherwise. Safe on arbitrary pointers.
//
//go:nosplit
func cframeLookupSize(frame unsafe.Pointer) uintptr {
	if frame == nil {
		return 0
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		return cframeLookupSizeLocked(frame)
	}
	cframeLock.lock()
	sz := cframeLookupSizeLocked(frame)
	cframeLock.unlock()
	return sz
}

//go:nosplit
func cframeLookupSizeLocked(frame unsafe.Pointer) uintptr {
	minAddr := uintptr(rtAtomicLoadPtr(&cframeMinAddr))
	if frame == nil || minAddr == 0 {
		return 0
	}
	addr := uintptr(frame)
	if addr < minAddr+cframeHdrSize || addr >= uintptr(rtAtomicLoadPtr(&cframeMaxAddr)) {
		return 0
	}
	if cframeInSlabFast(addr) {
		hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
		if cls := hdr.meta & cframeClassMask; hdr.magic == cframeMagicPool && cls < cframeNumClasses {
			return cframeClassPayload(int(cls))
		}
		return 0
	}
	slot := (addr >> cframeSlabShift) & (cframeSlabCacheLen - 1)
	for s := cframeSlabs; s != nil; s = s.next {
		if addr >= uintptr(s.base)+cframeSlabHdrSize+cframeHdrSize && addr < s.limit {
			rtAtomicStorePtr(&cframeSlabCache[slot], unsafe.Pointer(s))
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if cls := hdr.meta & cframeClassMask; hdr.magic == cframeMagicPool && cls < cframeNumClasses {
				return cframeClassPayload(int(cls))
			}
			return 0
		}
	}
	for n := cframeLargeHead; n != nil; n = n.next {
		if unsafe.Add(unsafe.Pointer(n), cframeLargeHdrSize) == frame {
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicLarge && n.total > cframeLargeHdrSize {
				return n.total - cframeLargeHdrSize
			}
			return 0
		}
	}
	return 0
}

//go:nosplit
func rtReadCFrameStats(inUse, freeSlots, reused, osBytes *uint64) {
	cframeLock.lock()
	var cached, mReuses uint64
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		for i := 0; i < cframeNumClasses; i++ {
			cached += uint64(rtAtomicLoadRelaxed32(&mp.cframeCacheCnt[i]))
		}
		mReuses += rtAtomicLoadRelaxed64(&mp.cframeReuses)
	}
	if inUse != nil {
		if cframeInUseCount >= cached {
			*inUse = cframeInUseCount - cached
		} else {
			*inUse = 0
		}
	}
	if freeSlots != nil {
		total := cached
		for i := 0; i < cframeNumClasses; i++ {
			total += cframeFreeCount[i]
		}
		*freeSlots = total
	}
	if reused != nil {
		*reused = cframeReusedCnt + mReuses
	}
	if osBytes != nil {
		*osBytes = cframeOSBytes
	}
	cframeLock.unlock()
}

//go:nosplit
func memmove(to, from unsafe.Pointer, n uintptr) {
	if n == 0 || to == from || to == nil || from == nil {
		return
	}
	const wordSize = unsafe.Sizeof(uintptr(0))
	if dst, src := uintptr(to), uintptr(from); dst < src || dst >= src+n {
		var i uintptr
		for ; i+wordSize <= n; i += wordSize {
			*(*uintptr)(unsafe.Add(to, i)) = *(*uintptr)(unsafe.Add(from, i))
		}
		for ; i < n; i++ {
			*(*byte)(unsafe.Add(to, i)) = *(*byte)(unsafe.Add(from, i))
		}
		return
	}
	rem := n
	for rem >= wordSize {
		rem -= wordSize
		*(*uintptr)(unsafe.Add(to, rem)) = *(*uintptr)(unsafe.Add(from, rem))
	}
	for rem > 0 {
		rem--
		*(*byte)(unsafe.Add(to, rem)) = *(*byte)(unsafe.Add(from, rem))
	}
}

//go:nosplit
func memclrNoHeapPointers(ptr unsafe.Pointer, n uintptr) {
	if n == 0 || ptr == nil {
		return
	}
	const wordSize = unsafe.Sizeof(uintptr(0))
	var i uintptr
	for ; i+wordSize <= n; i += wordSize {
		*(*uintptr)(unsafe.Add(ptr, i)) = 0
	}
	for ; i < n; i++ {
		*(*byte)(unsafe.Add(ptr, i)) = 0
	}
}
