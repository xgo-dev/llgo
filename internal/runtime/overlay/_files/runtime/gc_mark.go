//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Pure-Go tri-color mark engine, unmanaged mark stack, exact shadow-stack /
// coroutine-frame / global-root scanning, and hybrid Yuasa + Dijkstra write
// barriers (zero recursion, zero Go-heap self-allocation).

const (
	gcPhaseOff   uint32 = 0
	gcPhaseMark  uint32 = 1
	gcPhaseSweep uint32 = 2

	gcMarkChunkCap = 508 // ~8 KiB per unmanaged mark-stack chunk on 64-bit
)

// coroFrameHeader mirrors internal/coro/helpers.go and internal/runtime/gc/gc.go:
// gcGPrefix matches the canonical hot prefix of runtime.g (Proposal 03):
//
//	gcFrame @ 0, rootFrame @ wordSize.
//
// (coroFrameHeader is defined canonically in sched.go.)
type gcGPrefix struct {
	gcFrame   *shadowFrame
	rootFrame unsafe.Pointer
}

// gcRootEntry describes one registered static/global GC root range.
type gcRootEntry struct {
	addr    unsafe.Pointer
	size    uintptr
	ptrMask *byte
}

type gcMarkEntry struct {
	sp   *gcSpan
	slot uint32
}

type gcMarkChunk struct {
	prev    *gcMarkChunk
	next    *gcMarkChunk
	count   uint32
	entries [gcMarkChunkCap]gcMarkEntry
}

type gcRootTableNode struct {
	next       *gcRootTableNode
	entries    unsafe.Pointer
	count      uintptr
	registered uintptr
}

var (
	gcPhase       uint32
	gcRootRegLock rtMutex

	// Unmanaged iterative mark stack (static bootstrap chunk + osAllocPages overflow).
	gcMarkBoot     gcMarkChunk
	gcMarkCur      *gcMarkChunk
	gcMarkOverflow bool

	// Unmanaged registered global roots.
	gcRootsBoot  [gcRootsBootLen]gcRootEntry
	gcRootsPtr   *gcRootEntry
	gcRootsLen   uintptr
	gcRootsCap   uintptr
	gcRootsOSB   uintptr
	gcRootTables *gcRootTableNode
)

// --- Unmanaged mark worklist ---

//go:nosplit
//go:nowritebarrierrec
func gcMarkReset() {
	gcMarkBoot.prev = nil
	gcMarkBoot.count = 0
	for c := gcMarkBoot.next; c != nil; c = c.next {
		c.count = 0
	}
	gcMarkCur = &gcMarkBoot
	gcMarkOverflow = false
	gcStackObjReset()
}

//go:nosplit
//go:nowritebarrierrec
func gcMarkPush(sp *gcSpan, slot uint32) {
	if gcMarkCur == nil {
		gcMarkCur = &gcMarkBoot
	}
	if gcMarkCur.count >= gcMarkChunkCap {
		if gcMarkCur.next != nil {
			gcMarkCur = gcMarkCur.next
			gcMarkCur.count = 0
		} else {
			chunkBytes, ok := gcAlignPage(unsafe.Sizeof(gcMarkChunk{}))
			if !ok {
				gcMarkOverflow = true
				return
			}
			raw := osAllocPages(chunkBytes)
			if raw == nil {
				gcMarkOverflow = true
				return
			}
			ch := (*gcMarkChunk)(raw)
			ch.prev = gcMarkCur
			ch.next = nil
			ch.count = 0
			gcMarkCur.next = ch
			gcMarkCur = ch
		}
	}
	gcMarkCur.entries[gcMarkCur.count] = gcMarkEntry{sp: sp, slot: slot}
	gcMarkCur.count++
}

//go:nosplit
//go:nowritebarrierrec
func gcMarkPop() (sp *gcSpan, slot uint32, ok bool) {
	for gcMarkCur != nil && gcMarkCur.count == 0 {
		gcMarkCur = gcMarkCur.prev
	}
	if gcMarkCur == nil {
		return nil, 0, false
	}
	gcMarkCur.count--
	e := gcMarkCur.entries[gcMarkCur.count]
	return e.sp, e.slot, true
}

