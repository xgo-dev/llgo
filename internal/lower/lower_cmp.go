package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isConstNilOrZero(v goir.Value) bool {
	return v.Valid() && (v.Op() == goir.OpConstNil || v.Op() == goir.OpConstZero)
}

func typeEqMayPanic(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeInterface:
		return true
	case goir.TypeArray, goir.TypeVector:
		return t.ArrayLen() > 0 && typeEqMayPanic(t.Elem())
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" && typeEqMayPanic(t.FieldType(i)) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (fl *funcLowerer) lowerCompare(v goir.Value) error {
	x := fl.getVal(v.ArgID(0))
	y := fl.getVal(v.ArgID(1))
	argT := v.Arg(0).Type()
	k := argT.Kind()

	if (k == goir.TypeArray || k == goir.TypeStruct) && (v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE) {
		if argT.Size() == 0 {
			val := int64(1)
			if v.Op() == goir.OpCmpNE {
				val = 0
			}
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, val, "")
			return nil
		}
		var xPtr, yPtr ssa.ValueID
		if isLargeAggregate(argT) {
			xPtr, yPtr = x, y
		} else {
			slots := fl.preCmpSlot[v.ID()]
			xPtr, yPtr = slots[0], slots[1]
			align := max(argT.Align(), 1)
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", xPtr, x)
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, align, "", yPtr, y)
		}
		eqSym := reflectdata.EqSymbol(fl.pl.pkg.PkgPath(), argT)
		eq := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, int64(lir.CCGo), eqSym, xPtr, yPtr)
		fl.setValDebug(eq, v)
		if typeEqMayPanic(argT) {
			fl.markSafepoint(eq, nil)
			fl.wrapDeferInvokeIfNeeded(eq)
		} else {
			fl.lirFn.Value(eq).AddFlags(lir.FlagNoUnwind)
		}
		if v.Op() == goir.OpCmpNE {
			one := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
			eq = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, fl.tl.i1T, 0, "", eq, one)
		}
		fl.valMap[v.ID()] = eq
		return nil
	}
	if k == goir.TypeSlice && (v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE) {
		xPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
		yPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
		pred := int64(lir.ICmpEQ)
		if v.Op() == goir.OpCmpNE {
			pred = lir.ICmpNE
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, pred, "", xPtr, yPtr)
		return nil
	}
	if k == goir.TypeString {
		return fl.lowerStringCompare(v, x, y)
	}
	if (k == goir.TypeComplex64 || k == goir.TypeComplex128) && (v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE) {
		elemT := fl.tl.f64T
		if k == goir.TypeComplex64 {
			elemT = fl.tl.f32T
		}
		xRe := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 0, "", x)
		xIm := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 1, "", x)
		yRe := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 0, "", y)
		yIm := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 1, "", y)
		if v.Op() == goir.OpCmpEQ {
			reEq := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpOEQ, "", xRe, yRe)
			imEq := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpOEQ, "", xIm, yIm)
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i1T, 0, "", reEq, imEq)
		} else {
			reNe := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpUNE, "", xRe, yRe)
			imNe := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpUNE, "", xIm, yIm)
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i1T, 0, "", reNe, imNe)
		}
		return nil
	}
	if k == goir.TypeInterface && (v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE) {
		return fl.lowerInterfaceCompare(v, argT, x, y)
	}

	if isFloatTypeKind(k) {
		var pred int64
		switch v.Op() {
		case goir.OpCmpEQ:
			pred = lir.FCmpOEQ
		case goir.OpCmpNE:
			pred = lir.FCmpUNE
		case goir.OpCmpLT:
			pred = lir.FCmpOLT
		case goir.OpCmpLE:
			pred = lir.FCmpOLE
		case goir.OpCmpGT:
			pred = lir.FCmpOGT
		case goir.OpCmpGE:
			pred = lir.FCmpOGE
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, pred, "", x, y)
		return nil
	}

	signed := isSignedIntKind(k)
	var pred int64
	switch v.Op() {
	case goir.OpCmpEQ:
		pred = lir.ICmpEQ
	case goir.OpCmpNE:
		pred = lir.ICmpNE
	case goir.OpCmpLT:
		if signed {
			pred = lir.ICmpSLT
		} else {
			pred = lir.ICmpULT
		}
	case goir.OpCmpLE:
		if signed {
			pred = lir.ICmpSLE
		} else {
			pred = lir.ICmpULE
		}
	case goir.OpCmpGT:
		if signed {
			pred = lir.ICmpSGT
		} else {
			pred = lir.ICmpUGT
		}
	case goir.OpCmpGE:
		if signed {
			pred = lir.ICmpSGE
		} else {
			pred = lir.ICmpUGE
		}
	}
	fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, pred, "", x, y)
	return nil
}

