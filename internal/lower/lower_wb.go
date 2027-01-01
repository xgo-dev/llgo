package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// singlePtrLeaf returns the byte offset and OpSelectN extraction path when valT
// contains exactly one Go GC pointer leaf (string, slice, interface data word,
// or a small struct/1-element array with one pointer-bearing leaf).
func (tl *typeLowerer) singlePtrLeaf(t goir.Type) (int64, []int, bool) {
	if !t.Valid() || !t.HasPointers() {
		return 0, nil, false
	}
	switch t.Kind() {
	case goir.TypePointer, goir.TypeUnsafePtr, goir.TypeMap, goir.TypeChan:
		return 0, nil, true
	case goir.TypeFunc:
		if t.IsNativeFunc() {
			return 0, nil, false
		}
		return 0, nil, true
	case goir.TypeString, goir.TypeSlice:
		return 0, []int{0}, true
	case goir.TypeInterface:
		return tl.wordSize, []int{tl.ifaceDataFieldIdx}, true
	case goir.TypeStruct:
		memTID, err := tl.lowerMemType(t.ID())
		if err != nil {
			return 0, nil, false
		}
		physIdx := tl.tm.StructPhysFieldIndices(t.ID())
		found := false
		var outOff int64
		var outPath []int
		for i := range t.NumFields() {
			ft := t.FieldType(i)
			if !ft.HasPointers() {
				continue
			}
			if found {
				return 0, nil, false
			}
			fPhys := i
			if i < len(physIdx) {
				fPhys = physIdx[i]
			}
			fOff := t.Field(i).Offset
			if tl.fieldIsWrappedGoPtr(memTID, fPhys) {
				outOff = fOff
				outPath = []int{fPhys, 0}
				found = true
				continue
			}
			subOff, subPath, ok := tl.singlePtrLeaf(ft)
			if !ok {
				return 0, nil, false
			}
			outOff = fOff + subOff
			outPath = make([]int, 1+len(subPath))
			outPath[0] = fPhys
			copy(outPath[1:], subPath)
			found = true
		}
		return outOff, outPath, found
	case goir.TypeArray:
		if t.ArrayLen() != 1 {
			return 0, nil, false
		}
		elem := t.Elem()
		if !elem.HasPointers() {
			return 0, nil, false
		}
		if tl.isWrappedGoPtrField(elem) {
			return 0, []int{0, 0}, true
		}
		subOff, subPath, ok := tl.singlePtrLeaf(elem)
		if !ok {
			return 0, nil, false
		}
		outPath := make([]int, 1+len(subPath))
		outPath[0] = 0
		copy(outPath[1:], subPath)
		return subOff, outPath, true
	default:
		return 0, nil, false
	}
}

func (fl *funcLowerer) extractPtrLeaf(srcVal ssa.ValueID, path []int) (ssa.ValueID, bool) {
	cur := srcVal
	for _, idx := range path {
		aggT := fl.lirFn.Value(cur).Type()
		var elemTID lir.TypeID
		switch aggT.Kind() {
		case lir.PhysStruct:
			if idx < 0 || idx >= aggT.NumFields() {
				return ssa.NoValue, false
			}
			elemTID = aggT.FieldID(idx)
		case lir.PhysArray:
			if idx < 0 || int64(idx) >= aggT.ArrayLen() {
				return ssa.NoValue, false
			}
			elemTID = aggT.Elem().ID()
		default:
			return ssa.NoValue, false
		}
		cur = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemTID, int64(idx), "", cur)
	}
	if fl.lirFn.Value(cur).TypeID != fl.tl.ptrT {
		return ssa.NoValue, false
	}
	return cur, true
}

