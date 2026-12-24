package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerBinaryArith(v goir.Value) error {
	physT, err := fl.tl.lowerSSAType(v.TypeID())
	if err != nil {
		return err
	}
	x := fl.getVal(v.ArgID(0))
	y := fl.getVal(v.ArgID(1))
	k := v.Type().Kind()
	isFloat := isFloatTypeKind(k)
	isSigned := isSignedIntKind(k)

	var lid ssa.ValueID
	switch v.Op() {
	case goir.OpAdd:
		if isFloat {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFAdd, physT, 0, "", x, y)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, physT, 0, "", x, y)
		}
	case goir.OpSub:
		if isFloat {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, physT, 0, "", x, y)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpISub, physT, 0, "", x, y)
		}
	case goir.OpMul:
		if isFloat {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFMul, physT, 0, "", x, y)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpIMul, physT, 0, "", x, y)
		}
	case goir.OpDiv:
		if isFloat {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFDiv, physT, 0, "", x, y)
		} else if isSigned {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpSDiv, physT, 0, "", x, y)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpUDiv, physT, 0, "", x, y)
		}
	case goir.OpRem:
		if isSigned {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpSRem, physT, 0, "", x, y)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpURem, physT, 0, "", x, y)
		}
	case goir.OpAnd:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, physT, 0, "", x, y)
	case goir.OpOr:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpOr, physT, 0, "", x, y)
	case goir.OpXor:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, physT, 0, "", x, y)
	case goir.OpShl:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpShl, physT, 0, "", x, y)
	case goir.OpShr:
		if isSigned {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpAShr, physT, 0, "", x, y)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpLShr, physT, 0, "", x, y)
		}
	case goir.OpAndNot:
		allOnes := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, -1, "")
		invY := fl.lirFn.AddValue(fl.curBlk, lir.OpXor, physT, 0, "", y, allOnes)
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, physT, 0, "", x, invY)
	}
	fl.valMap[v.ID()] = lid
	return nil
}

func (fl *funcLowerer) lowerUnaryArith(v goir.Value) error {
	physT, err := fl.tl.lowerSSAType(v.TypeID())
	if err != nil {
		return err
	}
	x := fl.getVal(v.ArgID(0))
	k := v.Type().Kind()
	var lid ssa.ValueID
	switch v.Op() {
	case goir.OpNeg:
		if isFloatTypeKind(k) {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFNeg, physT, 0, "", x)
		} else {
			zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpISub, physT, 0, "", zero, x)
		}
	case goir.OpNot:
		if k == goir.TypeBool {
			one := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 1, "")
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, physT, 0, "", x, one)
		} else {
			allOnes := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, -1, "")
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, physT, 0, "", x, allOnes)
		}
	}
	fl.valMap[v.ID()] = lid
	return nil
}

