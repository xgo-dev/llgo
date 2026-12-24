package gc

import "unsafe"

type grayItem struct {
	sp      *span
	slotIdx uint16
	base    unsafe.Pointer
}

// WriteBarrier stores newVal into *slot. When marking is active, it applies
// the hybrid Yuasa deletion + Dijkstra insertion barrier by shading both the
// overwritten pointer and the newly written pointer.
func (h *Heap) WriteBarrier(slot *unsafe.Pointer, newVal unsafe.Pointer) {
	if slot == nil {
		return
	}
	oldVal := *slot
	*slot = newVal
	if h.wbActive {
		if oldVal != nil {
			h.shade(oldVal)
		}
		if newVal != nil {
			h.shade(newVal)
		}
	}
}

// WriteBarrierRange shades every pointer-aligned non-nil word in [base, base+bytes)
// while marking is active.
func (h *Heap) WriteBarrierRange(base unsafe.Pointer, bytes uintptr) {
	if !h.wbActive || base == nil || bytes < ptrSize {
		return
	}
	rem := uintptr(base) & (ptrSize - 1)
	var off uintptr
	if rem != 0 {
		off = ptrSize - rem
	}
	for off <= bytes && bytes-off >= ptrSize {
		p := *(*unsafe.Pointer)(unsafe.Add(base, off))
		if p != nil {
			h.shade(p)
		}
		off += ptrSize
	}
}

// shade marks the heap object containing ptr (supporting interior pointers) and
// enqueues it on the gray mark list if it resides in a scan span.
func (h *Heap) shade(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	sp, slotIdx, slotBase, ok := h.findObject(ptr)
	if !ok {
		return
	}
	if sp.isMarked(slotIdx) {
		return
	}
	sp.setMarked(slotIdx)
	if !sp.noscan {
		h.gray = append(h.gray, grayItem{
			sp:      sp,
			slotIdx: slotIdx,
			base:    slotBase,
		})
	}
}

// scanBitmap scans pointer words in [base, base+ptrData) identified by bitmap.
func (h *Heap) scanBitmap(base unsafe.Pointer, ptrData uintptr, bitmap []byte) {
	if base == nil || ptrData < ptrSize || len(bitmap) == 0 {
		return
	}
	nWords := ptrData / ptrSize
	maxWords := uintptr(len(bitmap)) * 8
	if nWords > maxWords {
		nWords = maxWords
	}
	for w := uintptr(0); w < nWords; w++ {
		if (bitmap[w>>3] & (byte(1) << (w & 7))) != 0 {
			p := *(*unsafe.Pointer)(unsafe.Add(base, w*ptrSize))
			if p != nil {
				h.shade(p)
			}
		}
	}
}

// clampPtrData bounds typ.PtrData by typ.Size (when non-zero) and, if base
// lies inside a live GC-managed span slot, by the remaining bytes in that slot.
func (h *Heap) clampPtrData(base unsafe.Pointer, typ *TypeDesc) uintptr {
	if typ == nil || typ.PtrData == 0 {
		return 0
	}
	ptrData := typ.PtrData
	if typ.Size > 0 && ptrData > typ.Size {
		ptrData = typ.Size
	}
	if sp, _, slotBase, ok := h.findObject(base); ok {
		off := uintptr(base) - uintptr(slotBase)
		if off >= sp.elemSize {
			return 0
		}
		avail := sp.elemSize - off
		if ptrData > avail {
			ptrData = avail
		}
	}
	return ptrData
}

// scanShadowFrames walks a ShadowFrame chain, scanning both inline pointer
// slots ([NSlots]unsafe.Pointer) and inline typed value ranges ([NRanges]RootRange).
func (h *Heap) scanShadowFrames(gcFrame *ShadowFrame) {
	hdrSize := unsafe.Sizeof(ShadowFrame{})
	rangeSize := unsafe.Sizeof(RootRange{})
	for sf := gcFrame; sf != nil; sf = sf.Prev {
		slotsBase := unsafe.Add(unsafe.Pointer(sf), hdrSize)
		for i := range sf.NSlots {
			p := *(*unsafe.Pointer)(unsafe.Add(slotsBase, uintptr(i)*ptrSize))
			if p != nil {
				h.shade(p)
			}
		}
		if sf.NRanges > 0 {
			rangesBase := unsafe.Add(slotsBase, uintptr(sf.NSlots)*ptrSize)
			for i := range sf.NRanges {
				rr := (*RootRange)(unsafe.Add(rangesBase, uintptr(i)*rangeSize))
				if rr.Base != nil && rr.Type != nil && rr.Type.PtrData > 0 {
					ptrData := h.clampPtrData(rr.Base, rr.Type)
					h.scanBitmap(rr.Base, ptrData, rr.Type.Bitmap)
				}
			}
		}
	}
}

