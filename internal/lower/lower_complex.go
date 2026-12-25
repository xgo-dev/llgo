package lower

import (
	"fmt"
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func isComplexTypeKind(k goir.TypeKind) bool {
	return k == goir.TypeComplex64 || k == goir.TypeComplex128
}

func (fl *funcLowerer) complexElemType(k goir.TypeKind) lir.TypeID {
	if k == goir.TypeComplex64 {
		return fl.tl.f32T
	}
	return fl.tl.f64T
}

func (fl *funcLowerer) packComplex(blk ssa.BlockID, physT lir.TypeID, re, im ssa.ValueID) ssa.ValueID {
	z := fl.lirFn.AddValue(blk, lir.OpConstZero, physT, 0, "")
	c1 := fl.lirFn.AddValue(blk, lir.OpInsertValue, physT, 0, "", z, re)
	return fl.lirFn.AddValue(blk, lir.OpInsertValue, physT, 1, "", c1, im)
}

func (fl *funcLowerer) lowerComplexNeg(physT lir.TypeID, x ssa.ValueID, k goir.TypeKind) ssa.ValueID {
	elemT := fl.complexElemType(k)
	re := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 0, "", x)
	im := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 1, "", x)
	negRe := fl.lirFn.AddValue(fl.curBlk, lir.OpFNeg, elemT, 0, "", re)
	negIm := fl.lirFn.AddValue(fl.curBlk, lir.OpFNeg, elemT, 0, "", im)
	return fl.packComplex(fl.curBlk, physT, negRe, negIm)
}

func (fl *funcLowerer) lowerComplexBinaryArith(v goir.Value, physT lir.TypeID, x, y ssa.ValueID, k goir.TypeKind) (ssa.ValueID, error) {
	elemT := fl.complexElemType(k)
	a := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 0, "", x)
	b := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 1, "", x)
	c := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 0, "", y)
	d := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, elemT, 1, "", y)

	switch v.Op() {
	case goir.OpAdd:
		re := fl.lirFn.AddValue(fl.curBlk, lir.OpFAdd, elemT, 0, "", a, c)
		im := fl.lirFn.AddValue(fl.curBlk, lir.OpFAdd, elemT, 0, "", b, d)
		return fl.packComplex(fl.curBlk, physT, re, im), nil

	case goir.OpSub:
		re := fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, elemT, 0, "", a, c)
		im := fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, elemT, 0, "", b, d)
		return fl.packComplex(fl.curBlk, physT, re, im), nil

	case goir.OpMul:
		ac := fl.lirFn.AddValue(fl.curBlk, lir.OpFMul, elemT, 0, "", a, c)
		bd := fl.lirFn.AddValue(fl.curBlk, lir.OpFMul, elemT, 0, "", b, d)
		re := fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, elemT, 0, "", ac, bd)
		ad := fl.lirFn.AddValue(fl.curBlk, lir.OpFMul, elemT, 0, "", a, d)
		bc := fl.lirFn.AddValue(fl.curBlk, lir.OpFMul, elemT, 0, "", b, c)
		im := fl.lirFn.AddValue(fl.curBlk, lir.OpFAdd, elemT, 0, "", ad, bc)
		return fl.packComplex(fl.curBlk, physT, re, im), nil

	case goir.OpDiv:
		return fl.lowerComplexDiv(physT, a, b, c, d, k), nil
	default:
		return ssa.NoValue, fmt.Errorf("lower: unsupported complex binary op %s in %s", v.Op(), fl.goFn.Sym())
	}
}

