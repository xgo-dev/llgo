//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Per-M unmanaged write-barrier pointer buffers (gcWBBuf) backed by an
// unbounded osAllocPages slab carver for lock-free, zero-span-lookup hybrid
// Yuasa + Dijkstra pointer buffering during concurrent marking, plus STW2
// full-M buffer drain and STW mark-chunk reclamation.
//
// All package globals carry the `gc` prefix and are classified unmanaged in
// runtimeGCRootRegistry.

const (
	// gcWBBuf holds 254 raw pointers per M (2048 B on 64-bit, 8 per 16 KiB slab).
	gcWBBufCap    = 254
	gcWBSlabShift = 3
	gcWBSlabBufs  = 1 << gcWBSlabShift
)

type gcWBBuf struct {
	count uintptr
	next  *gcWBBuf
	ptrs  [gcWBBufCap]unsafe.Pointer
}

// gcWBSlabBytes is the actual size of gcWBSlabBufs records rounded to the
// allocator granularity. On 32-bit this is 8 KiB instead of the 16 KiB page.
var gcWBSlabBytes = (gcWBSlabBufs*unsafe.Sizeof(gcWBBuf{}) + 7) &^ 7

var (
	// Unbounded intrusive free list of unmanaged gcWBBuf records carved from 16 KiB OS pages.
	gcWBSlabLock rtMutex
	gcWBFreeHead *gcWBBuf
)

//go:nosplit
func gcWBPtrAt(buf *gcWBBuf, i uintptr) *unsafe.Pointer {
	return (*unsafe.Pointer)(unsafe.Add(unsafe.Pointer(&buf.ptrs[0]), i*unsafe.Sizeof(unsafe.Pointer(nil))))
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWBAllocBuf() *gcWBBuf {
	gcWBSlabLock.lock()
	if b := gcWBFreeHead; b != nil {
		gcWBFreeHead = b.next
		gcWBSlabLock.unlock()
		b.count = 0
		b.next = nil
		return b
	}
	gcWBSlabLock.unlock()

	raw := osAllocPages(gcWBSlabBytes)
	if raw == nil {
		return nil
	}
	stride := unsafe.Sizeof(gcWBBuf{})
	var head, tail *gcWBBuf
	for j := uintptr(1); j < gcWBSlabBufs; j++ {
		node := (*gcWBBuf)(unsafe.Add(raw, j*stride))
		node.count = 0
		node.next = head
		if tail == nil {
			tail = node
		}
		head = node
	}
	if head != nil {
		gcWBSlabLock.lock()
		tail.next = gcWBFreeHead
		gcWBFreeHead = head
		gcWBSlabLock.unlock()
	}
	b := (*gcWBBuf)(raw)
	b.count = 0
	b.next = nil
	return b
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

// gcMarkShadeOne shades one raw pointer atomically, records exact marked live
// bytes into markedOut (or gcCycleMarkedBytes when markedOut == nil), and
// pushes grey work to mp's local gcWorkBuf (lock-free, zero rtMutex).
//
//go:nosplit
func gcMarkShadeOne(mp *mState, ptr unsafe.Pointer, markedOut *uint64) {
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
	if markedOut != nil {
		*markedOut += uint64(sp.elemSize)
	} else {
		rtAtomicXadd64(&gcCycleMarkedBytes, int64(sp.elemSize))
	}
	if sp.noscan == 0 {
		gcWorkPushLocal(mp, sp, uint32(slot))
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
	var localMarked uint64
	for i := uintptr(0); i < n; i++ {
		if p := *gcWBPtrAt(buf, i); p != nil {
			gcMarkShadeOne(mp, p, &localMarked)
		}
	}
	if localMarked > 0 {
		rtAtomicXadd64(&gcCycleMarkedBytes, int64(localMarked))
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
		gcMarkShadeOne(nil, ptr, nil)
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
			gcMarkShadeOne(nil, oldVal, nil)
		}
		if newVal != nil {
			gcMarkShadeOne(nil, newVal, nil)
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
				gcMarkShadeOne(mp, ptrA, nil)
			}
			if ptrB != nil {
				gcMarkShadeOne(mp, ptrB, nil)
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
				gcMarkShadeOne(nil, p, nil)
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

// gcConcResetAfterCOWFork clears concurrent mark and sweep state in a
// copy-on-write fork child process (invoked from gcAfterCOWForkInChild).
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
	rtAtomicStore32(&gcSweepInFlight, 0)
	rtAtomicStore32(&gcSweepBgActive, 0)
	rtAtomicStore32(&gcSweepIdleTrimNeeded, 0)
	rtAtomicStore32(&gcMarksClean, 0)
	gcNewSpanResetAfterCOWFork()
	rtAtomicStore32(&gcWorkSlabLock.state, 0)
	rtAtomicStore32(&gcWBSlabLock.state, 0)
}
