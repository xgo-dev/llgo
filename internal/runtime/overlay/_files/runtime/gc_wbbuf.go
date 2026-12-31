//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Per-M unmanaged write-barrier pointer buffers (gcWBBuf) for lock-free,
// zero-span-lookup hybrid Yuasa + Dijkstra pointer buffering during concurrent
// marking, plus STW2 full-M buffer drain and STW mark-chunk reclamation.
//
// All package globals carry the `gc` prefix so lower's isGCTrackedGlobal
// excludes unmanaged OS-page metadata from strong root scanning.

const (
	// gcWBBuf holds 254 raw pointers per M (2048 B on 64-bit, 8 per 16 KiB slab).
	gcWBBufCap    = 254
	gcWBSlabShift = 3
	gcWBSlabMask  = (1 << gcWBSlabShift) - 1
	gcWBSlabBufs  = 1 << gcWBSlabShift
	gcWBMaxSlabs  = 128 // Up to 1024 per-M WB buffers
)

type gcWBBuf struct {
	count uintptr
	_pad  uintptr
	ptrs  [gcWBBufCap]unsafe.Pointer
}

var (
	// Unmanaged slab directory for per-M gcWBBuf (1 KiB static BSS on 64-bit).
	gcWBSlabLock  rtMutex
	gcWBSlabs     [gcWBMaxSlabs]unsafe.Pointer
	gcWBSlabCount uint32
	gcWBNextSlot  uint32
)

//go:nosplit
func gcWBPtrAt(buf *gcWBBuf, i uintptr) *unsafe.Pointer {
	return (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&buf.ptrs[0]), i*unsafe.Sizeof(unsafe.Pointer(nil))))
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWBAllocBuf() *gcWBBuf {
	for {
		gcWBSlabLock.lock()
		slot := gcWBNextSlot
		slabIdx := slot >> gcWBSlabShift
		if slabIdx >= gcWBMaxSlabs {
			gcWBSlabLock.unlock()
			return nil
		}
		if slabIdx < gcWBSlabCount {
			inSlab := uintptr(slot & gcWBSlabMask)
			slab := gcWBSlabs[slabIdx]
			gcWBNextSlot = slot + 1
			gcWBSlabLock.unlock()
			b := (*gcWBBuf)(unsafe.Add(slab, inSlab*unsafe.Sizeof(gcWBBuf{})))
			b.count = 0
			return b
		}
		gcWBSlabLock.unlock()
		raw := osAllocPages(gcSmallSpan16K)
		if raw == nil {
			return nil
		}
		gcWBSlabLock.lock()
		if gcWBSlabCount >= gcWBMaxSlabs {
			gcWBSlabLock.unlock()
			osFreePages(raw, gcSmallSpan16K)
			return nil
		}
		gcWBSlabs[gcWBSlabCount] = raw
		gcWBSlabCount++
		gcWBSlabLock.unlock()
	}
}

// gcWBEnsureAllMsPrealloc assigns unmanaged per-M write-barrier buffers to
// registered Ms outside STW so steady-state write barriers never allocate.
//
//go:nosplit
//go:nowritebarrierrec
func gcWBEnsureAllMsPrealloc() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.wbBuf == nil {
			if b := gcWBAllocBuf(); b != nil {
				mp.wbBuf = unsafe.Pointer(b)
			}
		}
	}
}

// gcMarkShadeOne shades one raw pointer atomically and pushes grey work to mp's
// local gcWorkBuf (lock-free, zero rtMutex acquisition).
//
//go:nosplit
func gcMarkShadeOne(mp *mState, ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	sp, slot, _, ok := gcFindObject(ptr)
	if !ok {
		return
	}
	if !gcTryMarkBit(sp, slot) {
		return
	}
	if sp.noscan == 0 {
		gcWorkPushLocal(mp, sp, slot)
	}
}

