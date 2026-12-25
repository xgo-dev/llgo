//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// O(1) size-classed coroutine frame (cframe) pool with out-of-order slot reuse
// and empty-chunk recycling (Proposal 03, section 3.4).
//
// In the current single-threaded scheduler this pool is process-global and
// backs runtime leaf coroutine frames (<= 512 bytes across 5 power-of-two size
// classes: 32, 64, 128, 256, 512 bytes in 4 KiB aligned chunks), while compiled
// coroutine frames allocate from the slab pool in alloc.go; per-G/per-P pool
// sharding attaches when multi-M scheduling is enabled.
// Larger leaf frames fall back to rtAllocZeroed on the main heap.

const (
	cframeChunkSize      uintptr = 4096
	cframeQuantum        uintptr = 32
	cframeQuantumShift   uintptr = 5
	cframeNumQuanta              = 128 // 4096 / 32
	cframePoolNumClasses         = 5
	cframeMaxSize        uintptr = 512
	cframeMaxIdle                = 8
	cframeChunkMagic     uint64  = 0x4346524D504F4F4C // "CFRMPOOL"
	cframeFlagCFrame     uint32  = 1 << 0
)

type cframeChunk struct {
	magic       uint64
	self        unsafe.Pointer
	poolNext    *cframeChunk
	freeHead    [cframePoolNumClasses]unsafe.Pointer
	partialPrev [cframePoolNumClasses]*cframeChunk
	partialNext [cframePoolNumClasses]*cframeChunk
	top         uint16
	liveCount   uint16
	partialMask uint8
	_           [3]byte
	slotClass   [cframeNumQuanta]uint8
}

type cframePoolState struct {
	current         *cframeChunk
	partial         [cframePoolNumClasses]*cframeChunk
	idleChunks      *cframeChunk
	idleCount       int
	minAddr         uintptr
	maxAddr         uintptr
	allocs          uint64
	frees           uint64
	reuses          uint64
	chunksAlloc     uint64
	chunksRecycled  uint64
	liveFrames      int64
	highWaterChunks uint64
	activeChunks    uint64
}

var (
	rtCFramePool     cframePoolState
	rtCFramePoolLock rtMutex
)

//go:nosplit
func cframeDataOffset() uintptr {
	sz := unsafe.Sizeof(cframeChunk{})
	return (sz + cframeQuantum - 1) &^ (cframeQuantum - 1)
}

//go:nosplit
func cframeClassForSize(size uintptr) int {
	switch {
	case size <= 32:
		return 0
	case size <= 64:
		return 1
	case size <= 128:
		return 2
	case size <= 256:
		return 3
	case size <= 512:
		return 4
	default:
		return -1
	}
}

//go:nosplit
func cframeClassSize(cls int) uintptr {
	return cframeQuantum << uintptr(cls)
}

//go:nosplit
func cframeLinkPartial(pool *cframePoolState, ch *cframeChunk, cls int) {
	bit := uint8(1) << uint8(cls)
	if (ch.partialMask & bit) != 0 {
		return
	}
	ch.partialMask |= bit
	head := pool.partial[cls]
	ch.partialPrev[cls] = nil
	ch.partialNext[cls] = head
	if head != nil {
		head.partialPrev[cls] = ch
	}
	pool.partial[cls] = ch
}

//go:nosplit
func cframeUnlinkPartial(pool *cframePoolState, ch *cframeChunk, cls int) {
	bit := uint8(1) << uint8(cls)
	if (ch.partialMask & bit) == 0 {
		return
	}
	ch.partialMask &^= bit
	prev := ch.partialPrev[cls]
	next := ch.partialNext[cls]
	if prev != nil {
		prev.partialNext[cls] = next
	} else {
		pool.partial[cls] = next
	}
	if next != nil {
		next.partialPrev[cls] = prev
	}
	ch.partialPrev[cls] = nil
	ch.partialNext[cls] = nil
}