// gcMarkDetachExtraChunks detaches overflow mark chunks during STW so their
// OS mappings can be freed outside STW and locks (implemented in gc_heap.go).

// --- Shading & hybrid Yuasa + Dijkstra write barriers ---

//go:nosplit
//go:nowritebarrierrec
func gcShade(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	if gcCheckmarkEnabled {
		if gcCheckmarkActive() {
			gcCheckmarkHookShade(ptr)
			return
		}
	}
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
		gcWBBufferPtr(ptr)
		return
	}
	if a64 := uint64(uintptr(ptr)); a64 < rtAtomicLoadRelaxed64(&gcHeapMinAddr) || a64 >= rtAtomicLoadRelaxed64(&gcHeapMaxAddr) {
		if gcStackObjLen > 0 {
			gcShadeStackObject(ptr)
		}
		return
	}
	sp, slot, _, ok := gcFindObject(ptr)
	if !ok {
		if gcStackObjLen > 0 {
			gcShadeStackObject(ptr)
		}
		return
	}
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	if (sp.markBits[w] & bit) != 0 {
		return
	}
	sp.markBits[w] |= bit
	rtAtomicXadd64(&gcCycleMarkedBytes, int64(sp.elemSize))
	if sp.noscan == 0 {
		gcMarkPush(sp, uint32(slot))
	}
}

// gcMarkOnly sets the mark bit for ptr's owning heap object without pushing it
// onto the conservative word-scanner (used for coroutine frames scanned via
// exact PtrData/PtrBitmap descriptors).
//
//go:nosplit
func gcMarkOnly(ptr unsafe.Pointer) {
	if ptr == nil {
		return
	}
	if gcCheckmarkEnabled {
		if gcCheckmarkActive() {
			gcCheckmarkHookMarkOnly(ptr)
			return
		}
	}
	sp, slot, _, ok := gcFindObject(ptr)
	if !ok {
		if gcStackObjLen > 0 {
			gcShadeStackObject(ptr)
		}
		return
	}
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	if (sp.markBits[w] & bit) == 0 {
		sp.markBits[w] |= bit
		rtAtomicXadd64(&gcCycleMarkedBytes, int64(sp.elemSize))
	}
}

//go:nosplit
func gcShadeRangeWords(base unsafe.Pointer, size uintptr) {
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	if base == nil || size < ptrSz {
		return
	}
	if gcCheckmarkEnabled {
		if gcCheckmarkActive() {
			gcCheckmarkHookRangeWords(base, size)
			return
		}
	}
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
		gcWBBufferRange(base, size)
		return
	}
	rem := uintptr(base) & (ptrSz - 1)
	var off uintptr
	if rem != 0 {
		off = ptrSz - rem
	}
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	if rangeLen == 0 && soLen == 0 {
		return
	}
	for off <= size && size-off >= ptrSz {
		p := *(*unsafe.Pointer)(unsafe.Add(base, off))
		if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
			gcShade(p)
		}
		off += ptrSz
	}
}

// rtGCWriteBarrier implements the hybrid Yuasa deletion + Dijkstra insertion
// write barrier: when gcPhase == gcPhaseMark, it shades both the overwritten
// pointer (*slot) and the newly stored pointer (val) before performing *slot = val.
//
//go:nosplit
//go:nowritebarrierrec
func rtGCWriteBarrier(slot *unsafe.Pointer, val unsafe.Pointer) {
	if slot == nil {
		return
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		oldVal := *slot
		if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
			gcWBBufferPair(oldVal, val)
		} else {
			if oldVal != nil {
				gcShade(oldVal)
			}
			if val != nil {
				gcShade(val)
			}
		}
	}
	*slot = val
}