// lowerComplexDiv lowers complex64/complex128 division using Smith's Algorithm 116
// with Go's C99 Annex G.5.1 Inf/NaN/zero fixup (matching runtime.complex128div).
// complex64 operands are promoted to float64 for the scaled division and truncated
// back to float32, matching Go's compiler and avoiding float32 denominator overflow.
func (fl *funcLowerer) lowerComplexDiv(physT lir.TypeID, a, b, c, d ssa.ValueID, k goir.TypeKind) ssa.ValueID {
	f64 := fl.tl.f64T
	i1 := fl.tl.i1T

	if k == goir.TypeComplex64 {
		a = fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, f64, 0, "", a)
		b = fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, f64, 0, "", b)
		c = fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, f64, 0, "", c)
		d = fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, f64, 0, "", d)
	}

	absC := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, f64, 0, "llvm.fabs.f64", c)
	absD := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, f64, 0, "llvm.fabs.f64", d)
	ge := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, i1, lir.FCmpOGE, "", absC, absD)

	bCase1 := fl.lirFn.AddBlock()
	bCase2 := fl.lirFn.AddBlock()
	bMerge := fl.lirFn.AddBlock()
	bFixup := fl.lirFn.AddBlock()
	bDone := fl.lirFn.AddBlock()

	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{ge}, []ssa.BlockID{bCase1, bCase2})

	// Case 1: |c| >= |d|
	r1 := fl.lirFn.AddValue(bCase1, lir.OpFDiv, f64, 0, "", d, c)
	r1d := fl.lirFn.AddValue(bCase1, lir.OpFMul, f64, 0, "", r1, d)
	denom1 := fl.lirFn.AddValue(bCase1, lir.OpFAdd, f64, 0, "", c, r1d)
	br1 := fl.lirFn.AddValue(bCase1, lir.OpFMul, f64, 0, "", b, r1)
	eNum1 := fl.lirFn.AddValue(bCase1, lir.OpFAdd, f64, 0, "", a, br1)
	e1 := fl.lirFn.AddValue(bCase1, lir.OpFDiv, f64, 0, "", eNum1, denom1)
	ar1 := fl.lirFn.AddValue(bCase1, lir.OpFMul, f64, 0, "", a, r1)
	fNum1 := fl.lirFn.AddValue(bCase1, lir.OpFSub, f64, 0, "", b, ar1)
	f1 := fl.lirFn.AddValue(bCase1, lir.OpFDiv, f64, 0, "", fNum1, denom1)
	fl.lirFn.SetBlock(bCase1, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// Case 2: |c| < |d| (or either is NaN)
	r2 := fl.lirFn.AddValue(bCase2, lir.OpFDiv, f64, 0, "", c, d)
	r2c := fl.lirFn.AddValue(bCase2, lir.OpFMul, f64, 0, "", r2, c)
	denom2 := fl.lirFn.AddValue(bCase2, lir.OpFAdd, f64, 0, "", d, r2c)
	ar2 := fl.lirFn.AddValue(bCase2, lir.OpFMul, f64, 0, "", a, r2)
	eNum2 := fl.lirFn.AddValue(bCase2, lir.OpFAdd, f64, 0, "", ar2, b)
	e2 := fl.lirFn.AddValue(bCase2, lir.OpFDiv, f64, 0, "", eNum2, denom2)
	br2 := fl.lirFn.AddValue(bCase2, lir.OpFMul, f64, 0, "", b, r2)
	fNum2 := fl.lirFn.AddValue(bCase2, lir.OpFSub, f64, 0, "", br2, a)
	f2 := fl.lirFn.AddValue(bCase2, lir.OpFDiv, f64, 0, "", fNum2, denom2)
	fl.lirFn.SetBlock(bCase2, lir.BlockPlain, nil, []ssa.BlockID{bMerge})

	// Merge Smith's result and test cold Inf/NaN/zero fixup condition: isNaN(e) && isNaN(f).
	e0 := fl.lirFn.AddValue(bMerge, lir.OpPhi, f64, 0, "", e1, e2)
	f0 := fl.lirFn.AddValue(bMerge, lir.OpPhi, f64, 0, "", f1, f2)
	eNaN := fl.lirFn.AddValue(bMerge, lir.OpFCmp, i1, lir.FCmpUNO, "", e0, e0)
	fNaN := fl.lirFn.AddValue(bMerge, lir.OpFCmp, i1, lir.FCmpUNO, "", f0, f0)
	bothNaN := fl.lirFn.AddValue(bMerge, lir.OpAnd, i1, 0, "", eNaN, fNaN)
	fl.lirFn.SetBlock(bMerge, lir.BlockIf, []ssa.ValueID{bothNaN}, []ssa.BlockID{bFixup, bDone})

	// Cold fixup block matching Go's runtime.complex128div C99 Annex G.5.1 switch:
	//   case m == 0 && (!isNaN(a) || !isNaN(b)):
	//       e, f = copysign(+Inf, c)*a, copysign(+Inf, c)*b
	//   case (isInf(a) || isInf(b)) && isFinite(c) && isFinite(d):
	//       a1, b1 = inf2one(a), inf2one(b)
	//       e, f = +Inf*(a1*c + b1*d), +Inf*(b1*c - a1*d)
	//   case (isInf(c) || isInf(d)) && isFinite(a) && isFinite(b):
	//       c1, d1 = inf2one(c), inf2one(d)
	//       e, f = 0*(a*c1 + b*d1), 0*(b*c1 - a*d1)
	cZero := fl.lirFn.AddValue(bFixup, lir.OpConstFloat, f64, int64(math.Float64bits(0.0)), "")
	cOne := fl.lirFn.AddValue(bFixup, lir.OpConstFloat, f64, int64(math.Float64bits(1.0)), "")
	cInf := fl.lirFn.AddValue(bFixup, lir.OpConstFloat, f64, int64(math.Float64bits(math.Inf(1))), "")

	absA := fl.lirFn.AddValue(bFixup, lir.OpLLVMIntrinsic, f64, 0, "llvm.fabs.f64", a)
	absB := fl.lirFn.AddValue(bFixup, lir.OpLLVMIntrinsic, f64, 0, "llvm.fabs.f64", b)

	aInf := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOEQ, "", absA, cInf)
	bInf := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOEQ, "", absB, cInf)
	cInfC := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOEQ, "", absC, cInf)
	dInfC := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOEQ, "", absD, cInf)

	aFin := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOLT, "", absA, cInf)
	bFin := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOLT, "", absB, cInf)
	cFin := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOLT, "", absC, cInf)
	dFin := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOLT, "", absD, cInf)

	inf2one := func(x, xIsInf ssa.ValueID) ssa.ValueID {
		g := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", xIsInf, cOne, cZero)
		return fl.lirFn.AddValue(bFixup, lir.OpLLVMIntrinsic, f64, 0, "llvm.copysign.f64", g, x)
	}

	// Branch 3: (isInf(c) || isInf(d)) && isFinite(a) && isFinite(b)
	cdInf := fl.lirFn.AddValue(bFixup, lir.OpOr, i1, 0, "", cInfC, dInfC)
	abFin := fl.lirFn.AddValue(bFixup, lir.OpAnd, i1, 0, "", aFin, bFin)
	cond3 := fl.lirFn.AddValue(bFixup, lir.OpAnd, i1, 0, "", cdInf, abFin)
	c1 := inf2one(c, cInfC)
	d1 := inf2one(d, dInfC)
	ac1 := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", a, c1)
	bd1 := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", b, d1)
	e3Sum := fl.lirFn.AddValue(bFixup, lir.OpFAdd, f64, 0, "", ac1, bd1)
	e3 := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", cZero, e3Sum)
	bc1 := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", b, c1)
	ad1 := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", a, d1)
	f3Diff := fl.lirFn.AddValue(bFixup, lir.OpFSub, f64, 0, "", bc1, ad1)
	f3 := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", cZero, f3Diff)

	// Branch 2: (isInf(a) || isInf(b)) && isFinite(c) && isFinite(d)
	abInf := fl.lirFn.AddValue(bFixup, lir.OpOr, i1, 0, "", aInf, bInf)
	cdFin := fl.lirFn.AddValue(bFixup, lir.OpAnd, i1, 0, "", cFin, dFin)
	cond2 := fl.lirFn.AddValue(bFixup, lir.OpAnd, i1, 0, "", abInf, cdFin)
	a1 := inf2one(a, aInf)
	b1 := inf2one(b, bInf)
	a1c := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", a1, c)
	b1d := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", b1, d)
	e2Sum := fl.lirFn.AddValue(bFixup, lir.OpFAdd, f64, 0, "", a1c, b1d)
	e2Fix := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", cInf, e2Sum)
	b1c := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", b1, c)
	a1d := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", a1, d)
	f2Diff := fl.lirFn.AddValue(bFixup, lir.OpFSub, f64, 0, "", b1c, a1d)
	f2Fix := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", cInf, f2Diff)

	// Branch 1: m == 0 && (!isNaN(a) || !isNaN(b))
	cEq0 := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOEQ, "", c, cZero)
	dEq0 := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpOEQ, "", d, cZero)
	mZero := fl.lirFn.AddValue(bFixup, lir.OpAnd, i1, 0, "", cEq0, dEq0)
	aOrd := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpORD, "", a, a)
	bOrd := fl.lirFn.AddValue(bFixup, lir.OpFCmp, i1, lir.FCmpORD, "", b, b)
	anyOrd := fl.lirFn.AddValue(bFixup, lir.OpOr, i1, 0, "", aOrd, bOrd)
	cond1 := fl.lirFn.AddValue(bFixup, lir.OpAnd, i1, 0, "", mZero, anyOrd)
	signedInf := fl.lirFn.AddValue(bFixup, lir.OpLLVMIntrinsic, f64, 0, "llvm.copysign.f64", cInf, c)
	e1Fix := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", signedInf, a)
	f1Fix := fl.lirFn.AddValue(bFixup, lir.OpFMul, f64, 0, "", signedInf, b)

	// Combine branches in exact Go switch priority: Branch 1 > Branch 2 > Branch 3 > (e0, f0).
	eSel3 := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", cond3, e3, e0)
	fSel3 := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", cond3, f3, f0)
	eSel2 := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", cond2, e2Fix, eSel3)
	fSel2 := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", cond2, f2Fix, fSel3)
	eFix := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", cond1, e1Fix, eSel2)
	fFix := fl.lirFn.AddValue(bFixup, lir.OpSelect, f64, 0, "", cond1, f1Fix, fSel2)
	fl.lirFn.SetBlock(bFixup, lir.BlockPlain, nil, []ssa.BlockID{bDone})

	// Done: predecessors in SetBlock order are bMerge (fast path) and bFixup (cold path).
	eRes := fl.lirFn.AddValue(bDone, lir.OpPhi, f64, 0, "", e0, eFix)
	fRes := fl.lirFn.AddValue(bDone, lir.OpPhi, f64, 0, "", f0, fFix)
	fl.curBlk = bDone

	if k == goir.TypeComplex64 {
		eRes = fl.lirFn.AddValue(fl.curBlk, lir.OpFPTrunc, fl.tl.f32T, 0, "", eRes)
		fRes = fl.lirFn.AddValue(fl.curBlk, lir.OpFPTrunc, fl.tl.f32T, 0, "", fRes)
	}
	return fl.packComplex(fl.curBlk, physT, eRes, fRes)
}