func (fl *funcLowerer) lowerStringCompare(v goir.Value, x, y ssa.ValueID) error {
	xPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
	xLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", x)
	yPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
	yLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", y)
	if v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE {
		// Short-circuit string equality:
		//   1. xLen != yLen -> false
		//   2. xPtr == yPtr || xLen == 0 -> true
		//   3. byte comparison (inline 1..16B const or runtime.memequal)
		cFalse := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 0, "")
		cTrue := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
		zeroW := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
		sameLen := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xLen, yLen)

		bSameLen := fl.lirFn.AddBlock()
		bCall := fl.lirFn.AddBlock()
		bMerge := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{sameLen}, []ssa.BlockID{bSameLen, bMerge})

		samePtr := fl.lirFn.AddValue(bSameLen, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xPtr, yPtr)
		isEmpty := fl.lirFn.AddValue(bSameLen, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xLen, zeroW)
		trivialEq := fl.lirFn.AddValue(bSameLen, lir.OpOr, fl.tl.i1T, 0, "", samePtr, isEmpty)
		fl.lirFn.SetBlock(bSameLen, lir.BlockIf, []ssa.ValueID{trivialEq}, []ssa.BlockID{bMerge, bCall})

		// When either operand is a constant short string (1..16 bytes), compare
		// directly via 1-2 overlapping endianness-agnostic loads instead of a call.
		constLen := -1
		if a0 := v.Arg(0); a0.Op() == goir.OpConstString {
			constLen = len(a0.SymName())
		} else if a1 := v.Arg(1); a1.Op() == goir.OpConstString {
			constLen = len(a1.SymName())
		}
		var slowEq ssa.ValueID
		if constLen >= 1 && constLen <= 16 {
			loadEq := func(off int64, ty lir.TypeID) ssa.ValueID {
				px, py := xPtr, yPtr
				if off > 0 {
					px = fl.lirFn.AddValue(bCall, lir.OpFieldPtr, fl.tl.ptrT, off, "", xPtr)
					if fl.canMarkInBounds(v.ArgID(0)) {
						fl.lirFn.Value(px).AddFlags(lir.FlagInBounds)
					}
					py = fl.lirFn.AddValue(bCall, lir.OpFieldPtr, fl.tl.ptrT, off, "", yPtr)
					if fl.canMarkInBounds(v.ArgID(1)) {
						fl.lirFn.Value(py).AddFlags(lir.FlagInBounds)
					}
				}
				lx := fl.lirFn.AddValue(bCall, lir.OpLoad, ty, 1, "", px)
				ly := fl.lirFn.AddValue(bCall, lir.OpLoad, ty, 1, "", py)
				return fl.lirFn.AddValue(bCall, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", lx, ly)
			}
			switch {
			case constLen == 1:
				slowEq = loadEq(0, fl.tl.i8T)
			case constLen == 2:
				slowEq = loadEq(0, fl.tl.i16T)
			case constLen == 3:
				c1 := loadEq(0, fl.tl.i16T)
				c2 := loadEq(2, fl.tl.i8T)
				slowEq = fl.lirFn.AddValue(bCall, lir.OpAnd, fl.tl.i1T, 0, "", c1, c2)
			case constLen == 4:
				slowEq = loadEq(0, fl.tl.i32T)
			case constLen < 8:
				c1 := loadEq(0, fl.tl.i32T)
				c2 := loadEq(int64(constLen-4), fl.tl.i32T)
				slowEq = fl.lirFn.AddValue(bCall, lir.OpAnd, fl.tl.i1T, 0, "", c1, c2)
			case constLen == 8:
				slowEq = loadEq(0, fl.tl.i64T)
			default:
				c1 := loadEq(0, fl.tl.i64T)
				c2 := loadEq(int64(constLen-8), fl.tl.i64T)
				slowEq = fl.lirFn.AddValue(bCall, lir.OpAnd, fl.tl.i1T, 0, "", c1, c2)
			}
		} else {
			// bCall already proved xLen == yLen && xLen > 0 && xPtr != yPtr: call
			// runtime.memequal directly rather than going through runtime.strequalVal.
			slowEq = fl.lirFn.AddValue(bCall, lir.OpCall, fl.tl.i1T, 0, "runtime.memequal", xPtr, yPtr, xLen)
			fl.lirFn.Value(slowEq).AddFlags(lir.FlagNoUnwind)
		}
		fl.lirFn.SetBlock(bCall, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

		// Predecessors of bMerge in exact SetBlock order: [fl.curBlk, bSameLen, bCall].
		eq := fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.i1T, 0, "", cFalse, cTrue, slowEq)
		fl.curBlk = bMerge
		if v.Op() == goir.OpCmpNE {
			oneM := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
			eq = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, fl.tl.i1T, 0, "", eq, oneM)
		}
		fl.valMap[v.ID()] = eq
		return nil
	}
	cmp := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.wordT, 0, "runtime.cmpstring", xPtr, xLen, yPtr, yLen)
	fl.lirFn.Value(cmp).AddFlags(lir.FlagNoUnwind)
	zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, 0, "")
	var pred int64
	switch v.Op() {
	case goir.OpCmpLT:
		pred = lir.ICmpSLT
	case goir.OpCmpLE:
		pred = lir.ICmpSLE
	case goir.OpCmpGT:
		pred = lir.ICmpSGT
	default:
		pred = lir.ICmpSGE
	}
	fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, pred, "", cmp, zero)
	return nil
}

