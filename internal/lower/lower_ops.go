package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerValue(v goir.Value) error {
	op := v.Op()
	switch op {
	case goir.OpInitMem, goir.OpParam:
		return nil

	case goir.OpPhi:
		if v.IsMemory() {
			return nil
		}
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpPhi, physT, 0, "")
		fl.setValDebug(lid, v)
		fl.valMap[v.ID()] = lid
		fl.pendingPhis = append(fl.pendingPhis, pendingPhi{goirPhi: v, lirPhi: lid, toGB: v.BlockID()})
		if isCoroFramePtrType(v.Type()) {
			fl.noWBSet[lid] = true
		} else if v.Type().HasPointers() && !isLargeAggregate(v.Type()) {
			fl.registerGCRoot(lid, v.TypeID())
		}
		return nil

	case goir.OpConstInt:
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, v.AuxInt(), "")
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpConstFloat:
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpConstFloat, physT, v.AuxInt(), "")
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpConstString:
		s := v.SymName()
		var ptrVal ssa.ValueID
		if len(s) == 0 {
			ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		} else {
			sym := fl.pl.internStringLit(s)
			ptrVal = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
		}
		lenVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, int64(len(s)), "")
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, ptrVal)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, int64(fl.tl.strLenFieldIdx), "", s1, lenVal)
		fl.valMap[v.ID()] = s2
		return nil

	case goir.OpConstNil:
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		var lid ssa.ValueID
		if fl.tl.cgu.Type(physT).Kind() == lir.PhysPtr {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, physT, 0, "")
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpConstZero:
		if isLargeAggregate(v.Type()) {
			slot, ok := fl.preAllocSlot[v.ID()]
			if !ok {
				slot = fl.emitHeapTempAlloc(fl.curBlk, v.Type(), v)
			} else {
				zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
				sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, v.Type().Size(), "")
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(v.Type().Align(), 1), "", slot, zeroB, sz)
			}
			fl.valMap[v.ID()] = slot
			return nil
		}
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		var lid ssa.ValueID
		if fl.tl.cgu.Type(physT).Kind() == lir.PhysPtr {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, physT, 0, "")
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpUndef:
		if isLargeAggregate(v.Type()) {
			slot, ok := fl.preAllocSlot[v.ID()]
			if !ok {
				slot = fl.emitHeapTempAlloc(fl.curBlk, v.Type(), v)
			}
			fl.valMap[v.ID()] = slot
			return nil
		}
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpUndef, physT, 0, "")
		return nil

	case goir.OpGlobalAddr:
		sym := v.SymName()
		if sym == "runtime.gTLS" && fl.pl.pkg.PkgPath() != "runtime" {
			fl.valMap[v.ID()] = fl.emitTLSLoad(fl.curBlk)
			return nil
		}
		if recv, ok := strings.CutPrefix(sym, "$type."); ok {
			sym = reflectdata.TypeSymbolForReceiver(recv)
		} else if v.Type().Kind() == goir.TypePointer && v.Type().Elem().Valid() && v.Type().Elem().Size() == 0 &&
			!strings.HasPrefix(sym, "runtime.") && !strings.HasPrefix(sym, "rtti.") {
			useZeroBase := true
			for gi := range fl.pl.pkg.NumGlobals() {
				g := fl.pl.pkg.Global(gi)
				if g.Sym == sym && (g.External || g.IsGLS() || g.IsTLS() || g.Weak) {
					useZeroBase = false
					break
				}
			}
			if useZeroBase {
				sym = "runtime.gcZeroBase"
			}
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpFuncAddr:
		sym := v.SymName()
		if v.Type().Kind() == goir.TypeFunc && !v.Type().IsNativeFunc() && !strings.HasSuffix(sym, "$resume") {
			if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().IsNativeFunc() {
				if callee.IsDefined() {
					sym = fl.pl.internFuncVal(sym + "$go")
				} else {
					var err error
					sym, err = fl.pl.internNativeGoFuncVal(callee)
					if err != nil {
						return err
					}
				}
			} else {
				sym = fl.pl.internFuncVal(sym)
			}
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpAlloc:
		allocT := fl.allocElemType(v)
		if allocT.Size() == 0 {
			lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
			fl.bindSingleOrTuple(v, lid)
			return nil
		}
		slot, ok := fl.preAllocSlot[v.ID()]
		if !ok {
			slot = fl.emitHeapTempAlloc(fl.curBlk, allocT, v)
		} else if allocT.Size() > 0 && !(fl.transientRetSlots[v.ID()] && !allocT.HasPointers() && allocT.Size() <= goir.CoroMaxEncodedRetBytes) {
			zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, allocT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(allocT.Align(), 1), "", slot, zeroB, sz)
		}
		fl.bindSingleOrTuple(v, slot)
		return nil

	case goir.OpHeapAlloc:
		allocT := fl.allocElemType(v)
		if allocT.Size() == 0 {
			lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
			fl.bindSingleOrTuple(v, lid)
			return nil
		}
		szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, max(allocT.Size(), 1), "")
		var callID ssa.ValueID
		if v.HasFlag(goir.FlagNoScan) || !allocT.HasPointers() {
			callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
		} else {
			rttiSym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), allocT)
			rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
			callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
		}
		fl.setValDebug(callID, v)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(callID, nil)
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) > 0 {
			fl.registerGCRoot(callID, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, callID)
		return nil

	case goir.OpLoad:
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) == 0 {
			return nil
		}
		elemT := resTypes[0]
		srcPtr := fl.getVal(v.ArgID(0))
		if isLargeAggregate(elemT) {
			slot, ok := fl.preAllocSlot[v.ID()]
			if !ok {
				slot = fl.emitHeapTempAlloc(fl.curBlk, elemT, v)
			}
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(elemT.Align(), 1), "", slot, srcPtr, sz)
			fl.bindSingleOrTuple(v, slot)
			return nil
		}
		physT, err := fl.tl.lowerSSAType(elemT.ID())
		if err != nil {
			return err
		}
		if elemT.Size() == 0 {
			lid := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
			fl.bindSingleOrTuple(v, lid)
			return nil
		}
		var lid ssa.ValueID
		if ord, ok := fl.runtimeAtomicLoadOrder(v, elemT, fl.pl.cgu.Type(physT).Kind()); ok {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicLoad, physT, ord, "", srcPtr)
		} else {
			loadAlign := max(elemT.Align(), 1)
			if fl.tl.addrSize == 2 {
				loadAlign = min(loadAlign, max(fl.tl.i64Align, 1))
			}
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, physT, loadAlign, "", srcPtr)
		}
		fl.setValDebug(lid, v)
		if elemT.HasPointers() {
			if fl.isUnmanagedCoroPtrLoad(v) {
				fl.noWBSet[lid] = true
				if fl.singleBodyFrameGo != ssa.NoValue && v.ID() == fl.singleBodyFrameGo {
					fl.singleBodyFrameLIR = lid
				}
			} else {
				fl.registerGCRoot(lid, elemT.ID())
			}
		}
		fl.bindSingleOrTuple(v, lid)
		return nil

	case goir.OpStore:
		// Preserve Stage 6 staticdata `-ldflags -X` string overrides when lowering
		// synthesized pkg.init: skip constant string re-initializations of overridden globals.
		if len(fl.pl.opts.StringOverrides) > 0 && fl.goFn.Sym() == fl.pl.pkg.PkgPath()+".init" {
			dstGo := v.Arg(0)
			srcGo := v.Arg(1)
			if dstGo.Op() == goir.OpGlobalAddr && srcGo.Op() == goir.OpConstString {
				if _, overridden := fl.pl.opts.StringOverrides[dstGo.SymName()]; overridden {
					return nil
				}
			}
		}
		dstPtr := fl.getVal(v.ArgID(0))
		srcGo := v.Arg(1)
		srcVal := fl.getVal(v.ArgID(1))
		valT := srcGo.Type()
		if valT.Size() == 0 {
			return nil
		}
		if !isLargeAggregate(valT) && !valT.HasPointers() {
			if physT, err := fl.tl.lowerSSAType(valT.ID()); err == nil {
				if ord, ok := fl.runtimeAtomicStoreOrder(v, valT, fl.pl.cgu.Type(physT).Kind()); ok {
					st := fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicStore, fl.tl.voidT, ord, "", dstPtr, srcVal)
					fl.setValDebug(st, v)
					return nil
				}
			}
		}
		storeAlign := max(valT.Align(), 1)
		if fl.tl.addrSize == 2 {
			storeAlign = min(storeAlign, max(fl.tl.i64Align, 1))
		}
		fl.emitLoweredStore(v, dstPtr, srcVal, valT, storeAlign)
		return nil

	case goir.OpFieldAddr:
		basePtr := fl.getVal(v.ArgID(0))
		offset := v.AuxInt()
		fieldName := ""
		argT := v.Arg(0).Type()
		if argT.Kind() == goir.TypePointer {
			elem := argT.Elem()
			if elem.Kind() == goir.TypeStruct && offset >= 0 && int(offset) < elem.NumFields() {
				fd := elem.Field(int(offset))
				offset = fd.Offset
				fieldName = fd.Name
			}
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, offset, fieldName, basePtr)
		if fl.canMarkInBounds(v.ArgID(0)) {
			fl.lirFn.Value(lid).AddFlags(lir.FlagInBounds)
		}
		fl.registerBaseOf(lid, basePtr)
		if fl.stackAllocSet[basePtr] {
			fl.stackAllocSet[lid] = true
		}
		if fl.noWBSet[basePtr] {
			fl.noWBSet[lid] = true
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpIndexAddr:
		baseVal := fl.getVal(v.ArgID(0))
		idxVal := fl.getVal(v.ArgID(1))
		argT := v.Arg(0).Type()
		var basePtr ssa.ValueID
		var stride int64 = 1
		switch argT.Kind() {
		case goir.TypeSlice:
			basePtr = fl.sliceBasePtr(baseVal)
			stride = argT.Elem().Size()
		case goir.TypePointer:
			basePtr = baseVal
			if v.Type().Kind() == goir.TypePointer {
				stride = v.Type().Elem().Size()
			} else if argT.Elem().Kind() == goir.TypeArray {
				stride = argT.Elem().Elem().Size()
			} else {
				stride = argT.Elem().Size()
			}
		default:
			basePtr = baseVal
			if v.Type().Kind() == goir.TypePointer {
				stride = v.Type().Elem().Size()
			}
		}
		var lid ssa.ValueID
		if stride == 0 {
			lid = basePtr
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, stride, "", basePtr, idxVal)
			if fl.canMarkInBounds(v.ArgID(0)) {
				fl.lirFn.Value(lid).AddFlags(lir.FlagInBounds)
			}
			fl.registerBaseOf(lid, baseVal)
			if argT.Kind() == goir.TypePointer {
				if fl.stackAllocSet[baseVal] {
					fl.stackAllocSet[lid] = true
				}
				if fl.noWBSet[baseVal] {
					fl.noWBSet[lid] = true
				}
			}
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpPtrAdd:
		basePtr := fl.getVal(v.ArgID(0))
		offVal := fl.coerceToWord(v.Arg(1), fl.getVal(v.ArgID(1)))
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, 1, "", basePtr, offVal)
		fl.registerBaseOf(lid, basePtr)
		if fl.stackAllocSet[basePtr] {
			fl.stackAllocSet[lid] = true
		}
		if fl.noWBSet[basePtr] {
			fl.noWBSet[lid] = true
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpMemCopy:
		dst := fl.getVal(v.ArgID(0))
		src := fl.getVal(v.ArgID(1))
		var sz ssa.ValueID
		if v.NumArgs() >= 3 {
			sz = fl.getVal(v.ArgID(2))
		} else {
			sz = fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, v.AuxInt(), "")
		}
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, 1, "", dst, src, sz)
		return nil

	case goir.OpMemZero:
		if v.NumArgs() == 1 && v.Arg(0).Type().Kind() == goir.TypeSlice {
			return fl.lowerSliceClear(v)
		}
		dst := fl.getVal(v.ArgID(0))
		var sz ssa.ValueID
		if v.NumArgs() >= 2 {
			sz = fl.getVal(v.ArgID(1))
		} else {
			n := v.AuxInt()
			if n == 0 && v.Arg(0).Type().Kind() == goir.TypePointer {
				n = v.Arg(0).Type().Elem().Size()
			}
			if n <= 0 {
				return nil
			}
			sz = fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, n, "")
		}
		zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, 1, "", dst, zeroB, sz)
		return nil

	case goir.OpAdd, goir.OpSub, goir.OpMul, goir.OpDiv, goir.OpRem,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpShl, goir.OpShr, goir.OpAndNot:
		return fl.lowerBinaryArith(v)

	case goir.OpNeg, goir.OpNot:
		return fl.lowerUnaryArith(v)

	case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		return fl.lowerCompare(v)

	case goir.OpConvert:
		if fl.tryLowerStackConvert(v) {
			return nil
		}
		return fl.lowerConvert(v)

	case goir.OpBoundsCheck:
		return fl.lowerBoundsCheck(v)

	case goir.OpSliceBoundsCheck:
		return fl.lowerSliceBoundsCheck(v)

	case goir.OpNilCheck:
		if v.HasFlag(goir.FlagNonNil) || fl.elidedNilCheck[v.ID()] ||
			(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) ||
			(fl.pl.pkg.PkgPath() == "internal/runtime/maps" && rtcontract.IsNoAllocMapsLookupSym(fl.goFn.Sym())) {
			return nil
		}
		ptr := fl.getVal(v.ArgID(0))
		if v.Arg(0).Type().Kind() == goir.TypeInterface {
			ptr = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", ptr)
		}
		fl.emitNilCheckPtr(ptr, v)
		return nil

	case goir.OpSliceMake:
		return fl.lowerSliceMake(v)

	case goir.OpSliceSub:
		return fl.lowerSliceSub(v)

	case goir.OpSliceLen:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceLenFieldIdx), "", s)
		return nil

	case goir.OpSliceCap:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.sliceCapFieldIdx), "", s)
		return nil

	case goir.OpSlicePtr:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.sliceBasePtr(s)
		return nil

	case goir.OpSliceAppend:
		return fl.lowerSliceAppend(v)

	case goir.OpSliceCopy:
		return fl.lowerSliceCopy(v)

	case goir.OpStringLen:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", s)
		return nil

	case goir.OpStringPtr:
		if src := v.Arg(0); src.Op() == goir.OpConstString {
			if s := src.SymName(); len(s) > 0 {
				sym := fl.pl.internStringLit(s)
				fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
				return nil
			}
		}
		s := fl.getVal(v.ArgID(0))
		p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", s)
		fl.registerBaseOf(p, s)
		fl.valMap[v.ID()] = p
		return nil

	case goir.OpStringConcat:
		return fl.lowerStringConcat(v)

	case goir.OpStringIndex:
		s := fl.getVal(v.ArgID(0))
		idx := fl.getVal(v.ArgID(1))
		p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", s)
		ep := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, 1, "", p, idx)
		if fl.canMarkInBounds(v.ArgID(0)) {
			fl.lirFn.Value(ep).AddFlags(lir.FlagInBounds)
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i8T, 1, "", ep)
		return nil

	case goir.OpMakeTuple:
		elems := make([]ssa.ValueID, v.NumArgs())
		for i := range elems {
			elems[i] = fl.getVal(v.ArgID(i))
		}
		fl.tupleResults[v.ID()] = elems
		return nil

	case goir.OpSelectN:
		if v.IsMemory() {
			return nil
		}
		idx := int(v.AuxInt())
		if elems, ok := fl.tupleResults[v.ArgID(0)]; ok && idx >= 0 && idx < len(elems) {
			fl.valMap[v.ID()] = elems[idx]
			return nil
		}
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		src := fl.getVal(v.ArgID(0))
		srcGoT := v.Arg(0).Type()
		if (srcGoT.Kind() == goir.TypeStruct || srcGoT.Kind() == goir.TypeArray) && isLargeAggregate(srcGoT) {
			var off int64
			if srcGoT.Kind() == goir.TypeStruct && idx >= 0 && idx < srcGoT.NumFields() {
				off = srcGoT.Field(idx).Offset
			} else if srcGoT.Kind() == goir.TypeArray {
				off = int64(idx) * srcGoT.Elem().Size()
			}
			fp := src
			if off != 0 {
				offV := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, off, "")
				fp = fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, 1, "", src, offV)
				if fl.canMarkInBounds(v.ArgID(0)) {
					fl.lirFn.Value(fp).AddFlags(lir.FlagInBounds)
				}
				fl.registerBaseOf(fp, src)
			}
			var lid ssa.ValueID
			if isLargeAggregate(v.Type()) {
				lid = fp
			} else if v.Type().Size() == 0 {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, physT, max(v.Type().Align(), 1), "", fp)
			}
			if v.Type().HasPointers() && !isLargeAggregate(v.Type()) {
				fl.registerGCRoot(lid, v.TypeID())
			}
			fl.valMap[v.ID()] = lid
			return nil
		}
		if fl.lirFn.Value(src).TypeID == physT && idx == 0 {
			fl.valMap[v.ID()] = src
			return nil
		}
		physFieldIdx := v.AuxInt()
		if srcGoT.Kind() == goir.TypeStruct {
			if _, err := fl.tl.lowerMemType(srcGoT.ID()); err != nil {
				return err
			}
			if physMap := fl.tl.tm.StructPhysFieldIndices(srcGoT.ID()); idx >= 0 && idx < len(physMap) {
				physFieldIdx = int64(physMap[idx])
			}
		}
		lid := fl.emitSelectField(src, physFieldIdx, physT)
		if v.Type().HasPointers() && !isLargeAggregate(v.Type()) {
			fl.registerGCRoot(lid, v.TypeID())
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete,
		goir.OpMapLen, goir.OpMapClear, goir.OpMapIterInit, goir.OpMapIterNext:
		return fl.lowerMapOp(v)

	case goir.OpChanMake, goir.OpChanSend, goir.OpChanRecv, goir.OpChanClose,
		goir.OpChanLen, goir.OpChanCap, goir.OpChanSelect, goir.OpGoSpawn, goir.OpPreemptCheck:
		return fl.lowerRuntimeHelperOp(v)

	case goir.OpMakeIface:
		return fl.lowerMakeIface(v)

	case goir.OpIfaceType:
		return fl.lowerIfaceType(v)

	case goir.OpIfaceData:
		ifc := fl.getVal(v.ArgID(0))
		p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", ifc)
		fl.registerBaseOf(p, ifc)
		if vt := v.Type(); goir.IsDirectIface(vt) && !isSingleGoPtrKind(vt) {
			dstPhys, err := fl.tl.lowerSSAType(vt.ID())
			if err != nil {
				return err
			}
			wrapped := fl.wrapDirectIfaceLeaf(fl.curBlk, vt, dstPhys, p)
			fl.registerGCRoot(wrapped, vt.ID())
			fl.valMap[v.ID()] = wrapped
			return nil
		}
		fl.valMap[v.ID()] = p
		return nil

	case goir.OpTypeAssert:
		return fl.lowerTypeAssert(v)

	case goir.OpIfaceCall:
		return fl.lowerIfaceCall(v)

	case goir.OpMakeClosure:
		return fl.lowerMakeClosure(v)

	case goir.OpClosureEnv:
		return fl.lowerClosureEnv(v)

	case goir.OpDeferPush:
		return fl.lowerDeferPush(v)

	case goir.OpDeferRun:
		var err error
		fl.curBlk, _, err = fl.emitDeferDrain(fl.curBlk, ssa.NoValue)
		return err

	case goir.OpPanic:
		args := fl.resolveArgs(v)
		ls, err := fl.tl.lowerCallSig(nil, nil, directive.CallConvGo, false)
		if err != nil {
			return err
		}
		return fl.emitGoCall(v, "runtime.gopanic", lir.OpCall, ssa.NoValue, args, ls, ssa.NoValue, nil, true)

	case goir.OpRecover:
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ifaceHdrT, 0, "runtime.gorecover")
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) > 0 {
			fl.registerGCRoot(callID, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, callID)
		return nil

	case goir.OpCall:
		return fl.lowerCall(v)

	case goir.OpCallIndirect:
		return fl.lowerCallIndirect(v)

	case goir.OpForeignCall:
		_, _, rawSym, cc, _, _ := fl.resolveCCallSite(v)
		return fl.lowerCCall(v, rawSym, cc)

	case goir.OpAtomic:
		return fl.lowerAtomic(v)

	case goir.OpSIMD:
		physT, err := fl.tl.lowerSSAType(v.TypeID())
		if err != nil {
			return err
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSIMD, physT, v.AuxInt(), "", fl.resolveArgs(v)...)
		return nil

	case goir.OpIntrinsic:
		return fl.lowerIntrinsic(v)

	case goir.OpLLVMIntrinsic:
		return fl.lowerLLVMIntrinsic(v)

	case goir.OpKeepAlive:
		var kaArgs []ssa.ValueID
		for i := range v.NumArgs() {
			la := fl.getVal(v.ArgID(i))
			if base, ok := fl.uintptrBaseOf[la]; ok {
				kaArgs = append(kaArgs, base)
			} else {
				kaArgs = append(kaArgs, la)
			}
		}
		anchor := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.keepAlive", kaArgs...)
		fl.lirFn.Value(anchor).AddFlags(lir.FlagNoUnwind)
		if len(kaArgs) > 0 {
			fl.meta.rootInput.KeepAlives[anchor] = append(fl.meta.rootInput.KeepAlives[anchor], kaArgs...)
		}
		return nil

	case goir.OpCoroAllocFrame:
		fl.lowerCoroAllocFrame(v)
		return nil

	case goir.OpCoroSuspend:
		fl.lowerCoroSuspend(v)
		return nil

	default:
		return fmt.Errorf("unsupported goir.Op %s in %s", op, v)
	}
}