// drainGray iteratively pops gray objects and scans their outgoing pointer fields.
func (h *Heap) drainGray() {
	for len(h.gray) > 0 {
		last := len(h.gray) - 1
		item := h.gray[last]
		h.gray[last] = grayItem{}
		h.gray = h.gray[:last]

		if item.sp.noscan || item.sp.types == nil {
			continue
		}
		typ := item.sp.types[item.slotIdx]
		if typ == nil || typ.PtrData == 0 {
			continue
		}
		ptrData := min(typ.PtrData, item.sp.elemSize)
		if typ.Size > 0 && ptrData > typ.Size {
			ptrData = typ.Size
		}
		h.scanBitmap(item.base, ptrData, typ.Bitmap)
	}
}

// TriggerGC runs a precise tri-color mark-sweep collection cycle.
// This standalone host-testable core always performs a synchronous STW
// mark-and-sweep cycle; the sync parameter is reserved for future concurrent
// mark scheduling. TriggerGC is a no-op for ProfileNoGC and ProfileArena, and
// guards against re-entrancy.
func (h *Heap) TriggerGC(sync bool) {
	_ = sync
	if h.isBumpProfile() || h.inGC {
		return
	}
	h.inGC = true

	if h.roots != nil {
		h.roots.StopTheWorld()
	}

	h.wbActive = true
	h.gray = h.gray[:0]

	// 1. Clear mark bits on all active spans.
	for _, sp := range h.activeSpans {
		sp.clearAllMarks()
	}

	// 2. Scan global roots, goroutine ShadowFrame chains (slots + ranges),
	//    coroutine frames, live cleanup arguments, and queued/active callback args.
	if h.roots != nil {
		h.roots.ForEachGlobalRoot(func(base unsafe.Pointer, ptrData uintptr, bitmap []byte) {
			h.scanBitmap(base, ptrData, bitmap)
		})
		h.roots.ForEachGRoot(func(gcFrame *ShadowFrame, coroFrame unsafe.Pointer, coroType *TypeDesc) {
			h.scanShadowFrames(gcFrame)
			if coroFrame != nil {
				// Keep heap-allocated coroutine frames themselves alive as well
				// as scanning their exact bitmap (which covers Child @0 + spills).
				h.shade(coroFrame)
				if coroType != nil && coroType.PtrData > 0 {
					ptrData := h.clampPtrData(coroFrame, coroType)
					h.scanBitmap(coroFrame, ptrData, coroType.Bitmap)
				}
			}
		})
	}
	// Keep registered cleanup arguments alive until their cleanup executes.
	for i := range len(h.cleanups) {
		if h.cleanups[i].arg != nil {
			h.shade(h.cleanups[i].arg)
		}
	}
	// Keep arguments of in-flight and queued callbacks alive across nested GCs.
	for i := h.activeCbHead; i < len(h.activeCallbacks); i++ {
		if h.activeCallbacks[i].arg != nil {
			h.shade(h.activeCallbacks[i].arg)
		}
	}

	// 3. Drain strong-reachability mark graph, then flush buffered write
	//    barriers (STW2 semantics) and drain any residual gray objects.
	h.drainGray()
	if h.roots != nil {
		h.roots.FlushWriteBarrierBuffers(func(ptr unsafe.Pointer) {
			if ptr != nil {
				h.shade(ptr)
			}
		})
	}
	h.drainGray()

	// 4. Mark termination: clear weak handles whose targets are no longer strongly
	//    reachable (before finalizer resurrection).
	for key, we := range h.weaks {
		if !we.sp.isMarked(we.slotIdx) {
			we.handle.ptr = nil
			delete(h.weaks, key)
		}
	}

	// 5. Finalizers: resurrect unmarked finalizable objects and their transitive
	//    subgraphs once, removing each triggered finalizer so it fires at most once.
	var pendingFinalizers []pendingCallback
	if len(h.finalizers) > 0 {
		nKept := 0
		for i := range len(h.finalizers) {
			f := h.finalizers[i]
			if !f.sp.isMarked(f.slotIdx) {
				delete(h.finalizerIndex, f.key)
				pendingFinalizers = append(pendingFinalizers, pendingCallback{fn: f.fn, arg: f.obj})
			} else {
				h.finalizers[nKept] = f
				h.finalizerIndex[f.key] = nKept
				nKept++
			}
		}
		clear(h.finalizers[nKept:])
		h.finalizers = h.finalizers[:nKept]
		for _, cb := range pendingFinalizers {
			h.shade(cb.arg)
		}
		h.drainGray()
	}

	// 6. Cleanups: queue callbacks for unmarked targets without resurrecting them.
	var pendingCleanups []pendingCallback
	if len(h.cleanups) > 0 {
		nKept := 0
		for i := range len(h.cleanups) {
			c := h.cleanups[i]
			if !c.sp.isMarked(c.slotIdx) {
				pendingCleanups = append(pendingCleanups, pendingCallback{fn: c.fn, arg: c.arg})
			} else {
				h.cleanups[nKept] = c
				nKept++
			}
		}
		clear(h.cleanups[nKept:])
		h.cleanups = h.cleanups[:nKept]
	}

	// 7. Enqueue newly triggered callbacks on Heap before leaving STW so any
	//    nested GC keeps their arguments live until each callback finishes.
	h.activeCallbacks = append(h.activeCallbacks, pendingFinalizers...)
	h.activeCallbacks = append(h.activeCallbacks, pendingCleanups...)

	// 8. Sweep unmarked slots, reclaim empty spans, and release excess idle
	//    pages if retained memory exceeds memLimit.
	h.sweep()
	h.scavengeIdleToLimit()

	// 9. Update cycle statistics and recompute next GC trigger.
	h.stats.NumGC++
	h.lastLive = h.stats.HeapAlloc
	h.lastRetained = h.retainedBytes()
	h.recomputeTrigger(h.lastLive, h.lastRetained)

	h.wbActive = false
	h.inGC = false

	if h.roots != nil {
		h.roots.StartTheWorld()
	}

	// 10. Drain queued finalizers and cleanups strictly outside STW.
	h.drainCallbacks()
}

