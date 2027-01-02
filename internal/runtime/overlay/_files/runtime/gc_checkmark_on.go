//go:build llgo && llgo_gc_checkmark && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Debug STW GC checkmark verifier (-tags=llgo_gc_checkmark).
//
// Runs inside gcFinishMarkAndSweepHooks strictly after gcDrainMarkStack and
// strictly before weakSweepClear, gcProcessFinalizers, gcSynctestSweep,
// gcStackObjReset, and gcMProfSweep.
//
// Enforces the unidirectional soundness invariant:
//   checkmark_reachable subset_of formal_marked
//
// Formal sp.markBits, gcCycleMarkedBytes, gcMarkCur, and gcStackObj*.marked
// remain strictly read-only throughout verification. All side tables (per-span
// visited bitmaps, BFS provenance work queue, and demand stack-object visited
// state) live exclusively in temporary unmanaged osAllocPages memory and are
// released cleanly on exit. All package globals are pure non-pointer scalars so
// runtime.$gcRoots and write-barrier call-graph audits remain untouched.

const gcCheckmarkEnabled = true

const (
	gcCheckEdgeTyped        uint8 = 1
	gcCheckEdgeConservative uint8 = 2
)

const (
	gcCheckRootUnknown      uint8 = 0
	gcCheckRootM            uint8 = 1
	gcCheckRootShadowStack  uint8 = 2
	gcCheckRootCoroFrame    uint8 = 3
	gcCheckRootSchedG       uint8 = 4
	gcCheckRootGlobal       uint8 = 5
	gcCheckRootRuntimeTable uint8 = 6
	gcCheckRootFinalizer    uint8 = 7
	gcCheckRootPinner       uint8 = 8
	gcCheckRootExtThread    uint8 = 9
	gcCheckRootStackObj     uint8 = 10
)

const (
	gcCheckSpanInitCap  uintptr = 512
	gcCheckBitsInitCap  uint32  = 64
	gcCheckWorkChunkCap uint32  = 384 // <= 16 KiB per chunk on 64-bit and 32-bit
	gcCheckSOWorkCap    uintptr = 64

	gcCheckSpanFlagSmall uint32 = 1
	gcCheckSpanFlagLarge uint32 = 2
)

type gcCheckSpanSlot struct {
	spAddr  uintptr // 0 = empty slot
	bitsIdx uint32  // index into dense small-span bitmap pool
	flags   uint32  // gcCheckSpanFlagSmall or gcCheckSpanFlagLarge
}

type gcCheckSpanBits struct {
	words [gcBitmapWords]uint64
}

type gcCheckWorkEntry struct {
	spAddr      uintptr
	objPtr      uintptr
	parentPtr   uintptr
	fieldOffset uintptr
	slot        uint32
	rootKind    uint8
	edgeKind    uint8
	_pad        uint16
}

type gcCheckWorkChunk struct {
	allocNext uintptr // chain of all allocated chunks for bulk osFreePages
	qNext     uintptr // next chunk in active FIFO queue or freelist
	head      uint32
	tail      uint32
	entries   [gcCheckWorkChunkCap]gcCheckWorkEntry
}

type gcCheckStackObjWork struct {
	idx         uint32
	rootKind    uint8
	edgeKind    uint8
	_pad        uint16
	parentPtr   uintptr
	fieldOffset uintptr
}

// gcCheckmarkState stores exclusively scalar fields (zero Go/unsafe pointers)
// so lower never includes it in runtime.$gcRoots and emits zero write barriers.
type gcCheckmarkState struct {
	active uint32

	curRootKind   uint8
	_pad0         [3]byte
	curRootParent uintptr

	// Cumulative atomic telemetry.
	cycles            uint64
	objectsVisited    uint64
	typedEdges        uint64
	conservativeEdges uint64
	violations        uint64

	// Side table 1: open-addressing span hash index + dense small-span bitmaps.
	spanTabPtr  uintptr
	spanTabCap  uintptr
	spanTabLen  uintptr
	spanTabOSB  uintptr
	bitsPoolPtr uintptr
	bitsPoolCap uint32
	bitsPoolLen uint32
	bitsPoolOSB uintptr

	// Side table 2: BFS chunked unmanaged provenance work queue.
	workAllPtr  uintptr
	workFreePtr uintptr
	workHeadPtr uintptr
	workTailPtr uintptr
	workChunkOS uintptr

	// Side table 3: demand stack-object visited bitmap & unmanaged worklist.
	soBitsPtr uintptr
	soBitsOSB uintptr
	soWorkPtr uintptr
	soWorkLen uintptr
	soWorkCap uintptr
	soWorkOSB uintptr

	// Last captured violation provenance.
	lastObjPtr      uintptr
	lastRawPtr      uintptr
	lastParentPtr   uintptr
	lastFieldOffset uintptr
	lastRootKind    uint8
	lastEdgeKind    uint8
	_pad1           [2]byte

	// Test-only fault-injection and capture controls (llgo_gc_checkmark only).
	captureOnly         uint32
	faultClearTarget    uintptr
	faultOvermarkTarget uintptr
	faultStatus         uint32 // bit 0: clear applied; bit 1: overmark applied while unmarked
	_pad2               uint32
}