// rtGCWriteBarrierRange implements the range hybrid write barrier: when
// gcPhase == gcPhaseMark, it shades overwritten pointer words in [dst, dst+size)
// (Yuasa) and incoming pointer words in [src, src+size) (Dijkstra) before
// performing the copy (if src != nil).
//
//go:nosplit
//go:nowritebarrierrec
func rtGCWriteBarrierRange(dst, src unsafe.Pointer, size uintptr) {
	if dst == nil || size == 0 {
		return
	}
	if rtAtomicLoad32(&gcPhase) == gcPhaseMark {
		gcShadeRangeWords(dst, size)
		if src != nil {
			gcShadeRangeWords(src, size)
		}
	}
	if src != nil && dst != src {
		memmove(dst, src, size)
	}
}

// --- Global root & coroutine frame descriptor registries ---

//go:nosplit
func gcRootEntryAt(i uintptr) *gcRootEntry {
	return (*gcRootEntry)(unsafe.Add(unsafe.Pointer(gcRootsPtr), i*unsafe.Sizeof(gcRootEntry{})))
}

// gcRegisterRootTable links a compiler-emitted static package global root
// table into the GC root list in O(1) with zero heap allocation.
//
//go:nosplit
func gcRegisterRootTable(nodeRaw unsafe.Pointer) {
	if nodeRaw == nil {
		return
	}
	gcRootRegLock.lock()
	node := (*gcRootTableNode)(nodeRaw)
	if node.registered != 0 || node.entries == nil || node.count == 0 {
		gcRootRegLock.unlock()
		return
	}
	node.registered = 1
	node.next = gcRootTables
	gcRootTables = node
	gcRootRegLock.unlock()
}

//go:nosplit
func gcRegisterRoot(addr unsafe.Pointer, size uintptr, ptrMask *byte) {
	if addr == nil || size == 0 {
		return
	}
	gcRootRegLock.lock()
	if gcRootsPtr == nil {
		gcRootsPtr = &gcRootsBoot[0]
		gcRootsCap = uintptr(len(gcRootsBoot))
	}
	for i := uintptr(0); i < gcRootsLen; i++ {
		e := gcRootEntryAt(i)
		if e.addr == addr {
			e.size = size
			e.ptrMask = ptrMask
			gcRootRegLock.unlock()
			return
		}
	}
	var oldBuf unsafe.Pointer
	var oldBytes uintptr
	if gcRootsLen >= gcRootsCap {
		var nb unsafe.Pointer
		nb, gcRootsCap, gcRootsOSB, oldBuf, oldBytes = gcGrowUnmanagedTable(
			unsafe.Pointer(gcRootsPtr), gcRootsLen, gcRootsCap, gcRootsOSB, unsafe.Sizeof(gcRootEntry{}))
		gcRootsPtr = (*gcRootEntry)(nb)
	}
	e := gcRootEntryAt(gcRootsLen)
	e.addr = addr
	e.size = size
	e.ptrMask = ptrMask
	gcRootsLen++
	gcRootRegLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
}

//go:nosplit
func gcUnregisterRoot(addr unsafe.Pointer) {
	if addr == nil {
		return
	}
	gcRootRegLock.lock()
	if gcRootsPtr == nil || gcRootsLen == 0 {
		gcRootRegLock.unlock()
		return
	}
	for i := uintptr(0); i < gcRootsLen; i++ {
		e := gcRootEntryAt(i)
		if e.addr == addr {
			last := gcRootsLen - 1
			if i != last {
				*e = *gcRootEntryAt(last)
			}
			gcRootsLen = last
			gcRootRegLock.unlock()
			return
		}
	}
	gcRootRegLock.unlock()
}

// --- Exact root scanners ---