func (fl *funcLowerer) lowerCompare(v goir.Value) error {
	x := fl.getVal(v.ArgID(0))
	y := fl.getVal(v.ArgID(1))
	argT := v.Arg(0).Type()
	k := argT.Kind()

	if k == goir.TypeString && (v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE) {
		xPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
		xLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", x)
		yPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
		yLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", y)
		eq := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, 0, "runtime.strequalVal", xPtr, xLen, yPtr, yLen)
		fl.lirFn.Value(eq).AddFlags(lir.FlagNoUnwind)
		if v.Op() == goir.OpCmpNE {
			one := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
			eq = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, fl.tl.i1T, 0, "", eq, one)
		}
		fl.valMap[v.ID()] = eq
		return nil
	}
	if k == goir.TypeInterface && (v.Op() == goir.OpCmpEQ || v.Op() == goir.OpCmpNE) {
		sym := "runtime.interequalVal"
		if argT.IsEmptyInterface() {
			sym = "runtime.nilinterequalVal"
		}
		xTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
		xData := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", x)
		yTab := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
		yData := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, int64(fl.tl.ifaceDataFieldIdx), "", y)
		eq := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, 0, sym, xTab, xData, yTab, yData)
		fl.lirFn.Value(eq).AddFlags(lir.FlagNoUnwind)
		if v.Op() == goir.OpCmpNE {
			one := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
			eq = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, fl.tl.i1T, 0, "", eq, one)
		}
		fl.valMap[v.ID()] = eq
		return nil
	}

	if isFloatTypeKind(k) {
		var pred int64
		switch v.Op() {
		case goir.OpCmpEQ:
			pred = lir.FCmpOEQ
		case goir.OpCmpNE:
			pred = lir.FCmpONE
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

func (fl *funcLowerer) lowerConvert(v goir.Value) error {
	srcGo := v.Arg(0)
	srcT := srcGo.Type()
	dstT := v.Type()
	if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		dstT = resTypes[0]
	}
	src := fl.getVal(v.ArgID(0))
	dstPhys, err := fl.tl.lowerSSAType(dstT.ID())
	if err != nil {
		return err
	}
	srcPhys := fl.lirFn.Value(src).TypeID
	sk, dk := srcT.Kind(), dstT.Kind()

	// String <-> []byte / []rune / int -> string conversions.
	if sk == goir.TypeString && dk == goir.TypeSlice {
		sPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		sLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.stringtoslicebyte", sPtr, sLen)
		fl.markSafepoint(newPtr, nil)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, sLen)
		s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, sLen)
		fl.registerGCRoot(s3, dstT.ID())
		fl.bindSingleOrTuple(v, s3)
		return nil
	}
	if sk == goir.TypeSlice && dk == goir.TypeString {
		bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.slicebytetostring", bPtr, bLen)
		fl.markSafepoint(newPtr, nil)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, bLen)
		fl.registerGCRoot(s2, dstT.ID())
		fl.bindSingleOrTuple(v, s2)
		return nil
	}
	if isIntTypeKind(sk) && dk == goir.TypeString {
		r64 := fl.coerceToI64(srcGo, src, isSignedIntKind(sk))
		outLenPtr := fl.preWordSlot[v.ID()]
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.intstring", r64, outLenPtr)
		fl.markSafepoint(newPtr, nil)
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outLenPtr)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, newLen)
		fl.registerGCRoot(s2, dstT.ID())
		fl.bindSingleOrTuple(v, s2)
		return nil
	}

	// Pointer <-> Pointer (same PhysPtr).
	if srcPhys == fl.tl.ptrT && dstPhys == fl.tl.ptrT {
		fl.valMap[v.ID()] = src
		return nil
	}

	// Pointer -> Integer (uintptr): record pointer provenance for KeepAlive / uintptrescapes.
	if srcPhys == fl.tl.ptrT && isIntTypeKind(dk) {
		var lid ssa.ValueID
		if fl.tl.wordSize == 8 && fl.tl.addrSize == 4 && intBitWidth(dk, fl.tl.wordSize) == 64 {
			p32 := fl.lirFn.AddValue(fl.curBlk, lir.OpPtrToInt, fl.tl.i32T, 0, "", src)
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, dstPhys, 0, "", p32)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpPtrToInt, dstPhys, 0, "", src)
		}
		if fl.meta.rootInput.GCRoots[src] {
			fl.uintptrBaseOf[lid] = src
		} else if base, ok := fl.meta.rootInput.BaseOf[src]; ok {
			fl.uintptrBaseOf[lid] = base
		}
		fl.valMap[v.ID()] = lid
		return nil
	}

	// Integer -> Pointer.
	if isIntTypeKind(sk) && dstPhys == fl.tl.ptrT {
		in := src
		if fl.tl.wordSize == 8 && fl.tl.addrSize == 4 && intBitWidth(sk, fl.tl.wordSize) == 64 {
			in = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, fl.tl.i32T, 0, "", src)
		}
		lid := fl.lirFn.AddValue(fl.curBlk, lir.OpIntToPtr, fl.tl.ptrT, 0, "", in)
		if base, ok := fl.uintptrBaseOf[src]; ok {
			fl.registerBaseOf(lid, base)
		}
		fl.valMap[v.ID()] = lid
		return nil
	}

	// Int/Bool <-> Int.
	if (isIntTypeKind(sk) || sk == goir.TypeBool) && isIntTypeKind(dk) {
		sw := intBitWidth(sk, fl.tl.wordSize)
		dw := intBitWidth(dk, fl.tl.wordSize)
		var lid ssa.ValueID
		switch {
		case sw == dw:
			lid = src
		case sw < dw:
			if isSignedIntKind(sk) {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, dstPhys, 0, "", src)
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, dstPhys, 0, "", src)
			}
		default:
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", src)
		}
		fl.valMap[v.ID()] = lid
		return nil
	}

	// Float <-> Float.
	if isFloatTypeKind(sk) && isFloatTypeKind(dk) {
		var lid ssa.ValueID
		switch {
		case sk == dk:
			lid = src
		case sk == goir.TypeFloat32 && dk == goir.TypeFloat64:
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, dstPhys, 0, "", src)
		default:
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFPTrunc, dstPhys, 0, "", src)
		}
		fl.valMap[v.ID()] = lid
		return nil
	}

	// Int -> Float.
	if isIntTypeKind(sk) && isFloatTypeKind(dk) {
		if isSignedIntKind(sk) {
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpSIToFP, dstPhys, 0, "", src)
		} else {
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpUIToFP, dstPhys, 0, "", src)
		}
		return nil
	}

	// Float -> Int.
	// Sub-64-bit conversions go through int64 first to match Go's wraparound
	// semantics without triggering LLVM fptosi/fptoui poison on overflow or
	// negative-to-unsigned casts (e.g. uint32(float32(-1.1)) == 0xffffffff).
	if isFloatTypeKind(sk) && isIntTypeKind(dk) {
		dw := intBitWidth(dk, fl.tl.wordSize)
		if dw < 64 {
			i64Val := fl.lirFn.AddValue(fl.curBlk, lir.OpFPToSI, fl.tl.i64T, 0, "", src)
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", i64Val)
			return nil
		}
		if isSignedIntKind(dk) {
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpFPToSI, dstPhys, 0, "", src)
		} else {
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpFPToUI, dstPhys, 0, "", src)
		}
		return nil
	}

	if srcPhys == dstPhys {
		fl.valMap[v.ID()] = src
		return nil
	}
	fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, dstPhys, 0, "", src)
	return nil
}
