package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/reflectdata"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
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
		fl.lirFn.Value(lid).SetPos(v.Pos())
		fl.valMap[v.ID()] = lid
		fl.pendingPhis = append(fl.pendingPhis, pendingPhi{goirPhi: v, lirPhi: lid, toGB: v.BlockID()})
		if v.Type().HasPointers() && !isLargeAggregate(v.Type()) {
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
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, lenVal)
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
			slot := fl.preAllocSlot[v.ID()]
			zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, v.Type().Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(v.Type().Align(), 1), "", slot, zeroB, sz)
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
			fl.valMap[v.ID()] = fl.preAllocSlot[v.ID()]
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
		if recv, ok := strings.CutPrefix(sym, "$type."); ok {
			sym = reflectdata.TypeSymbolForReceiver(recv)
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpFuncAddr:
		sym := v.SymName()
		if v.Type().Kind() == goir.TypeFunc && !v.Type().IsNativeFunc() && !strings.HasSuffix(sym, "$resume") {
			sym = fl.pl.internFuncVal(sym)
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpAlloc:
		slot := fl.preAllocSlot[v.ID()]
		allocT := fl.allocElemType(v)
		if allocT.Size() > 0 {
			zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, allocT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(allocT.Align(), 1), "", slot, zeroB, sz)
		}
		fl.bindSingleOrTuple(v, slot)
		return nil

	case goir.OpHeapAlloc:
		allocT := fl.allocElemType(v)
		szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, max(allocT.Size(), 1), "")
		var callID ssa.ValueID
		if v.HasFlag(goir.FlagNoScan) || !allocT.HasPointers() {
			callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
		} else {
			rttiSym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), allocT)
			rttiPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym)
			callID = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAlloc", szVal, rttiPtr)
		}
		fl.lirFn.Value(callID).SetPos(v.Pos())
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
			slot := fl.preAllocSlot[v.ID()]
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
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, physT, max(elemT.Align(), 1), "", srcPtr)
		fl.lirFn.Value(lid).SetPos(v.Pos())
		if elemT.HasPointers() {
			fl.registerGCRoot(lid, elemT.ID())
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
		fl.emitHeapStoreWithBarrier(dstPtr, srcVal, valT, max(valT.Align(), 1))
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
		fl.registerBaseOf(lid, basePtr)
		if fl.stackAllocSet[basePtr] {
			fl.stackAllocSet[lid] = true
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
			basePtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", baseVal)
			fl.registerBaseOf(basePtr, baseVal)
			stride = argT.Elem().Size()
		case goir.TypePointer:
			basePtr = baseVal
			if argT.Elem().Kind() == goir.TypeArray {
				stride = argT.Elem().Elem().Size()
			} else {
				stride = argT.Elem().Size()
			}
		default:
			basePtr = baseVal
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, stride, "", basePtr, idxVal)
		fl.registerBaseOf(lid, baseVal)
		if fl.stackAllocSet[baseVal] {
			fl.stackAllocSet[lid] = true
		}
		fl.valMap[v.ID()] = lid
		return nil

	case goir.OpPtrAdd:
		basePtr := fl.getVal(v.ArgID(0))
		offVal := fl.getVal(v.ArgID(1))
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpGEP, fl.tl.ptrT, 1, "", basePtr, offVal)
		fl.registerBaseOf(lid, basePtr)
		if fl.stackAllocSet[basePtr] {
			fl.stackAllocSet[lid] = true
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
		return fl.lowerConvert(v)

	case goir.OpBoundsCheck:
		if v.HasFlag(goir.FlagInBounds) || (fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) {
			return nil
		}
		idxGo, lenGo := v.Arg(0), v.Arg(1)
		idxRaw, lenRaw := fl.getVal(v.ArgID(0)), fl.getVal(v.ArgID(1))
		idxW := fl.coerceToWord(idxGo, idxRaw)
		lenW := fl.coerceToWord(lenGo, lenRaw)
		var oob ssa.ValueID
		if intBitWidth(idxGo.Type().Kind(), fl.tl.wordSize) > fl.tl.wordSize*8 {
			// 64-bit index on 32-bit target: compare at 64-bit before narrowing so
			// values >= 2^32 are not masked to in-bounds indices.
			idx64 := fl.coerceToI64(idxGo, idxRaw, isSignedIntKind(idxGo.Type().Kind()))
			len64 := fl.coerceToI64(lenGo, lenRaw, false)
			oob = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGE, "", idx64, len64)
		} else {
			oob = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGE, "", idxW, lenW)
		}
		bTrap := fl.lirFn.AddBlock()
		bOK := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
		pCall := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkBounds", idxW, lenW)
		fl.lirFn.Value(pCall).SetPos(v.Pos())
		if fl.hasDefer {
			fl.markSafepoint(pCall, nil)
			bNorm := fl.lirFn.AddBlock()
			bLPad := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(bTrap, lir.BlockInvoke, []ssa.ValueID{pCall}, []ssa.BlockID{bNorm, bLPad})
			fl.lirFn.SetBlock(bNorm, lir.BlockUnreachable, nil, nil)
			ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
			ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
			fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
			fl.routeUnwindToDeferDrain(bLPad, ex)
		} else {
			fl.lirFn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
		}
		fl.curBlk = bOK
		return nil

	case goir.OpSliceBoundsCheck:
		if v.HasFlag(goir.FlagInBounds) || (fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) {
			return nil
		}
		args := make([]ssa.ValueID, v.NumArgs())
		for i := range args {
			args[i] = fl.coerceToWord(v.Arg(i), fl.getVal(v.ArgID(i)))
		}
		if len(args) == 3 {
			// Unsigned comparisons catch negative low/high AND low>high OR high>cap in 3 ops.
			badLo := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", args[0], args[1])
			badHi := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpUGT, "", args[1], args[2])
			oob := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i1T, 0, "", badLo, badHi)
			bTrap := fl.lirFn.AddBlock()
			bOK := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
			pCall := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkSliceBounds", args...)
			fl.lirFn.Value(pCall).SetPos(v.Pos())
			if fl.hasDefer {
				fl.markSafepoint(pCall, nil)
				bNorm := fl.lirFn.AddBlock()
				bLPad := fl.lirFn.AddBlock()
				fl.lirFn.SetBlock(bTrap, lir.BlockInvoke, []ssa.ValueID{pCall}, []ssa.BlockID{bNorm, bLPad})
				fl.lirFn.SetBlock(bNorm, lir.BlockUnreachable, nil, nil)
				ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
				ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
				fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
				fl.routeUnwindToDeferDrain(bLPad, ex)
			} else {
				fl.lirFn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
			}
			fl.curBlk = bOK
			return nil
		}
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.checkSliceBounds", args...)
		return nil

	case goir.OpNilCheck:
		if v.HasFlag(goir.FlagNonNil) || (fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) {
			return nil
		}
		ptr := fl.getVal(v.ArgID(0))
		nilPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		isNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", ptr, nilPtr)
		bTrap := fl.lirFn.AddBlock()
		bOK := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{isNil}, []ssa.BlockID{bTrap, bOK})
		pCall := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.checkNil", ptr)
		fl.lirFn.Value(pCall).SetPos(v.Pos())
		if fl.hasDefer {
			fl.markSafepoint(pCall, nil)
			bNorm := fl.lirFn.AddBlock()
			bLPad := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(bTrap, lir.BlockInvoke, []ssa.ValueID{pCall}, []ssa.BlockID{bNorm, bLPad})
			fl.lirFn.SetBlock(bNorm, lir.BlockUnreachable, nil, nil)
			ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
			ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
			fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
			fl.routeUnwindToDeferDrain(bLPad, ex)
		} else {
			fl.lirFn.SetBlock(bTrap, lir.BlockUnreachable, nil, nil)
		}
		fl.curBlk = bOK
		return nil

	case goir.OpSliceMake:
		return fl.lowerSliceMake(v)

	case goir.OpSliceSub:
		return fl.lowerSliceSub(v)

	case goir.OpSliceLen:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", s)
		return nil

	case goir.OpSliceCap:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 2, "", s)
		return nil

	case goir.OpSlicePtr:
		s := fl.getVal(v.ArgID(0))
		p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", s)
		fl.registerBaseOf(p, s)
		fl.valMap[v.ID()] = p
		return nil

	case goir.OpSliceAppend:
		return fl.lowerSliceAppend(v)

	case goir.OpSliceCopy:
		return fl.lowerSliceCopy(v)

	case goir.OpStringLen:
		s := fl.getVal(v.ArgID(0))
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", s)
		return nil

	case goir.OpStringPtr:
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
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, physT, v.AuxInt(), "", src)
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
		sym := v.SymName()
		cc := directive.CallConvCdecl
		if strings.HasPrefix(sym, "stdcall.") {
			cc = directive.CallConvStdcall
		} else if callee := fl.pl.pkg.Func(stripCPrefix(sym)); callee.Valid() && callee.Sig().IsNativeFunc() {
			cc = callee.Sig().CallConv()
		}
		return fl.lowerCCall(v, sym, cc)

	case goir.OpPyCall:
		return fl.lowerCCall(v, v.SymName(), directive.CallConvCdecl)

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
		sz := v.AuxInt()
		if sz <= 0 {
			sz = gc.CoroFrameABIForTarget(fl.tl.wordSize, fl.tl.addrSize).HeaderSize
		}
		szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, sz, "")
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.coroAllocFrame", szVal)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(callID, nil)
		resTypes := fl.dataResultTypes(v)
		if len(resTypes) > 0 {
			fl.registerGCRoot(callID, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, callID)
		return nil

	case goir.OpCoroSuspend:
		stateVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, v.AuxInt(), "")
		args := make([]ssa.ValueID, 0, 1+v.NumArgs())
		args = append(args, stateVal)
		args = append(args, fl.resolveArgs(v)...)
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.coroSuspend", args...)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(callID, nil)
		return nil

	default:
		return fmt.Errorf("unsupported goir.Op %s in %s", op, v)
	}
}