//go:nosplit
func gcScanMaskWords(base unsafe.Pointer, ptrData uintptr, ptrMask *byte, maskBytes uintptr) {
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	if base == nil || ptrData < ptrSz || ptrMask == nil {
		return
	}
	if gcCheckmarkEnabled {
		if gcCheckmarkActive() {
			gcCheckmarkHookMaskWords(base, ptrData, ptrMask, maskBytes)
			return
		}
	}
	nWords := ptrData / ptrSz
	if maskBytes > 0 {
		maxWords := maskBytes * 8
		if nWords > maxWords {
			nWords = maxWords
		}
	}
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	if rangeLen == 0 && soLen == 0 {
		return
	}
	for w := uintptr(0); w < nWords; {
		b := *(*byte)(unsafe.Add(unsafe.Pointer(ptrMask), w>>3))
		if b == 0 {
			w += 8 - (w & 7)
			continue
		}
		if (b & (byte(1) << byte(w&7))) != 0 {
			p := *(*unsafe.Pointer)(unsafe.Add(base, w*ptrSz))
			if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
				gcShade(p)
			}
		}
		w++
	}
}

//go:nosplit
func gcScanShadowStack(top *shadowFrame) {
	if gcCheckmarkEnabled {
		if gcCheckmarkActive() {
			gcCheckmarkHookShadowStack(top)
			return
		}
	}
	hdrSz := unsafe.Sizeof(shadowFrame{})
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	if rangeLen == 0 && soLen == 0 {
		return
	}
	for f := top; f != nil; f = f.prev {
		slotsBase := unsafe.Add(unsafe.Pointer(f), hdrSz)
		n := uintptr(f.nslots)
		for i := uintptr(0); i < n; i++ {
			p := *(*unsafe.Pointer)(unsafe.Add(slotsBase, i*ptrSz))
			if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
				gcShade(p)
			}
		}
		if f.nranges > 0 {
			rangesBase := unsafe.Add(slotsBase, n*ptrSz)
			rangeSz := 2 * ptrSz
			for i := uintptr(0); i < uintptr(f.nranges); i++ {
				rr := unsafe.Add(rangesBase, i*rangeSz)
				base := *(*unsafe.Pointer)(rr)
				rtti := *(*unsafe.Pointer)(unsafe.Add(rr, ptrSz))
				if base == nil || rtti == nil || (uintptr(rtti)&1) != 0 {
					continue
				}
				rt := (*rtABIType)(rtti)
				if rt.ptrBytes == 0 {
					continue
				}
				if rt.gcData != nil {
					gcScanMaskWords(base, rt.ptrBytes, rt.gcData, 0)
				} else {
					gcShadeRangeWords(base, rt.ptrBytes)
				}
			}
		}
	}
}

//go:nosplit
func gcFrameAllocSize(frame unsafe.Pointer) uintptr {
	if sz := cframeLookupSize(frame); sz > 0 {
		return sz
	}
	if sp, _, objBase, ok := gcFindObject(frame); ok {
		off := uintptr(frame) - uintptr(objBase)
		if off < sp.elemSize {
			return sp.elemSize - off
		}
	}
	return 0
}

//go:nosplit
func gcScanCoroFrameChain(root unsafe.Pointer) {
	if gcCheckmarkEnabled {
		if gcCheckmarkActive() {
			gcCheckmarkHookCoroFrameChain(root)
			return
		}
	}
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	hdrSz := unsafe.Sizeof(coroFrameHeader{})
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	cur := root
	for steps := 0; cur != nil && steps < 65536; steps++ {
		hdr := (*coroFrameHeader)(cur)
		chdr := cframeLookupHeaderSTW(cur)
		var nextChild unsafe.Pointer
		if chdr != nil && (chdr.meta&cframeMetaHasDesc) != 0 {
			if (hdr.flags & cframeFlagCFrame) == 0 {
				gcMarkOnly(cur)
			}
			rtAtomicXadd64(&gcCoroPreciseScans, 1)
			meta := chdr.meta
			if (meta & cframeMetaIsExt) == 0 {
				nextChild = hdr.child
				if rangeLen != 0 || soLen != 0 {
					for bits := uint64(meta >> cframeMetaDescShift); bits != 0; {
						bit := uintptr(gcTrailingZeros64(bits))
						bits &^= uint64(1) << bit
						p := *(*unsafe.Pointer)(unsafe.Add(cur, (coroFrameHdrWords+bit)*ptrSz))
						if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
							gcShade(p)
						}
					}
				}
			} else if nWords, bmp := gcCoroWideDescInfo(uintptr(meta >> cframeMetaDescShift)); bmp != nil {
				if nWords > 0 && (*(*byte)(bmp)&1) != 0 {
					nextChild = hdr.child
				}
				if rangeLen != 0 || soLen != 0 {
					for w := uintptr(1); w < nWords; {
						b := *(*byte)(unsafe.Add(bmp, w>>3))
						if b == 0 {
							w += 8 - (w & 7)
							continue
						}
						if (b & (byte(1) << byte(w&7))) != 0 {
							p := *(*unsafe.Pointer)(unsafe.Add(cur, w*ptrSz))
							if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
								gcShade(p)
							}
						}
						w++
					}
				}
			} else {
				nextChild = hdr.child
				if frameSz := gcFrameAllocSize(cur); frameSz > hdrSz {
					gcShadeRangeWords(unsafe.Add(cur, hdrSz), frameSz-hdrSz)
				}
			}
		} else {
			if (hdr.flags & cframeFlagCFrame) == 0 {
				gcMarkOnly(cur)
			}
			rtAtomicXadd64(&gcCoroFallbackScans, 1)
			nextChild = hdr.child
			if frameSz := gcFrameAllocSize(cur); frameSz > hdrSz {
				gcShadeRangeWords(unsafe.Add(cur, hdrSz), frameSz-hdrSz)
			}
		}
		cur = nextChild
	}
}