// gcWBFlushM drains mp.wbBuf into lock-free grey workbufs and resets buf.count.
// Safe to call while mp.locks > 0 (never acquires any rtMutex or osAllocPages).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWBFlushM(mp *mState) {
	if mp == nil || mp.wbBuf == nil {
		return
	}
	buf := (*gcWBBuf)(mp.wbBuf)
	n := buf.count
	if n == 0 {
		return
	}
	buf.count = 0
	for i := uintptr(0); i < n; i++ {
		if p := *gcWBPtrAt(buf, i); p != nil {
			gcMarkShadeOne(mp, p)
		}
	}
	if mp.gcWorkBuf != nil && rtAtomicLoadRelaxed32(&gcWorkFullCnt) == 0 {
		gcWorkFlushLocal(mp)
	}
}

// gcWBBufferPtr appends ptr to the current M's private write-barrier buffer.
//
//go:nosplit
//go:nowritebarrierrec
func gcWBBufferPtr(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	mp := gTLS.m
	if mp == nil {
		gcMarkShadeOne(nil, ptr)
		return
	}
	buf := (*gcWBBuf)(mp.wbBuf)
	if buf != nil && buf.count < gcWBBufCap {
		*gcWBPtrAt(buf, buf.count) = ptr
		buf.count++
		return
	}
	gcWBBufferSlow(mp, ptr, nil)
}

// gcWBBufferPair appends up to two pointers (old Yuasa + new Dijkstra) into
// the current M's private write-barrier buffer with zero locks or atomics.
//
//go:nosplit
//go:nowritebarrierrec
func gcWBBufferPair(oldVal, newVal unsafe.Pointer) {
	if oldVal == nil && newVal == nil {
		return
	}
	mp := gTLS.m
	if mp == nil {
		if oldVal != nil {
			gcMarkShadeOne(nil, oldVal)
		}
		if newVal != nil {
			gcMarkShadeOne(nil, newVal)
		}
		return
	}
	buf := (*gcWBBuf)(mp.wbBuf)
	if buf != nil && buf.count+2 <= gcWBBufCap {
		n := buf.count
		if oldVal != nil {
			*gcWBPtrAt(buf, n) = oldVal
			n++
		}
		if newVal != nil {
			*gcWBPtrAt(buf, n) = newVal
			n++
		}
		buf.count = n
		return
	}
	gcWBBufferSlow(mp, oldVal, newVal)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWBBufferSlow(mp *mState, ptrA, ptrB unsafe.Pointer) {
	buf := (*gcWBBuf)(mp.wbBuf)
	if buf == nil {
		if mp.locks == 0 {
			buf = gcWBAllocBuf()
			if buf != nil {
				mp.wbBuf = unsafe.Pointer(buf)
			}
		}
		if buf == nil {
			if ptrA != nil {
				gcMarkShadeOne(mp, ptrA)
			}
			if ptrB != nil {
				gcMarkShadeOne(mp, ptrB)
			}
			return
		}
	}
	if buf.count+2 > gcWBBufCap {
		gcWBFlushM(mp)
	}
	n := buf.count
	if ptrA != nil {
		*gcWBPtrAt(buf, n) = ptrA
		n++
	}
	if ptrB != nil {
		*gcWBPtrAt(buf, n) = ptrB
		n++
	}
	buf.count = n
}

// gcWBBufferRange buffers all non-nil pointer words in [base, base+size).
//
//go:nosplit
//go:nowritebarrierrec
func gcWBBufferRange(base unsafe.Pointer, size uintptr) {
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	if base == nil || size < ptrSz {
		return
	}
	rem := uintptr(base) & (ptrSz - 1)
	var off uintptr
	if rem != 0 {
		off = ptrSz - rem
	}
	mp := gTLS.m
	var buf *gcWBBuf
	if mp != nil {
		buf = (*gcWBBuf)(mp.wbBuf)
	}
	for off <= size && size-off >= ptrSz {
		p := *(*unsafe.Pointer)(unsafe.Add(base, off))
		if p != nil {
			if buf != nil && buf.count < gcWBBufCap {
				*gcWBPtrAt(buf, buf.count) = p
				buf.count++
			} else if mp != nil {
				gcWBBufferSlow(mp, p, nil)
				buf = (*gcWBBuf)(mp.wbBuf)
			} else {
				gcMarkShadeOne(nil, p)
			}
		}
		off += ptrSz
	}
}

// gcWBDrainAllMsSTW shades every pointer buffered in every M's private wbBuf
// during STW2 (world stopped, gcConcMarkingFlag == 0 -> shades into STW mark stack).
//
//go:nosplit
func gcWBDrainAllMsSTW() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		if mp.wbBuf == nil {
			continue
		}
		buf := (*gcWBBuf)(mp.wbBuf)
		n := buf.count
		buf.count = 0
		for i := uintptr(0); i < n; i++ {
			if p := *gcWBPtrAt(buf, i); p != nil {
				gcShade(p)
			}
		}
	}
}