func (fl *funcLowerer) lowerInterfaceCompare(v goir.Value, argT goir.Type, x, y ssa.ValueID) error {
	// Fast path 1: compile-time nil comparison (`err != nil`, `x == nil`) is a
	// single pointer compare on the interface type/itab word with zero calls.
	if isConstNilOrZero(v.Arg(0)) {
		yTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
		nullP := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		pred := int64(lir.ICmpEQ)
		if v.Op() == goir.OpCmpNE {
			pred = lir.ICmpNE
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, pred, "", yTab, nullP)
		return nil
	}
	if isConstNilOrZero(v.Arg(1)) {
		xTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
		nullP := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		pred := int64(lir.ICmpEQ)
		if v.Op() == goir.OpCmpNE {
			pred = lir.ICmpNE
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, pred, "", xTab, nullP)
		return nil
	}

	// Fast path 2: runtime nil/tag guard + inline same-type direct pointer
	// (Pointer=22, Chan=18, UnsafePointer=26) equality avoids calling
	// runtime.*equalVal on hot `err == ErrFoo`, `any == any`, and `Vector == Vector`.
	xTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
	yTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
	nullP := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
	origBlk := fl.curBlk

	emitIsDirectPtrKind := func(blk ssa.BlockID, typPtr ssa.ValueID) ssa.ValueID {
		kindPtr := fl.lirFn.AddValue(blk, lir.OpFieldPtr, fl.tl.ptrT, 2*fl.tl.wordSize+7, "abi.Type.kind", typPtr)
		kindByte := fl.lirFn.AddValue(blk, lir.OpLoad, fl.tl.i8T, 1, "", kindPtr)
		mask := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.i8T, 0x1F, "")
		kind := fl.lirFn.AddValue(blk, lir.OpAnd, fl.tl.i8T, 0, "", kindByte, mask)
		cPtr := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.i8T, 22, "")
		cChan := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.i8T, 18, "")
		cUPtr := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.i8T, 26, "")
		isP := fl.lirFn.AddValue(blk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", kind, cPtr)
		// Pointer-to-NotInHeap has PtrBytes == 0 and is stored indirectly (**T),
		// so direct pointer equality applies only when PtrBytes != 0.
		ptrBytesPtr := fl.lirFn.AddValue(blk, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "abi.Type.ptrBytes", typPtr)
		ptrBytes := fl.lirFn.AddValue(blk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", ptrBytesPtr)
		zeroW := fl.lirFn.AddValue(blk, lir.OpConstInt, fl.tl.wordT, 0, "")
		hasPtrBytes := fl.lirFn.AddValue(blk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", ptrBytes, zeroW)
		isDirectP := fl.lirFn.AddValue(blk, lir.OpAnd, fl.tl.i1T, 0, "", isP, hasPtrBytes)
		isC := fl.lirFn.AddValue(blk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", kind, cChan)
		isU := fl.lirFn.AddValue(blk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", kind, cUPtr)
		pOrC := fl.lirFn.AddValue(blk, lir.OpOr, fl.tl.i1T, 0, "", isDirectP, isC)
		return fl.lirFn.AddValue(blk, lir.OpOr, fl.tl.i1T, 0, "", pOrC, isU)
	}

	bCheckPtr := fl.lirFn.AddBlock()
	bPtrEq := fl.lirFn.AddBlock()
	bCall := fl.lirFn.AddBlock()
	bMerge := fl.lirFn.AddBlock()

	var sym string
	var fastEq, xData, yData ssa.ValueID
	if argT.IsEmptyInterface() {
		sym = "runtime.nilinterequalVal"
		sameTab := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xTab, yTab)
		xNil := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xTab, nullP)
		xNonNil := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", xTab, nullP)
		fastEq = fl.lirFn.AddValue(origBlk, lir.OpAnd, fl.tl.i1T, 0, "", sameTab, xNil)
		sameNonNil := fl.lirFn.AddValue(origBlk, lir.OpAnd, fl.tl.i1T, 0, "", sameTab, xNonNil)
		fl.lirFn.SetBlock(origBlk, lir.BlockIf, []ssa.ValueID{sameNonNil}, []ssa.BlockID{bCheckPtr, bMerge})

		xData = fl.lirFn.AddValue(bCheckPtr, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", x)
		yData = fl.lirFn.AddValue(bCheckPtr, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", y)
		isPtr := emitIsDirectPtrKind(bCheckPtr, xTab)
		fl.lirFn.SetBlock(bCheckPtr, lir.BlockIf, []ssa.ValueID{isPtr}, []ssa.BlockID{bPtrEq, bCall})
	} else {
		sym = "runtime.interequalVal"
		xNil := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xTab, nullP)
		yNil := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", yTab, nullP)
		xNonNil := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", xTab, nullP)
		yNonNil := fl.lirFn.AddValue(origBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", yTab, nullP)
		fastEq = fl.lirFn.AddValue(origBlk, lir.OpAnd, fl.tl.i1T, 0, "", xNil, yNil)
		bothNonNil := fl.lirFn.AddValue(origBlk, lir.OpAnd, fl.tl.i1T, 0, "", xNonNil, yNonNil)
		bNonNil := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(origBlk, lir.BlockIf, []ssa.ValueID{bothNonNil}, []ssa.BlockID{bNonNil, bMerge})

		xData = fl.lirFn.AddValue(bNonNil, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", x)
		yData = fl.lirFn.AddValue(bNonNil, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", y)
		sameTab := fl.lirFn.AddValue(bNonNil, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xTab, yTab)
		fl.lirFn.SetBlock(bNonNil, lir.BlockIf, []ssa.ValueID{sameTab}, []ssa.BlockID{bCheckPtr, bCall})

		typSlot := fl.lirFn.AddValue(bCheckPtr, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "itab.typ", xTab)
		typPtr := fl.lirFn.AddValue(bCheckPtr, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", typSlot)
		isPtr := emitIsDirectPtrKind(bCheckPtr, typPtr)
		fl.lirFn.SetBlock(bCheckPtr, lir.BlockIf, []ssa.ValueID{isPtr}, []ssa.BlockID{bPtrEq, bCall})
	}

	ptrEq := fl.lirFn.AddValue(bPtrEq, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", xData, yData)
	fl.lirFn.SetBlock(bPtrEq, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	slowEq := fl.lirFn.AddValue(bCall, lir.OpCall, fl.tl.i1T, 0, sym, xTab, xData, yTab, yData)
	fl.setValDebug(slowEq, v)
	if fl.hasDefer {
		fl.markSafepoint(slowEq, nil)
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.getSharedDeferLPad()
		fl.lirFn.SetBlock(bCall, lir.BlockInvoke, []ssa.ValueID{slowEq}, []ssa.BlockID{bNorm, bLPad})
		fl.lirFn.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bMerge})
	} else {
		fl.lirFn.SetBlock(bCall, lir.BlockPlain, nil, []ssa.BlockID{bMerge})
	}

	eq := fl.lirFn.AddValue(bMerge, lir.OpPhi, fl.tl.i1T, 0, "", fastEq, ptrEq, slowEq)
	fl.curBlk = bMerge
	if v.Op() == goir.OpCmpNE {
		one := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
		eq = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, fl.tl.i1T, 0, "", eq, one)
	}
	fl.valMap[v.ID()] = eq
	return nil
}