// emitSelectField extracts physical field physFieldIdx from src as wantTID.
// When wantTID is a bare PhysPtr and src stores that field as a wrapped
// GoPtrMemT ({ptr, i32} on Wasm32), it delegates to extractPtrLeaf so the
// intermediate GoPtrMemT type is computed up front and unwrapped via OpSelectN
// index 0 without mutating any arena value in place.
func (fl *funcLowerer) emitSelectField(src ssa.ValueID, physFieldIdx int64, wantTID lir.TypeID) ssa.ValueID {
	if wantTID == fl.tl.ptrT && fl.tl.fieldIsWrappedGoPtr(fl.lirFn.Value(src).TypeID, int(physFieldIdx)) {
		if unwrapped, ok := fl.extractPtrLeaf(src, []int{int(physFieldIdx), 0}); ok {
			return unwrapped
		}
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, wantTID, physFieldIdx, "", src)
}

// emitHeapStoreWithBarrier stores srcVal of Go type valT into dstPtr with a
// hybrid Yuasa+Dijkstra write barrier whenever dstPtr may reside on the Go GC
// heap and valT contains pointers:
//   - Known non-heap destinations (local OpStackAlloc slots, runtime TLS,
//     unmanaged coroutine frames, and $resume stack retOut) skip write barriers.
//   - Single Go pointer or single-pointer-leaf aggregate (string, slice,
//     interface, or 1-pointer small struct): one runtime.gcWriteBarrier(leafDst,
//     leafPtr) before OpStore shades both old and new pointers.
//   - Multi-pointer or large pointer-bearing aggregate: runtime.gcWriteBarrierRange
//     before the write (Yuasa) AND after the write (Dijkstra).
func (fl *funcLowerer) emitHeapStoreWithBarrier(dstPtr, srcVal ssa.ValueID, valT goir.Type, align int64) {
	needWB := fl.pl.opts.GCCaps.NeedsWriteBarrier && valT.HasPointers() &&
		!fl.noWBSet[dstPtr] && !fl.stackAllocSet[dstPtr] &&
		!fl.suppressWriteBarrier()
	if isLargeAggregate(valT) {
		if !needWB {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
			return
		}
		fl.emitGuardedRangeWBStore(dstPtr, valT.Size(), func(blk ssa.BlockID, sz ssa.ValueID) {
			_ = fl.lirFn.AddValue(blk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
		})
		return
	}
	if !needWB {
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
		return
	}
	if isSingleGoPtrKind(valT) {
		wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrier", dstPtr, srcVal)
		fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
		return
	}
	if byteOff, path, ok := fl.tl.singlePtrLeaf(valT); ok {
		if leafVal, ok := fl.extractPtrLeaf(srcVal, path); ok {
			leafDst := dstPtr
			if byteOff > 0 {
				leafDst = fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, byteOff, "", dstPtr)
			}
			wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrier", leafDst, leafVal)
			fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
			return
		}
	}
	fl.emitGuardedRangeWBStore(dstPtr, valT.Size(), func(blk ssa.BlockID, _ ssa.ValueID) {
		_ = fl.lirFn.AddValue(blk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
	})
}

func isStartupFuncSym(pkgPath, sym string) bool {
	if pkgPath == "" || sym == "" {
		return false
	}
	return sym == pkgPath+".init" ||
		strings.HasPrefix(sym, pkgPath+".init#") ||
		strings.HasPrefix(sym, pkgPath+".init$p") ||
		strings.HasPrefix(sym, pkgPath+".$mapinit.")
}

func (fl *funcLowerer) isCurGoBlockInLoop() bool {
	if !fl.goLoopBlocksReady {
		fl.goLoopBlocksReady = true
		n := fl.goFn.NumBlocks()
		if n > 1 {
			for _, lp := range fl.goFn.DomTree().Loops(fl.goFn) {
				if fl.goLoopBlocks == nil {
					fl.goLoopBlocks = make([]bool, n)
				}
				for _, b := range lp.Blocks {
					if int(b) < n {
						fl.goLoopBlocks[b] = true
					}
				}
			}
		}
	}
	bi := int(fl.curGoBlk)
	return bi >= 0 && bi < len(fl.goLoopBlocks) && fl.goLoopBlocks[bi]
}

func (fl *funcLowerer) skipInlineRangeWBGuard() bool {
	if fl.pl.opts.MinSize {
		return true
	}
	if fl.lirFn.Spec.Attr&(lir.AttrCold|lir.AttrMinSize|lir.AttrOptSize) != 0 || fl.inColdBlock {
		return true
	}
	if fl.pl.opts.OptimizeSize && !fl.isCurGoBlockInLoop() {
		return true
	}
	sym := fl.lirFn.Spec.Sym
	return strings.HasSuffix(sym, ".init") || strings.Contains(sym, ".init#") ||
		strings.Contains(sym, ".init$p") || fl.isResumeUnwindFn
}

// emitGuardedRangeWBStore wraps pre-Yuasa + store/memmove + post-Dijkstra
// range write barriers under a single runtime.gcPhase == 1 guard. Because STW
// synchronizes all Ms before toggling runtime.gcPhase and the plain store or
// memmove contains no GC safepoint, one check suffices to skip both barriers
// on the hot path.
func (fl *funcLowerer) emitGuardedRangeWBStore(dstPtr ssa.ValueID, size int64, emitWrite func(blk ssa.BlockID, sz ssa.ValueID)) {
	if fl.skipInlineRangeWBGuard() {
		sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, size, "")
		wbPre := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, sz)
		fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
		emitWrite(fl.curBlk, sz)
		wbPost := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, sz)
		fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
		return
	}

	gcStateAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcPhase")
	gcState := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i32T, 4, "", gcStateAddr)
	cMark := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, 1, "")
	markOn := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", gcState, cMark)
	fl.lirFn.Value(markOn).AddFlags(lir.FlagUnlikely)

	bSlow := fl.lirFn.AddBlock()
	bFast := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{markOn}, []ssa.BlockID{bSlow, bFast})

	szFast := fl.lirFn.AddValue(bFast, lir.OpConstInt, fl.tl.wordT, size, "")
	emitWrite(bFast, szFast)
	fl.lirFn.SetBlock(bFast, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	szSlow := fl.lirFn.AddValue(bSlow, lir.OpConstInt, fl.tl.wordT, size, "")
	wbPre := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, szSlow)
	fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind | lir.FlagCold)
	emitWrite(bSlow, szSlow)
	wbPost := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, szSlow)
	fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind | lir.FlagCold)
	fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	fl.curBlk = bDone
}

