//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Pure-Go memory allocator entrypoints, O(1) size-classed coroutine frame
// (cframe) reuse pool, and low-level byte primitives backed directly by
// osAllocPages / osFreePages (zero libc malloc/calloc/free dependency).

const (
	cframeMagicPool    uint32  = 0x4346524D // "CFRM"
	cframeMagicLarge   uint32  = 0x43464C47 // "CFLG"
	cframeHdrSize      uintptr = 16
	cframeLargeHdrSize uintptr = 32
	cframeSlabSize     uintptr = 16384
	cframeSlabShift    uintptr = 14
	cframeSlabCacheLen         = 512 // O(1) direct-mapped slab cache covering 8 MiB of cframe slabs
	cframeSlabHdrSize  uintptr = 32
	cframeMinPayload   uintptr = 32
	cframeMaxPayload   uintptr = 4096
	cframeNumClasses           = 8 // 32, 64, 128, 256, 512, 1024, 2048, 4096 B
	cframeCacheCap             = 32
)

// cframeHeader sits strictly at offset -cframeHdrSize (16 bytes) before every
// pointer returned by coroAllocFrame.
type cframeHeader struct {
	magic uint32
	class uint32
	size  uintptr
}

// cframeSlab is an unmanaged OS page slab carved into fixed-size cframe blocks.
type cframeSlab struct {
	next  *cframeSlab
	base  unsafe.Pointer
	limit uintptr
	used  uintptr
}

// cframeLargeNode prefixes oversized (>4096 B) coroutine frames allocated via
// dedicated osAllocPages mappings. cframeHeader sits at offset +16 inside the
// 32-byte prefix so frame - 16 always points to cframeHeader.
type cframeLargeNode struct {
	prev *cframeLargeNode
	next *cframeLargeNode
}

var (
	cframeLock       rtMutex
	cframeFree       [cframeNumClasses]unsafe.Pointer
	cframeFreeCount  [cframeNumClasses]uint64
	cframeSlabs      *cframeSlab
	cframeCurSlab    *cframeSlab
	cframeSlabCache  [cframeSlabCacheLen]*cframeSlab
	cframeLargeHead  *cframeLargeNode
	cframeMinAddr    uintptr
	cframeMaxAddr    uintptr
	cframeInUseCount uint64
	cframeReusedCnt  uint64
	cframeOSBytes    uint64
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
func rtAllocZeroed(size uintptr) unsafe.Pointer {
	return gcAllocObjectNoTrigger(size, false)
}

//go:nosplit
func gcAlloc(size uintptr, rtti unsafe.Pointer) unsafe.Pointer {
	noscan := rtti != nil && (*rtABIType)(rtti).ptrBytes == 0
	return gcAllocObject(size, noscan)
}

//go:nosplit
func gcAllocNoScan(size uintptr) unsafe.Pointer {
	return gcAllocObject(size, true)
}

//go:nosplit
func cframeSizeToClass(size uintptr) int {
	if size <= 32 {
		return 0
	}
	if size <= 64 {
		return 1
	}
	if size <= 128 {
		return 2
	}
	if size <= 256 {
		return 3
	}
	if size <= 512 {
		return 4
	}
	if size <= 1024 {
		return 5
	}
	if size <= 2048 {
		return 6
	}
	if size <= 4096 {
		return 7
	}
	return -1
}

//go:nosplit
func cframeClassPayload(cls int) uintptr {
	return cframeMinPayload << uintptr(cls)
}

//go:nosplit
func cframeTrackRange(start, limit uintptr) {
	if cframeMinAddr == 0 || start < cframeMinAddr {
		cframeMinAddr = start
	}
	if limit > cframeMaxAddr {
		cframeMaxAddr = limit
	}
}

//go:nosplit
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
		slab.next = cframeSlabs
		slab.base = raw
		slab.limit = limit
		slab.used = cframeSlabHdrSize
		cframeSlabs = slab
		cframeCurSlab = slab
		cframeSlabCache[(start>>cframeSlabShift)&(cframeSlabCacheLen-1)] = slab
		cframeSlabCache[((limit-1)>>cframeSlabShift)&(cframeSlabCacheLen-1)] = slab
		cframeOSBytes += uint64(cframeSlabSize)
		cframeTrackRange(start, limit)
	}
	blk := unsafe.Add(slab.base, slab.used)
	slab.used += blockBytes
	return blk
}

//go:nosplit
func coroAllocFrame(size uintptr) unsafe.Pointer {
	if size == 0 {
		size = cframeMinPayload
	}
	cls := cframeSizeToClass(size)
	if cls >= 0 {
		mp := gTLS.m
		if mp != nil {
			if head := mp.cframeCache[cls]; head != nil {
				next := *(*unsafe.Pointer)(head)
				mp.cframeCache[cls] = next
				*(*unsafe.Pointer)(head) = nil
				mp.cframeCacheCnt[cls]--
				return head
			}
		}
		cframeLock.lock()
		if head := cframeFree[cls]; head != nil {
			next := *(*unsafe.Pointer)(head)
			cframeFree[cls] = next
			*(*unsafe.Pointer)(head) = nil
			cframeFreeCount[cls]--
			cframeInUseCount++
			cframeReusedCnt++
			cframeLock.unlock()
			return head
		}
		payload := cframeClassPayload(cls)
		blk := cframeCarveSlab(cframeHdrSize + payload)
		hdr := (*cframeHeader)(blk)
		hdr.magic = cframeMagicPool
		hdr.class = uint32(cls)
		hdr.size = payload
		cframeInUseCount++
		cframeLock.unlock()
		return unsafe.Add(blk, cframeHdrSize)
	}

	// Oversized coroutine frame (> 4096 B): dedicated OS page mapping.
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
	node.prev = nil
	node.next = cframeLargeHead
	if cframeLargeHead != nil {
		cframeLargeHead.prev = node
	}
	cframeLargeHead = node

	hdr := (*cframeHeader)(unsafe.Add(raw, cframeLargeHdrSize-cframeHdrSize))
	hdr.magic = cframeMagicLarge
	hdr.class = 0
	hdr.size = total

	start := uintptr(raw)
	cframeTrackRange(start, start+total)
	cframeInUseCount++
	cframeOSBytes += uint64(total)
	cframeLock.unlock()
	return unsafe.Add(raw, cframeLargeHdrSize)
}