func (fl *funcLowerer) sliceBasePtr(baseVal ssa.ValueID) ssa.ValueID {
	if fl.slicePtrCache != nil {
		if ptr, ok := fl.slicePtrCache[baseVal]; ok {
			return ptr
		}
	}
	defBlk := fl.lirFn.ValueBlock(baseVal)
	targetBlk := fl.curBlk
	canCache := false
	if defBlk != ssa.NoBlock {
		b := fl.lirFn.Block(defBlk)
		v := fl.lirFn.Value(baseVal)
		// Emit the pure field-0 extract once in defBlk so sibling branches
		// (e.g. if/else stores to dst[i]) share one dominating base pointer
		// for LLVM EarlyCSE / MergedLoadStoreMotion / LoopVectorize.
		if b.Kind() != lir.BlockInvoke && v.Op != lir.OpCall && v.Op != lir.OpCallIndirect {
			targetBlk = defBlk
			canCache = true
		}
	}
	ptr := fl.lirFn.AddValue(targetBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", baseVal)
	fl.registerBaseOf(ptr, baseVal)
	if canCache {
		if fl.slicePtrCache == nil {
			fl.slicePtrCache = make(map[ssa.ValueID]ssa.ValueID)
		}
		fl.slicePtrCache[baseVal] = ptr
	}
	return ptr
}