var gcCheckmark gcCheckmarkState

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkActive() bool {
	return rtAtomicLoadRelaxed32(&gcCheckmark.active) != 0
}

//go:nosplit
func gcCheckmarkCycles() uint64 {
	return rtAtomicLoad64(&gcCheckmark.cycles)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkSetRoot(kind uint8, parent uintptr) {
	gcCheckmark.curRootKind = kind
	gcCheckmark.curRootParent = parent
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHashAddr(addr uintptr) uintptr {
	x := uint64(addr)
	x ^= x >> 17
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 31
	x *= 0x94d049bb133111eb
	x ^= x >> 32
	return uintptr(x)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkSpanSlotAt(base uintptr, idx uintptr) *gcCheckSpanSlot {
	return (*gcCheckSpanSlot)(unsafe.Add(unsafe.Pointer(base), idx*unsafe.Sizeof(gcCheckSpanSlot{})))
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkBitsAt(base uintptr, idx uint32) *gcCheckSpanBits {
	return (*gcCheckSpanBits)(unsafe.Add(unsafe.Pointer(base), uintptr(idx)*unsafe.Sizeof(gcCheckSpanBits{})))
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkSOWorkAt(base uintptr, idx uintptr) *gcCheckStackObjWork {
	return (*gcCheckStackObjWork)(unsafe.Add(unsafe.Pointer(base), idx*unsafe.Sizeof(gcCheckStackObjWork{})))
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkOOM() {
	rtFatalWrite("fatal error: llgo gc checkmark: out of unmanaged memory\n")
	osExit(2)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkAllocZeroPages(reqBytes uintptr) (uintptr, uintptr) {
	allocBytes, ok := gcAlignPage(reqBytes)
	if !ok {
		gcCheckmarkOOM()
	}
	raw := osAllocPages(allocBytes)
	if raw == nil {
		gcCheckmarkOOM()
	}
	memclrNoHeapPointers(raw, allocBytes)
	return uintptr(raw), allocBytes
}

// --- Side Table 1: Per-Span Checkmark Visited Bitmaps ---

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkGrowSpanTab() {
	newCap := gcCheckmark.spanTabCap << 1
	if newCap == 0 {
		newCap = gcCheckSpanInitCap
	}
	if newCap <= gcCheckmark.spanTabCap {
		gcCheckmarkOOM()
	}
	reqBytes, ok := gcMulNoOverflow(newCap, unsafe.Sizeof(gcCheckSpanSlot{}))
	if !ok {
		gcCheckmarkOOM()
	}
	newPtr, newOSB := gcCheckmarkAllocZeroPages(reqBytes)
	mask := newCap - 1
	oldPtr := gcCheckmark.spanTabPtr
	oldCap := gcCheckmark.spanTabCap
	oldOSB := gcCheckmark.spanTabOSB
	if oldPtr != 0 {
		for i := uintptr(0); i < oldCap; i++ {
			src := gcCheckmarkSpanSlotAt(oldPtr, i)
			if src.spAddr == 0 {
				continue
			}
			idx := gcCheckmarkHashAddr(src.spAddr) & mask
			for {
				dst := gcCheckmarkSpanSlotAt(newPtr, idx)
				if dst.spAddr == 0 {
					*dst = *src
					break
				}
				idx = (idx + 1) & mask
			}
		}
		osFreePages(unsafe.Pointer(oldPtr), oldOSB)
	}
	gcCheckmark.spanTabPtr = newPtr
	gcCheckmark.spanTabCap = newCap
	gcCheckmark.spanTabOSB = newOSB
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkAllocSmallBits() uint32 {
	if gcCheckmark.bitsPoolLen >= gcCheckmark.bitsPoolCap {
		newCap := gcCheckmark.bitsPoolCap << 1
		if newCap == 0 {
			newCap = gcCheckBitsInitCap
		}
		if newCap <= gcCheckmark.bitsPoolCap {
			gcCheckmarkOOM()
		}
		entSz := unsafe.Sizeof(gcCheckSpanBits{})
		reqBytes, ok := gcMulNoOverflow(uintptr(newCap), entSz)
		if !ok {
			gcCheckmarkOOM()
		}
		newPtr, newOSB := gcCheckmarkAllocZeroPages(reqBytes)
		if gcCheckmark.bitsPoolPtr != 0 && gcCheckmark.bitsPoolLen > 0 {
			copyBytes, copyOK := gcMulNoOverflow(uintptr(gcCheckmark.bitsPoolLen), entSz)
			if !copyOK || copyBytes > newOSB {
				gcCheckmarkOOM()
			}
			memmove(unsafe.Pointer(newPtr), unsafe.Pointer(gcCheckmark.bitsPoolPtr), copyBytes)
		}
		if gcCheckmark.bitsPoolPtr != 0 && gcCheckmark.bitsPoolOSB > 0 {
			osFreePages(unsafe.Pointer(gcCheckmark.bitsPoolPtr), gcCheckmark.bitsPoolOSB)
		}
		gcCheckmark.bitsPoolPtr = newPtr
		gcCheckmark.bitsPoolCap = newCap
		gcCheckmark.bitsPoolOSB = newOSB
	}
	idx := gcCheckmark.bitsPoolLen
	gcCheckmark.bitsPoolLen = idx + 1
	return idx
}

// gcCheckmarkTryVisitSpanSlot marks (sp, slot) in checkmark's own off-heap
// visited table and reports whether this is the first visit in this cycle.
//
//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkTryVisitSpanSlot(sp *gcSpan, slot uint16) bool {
	if gcCheckmark.spanTabCap == 0 || ((gcCheckmark.spanTabLen+1)<<1) >= gcCheckmark.spanTabCap {
		gcCheckmarkGrowSpanTab()
	}
	spAddr := uintptr(unsafe.Pointer(sp))
	mask := gcCheckmark.spanTabCap - 1
	idx := gcCheckmarkHashAddr(spAddr) & mask
	var ent *gcCheckSpanSlot
	for {
		cur := gcCheckmarkSpanSlotAt(gcCheckmark.spanTabPtr, idx)
		if cur.spAddr == spAddr {
			ent = cur
			break
		}
		if cur.spAddr == 0 {
			ent = cur
			ent.spAddr = spAddr
			gcCheckmark.spanTabLen++
			if sp.kind == gcSpanLarge {
				ent.flags = gcCheckSpanFlagLarge
				return true
			}
			ent.bitsIdx = gcCheckmarkAllocSmallBits()
			ent.flags = gcCheckSpanFlagSmall
			break
		}
		idx = (idx + 1) & mask
	}
	if sp.kind == gcSpanLarge {
		return false
	}
	bits := gcCheckmarkBitsAt(gcCheckmark.bitsPoolPtr, ent.bitsIdx)
	w := slot >> 6
	bit := uint64(1) << uint64(slot&63)
	if (bits.words[w] & bit) != 0 {
		return false
	}
	bits.words[w] |= bit
	return true
}

// --- Side Table 2: Unmanaged BFS Provenance Work Queue ---

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkWorkGetChunk() *gcCheckWorkChunk {
	if gcCheckmark.workFreePtr != 0 {
		ch := (*gcCheckWorkChunk)(unsafe.Pointer(gcCheckmark.workFreePtr))
		gcCheckmark.workFreePtr = ch.qNext
		ch.qNext = 0
		ch.head = 0
		ch.tail = 0
		return ch
	}
	chunkBytes := gcCheckmark.workChunkOS
	if chunkBytes == 0 {
		var ok bool
		chunkBytes, ok = gcAlignPage(unsafe.Sizeof(gcCheckWorkChunk{}))
		if !ok {
			gcCheckmarkOOM()
		}
		gcCheckmark.workChunkOS = chunkBytes
	}
	raw := osAllocPages(chunkBytes)
	if raw == nil {
		gcCheckmarkOOM()
	}
	ch := (*gcCheckWorkChunk)(raw)
	ch.allocNext = gcCheckmark.workAllPtr
	gcCheckmark.workAllPtr = uintptr(raw)
	ch.qNext = 0
	ch.head = 0
	ch.tail = 0
	return ch
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkWorkPush(e gcCheckWorkEntry) {
	var tail *gcCheckWorkChunk
	if gcCheckmark.workTailPtr != 0 {
		tail = (*gcCheckWorkChunk)(unsafe.Pointer(gcCheckmark.workTailPtr))
	}
	if tail == nil || tail.tail >= gcCheckWorkChunkCap {
		nb := gcCheckmarkWorkGetChunk()
		if tail != nil {
			tail.qNext = uintptr(unsafe.Pointer(nb))
		} else {
			gcCheckmark.workHeadPtr = uintptr(unsafe.Pointer(nb))
		}
		gcCheckmark.workTailPtr = uintptr(unsafe.Pointer(nb))
		tail = nb
	}
	tail.entries[tail.tail] = e
	tail.tail++
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkWorkPop() (gcCheckWorkEntry, bool) {
	for gcCheckmark.workHeadPtr != 0 {
		head := (*gcCheckWorkChunk)(unsafe.Pointer(gcCheckmark.workHeadPtr))
		if head.head < head.tail {
			e := head.entries[head.head]
			head.head++
			return e, true
		}
		next := head.qNext
		head.qNext = gcCheckmark.workFreePtr
		gcCheckmark.workFreePtr = uintptr(unsafe.Pointer(head))
		gcCheckmark.workHeadPtr = next
		if next == 0 {
			gcCheckmark.workTailPtr = 0
		}
	}
	return gcCheckWorkEntry{}, false
}

// --- Side Table 3: Demand Stack-Object Visited Bitmap & Queue ---

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkTryVisitStackObj(idx uintptr, rootKind uint8, parentPtr, fieldOffset uintptr, edgeKind uint8) {
	if gcStackObjLen == 0 || idx >= gcStackObjLen {
		return
	}
	if gcCheckmark.soBitsPtr == 0 {
		nWords := (gcStackObjLen + 63) >> 6
		reqBytes, ok := gcMulNoOverflow(nWords, unsafe.Sizeof(uint64(0)))
		if !ok {
			gcCheckmarkOOM()
		}
		gcCheckmark.soBitsPtr, gcCheckmark.soBitsOSB = gcCheckmarkAllocZeroPages(reqBytes)
	}
	w := idx >> 6
	bit := uint64(1) << uint64(idx&63)
	wp := (*uint64)(unsafe.Add(unsafe.Pointer(gcCheckmark.soBitsPtr), w*unsafe.Sizeof(uint64(0))))
	if (*wp & bit) != 0 {
		return
	}
	*wp |= bit
	if gcCheckmark.soWorkLen >= gcCheckmark.soWorkCap {
		newCap := gcCheckmark.soWorkCap << 1
		if newCap == 0 {
			newCap = gcCheckSOWorkCap
		}
		if newCap <= gcCheckmark.soWorkCap {
			gcCheckmarkOOM()
		}
		entSz := unsafe.Sizeof(gcCheckStackObjWork{})
		reqBytes, ok := gcMulNoOverflow(newCap, entSz)
		if !ok {
			gcCheckmarkOOM()
		}
		newPtr, newOSB := gcCheckmarkAllocZeroPages(reqBytes)
		if gcCheckmark.soWorkPtr != 0 && gcCheckmark.soWorkLen > 0 {
			copyBytes, copyOK := gcMulNoOverflow(gcCheckmark.soWorkLen, entSz)
			if !copyOK || copyBytes > newOSB {
				gcCheckmarkOOM()
			}
			memmove(unsafe.Pointer(newPtr), unsafe.Pointer(gcCheckmark.soWorkPtr), copyBytes)
		}
		if gcCheckmark.soWorkPtr != 0 && gcCheckmark.soWorkOSB > 0 {
			osFreePages(unsafe.Pointer(gcCheckmark.soWorkPtr), gcCheckmark.soWorkOSB)
		}
		gcCheckmark.soWorkPtr = newPtr
		gcCheckmark.soWorkCap = newCap
		gcCheckmark.soWorkOSB = newOSB
	}
	*gcCheckmarkSOWorkAt(gcCheckmark.soWorkPtr, gcCheckmark.soWorkLen) = gcCheckStackObjWork{
		idx:         uint32(idx),
		rootKind:    rootKind,
		edgeKind:    edgeKind,
		parentPtr:   parentPtr,
		fieldOffset: fieldOffset,
	}
	gcCheckmark.soWorkLen++
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkFreeTables() {
	if gcCheckmark.spanTabPtr != 0 && gcCheckmark.spanTabOSB > 0 {
		osFreePages(unsafe.Pointer(gcCheckmark.spanTabPtr), gcCheckmark.spanTabOSB)
	}
	gcCheckmark.spanTabPtr, gcCheckmark.spanTabCap, gcCheckmark.spanTabLen, gcCheckmark.spanTabOSB = 0, 0, 0, 0

	if gcCheckmark.bitsPoolPtr != 0 && gcCheckmark.bitsPoolOSB > 0 {
		osFreePages(unsafe.Pointer(gcCheckmark.bitsPoolPtr), gcCheckmark.bitsPoolOSB)
	}
	gcCheckmark.bitsPoolPtr, gcCheckmark.bitsPoolCap, gcCheckmark.bitsPoolLen, gcCheckmark.bitsPoolOSB = 0, 0, 0, 0

	chunkOS := gcCheckmark.workChunkOS
	for cur := gcCheckmark.workAllPtr; cur != 0; {
		ch := (*gcCheckWorkChunk)(unsafe.Pointer(cur))
		next := ch.allocNext
		if chunkOS > 0 {
			osFreePages(unsafe.Pointer(cur), chunkOS)
		}
		cur = next
	}
	gcCheckmark.workAllPtr, gcCheckmark.workFreePtr, gcCheckmark.workHeadPtr, gcCheckmark.workTailPtr = 0, 0, 0, 0

	if gcCheckmark.soBitsPtr != 0 && gcCheckmark.soBitsOSB > 0 {
		osFreePages(unsafe.Pointer(gcCheckmark.soBitsPtr), gcCheckmark.soBitsOSB)
	}
	gcCheckmark.soBitsPtr, gcCheckmark.soBitsOSB = 0, 0

	if gcCheckmark.soWorkPtr != 0 && gcCheckmark.soWorkOSB > 0 {
		osFreePages(unsafe.Pointer(gcCheckmark.soWorkPtr), gcCheckmark.soWorkOSB)
	}
	gcCheckmark.soWorkPtr, gcCheckmark.soWorkLen, gcCheckmark.soWorkCap, gcCheckmark.soWorkOSB = 0, 0, 0, 0
}

// --- STW Checkmark Entrypoint & Test Hooks ---

// gcCheckmarkVerifySTW performs a full read-only reachability pass from all
// runtime roots inside STW right after gcDrainMarkStack and before sweep hooks,
// asserting that every reachable heap object already carries a formal mark bit.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkVerifySTW() {
	if gcCheckmark.active != 0 {
		return
	}

	// Optional one-shot test fault injection (compiled strictly under llgo_gc_checkmark).
	var restoreSp *gcSpan
	var restoreSlot uint16
	var restoreFormalBit bool
	if target := gcCheckmark.faultClearTarget; target != 0 {
		gcCheckmark.faultClearTarget = 0
		if sp, slot, _, ok := gcFindObject(unsafe.Pointer(target)); ok {
			w := slot >> 6
			bit := uint64(1) << uint64(slot&63)
			if (sp.markBits[w] & bit) != 0 {
				sp.markBits[w] &^= bit
				gcCheckmark.faultStatus |= 1
				restoreSp = sp
				restoreSlot = slot
				restoreFormalBit = true
			}
		}
	}
	if target := gcCheckmark.faultOvermarkTarget; target != 0 {
		gcCheckmark.faultOvermarkTarget = 0
		if sp, slot, _, ok := gcFindObject(unsafe.Pointer(target)); ok {
			w := slot >> 6
			bit := uint64(1) << uint64(slot&63)
			if (sp.markBits[w] & bit) == 0 {
				sp.markBits[w] |= bit
				gcCheckmark.faultStatus |= 2
			}
		}
	}

	rtAtomicStoreRelaxed32(&gcCheckmark.active, 1)
	gcCheckmark.curRootKind = gcCheckRootUnknown
	gcCheckmark.curRootParent = 0

	gcCheckmarkEnumerateRoots()
	for {
		for {
			e, ok := gcCheckmarkWorkPop()
			if !ok {
				break
			}
			gcCheckmarkScanObject(e)
		}
		if !gcCheckmarkDrainStackObjs() {
			break
		}
	}

	rtAtomicStoreRelaxed32(&gcCheckmark.active, 0)
	gcCheckmark.curRootKind = gcCheckRootUnknown
	gcCheckmark.curRootParent = 0
	gcCheckmarkFreeTables()

	if restoreFormalBit && rtAtomicLoadRelaxed32(&gcCheckmark.captureOnly) != 0 && restoreSp != nil {
		restoreSp.markBits[restoreSlot>>6] |= uint64(1) << uint64(restoreSlot&63)
	}
	rtAtomicXadd64(&gcCheckmark.cycles, 1)
}

// --- Telemetry & llgo_gc_checkmark-only Test Hooks ---

//go:nosplit
func rtGCCheckmarkEnabled() bool { return true }

//go:nosplit
func rtGCCheckmarkCycles() uint64 { return gcCheckmarkCycles() }

//go:nosplit
func rtGCCheckmarkReadStats(cycles, objectsVisited, typedEdges, conservativeEdges, violations *uint64) {
	if cycles != nil {
		*cycles = rtAtomicLoad64(&gcCheckmark.cycles)
	}
	if objectsVisited != nil {
		*objectsVisited = rtAtomicLoad64(&gcCheckmark.objectsVisited)
	}
	if typedEdges != nil {
		*typedEdges = rtAtomicLoad64(&gcCheckmark.typedEdges)
	}
	if conservativeEdges != nil {
		*conservativeEdges = rtAtomicLoad64(&gcCheckmark.conservativeEdges)
	}
	if violations != nil {
		*violations = rtAtomicLoad64(&gcCheckmark.violations)
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtGCCheckmarkTestReset() {
	rtAtomicStore64(&gcCheckmark.violations, 0)
	rtAtomicStoreRelaxed32(&gcCheckmark.captureOnly, 0)
	gcCheckmark.faultClearTarget = 0
	gcCheckmark.faultOvermarkTarget = 0
	gcCheckmark.faultStatus = 0
	gcCheckmark.lastObjPtr = 0
	gcCheckmark.lastRawPtr = 0
	gcCheckmark.lastParentPtr = 0
	gcCheckmark.lastFieldOffset = 0
	gcCheckmark.lastRootKind = 0
	gcCheckmark.lastEdgeKind = 0
}

//go:nosplit
//go:nowritebarrierrec
func rtGCCheckmarkTestArmClearMark(target uintptr, captureOnly bool) {
	if captureOnly {
		rtAtomicStoreRelaxed32(&gcCheckmark.captureOnly, 1)
	} else {
		rtAtomicStoreRelaxed32(&gcCheckmark.captureOnly, 0)
	}
	gcCheckmark.faultStatus &^= 1
	gcCheckmark.faultClearTarget = target
}

//go:nosplit
//go:nowritebarrierrec
func rtGCCheckmarkTestArmOvermark(target uintptr) {
	gcCheckmark.faultStatus &^= 2
	gcCheckmark.faultOvermarkTarget = target
}

//go:nosplit
//go:nowritebarrierrec
func rtGCCheckmarkTestReadViolation(out *[8]uint64) {
	if out == nil {
		return
	}
	out[0] = rtAtomicLoad64(&gcCheckmark.violations)
	out[1] = uint64(gcCheckmark.lastObjPtr)
	out[2] = uint64(gcCheckmark.lastRawPtr)
	out[3] = uint64(gcCheckmark.lastParentPtr)
	out[4] = uint64(gcCheckmark.lastFieldOffset)
	out[5] = uint64(gcCheckmark.lastRootKind)
	out[6] = uint64(gcCheckmark.lastEdgeKind)
	out[7] = uint64(gcCheckmark.faultStatus)
}