func (h *Heap) drainCallbacks() {
	if h.drainingCallbacks {
		return
	}
	h.drainingCallbacks = true
	defer func() { h.drainingCallbacks = false }()
	for h.activeCbHead < len(h.activeCallbacks) {
		h.runFrontCallback()
	}
}

func (h *Heap) runFrontCallback() {
	cb := h.activeCallbacks[h.activeCbHead]
	defer func() {
		if h.activeCbHead < len(h.activeCallbacks) {
			h.activeCallbacks[h.activeCbHead] = pendingCallback{}
			h.activeCbHead++
			if h.activeCbHead == len(h.activeCallbacks) {
				h.activeCallbacks = h.activeCallbacks[:0]
				h.activeCbHead = 0
			}
		}
	}()
	invokeCallback(cb.fn, cb.arg)
}

func (h *Heap) sweep() {
	for c := range numSizeClasses {
		clear(h.smallPartial[c][0])
		h.smallPartial[c][0] = h.smallPartial[c][0][:0]
		clear(h.smallPartial[c][1])
		h.smallPartial[c][1] = h.smallPartial[c][1][:0]
	}

	for i := 0; i < len(h.activeSpans); {
		sp := h.activeSpans[i]
		if sp.kind == spanLarge {
			if sp.isAlloc(0) && !sp.isMarked(0) {
				h.recordProfileFree(sp, 0)
				sp.clearAlloc(0)
				sp.nalloc = 0
				if sp.types != nil {
					sp.types[0] = nil
				}
				h.stats.HeapAlloc -= uint64(sp.elemSize)
				h.stats.Alloc = h.stats.HeapAlloc
				h.unregisterSpan(sp)
				h.releaseLargeSpan(sp)
				continue
			}
			i++
			continue
		}

		var freed uint16
		firstFreed := sp.nelems
		words := (int(sp.nelems) + 63) / 64
		for w := range words {
			dead := sp.allocBits[w] &^ sp.markBits[w]
			if dead == 0 {
				continue
			}
			sp.allocBits[w] &^= dead
			for dead != 0 {
				bit := trailingZeros64(dead)
				slotIdx := uint16(w*64) + bit
				dead &^= uint64(1) << bit
				freed++
				if slotIdx < firstFreed {
					firstFreed = slotIdx
				}
				if sp.types != nil {
					sp.types[slotIdx] = nil
				}
				h.recordProfileFree(sp, slotIdx)
			}
		}

		if freed > 0 {
			sp.nalloc -= freed
			if firstFreed < sp.freeHint {
				sp.freeHint = firstFreed
			}
			freedBytes := uint64(freed) * uint64(sp.elemSize)
			h.stats.HeapAlloc -= freedBytes
			h.stats.Alloc = h.stats.HeapAlloc
		}

		if sp.nalloc == 0 {
			h.unregisterSpan(sp)
			h.releaseSmallSpan(sp)
			continue
		}

		if sp.nalloc < sp.nelems {
			nsIdx := 0
			if sp.noscan {
				nsIdx = 1
			}
			h.smallPartial[sp.class][nsIdx] = append(h.smallPartial[sp.class][nsIdx], sp)
		}
		i++
	}
}