func sameGoIRAddr(a, b goir.Value, depth int) bool {
	if !a.Valid() || !b.Valid() || depth > 4 {
		return false
	}
	if a.ID() == b.ID() {
		return true
	}
	if a.Op() != b.Op() {
		return false
	}
	switch a.Op() {
	case goir.OpGlobalAddr:
		return a.SymName() != "" && a.SymName() == b.SymName()
	case goir.OpFieldAddr:
		return a.AuxInt() == b.AuxInt() && a.NumArgs() == 1 && b.NumArgs() == 1 &&
			sameGoIRAddr(a.Arg(0), b.Arg(0), depth+1)
	case goir.OpIndexAddr:
		return a.NumArgs() == 2 && b.NumArgs() == 2 &&
			a.ArgID(1) == b.ArgID(1) && sameGoIRAddr(a.Arg(0), b.Arg(0), depth+1)
	case goir.OpConvert:
		return a.TypeID() == b.TypeID() && a.NumArgs() == 1 && b.NumArgs() == 1 &&
			sameGoIRAddr(a.Arg(0), b.Arg(0), depth+1)
	default:
		return false
	}
}

func isNonClobberingForReslice(w goir.Value) bool {
	if !w.IsMemory() {
		return true
	}
	switch w.Op() {
	case goir.OpInitMem, goir.OpLoad, goir.OpSelectN, goir.OpSliceSub,
		goir.OpBoundsCheck, goir.OpSliceBoundsCheck, goir.OpNilCheck, goir.OpKeepAlive:
		return true
	default:
		return false
	}
}

