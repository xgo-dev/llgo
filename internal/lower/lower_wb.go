package lower

import (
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
		if _, err := tl.lowerMemType(t.ID()); err != nil {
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
			if tl.isWrappedGoPtrField(ft) {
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
		!(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit())
	if isLargeAggregate(valT) {
		sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
		if needWB {
			wbPre := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, sz)
			fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
		}
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
		if needWB {
			wbPost := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, sz)
			fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
		}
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
	sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
	wbPre := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, sz)
	fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
	wbPost := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", dstPtr, sz)
	fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
}