// gcMarkDetachExtraChunks detaches overflow mark chunks during STW so their
// OS mappings can be freed strictly outside STW and outside locks.
//
//go:nosplit
//go:nowritebarrierrec
func gcMarkDetachExtraChunks() *gcMarkChunk {
	c := gcMarkBoot.next
	gcMarkBoot.next = nil
	gcMarkBoot.count = 0
	gcMarkCur = &gcMarkBoot
	if !gcIsNativeOS() {
		gcMarkBoot.next = c
		return nil
	}
	return c
}

//go:nosplit
func gcMarkFreeDetachedChunks(c *gcMarkChunk) {
	if c == nil {
		return
	}
	chunkBytes, ok := gcAlignPage(unsafe.Sizeof(gcMarkChunk{}))
	if !ok {
		return
	}
	for c != nil {
		next := c.next
		osFreePages(unsafe.Pointer(c), chunkBytes)
		c = next
	}
}

// rtReadGCConcStats exports concurrent tri-color marking telemetry for runtime
// diagnostics and latency/concurrency verification tests.
//
//go:nosplit
func rtReadGCConcStats(cycles, markedBytes, bgBytes, assistBytes, lastSTW1Ns, lastSTW2Ns, lastMarkNs *uint64) {
	if cycles != nil {
		*cycles = rtAtomicLoad64(&gcConcCycles)
	}
	if markedBytes != nil {
		*markedBytes = rtAtomicLoad64(&gcConcMarkedBytes)
	}
	if bgBytes != nil {
		*bgBytes = rtAtomicLoad64(&gcConcBgMarkBytes)
	}
	if assistBytes != nil {
		*assistBytes = rtAtomicLoad64(&gcConcAssistBytes)
	}
	if lastSTW1Ns != nil {
		*lastSTW1Ns = rtAtomicLoad64(&gcConcLastSTW1Ns)
	}
	if lastSTW2Ns != nil {
		*lastSTW2Ns = rtAtomicLoad64(&gcConcLastSTW2Ns)
	}
	if lastMarkNs != nil {
		*lastMarkNs = rtAtomicLoad64(&gcConcLastMarkNs)
	}
}

// gcConcResetAfterCOWFork clears concurrent mark state in a copy-on-write fork
// child process (invoked from gcAfterCOWForkInChild).
//
//go:nosplit
//go:norace
func gcConcResetAfterCOWFork() {
	rtAtomicStoreSeq32(&gcConcState, gcConcIdle)
	rtAtomicStoreSeq32(&gcConcMarkingFlag, 0)
	rtAtomicStoreSeq32(&gcScavengeInFlight, 0)
	rtAtomicStoreSeq32(&gcConcWorkersActive, 0)
	rtAtomicStoreSeq32(&gcConcBgWorkers, 0)
	rtAtomicStoreSeq32(&gcConcTargetWorkers, 0)
	rtAtomicStoreSeq32(&gcConcTermWanted, 0)
	rtAtomicStoreSeq32(&gcConcCycleForced, 0)
	rtAtomicStore32(&gcWorkFullCnt, 0)
	rtAtomicStore32(&gcMarkOverflowFlag, 0)
	rtAtomicStore32(&gcMarkNewSpanCount, 0)
	rtAtomicStore64(&gcNewSpanMinAddr, 0)
	rtAtomicStore64(&gcNewSpanMaxAddr, 0)
	rtAtomicStore32(&gcWorkSlabLock.state, 0)
	rtAtomicStore32(&gcWBSlabLock.state, 0)
}