// isInPlacePrefixResliceLoad reports whether loadV precedes storeV along a
// straight unique-predecessor path (up to 4 blocks) with zero intervening
// memory-mutating instructions.
func (fl *funcLowerer) isInPlacePrefixResliceLoad(loadV, storeV goir.Value) bool {
	loadBlk := loadV.BlockID()
	curBlk := fl.curGoBlk
	for hops := 0; hops < 4; hops++ {
		gb := fl.goFn.Block(curBlk)
		endPos := gb.NumValues()
		if hops == 0 {
			found := false
			for vi := range gb.NumValues() {
				if gb.ValueID(vi) == storeV.ID() {
					endPos = vi
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		startPos := 0
		if curBlk == loadBlk {
			foundLoad := false
			for vi := endPos - 1; vi >= 0; vi-- {
				if gb.ValueID(vi) == loadV.ID() {
					startPos = vi + 1
					foundLoad = true
					break
				}
			}
			if !foundLoad {
				return false
			}
		}
		for vi := startPos; vi < endPos; vi++ {
			if !isNonClobberingForReslice(gb.Value(vi)) {
				return false
			}
		}
		if curBlk == loadBlk {
			return true
		}
		if gb.NumPreds() != 1 {
			return false
		}
		curBlk = gb.Pred(0)
	}
	return false
}

// tryEmitInPlaceResliceStore detects in-place prefix reslicing of a slice or
// string slot (`s = s[:n]` or `s = s[:n:m]` where low == 0 and dstAddr matches
// the immediately preceding OpLoad with no intervening memory writes). Because
// the base pointer word in memory is unchanged, the pointer store and its GC
// write barrier are elided, emitting only the scalar .len (and .cap for 3-index
// slice reslices) store.
func (fl *funcLowerer) tryEmitInPlaceResliceStore(v goir.Value, dstPtr, srcVal ssa.ValueID, valT goir.Type) bool {
	k := valT.Kind()
	if k != goir.TypeSlice && k != goir.TypeString {
		return false
	}
	if fl.freshRangeFlush != nil {
		if _, hasFlush := fl.freshRangeFlush[v.ID()]; hasFlush {
			return false
		}
	}
	srcGo := v.Arg(1)
	if srcGo.Valid() && srcGo.Op() == goir.OpSelectN && srcGo.AuxInt() == 0 && srcGo.NumArgs() == 1 {
		srcGo = srcGo.Arg(0)
	}
	if !srcGo.Valid() || srcGo.Op() != goir.OpSliceSub || srcGo.NumArgs() < 3 {
		return false
	}
	baseGo := srcGo.Arg(0)
	if !baseGo.Valid() || baseGo.Type().Kind() != k {
		return false
	}
	lowGo := srcGo.Arg(1)
	if !lowGo.Valid() || lowGo.Op() != goir.OpConstInt || lowGo.AuxInt() != 0 {
		return false
	}
	loadV := baseGo
	if loadV.Op() == goir.OpSelectN {
		if loadV.AuxInt() != 0 || loadV.NumArgs() != 1 {
			return false
		}
		loadV = loadV.Arg(0)
	}
	if !loadV.Valid() || loadV.Op() != goir.OpLoad || loadV.NumArgs() < 1 {
		return false
	}
	if !sameGoIRAddr(v.Arg(0), loadV.Arg(0), 0) {
		return false
	}
	if !fl.isInPlacePrefixResliceLoad(loadV, v) {
		return false
	}

	if k == goir.TypeSlice {
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", srcVal)
		lenPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "slice.len", dstPtr)
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.wordAlign, "", lenPtr, newLen)
		needCapStore := false
		if srcGo.NumArgs() >= 4 {
			maxGo := srcGo.Arg(3)
			if !(maxGo.Valid() && maxGo.Op() == goir.OpSliceCap && maxGo.NumArgs() == 1 && maxGo.ArgID(0) == baseGo.ID()) {
				needCapStore = true
			}
		}
		if needCapStore {
			newCap := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceCapFieldIdx), "", srcVal)
			capPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, 2*fl.tl.wordSize, "slice.cap", dstPtr)
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.wordAlign, "", capPtr, newCap)
		}
		return true
	}
	newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", srcVal)
	lenPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "str.len", dstPtr)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.wordAlign, "", lenPtr, newLen)
	return true
}