// emitHeapStoreWithBarrier stores srcVal of Go type valT into dstPtr with a
// hybrid Yuasa+Dijkstra write barrier whenever dstPtr may reside on the heap
// and valT contains pointers:
//   - Single Go pointer: runtime.gcWriteBarrier(tls, dstPtr, srcVal) before OpStore
//     shades both the overwritten slot (*dstPtr) and the newly stored pointer (srcVal).
//   - Pointer-bearing aggregate (small or large): runtime.gcWriteBarrierRange(tls, dstPtr, sz)
//     before the write (Yuasa deletion shading of old slots) AND after the write
//     (Dijkstra insertion shading of newly written pointers).
func (fl *funcLowerer) emitHeapStoreWithBarrier(dstPtr, srcVal ssa.ValueID, valT goir.Type, align int64) {
	needWB := fl.pl.opts.GCCaps.NeedsWriteBarrier && valT.HasPointers() && !fl.stackAllocSet[dstPtr] &&
		!(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit())
	if isLargeAggregate(valT) {
		sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
		if needWB {
			tls := fl.emitTLSLoad(fl.curBlk)
			wbPre := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, sz)
			fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
		}
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, align, "", dstPtr, srcVal, sz)
		if needWB {
			tls := fl.emitTLSLoad(fl.curBlk)
			wbPost := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, sz)
			fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
		}
		return
	}
	if !needWB {
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
		return
	}
	tls := fl.emitTLSLoad(fl.curBlk)
	if isSingleGoPtrKind(valT) {
		wb := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrier", tls, dstPtr, srcVal)
		fl.lirFn.Value(wb).AddFlags(lir.FlagNoUnwind)
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
		return
	}
	sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, valT.Size(), "")
	wbPre := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, sz)
	fl.lirFn.Value(wbPre).AddFlags(lir.FlagNoUnwind)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", dstPtr, srcVal)
	wbPost := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gcWriteBarrierRange", tls, dstPtr, sz)
	fl.lirFn.Value(wbPost).AddFlags(lir.FlagNoUnwind)
}