//go:nosplit
func gcScanMRoots(allM *mState) {
	scannedAnyM := false
	for mp := allM; mp != nil; mp = mp.allNext {
		if gcCheckmarkEnabled {
			gcCheckmarkSetRoot(gcCheckRootM, uintptr(unsafe.Pointer(mp)))
		}
		gcScanOneM(mp)
		scannedAnyM = true
	}
	if !scannedAnyM {
		if gcCheckmarkEnabled {
			gcCheckmarkSetRoot(gcCheckRootM, uintptr(unsafe.Pointer(&gTLS)))
		}
		gcScanShadowStack(gTLS.gcFrame)
		if gTLS.suspFrame != nil {
			gcScanCoroFrameChain(gTLS.suspFrame)
		}
		if gTLS.curG != nil {
			gp := (*gcGPrefix)(gTLS.curG)
			if gp.gcFrame != nil && gp.gcFrame != gTLS.gcFrame {
				gcScanShadowStack(gp.gcFrame)
			}
			if gp.rootFrame != nil {
				gcScanCoroFrameChain(gp.rootFrame)
			}
		}
		if gTLS.closureCtx != nil {
			gcShade(gTLS.closureCtx)
		}
		gcScanDStackMain()
	}
}

//go:nosplit
func gcScanGlobalRoots(rootsPtr *gcRootEntry, rootsLen uintptr, tables *gcRootTableNode) {
	if _, rLen, _, soLen := gcSTWRangeBounds(); rLen != 0 || soLen != 0 {
		if rootsPtr != nil {
			gcScanRootEntries(unsafe.Pointer(rootsPtr), rootsLen)
		}
		for tbl := tables; tbl != nil; tbl = tbl.next {
			gcScanRootEntries(tbl.entries, tbl.count)
		}
	}
}

//go:nosplit
func gcScanRuntimeAuxRoots(itabOverflow unsafe.Pointer, allP *[rtMaxP]pState, pollAll, pollFree *pollDesc, sudogPool *sudog, semaTab *[syncTableBuckets]semaBucketList, notifyTab *[syncTableBuckets]*notifyWaiter, poolCleanup func()) {
	if itabOverflow != nil {
		gcShade(itabOverflow)
	}
	gcScanDynIfaceRoots()
	gcScanTypelinkRoots()
	gcScanReflectRoots()
	gcScanProfRoots()
	gcScanOSRoots()
	for i := 0; i < rtMaxP; i++ {
		if buf := allP[i].timers.heapBuf; buf != nil {
			gcShade(buf)
		}
	}
	if pollAll != nil {
		gcShade(unsafe.Pointer(pollAll))
	}
	if pollFree != nil {
		gcShade(unsafe.Pointer(pollFree))
	}
	if sudogPool != nil {
		gcShade(unsafe.Pointer(sudogPool))
	}
	for i := 0; i < syncTableBuckets; i++ {
		for w := semaTab[i].head; w != nil; w = w.next {
			gcShade(unsafe.Pointer(w))
			if w.addr != nil {
				gcShade(unsafe.Pointer(w.addr))
			}
		}
		for w := notifyTab[i]; w != nil; w = w.next {
			gcShade(unsafe.Pointer(w))
			if w.list != nil {
				gcShade(w.list)
			}
		}
	}
	if poolCleanup != nil {
		if fnVal := *(*unsafe.Pointer)(unsafe.Pointer(&poolCleanup)); fnVal != nil {
			gcShade(fnVal)
		}
	}
	pclnScanRoots()
}

