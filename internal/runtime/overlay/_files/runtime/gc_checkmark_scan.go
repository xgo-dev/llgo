//go:build llgo && llgo_gc_checkmark && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Read-only root enumeration, shadow-stack / coroutine-frame traversal, and
// exact/conservative heap object scanning for the debug GC checkmark verifier.

// gcCheckmarkVisitPtr validates a single candidate edge against formal markBits
// (strictly read-only) and enqueues unseen scannable targets with provenance.
//
//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkVisitPtr(ptr unsafe.Pointer, rootKind uint8, parentPtr, fieldOffset uintptr, edgeKind uint8, markOnly bool) {
	if ptr == nil {
		return
	}
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	a64 := uint64(uintptr(ptr))
	inHeap := rangeLen != 0 && a64-minAddr < rangeLen
	inStackObj := soLen != 0 && uintptr(ptr)-soMin < soLen
	if !inHeap && !inStackObj {
		return
	}
	if inHeap {
		sp, slot, objBase, ok := gcFindObject(ptr)
		if ok {
			if edgeKind == gcCheckEdgeTyped {
				rtAtomicXadd64(&gcCheckmark.typedEdges, 1)
			} else {
				rtAtomicXadd64(&gcCheckmark.conservativeEdges, 1)
			}
			w := slot >> 6
			bit := uint64(1) << uint64(slot&63)
			if (sp.markBits[w] & bit) == 0 {
				gcCheckmarkReportViolation(uintptr(objBase), uintptr(ptr), rootKind, parentPtr, fieldOffset, edgeKind, sp, slot)
			}
			if !gcCheckmarkTryVisitSpanSlot(sp, slot) {
				return
			}
			rtAtomicXadd64(&gcCheckmark.objectsVisited, 1)
			if !markOnly && sp.noscan == 0 {
				gcCheckmarkWorkPush(gcCheckWorkEntry{
					spAddr:      uintptr(unsafe.Pointer(sp)),
					objPtr:      uintptr(objBase),
					parentPtr:   parentPtr,
					fieldOffset: fieldOffset,
					slot:        uint32(slot),
					rootKind:    rootKind,
					edgeKind:    edgeKind,
				})
			}
			return
		}
	}
	if inStackObj {
		if idx, found := gcFindStackObject(ptr); found {
			gcCheckmarkTryVisitStackObj(idx, rootKind, parentPtr, fieldOffset, edgeKind)
		}
	}
}

