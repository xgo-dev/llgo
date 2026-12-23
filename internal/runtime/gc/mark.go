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
		h.scanBitmap(item.base, ptrData, typ.Bitmap)
	}
}

// TriggerGC runs a precise tri-color mark-sweep collection cycle.
// It is a no-op for ProfileNoGC and ProfileArena, and guards against re-entrancy.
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
	for _, sp := range h.spans {
		sp.clearAllMarks()
	}

	// 2. Scan global roots, goroutine ShadowFrame chains, coroutine frames,
	//    buffered write barriers, and live cleanup arguments.
	if h.roots != nil {
		h.roots.ForEachGlobalRoot(func(base unsafe.Pointer, ptrData uintptr, bitmap []byte) {
			h.scanBitmap(base, ptrData, bitmap)
		})
		h.roots.ForEachGRoot(func(gcFrame *ShadowFrame, coroFrame unsafe.Pointer, coroType *TypeDesc) {
			for sf := gcFrame; sf != nil; sf = sf.Prev {
				if sf.NSlots > 0 {
					slotsBase := unsafe.Add(unsafe.Pointer(sf), unsafe.Sizeof(ShadowFrame{}))
					for i := range sf.NSlots {
						p := *(*unsafe.Pointer)(unsafe.Add(slotsBase, uintptr(i)*ptrSize))
						if p != nil {
							h.shade(p)
						}
					}
				}
			}
			if coroFrame != nil {
				// Keep heap-allocated coroutine frames themselves alive as well
				// as scanning their exact bitmap (which covers Child @0 + spills).
				h.shade(coroFrame)
				if coroType != nil && coroType.PtrData > 0 {
					h.scanBitmap(coroFrame, coroType.PtrData, coroType.Bitmap)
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

	// 7. Sweep unmarked slots and reclaim empty spans.
	h.sweep()

	// 8. Update cycle statistics and recompute next GC trigger.
	h.stats.NumGC++
	h.lastLive = h.stats.HeapAlloc
	h.recomputeTrigger(h.lastLive)

	h.wbActive = false
	h.inGC = false

	if h.roots != nil {
		h.roots.StartTheWorld()
	}

	// 9. Run queued finalizers and cleanups strictly outside STW.
	for _, cb := range pendingFinalizers {
		invokeCallback(cb.fn, cb.arg)
	}
	for _, cb := range pendingCleanups {
		invokeCallback(cb.fn, cb.arg)
	}
}

func (h *Heap) sweep() {
	for c := range numSizeClasses {
		clear(h.smallPartial[c][0])
		h.smallPartial[c][0] = h.smallPartial[c][0][:0]
		clear(h.smallPartial[c][1])
		h.smallPartial[c][1] = h.smallPartial[c][1][:0]
	}

	nKept := 0
	for _, sp := range h.spans {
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
				h.releaseLargeSpan(sp)
				continue
			}
			h.spans[nKept] = sp
			nKept++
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
			sp.types = nil
			sp.sampled = nil
			sp.freeHint = 0
			sp.clearAllMarks()
			h.stats.HeapInuse -= uint64(sp.bytes)
			h.stats.HeapIdle += uint64(sp.bytes)
			h.idleSmall = append(h.idleSmall, sp)
			continue
		}

		h.spans[nKept] = sp
		nKept++
		if sp.nalloc < sp.nelems {
			nsIdx := 0
			if sp.noscan {
				nsIdx = 1
			}
			h.smallPartial[sp.class][nsIdx] = append(h.smallPartial[sp.class][nsIdx], sp)
		}
	}

	clear(h.spans[nKept:])
	h.spans = h.spans[:nKept]
}