//go:nosplit
func gcScanAllRoots() {
	gcCollectAllStackObjs()

	gcScanMRoots((*mState)(rtAtomicLoadPtr(&rtAllM)))
	gcScanSchedRoots()
	gcScanGlobalRoots(gcRootsPtr, gcRootsLen, gcRootTables)

	for i := 0; i < itabCacheSize; i++ {
		if inter := rtAtomicLoadPtr(&itabCache[i].inter); inter != nil {
			gcShade(inter)
			if typ := itabCache[i].typ; typ != nil {
				gcShade(unsafe.Pointer(typ))
			}
			if tab := itabCache[i].tab; tab != nil {
				gcShade(tab)
			}
		}
	}
	rtTimersCleanZombiesSTW()
	gcScanRuntimeAuxRoots(rtAtomicLoadPtr(&itabOverflowHead), &rtAllP, rtPollAll, rtPollFree, rtSudogPool, &rtSemaTable, &rtNotifyTable, gcPoolCleanup)
	ehScanRoots()
	gcScanFinRoots()
	gcScanPinnedRoots()
	gcScanExtThreadRoots()
}

// --- Mark-bit clear & iterative tri-color worklist drain ---

//go:nosplit
func gcClearAllMarks() {
	curIdx := gcSweepCurIdx(rtAtomicLoad32(&gcSweepGen))
	for b := 0; b < gcNumBins; b++ {
		for sp := gcCentral[b].all[curIdx]; sp != nil; sp = sp.allNext {
			for w := uint8(0); w < sp.bitmapW; w++ {
				sp.markBits[w] = 0
			}
		}
	}
	for sp := gcLargeAll[curIdx]; sp != nil; sp = sp.allNext {
		sp.markBits[0] = 0
	}
}

//go:nosplit
func gcScanObjectSlot(sp *gcSpan, slot uint32) {
	gcScanSpanObject(nil, sp, slot, false, nil)
}

//go:nosplit
func gcRescanOverflow() {
	curIdx := gcSweepCurIdx(rtAtomicLoad32(&gcSweepGen))
	for b := 0; b < gcNumBins; b++ {
		for sp := gcCentral[b].all[curIdx]; sp != nil; sp = sp.allNext {
			if sp.noscan != 0 {
				continue
			}
			for w := uint8(0); w < sp.bitmapW; w++ {
				bits := sp.markBits[w]
				for bits != 0 {
					bit := gcTrailingZeros64(bits)
					bits &^= uint64(1) << uint64(bit)
					gcScanObjectSlot(sp, uint32((uint16(w)<<6)+bit))
				}
			}
		}
	}
	for sp := gcLargeAll[curIdx]; sp != nil; sp = sp.allNext {
		if sp.noscan == 0 && (sp.markBits[0]&1) != 0 {
			gcScanObjectSlot(sp, 0)
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcDrainMarkStack() {
	for {
		for {
			sp, slot, ok := gcMarkPop()
			if !ok {
				break
			}
			gcScanObjectSlot(sp, slot)
		}
		if gcDrainStackObjects() {
			continue
		}
		if !gcMarkOverflow {
			break
		}
		gcMarkOverflow = false
		gcRescanOverflow()
	}
}