//go:nosplit
func coroFreeFrame(frame unsafe.Pointer) {
	if frame == nil {
		return
	}
	// Check the leaf cframe chunk pool FIRST so leaf frames whose addresses
	// fall between two cframeSlabs are always freed cleanly without reading
	// frame - cframeHdrSize out of bounds.
	if cframePoolLookupSize(frame) > 0 {
		coroPoolFree(frame)
		return
	}
	cframeLock.lock()
	if cframeMinAddr == 0 {
		cframeLock.unlock()
		return
	}
	addr := uintptr(frame)
	if addr < cframeMinAddr+cframeHdrSize || addr >= cframeMaxAddr {
		cframeLock.unlock()
		return
	}
	if cframeLookupSizeLocked(frame) == 0 {
		cframeLock.unlock()
		return
	}
	hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
	if hdr.magic == cframeMagicPool && hdr.class < cframeNumClasses {
		cls := int(hdr.class)
		payload := cframeClassPayload(cls)
		mp := gTLS.m
		if mp != nil && mp.cframeCacheCnt[cls] < cframeCacheCap {
			cframeLock.unlock()
			memclrNoHeapPointers(frame, payload)
			*(*unsafe.Pointer)(frame) = mp.cframeCache[cls]
			mp.cframeCache[cls] = frame
			mp.cframeCacheCnt[cls]++
			return
		}
		memclrNoHeapPointers(frame, payload)
		*(*unsafe.Pointer)(frame) = cframeFree[cls]
		cframeFree[cls] = frame
		cframeFreeCount[cls]++
		if cframeInUseCount > 0 {
			cframeInUseCount--
		}
		cframeLock.unlock()
		return
	}
	if hdr.magic == cframeMagicLarge {
		total := hdr.size
		node := (*cframeLargeNode)(unsafe.Add(frame, -int(cframeLargeHdrSize)))
		if node.prev != nil {
			node.prev.next = node.next
		} else {
			cframeLargeHead = node.next
		}
		if node.next != nil {
			node.next.prev = node.prev
		}
		if cframeInUseCount > 0 {
			cframeInUseCount--
		}
		if cframeOSBytes >= uint64(total) {
			cframeOSBytes -= uint64(total)
		} else {
			cframeOSBytes = 0
		}
		cframeLock.unlock()
		osFreePages(unsafe.Pointer(node), total)
		return
	}
	cframeLock.unlock()
}

// cframeLookupSize returns the payload byte size of frame if it was allocated
// by coroAllocFrame, or 0 otherwise. Safe to call on arbitrary pointers.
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
	if frame == nil || cframeMinAddr == 0 {
		return 0
	}
	addr := uintptr(frame)
	if addr < cframeMinAddr || addr >= cframeMaxAddr {
		return 0
	}
	// Fast path: O(1) direct-mapped slab cache lookup.
	slot := (addr >> cframeSlabShift) & (cframeSlabCacheLen - 1)
	if s := cframeSlabCache[slot]; s != nil {
		minPayload := uintptr(s.base) + cframeSlabHdrSize + cframeHdrSize
		if addr >= minPayload && addr < s.limit {
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicPool {
				return hdr.size
			}
			return 0
		}
	}
	for s := cframeSlabs; s != nil; s = s.next {
		minPayload := uintptr(s.base) + cframeSlabHdrSize + cframeHdrSize
		if addr >= minPayload && addr < s.limit {
			cframeSlabCache[slot] = s
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicPool {
				return hdr.size
			}
			return 0
		}
	}
	for n := cframeLargeHead; n != nil; n = n.next {
		payload := unsafe.Add(unsafe.Pointer(n), cframeLargeHdrSize)
		if payload == frame {
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicLarge && hdr.size > cframeLargeHdrSize {
				return hdr.size - cframeLargeHdrSize
			}
			return 0
		}
	}
	return 0
}

//go:nosplit
func rtReadCFrameStats(inUse, freeSlots, reused, osBytes *uint64) {
	cframeLock.lock()
	var cached uint64
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		for i := 0; i < cframeNumClasses; i++ {
			cached += uint64(mp.cframeCacheCnt[i])
		}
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
		*reused = cframeReusedCnt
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
	dst := uintptr(to)
	src := uintptr(from)
	if dst < src || dst >= src+n {
		var i uintptr
		for ; i+wordSize <= n; i += wordSize {
			*(*uintptr)(unsafe.Add(to, i)) = *(*uintptr)(unsafe.Add(from, i))
		}
		for ; i < n; i++ {
			*(*byte)(unsafe.Add(to, i)) = *(*byte)(unsafe.Add(from, i))
		}
		return
	}
	// Overlapping backward copy: word-at-a-time with byte tail.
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