//go:nosplit
func cframeAcquireChunk(pool *cframePoolState) *cframeChunk {
	if pool.idleChunks != nil {
		ch := pool.idleChunks
		pool.idleChunks = ch.poolNext
		ch.poolNext = nil
		if pool.idleCount > 0 {
			pool.idleCount--
		}
		ch.top = uint16(cframeDataOffset())
		ch.liveCount = 0
		ch.partialMask = 0
		pool.activeChunks++
		if pool.activeChunks > pool.highWaterChunks {
			pool.highWaterChunks = pool.activeChunks
		}
		return ch
	}

	raw := osAllocPages(cframeChunkSize)
	if raw == nil {
		return nil
	}
	if uintptr(raw)&(cframeChunkSize-1) != 0 {
		osFreePages(raw, cframeChunkSize)
		raw = osAllocPages(cframeChunkSize * 2)
		if raw == nil {
			return nil
		}
		aligned := (uintptr(raw) + cframeChunkSize - 1) &^ (cframeChunkSize - 1)
		raw = unsafe.Pointer(aligned)
	}
	memclrNoHeapPointers(raw, cframeChunkSize)

	base := uintptr(raw)
	end := base + cframeChunkSize
	if pool.minAddr == 0 || base < pool.minAddr {
		pool.minAddr = base
	}
	if end > pool.maxAddr {
		pool.maxAddr = end
	}

	ch := (*cframeChunk)(raw)
	ch.magic = cframeChunkMagic
	ch.self = raw
	ch.top = uint16(cframeDataOffset())
	pool.chunksAlloc++
	pool.activeChunks++
	if pool.activeChunks > pool.highWaterChunks {
		pool.highWaterChunks = pool.activeChunks
	}
	return ch
}

// coroPoolAlloc allocates a zeroed coroutine frame of at least size bytes.
// Frames <= 512 bytes are served in O(1) from the size-classed cframe pool;
// larger frames fall back to rtAllocZeroed.
//
//go:nosplit
func coroPoolAlloc(size uintptr) unsafe.Pointer {
	if size == 0 {
		size = cframeQuantum
	}
	cls := cframeClassForSize(size)
	if cls < 0 {
		return rtAllocZeroed(size)
	}
	slotSize := cframeClassSize(cls)
	pool := &rtCFramePool
	rtCFramePoolLock.lock()

	// Fast path 1: O(1) reuse from a partial chunk's intrusive freelist.
	if ch := pool.partial[cls]; ch != nil && ch.freeHead[cls] != nil {
		p := ch.freeHead[cls]
		next := *(*unsafe.Pointer)(p)
		*(*unsafe.Pointer)(p) = nil
		ch.freeHead[cls] = next
		if next == nil {
			cframeUnlinkPartial(pool, ch, cls)
		}
		off := uintptr(p) - uintptr(unsafe.Pointer(ch))
		ch.slotClass[off>>cframeQuantumShift] = uint8(cls + 1)
		ch.liveCount++
		pool.allocs++
		pool.reuses++
		pool.liveFrames++
		rtCFramePoolLock.unlock()
		return p
	}

	// Fast path 2: O(1) bump allocate in current chunk.
	ch := pool.current
	if ch == nil || uintptr(ch.top)+slotSize > cframeChunkSize {
		ch = cframeAcquireChunk(pool)
		if ch == nil {
			rtCFramePoolLock.unlock()
			return rtAllocZeroed(size)
		}
		pool.current = ch
	}

	off := uintptr(ch.top)
	ch.top = uint16(off + slotSize)
	p := unsafe.Add(unsafe.Pointer(ch), off)
	memclrNoHeapPointers(p, slotSize)
	ch.slotClass[off>>cframeQuantumShift] = uint8(cls + 1)
	ch.liveCount++
	pool.allocs++
	pool.liveFrames++
	rtCFramePoolLock.unlock()
	return p
}