// --- Intercept Hooks Dispatched From gc_mark.go During Checkmark Pass ---

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookShade(ptr unsafe.Pointer) {
	gcCheckmarkVisitPtr(ptr, gcCheckmark.curRootKind, gcCheckmark.curRootParent, 0, gcCheckEdgeTyped, false)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookMarkOnly(ptr unsafe.Pointer) {
	gcCheckmarkVisitPtr(ptr, gcCheckmark.curRootKind, gcCheckmark.curRootParent, 0, gcCheckEdgeTyped, true)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookRangeWords(base unsafe.Pointer, size uintptr) {
	gcCheckmarkScanRange(base, size, uintptr(base), 0, gcCheckmark.curRootKind, gcCheckEdgeConservative)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookMaskWords(base unsafe.Pointer, ptrData uintptr, ptrMask *byte, maskBytes uintptr) {
	gcCheckmarkScanMask(base, ptrData, ptrMask, maskBytes, uintptr(base), 0, gcCheckmark.curRootKind)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookShadowStack(top *shadowFrame) {
	hdrSz := unsafe.Sizeof(shadowFrame{})
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	if rangeLen == 0 && soLen == 0 {
		return
	}
	for f := top; f != nil; f = f.prev {
		frameAddr := uintptr(unsafe.Pointer(f))
		slotsBase := unsafe.Add(unsafe.Pointer(f), hdrSz)
		n := uintptr(f.nslots)
		for i := uintptr(0); i < n; i++ {
			p := *(*unsafe.Pointer)(unsafe.Add(slotsBase, i*ptrSz))
			if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
				gcCheckmarkVisitPtr(p, gcCheckRootShadowStack, frameAddr, hdrSz+i*ptrSz, gcCheckEdgeTyped, false)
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
					gcCheckmarkScanMask(base, rt.ptrBytes, rt.gcData, 0, uintptr(base), 0, gcCheckRootShadowStack)
				} else {
					gcCheckmarkScanRange(base, rt.ptrBytes, uintptr(base), 0, gcCheckRootShadowStack, gcCheckEdgeConservative)
				}
			}
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkHookCoroFrameChain(root unsafe.Pointer) {
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	hdrSz := unsafe.Sizeof(coroFrameHeader{})
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	cur := root
	for steps := 0; cur != nil && steps < 65536; steps++ {
		hdr := (*coroFrameHeader)(cur)
		chdr := cframeLookupHeaderSTW(cur)
		curAddr := uintptr(cur)
		var nextChild unsafe.Pointer
		if chdr != nil && (chdr.meta&cframeMetaHasDesc) != 0 {
			if (hdr.flags & cframeFlagCFrame) == 0 {
				gcCheckmarkVisitPtr(cur, gcCheckRootCoroFrame, curAddr, 0, gcCheckEdgeTyped, true)
			}
			meta := chdr.meta
			if (meta & cframeMetaIsExt) == 0 {
				nextChild = hdr.child
				if rangeLen != 0 || soLen != 0 {
					for bits := uint64(meta >> cframeMetaDescShift); bits != 0; {
						bit := uintptr(gcTrailingZeros64(bits))
						bits &^= uint64(1) << bit
						off := (coroFrameHdrWords + bit) * ptrSz
						p := *(*unsafe.Pointer)(unsafe.Add(cur, off))
						if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
							gcCheckmarkVisitPtr(p, gcCheckRootCoroFrame, curAddr, off, gcCheckEdgeTyped, false)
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
							off := w * ptrSz
							p := *(*unsafe.Pointer)(unsafe.Add(cur, off))
							if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
								gcCheckmarkVisitPtr(p, gcCheckRootCoroFrame, curAddr, off, gcCheckEdgeTyped, false)
							}
						}
						w++
					}
				}
			} else {
				nextChild = hdr.child
				if frameSz := gcFrameAllocSize(cur); frameSz > hdrSz {
					gcCheckmarkScanRange(unsafe.Add(cur, hdrSz), frameSz-hdrSz, curAddr, hdrSz, gcCheckRootCoroFrame, gcCheckEdgeConservative)
				}
			}
		} else {
			if (hdr.flags & cframeFlagCFrame) == 0 {
				gcCheckmarkVisitPtr(cur, gcCheckRootCoroFrame, curAddr, 0, gcCheckEdgeConservative, true)
			}
			nextChild = hdr.child
			if frameSz := gcFrameAllocSize(cur); frameSz > hdrSz {
				gcCheckmarkScanRange(unsafe.Add(cur, hdrSz), frameSz-hdrSz, curAddr, hdrSz, gcCheckRootCoroFrame, gcCheckEdgeConservative)
			}
		}
		cur = nextChild
	}
}

// --- Read-Only Root Enumeration (Zero Timer Cleanup, Zero StackObj Rebuild) ---

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkEnumerateRoots() {
	gcCheckmarkSetRoot(gcCheckRootM, 0)
	gcScanMRoots((*mState)(rtAtomicLoadPtr(&rtAllM)))

	gcCheckmarkSetRoot(gcCheckRootSchedG, 0)
	gcScanSchedRoots()

	gcCheckmarkSetRoot(gcCheckRootGlobal, 0)
	gcScanGlobalRoots(gcRootsPtr, gcRootsLen, gcRootTables)

	gcCheckmarkSetRoot(gcCheckRootRuntimeTable, uintptr(unsafe.Pointer(&itabCache[0])))
	for i := 0; i < itabCacheSize; i++ {
		if inter := rtAtomicLoadPtr(&itabCache[i].inter); inter != nil {
			entAddr := uintptr(unsafe.Pointer(&itabCache[i]))
			gcCheckmarkVisitPtr(inter, gcCheckRootRuntimeTable, entAddr, 0, gcCheckEdgeTyped, false)
			if typ := itabCache[i].typ; typ != nil {
				gcCheckmarkVisitPtr(unsafe.Pointer(typ), gcCheckRootRuntimeTable, entAddr, unsafe.Offsetof(itabCache[i].typ), gcCheckEdgeTyped, false)
			}
			if tab := itabCache[i].tab; tab != nil {
				gcCheckmarkVisitPtr(tab, gcCheckRootRuntimeTable, entAddr, unsafe.Offsetof(itabCache[i].tab), gcCheckEdgeTyped, false)
			}
		}
	}

	gcCheckmarkSetRoot(gcCheckRootRuntimeTable, 0)
	gcScanRuntimeAuxRoots(rtAtomicLoadPtr(&itabOverflowHead), &rtAllP, rtPollAll, rtPollFree, rtSudogPool, &rtSemaTable, &rtNotifyTable, gcPoolCleanup)
	ehScanRoots()

	gcCheckmarkSetRoot(gcCheckRootFinalizer, 0)
	gcScanFinRoots()

	gcCheckmarkSetRoot(gcCheckRootPinner, 0)
	gcScanPinnedRoots()

	gcCheckmarkSetRoot(gcCheckRootExtThread, 0)
	gcScanExtThreadRoots()
}

// --- Exact & Conservative Word/Object Scanners ---

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkScanRange(base unsafe.Pointer, size, parentPtr, baseOff uintptr, rootKind, edgeKind uint8) {
	if base == nil || size < gcPtrSize {
		return
	}
	rem := uintptr(base) & (gcPtrSize - 1)
	var off uintptr
	if rem != 0 {
		off = gcPtrSize - rem
	}
	minAddr, rangeLen, soMin, soLen := gcSTWRangeBounds()
	if rangeLen == 0 && soLen == 0 {
		return
	}
	for off <= size && size-off >= gcPtrSize {
		p := *(*unsafe.Pointer)(unsafe.Add(base, off))
		if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
			gcCheckmarkVisitPtr(p, rootKind, parentPtr, baseOff+off, edgeKind, false)
		}
		off += gcPtrSize
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkScanMask(base unsafe.Pointer, ptrData uintptr, ptrMask *byte, maskBytes, parentPtr, baseOff uintptr, rootKind uint8) {
	if base == nil || ptrData < gcPtrSize || ptrMask == nil {
		return
	}
	nWords := ptrData >> uint(gcPtrShift)
	if maskBytes > 0 {
		maxWords := maskBytes << 3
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
			off := w << uint(gcPtrShift)
			p := *(*unsafe.Pointer)(unsafe.Add(base, off))
			if p != nil && (uint64(uintptr(p))-minAddr < rangeLen || uintptr(p)-soMin < soLen) {
				gcCheckmarkVisitPtr(p, rootKind, parentPtr, baseOff+off, gcCheckEdgeTyped, false)
			}
		}
		w++
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkScanTypedTiled(base unsafe.Pointer, totalSize uintptr, rt *rtABIType, rootKind uint8) {
	elemSize := rt.size
	if elemSize == 0 || totalSize < gcPtrSize {
		return
	}
	parentPtr := uintptr(base)
	single := totalSize == elemSize
	if !single && (elemSize&(gcPtrSize-1)) != 0 {
		gcCheckmarkScanRange(base, totalSize, parentPtr, 0, rootKind, gcCheckEdgeConservative)
		return
	}
	ptrWords := gcTypePtrWords(rt)
	if !single {
		elemWords := elemSize >> uint(gcPtrShift)
		if ptrWords > elemWords {
			ptrWords = elemWords
		}
	}
	nBytes := (ptrWords + 7) >> 3
	gcData := unsafe.Pointer(rt.gcData)
	maxOff := totalSize - gcPtrSize
	var elemOff uintptr
	for elemOff <= totalSize && elemSize <= totalSize-elemOff {
		for bi := uintptr(0); bi < nBytes; bi++ {
			baseWord := bi << 3
			byteOff := elemOff + (baseWord << uint(gcPtrShift))
			if byteOff > maxOff {
				break
			}
			bm := *(*byte)(unsafe.Add(gcData, bi))
			if bm == 0 {
				continue
			}
			if remBits := ptrWords - baseWord; remBits < 8 {
				bm &= (byte(1) << uint(remBits)) - 1
			}
			for bm != 0 {
				bit := uintptr(gcTrailingZeros64(uint64(bm)))
				bm &^= byte(1) << uint(bit)
				off := elemOff + ((baseWord + bit) << uint(gcPtrShift))
				if off > maxOff {
					break
				}
				if p := *(*unsafe.Pointer)(unsafe.Add(base, off)); p != nil {
					gcCheckmarkVisitPtr(p, rootKind, parentPtr, off, gcCheckEdgeTyped, false)
				}
			}
		}
		if single {
			return
		}
		elemOff += elemSize
	}
	if elemOff < totalSize {
		gcCheckmarkScanRange(unsafe.Add(base, elemOff), totalSize-elemOff, parentPtr, elemOff, rootKind, gcCheckEdgeConservative)
	}
}

// gcCheckmarkScanObject mirrors gcScanSpanObject (gc_heapbits.go) exactly while
// tagging every outgoing pointer word with parent address, byte offset, and
// typed vs conservative edge provenance.
//
//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkScanObject(e gcCheckWorkEntry) {
	sp := (*gcSpan)(unsafe.Pointer(e.spAddr))
	if sp == nil || sp.noscan != 0 {
		return
	}
	if sp.kind == gcSpanSmall {
		elemSize := sp.elemSize
		base := unsafe.Add(sp.base, uintptr(e.slot)*elemSize)
		parentPtr := uintptr(base)
		if sp.heapBits == nil {
			gcCheckmarkScanRange(base, elemSize, parentPtr, 0, e.rootKind, gcCheckEdgeConservative)
			return
		}
		startWord := (uintptr(e.slot) * elemSize) >> uint(gcPtrShift)
		slotWords := elemSize >> uint(gcPtrShift)
		wIdx := startWord >> 6
		bitOff := uint(startWord & 63)
		rem := slotWords
		objWord := uintptr(0)
		for rem > 0 {
			take := uintptr(64 - bitOff)
			if take > rem {
				take = rem
			}
			bits := rtAtomicLoadRelaxed64(gcHeapBitsWord(sp.heapBits, wIdx)) >> bitOff
			if take < 64 {
				bits &= (uint64(1) << uint(take)) - 1
			}
			for bits != 0 {
				b := uintptr(gcTrailingZeros64(bits))
				bits &^= uint64(1) << uint(b)
				off := (objWord + b) << uint(gcPtrShift)
				if p := *(*unsafe.Pointer)(unsafe.Add(base, off)); p != nil {
					gcCheckmarkVisitPtr(p, e.rootKind, parentPtr, off, gcCheckEdgeTyped, false)
				}
			}
			objWord += take
			rem -= take
			wIdx++
			bitOff = 0
		}
		return
	}

	scanSize := sp.elemSize
	if sp.reqSize > 0 && sp.reqSize < scanSize {
		scanSize = sp.reqSize
	}
	if sp.elemType != nil {
		rt := (*rtABIType)(sp.elemType)
		if rt.ptrBytes == 0 {
			return
		}
		if rtTypeHasFlatGCData(rt) && rt.size > 0 && scanSize >= rt.size {
			gcCheckmarkScanTypedTiled(sp.base, scanSize, rt, e.rootKind)
			return
		}
	}
	gcCheckmarkScanRange(sp.base, scanSize, uintptr(sp.base), 0, e.rootKind, gcCheckEdgeConservative)
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkDrainStackObjs() bool {
	if gcCheckmark.soWorkLen == 0 {
		return false
	}
	for gcCheckmark.soWorkLen > 0 {
		gcCheckmark.soWorkLen--
		item := *gcCheckmarkSOWorkAt(gcCheckmark.soWorkPtr, gcCheckmark.soWorkLen)
		e := gcStackObjEntryAt(uintptr(item.idx))
		rt := e.rt
		if rt == nil || rt.ptrBytes == 0 {
			continue
		}
		if rt.gcData != nil {
			gcCheckmarkScanMask(unsafe.Pointer(e.base), rt.ptrBytes, rt.gcData, 0, e.base, 0, gcCheckRootStackObj)
		} else {
			gcCheckmarkScanRange(unsafe.Pointer(e.base), rt.ptrBytes, e.base, 0, gcCheckRootStackObj, gcCheckEdgeConservative)
		}
	}
	return true
}

// --- Zero-Alloc Structured Violation Diagnostics ---

type gcCheckOutBuf struct {
	buf [512]byte
	n   int
}

//go:nosplit
//go:nowritebarrierrec
func (b *gcCheckOutBuf) flush() {
	if b.n > 0 {
		osWriteFD(2, unsafe.Pointer(&b.buf[0]), int32(b.n))
		b.n = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
func (b *gcCheckOutBuf) putByte(c byte) {
	if b.n >= len(b.buf) {
		b.flush()
	}
	b.buf[b.n] = c
	b.n++
}

//go:nosplit
//go:nowritebarrierrec
func (b *gcCheckOutBuf) str(s string) {
	for i := 0; i < len(s); i++ {
		b.putByte(s[i])
	}
}

//go:nosplit
//go:nowritebarrierrec
func (b *gcCheckOutBuf) u64(v uint64) {
	var tmp [24]byte
	if v == 0 {
		b.putByte('0')
		return
	}
	i := len(tmp)
	for v > 0 {
		q := v / 10
		i--
		tmp[i] = byte('0' + (v - q*10))
		v = q
	}
	for ; i < len(tmp); i++ {
		b.putByte(tmp[i])
	}
}

//go:nosplit
//go:nowritebarrierrec
func (b *gcCheckOutBuf) hex(v uint64) {
	const digits = "0123456789abcdef"
	b.str("0x")
	started := false
	for shift := uint(60); ; shift -= 4 {
		d := byte((v >> shift) & 0xf)
		if d != 0 || started || shift == 0 {
			b.putByte(digits[d])
			started = true
		}
		if shift == 0 {
			break
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkRootName(kind uint8) string {
	switch kind {
	case gcCheckRootM:
		return "m_root"
	case gcCheckRootShadowStack:
		return "shadow_stack"
	case gcCheckRootCoroFrame:
		return "coro_frame"
	case gcCheckRootSchedG:
		return "sched_g"
	case gcCheckRootGlobal:
		return "global"
	case gcCheckRootRuntimeTable:
		return "runtime_table"
	case gcCheckRootFinalizer:
		return "finalizer"
	case gcCheckRootPinner:
		return "pinner"
	case gcCheckRootExtThread:
		return "ext_thread"
	case gcCheckRootStackObj:
		return "stack_obj"
	default:
		return "unknown"
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkEdgeName(kind uint8) string {
	switch kind {
	case gcCheckEdgeTyped:
		return "typed"
	case gcCheckEdgeConservative:
		return "conservative"
	default:
		return "unknown"
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcCheckmarkReportViolation(objPtr, rawPtr uintptr, rootKind uint8, parentPtr, fieldOffset uintptr, edgeKind uint8, sp *gcSpan, slot uint16) {
	prevViolations := rtAtomicXadd64(&gcCheckmark.violations, 1) - 1
	if prevViolations == 0 {
		gcCheckmark.lastObjPtr = objPtr
		gcCheckmark.lastRawPtr = rawPtr
		gcCheckmark.lastParentPtr = parentPtr
		gcCheckmark.lastFieldOffset = fieldOffset
		gcCheckmark.lastRootKind = rootKind
		gcCheckmark.lastEdgeKind = edgeKind
	}

	var out gcCheckOutBuf
	out.str("\n=== LLGO GC CHECKMARK VIOLATION ===\n")
	out.str("rootKind=")
	out.str(gcCheckmarkRootName(rootKind))
	out.str("(")
	out.u64(uint64(rootKind))
	out.str(") edge=")
	out.str(gcCheckmarkEdgeName(edgeKind))
	out.str("(")
	out.u64(uint64(edgeKind))
	out.str(")\nparent=")
	out.hex(uint64(parentPtr))
	out.str(" offset=")
	out.u64(uint64(fieldOffset))
	out.str(" (")
	out.hex(uint64(fieldOffset))
	out.str(") obj=")
	out.hex(uint64(objPtr))
	if rawPtr != objPtr {
		out.str(" raw=")
		out.hex(uint64(rawPtr))
	}
	out.str("\nspan base=")
	out.hex(uint64(sp.start))
	out.str(" kind=")
	out.u64(uint64(sp.kind))
	out.str(" elemSize=")
	out.u64(uint64(sp.elemSize))
	out.str(" slot=")
	out.u64(uint64(slot))
	out.str(" noscan=")
	out.u64(uint64(sp.noscan))
	out.str("\ncycles gc=")
	out.u64(rtAtomicLoad64(&gcNumCycles))
	out.str(" conc=")
	out.u64(rtAtomicLoad64(&gcConcCycles))
	out.str(" checkmark=")
	out.u64(rtAtomicLoad64(&gcCheckmark.cycles))
	out.str("\n=== END LLGO GC CHECKMARK VIOLATION ===\n")
	out.flush()

	if rtAtomicLoadRelaxed32(&gcCheckmark.captureOnly) != 0 {
		return
	}
	gcCheckmark.active = 0
	gcCheckmarkFreeTables()
	osExit(2)
}