// coroPoolFree reclaims a coroutine frame allocated via coroPoolAlloc in O(1),
// immediately clearing its payload (zeroing any GC pointers) and either
// recycling an empty chunk, rewinding chunk.top, or pushing onto the per-class
// intrusive freelist for out-of-order child reuse. Safe and idempotent on
// nil or non-pool heap pointers.
//
//go:nosplit
func coroPoolFree(frame unsafe.Pointer) {
	if frame == nil {
		return
	}
	pool := &rtCFramePool
	addr := uintptr(frame)
	rtCFramePoolLock.lock()
	if pool.minAddr == 0 || addr < pool.minAddr || addr >= pool.maxAddr {
		rtCFramePoolLock.unlock()
		return
	}
	base := addr &^ (cframeChunkSize - 1)
	ch := (*cframeChunk)(unsafe.Pointer(base))
	if ch.magic != cframeChunkMagic || ch.self != unsafe.Pointer(ch) {
		rtCFramePoolLock.unlock()
		return
	}
	dataOff := cframeDataOffset()
	off := addr - base
	if off < dataOff || off >= cframeChunkSize || (off&(cframeQuantum-1)) != 0 {
		rtCFramePoolLock.unlock()
		return
	}
	q := off >> cframeQuantumShift
	if q >= cframeNumQuanta {
		rtCFramePoolLock.unlock()
		return
	}
	tag := ch.slotClass[q]
	if tag == 0 || tag > cframePoolNumClasses {
		rtCFramePoolLock.unlock()
		return
	}
	cls := int(tag - 1)
	slotSize := cframeClassSize(cls)

	// Immediately clear slot metadata and payload (clears GC pointers before reuse).
	ch.slotClass[q] = 0
	memclrNoHeapPointers(frame, slotSize)
	if ch.liveCount > 0 {
		ch.liveCount--
	}
	pool.frees++
	pool.liveFrames--

	// Case 1: Chunk is completely empty -> O(1) reset & recycle.
	if ch.liveCount == 0 {
		for c := 0; c < cframePoolNumClasses; c++ {
			if (ch.partialMask & (uint8(1) << uint8(c))) != 0 {
				cframeUnlinkPartial(pool, ch, c)
			}
			ch.freeHead[c] = nil
		}
		ch.top = uint16(dataOff)
		if pool.current != ch {
			if pool.activeChunks > 0 {
				pool.activeChunks--
			}
			if pool.idleCount < cframeMaxIdle {
				ch.poolNext = pool.idleChunks
				pool.idleChunks = ch
				pool.idleCount++
				pool.chunksRecycled++
			} else {
				ch.magic = 0
				ch.self = nil
				rtCFramePoolLock.unlock()
				osFreePages(unsafe.Pointer(ch), cframeChunkSize)
				return
			}
		}
		rtCFramePoolLock.unlock()
		return
	}

	// Case 2: Slot sits at bump top -> O(1) bump rewind.
	if off+slotSize == uintptr(ch.top) {
		ch.top = uint16(off)
		rtCFramePoolLock.unlock()
		return
	}

	// Case 3: Out-of-order child free -> push onto per-class intrusive freelist.
	*(*unsafe.Pointer)(frame) = ch.freeHead[cls]
	ch.freeHead[cls] = frame
	cframeLinkPartial(pool, ch, cls)
	rtCFramePoolLock.unlock()
}

// cframePoolLookupSize returns the slot size of a coroutine frame allocated
// by coroPoolAlloc, or 0 if frame is not owned by rtCFramePool.
//
//go:nosplit
func cframePoolLookupSize(frame unsafe.Pointer) uintptr {
	if frame == nil {
		return 0
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		return cframePoolLookupSizeLocked(frame)
	}
	rtCFramePoolLock.lock()
	sz := cframePoolLookupSizeLocked(frame)
	rtCFramePoolLock.unlock()
	return sz
}

//go:nosplit
func cframePoolLookupSizeLocked(frame unsafe.Pointer) uintptr {
	pool := &rtCFramePool
	addr := uintptr(frame)
	if pool.minAddr == 0 || addr < pool.minAddr || addr >= pool.maxAddr {
		return 0
	}
	base := addr &^ (cframeChunkSize - 1)
	ch := (*cframeChunk)(unsafe.Pointer(base))
	if ch.magic != cframeChunkMagic || ch.self != unsafe.Pointer(ch) {
		return 0
	}
	dataOff := cframeDataOffset()
	off := addr - base
	if off < dataOff || off >= cframeChunkSize || (off&(cframeQuantum-1)) != 0 {
		return 0
	}
	q := off >> cframeQuantumShift
	if q >= cframeNumQuanta {
		return 0
	}
	tag := ch.slotClass[q]
	if tag == 0 || tag > cframePoolNumClasses {
		return 0
	}
	return cframeClassSize(int(tag - 1))
}

// coroPoolStats exports pool telemetry counters for diagnostics and tests.
//
//go:nosplit
func coroPoolStats(outAllocs, outFrees, outReuses, outChunks *uint64) {
	rtCFramePoolLock.lock()
	if outAllocs != nil {
		*outAllocs = rtCFramePool.allocs
	}
	if outFrees != nil {
		*outFrees = rtCFramePool.frees
	}
	if outReuses != nil {
		*outReuses = rtCFramePool.reuses
	}
	if outChunks != nil {
		*outChunks = rtCFramePool.chunksAlloc
	}
	rtCFramePoolLock.unlock()
}
