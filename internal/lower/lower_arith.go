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
	if isComplexTypeKind(k) {
		lid, err := fl.lowerComplexBinaryArith(v, physT, x, y, k)
		if err != nil {
			return err
		}
		fl.valMap[v.ID()] = lid
		return nil
	}
	isFloat := isFloatTypeKind(k)
	isSigned := isSignedIntKind(k)

	var lid ssa.ValueID
	switch v.Op() {
	case goir.OpAdd:
		if isFloat {
			if fused, ok := fl.tryLowerFMA(v, physT, k, false); ok {
				lid = fused
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFAdd, physT, 0, "", x, y)
				fl.lirFn.Value(lid).AddFlags(lir.FlagContract)
			}
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpIAdd, physT, 0, "", x, y)
		}
	case goir.OpSub:
		if isFloat {
			if fused, ok := fl.tryLowerFMA(v, physT, k, true); ok {
				lid = fused
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, physT, 0, "", x, y)
				fl.lirFn.Value(lid).AddFlags(lir.FlagContract)
			}
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpISub, physT, 0, "", x, y)
		}
	case goir.OpMul:
		if isFloat {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFMul, physT, 0, "", x, y)
			fl.lirFn.Value(lid).AddFlags(lir.FlagContract)
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpIMul, physT, 0, "", x, y)
		}
	case goir.OpDiv:
		if isFloat {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpFDiv, physT, 0, "", x, y)
		} else {
			lid = fl.lowerIntDivRem(v, physT, x, y, k, isSigned, false)
		}
	case goir.OpRem:
		lid = fl.lowerIntDivRem(v, physT, x, y, k, isSigned, true)
	case goir.OpAnd:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, physT, 0, "", x, y)
	case goir.OpOr:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpOr, physT, 0, "", x, y)
	case goir.OpXor:
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpXor, physT, 0, "", x, y)
	case goir.OpShl:
		lid = fl.lowerIntShift(v, physT, x, y, k, false, false)
	case goir.OpShr:
		lid = fl.lowerIntShift(v, physT, x, y, k, true, isSigned)
	case goir.OpAndNot:
		allOnes := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, -1, "")
		invY := fl.lirFn.AddValue(fl.curBlk, lir.OpXor, physT, 0, "", y, allOnes)
		lid = fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, physT, 0, "", x, invY)
	}
	fl.valMap[v.ID()] = lid
	return nil
}

func (fl *funcLowerer) goirUseCount(id ssa.ValueID) int {
	if fl.goUseCounts == nil {
		counts := make([]int, fl.goFn.NumValues())
		for bi := range fl.goFn.NumBlocks() {
			b := fl.goFn.BlockAt(bi)
			for vi := range b.NumValues() {
				val := b.Value(vi)
				for ai := range val.NumArgs() {
					if aid := int(val.ArgID(ai)); aid >= 0 && aid < len(counts) {
						counts[aid]++
					}
				}
			}
			for ci := range b.NumControls() {
				if cid := int(b.Control(ci)); cid >= 0 && cid < len(counts) {
					counts[cid]++
				}
			}
		}
		fl.goUseCounts = counts
	}
	if int(id) < 0 || int(id) >= len(fl.goUseCounts) {
		return 0
	}
	return fl.goUseCounts[id]
}

// tryLowerFMA contracts a single-use same-block float OpMul directly feeding
// OpAdd or OpSub into llvm.fmuladd.{f32,f64} per Go 1.20+ FP contraction rules.
// Explicit float64(...)/float32(...) conversions remain OpConvert (lowered to
// llvm.arithmetic.fence), so they never match OpMul and never contract.
func (fl *funcLowerer) tryLowerFMA(v goir.Value, physT lir.TypeID, k goir.TypeKind, isSub bool) (ssa.ValueID, bool) {
	intrName := "llvm.fmuladd.f64"
	if k == goir.TypeFloat32 {
		intrName = "llvm.fmuladd.f32"
	} else if k != goir.TypeFloat64 {
		return ssa.NoValue, false
	}
	matchMul := func(argID ssa.ValueID) (ssa.ValueID, ssa.ValueID, bool) {
		mv := fl.goFn.Value(argID)
		if mv.Op() != goir.OpMul || mv.Type().Kind() != k || mv.BlockID() != v.BlockID() || mv.NumArgs() != 2 {
			return ssa.NoValue, ssa.NoValue, false
		}
		if fl.goirUseCount(argID) != 1 {
			return ssa.NoValue, ssa.NoValue, false
		}
		a, okA := fl.valMap[mv.ArgID(0)]
		b, okB := fl.valMap[mv.ArgID(1)]
		if !okA || !okB {
			return ssa.NoValue, ssa.NoValue, false
		}
		return a, b, true
	}

	if !isSub {
		if a, b, ok := matchMul(v.ArgID(1)); ok {
			c := fl.getVal(v.ArgID(0))
			return fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, physT, 0, intrName, a, b, c), true
		}
		if a, b, ok := matchMul(v.ArgID(0)); ok {
			c := fl.getVal(v.ArgID(1))
			return fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, physT, 0, intrName, a, b, c), true
		}
		return ssa.NoValue, false
	}
	if a, b, ok := matchMul(v.ArgID(1)); ok {
		negA := fl.lirFn.AddValue(fl.curBlk, lir.OpFNeg, physT, 0, "", a)
		c := fl.getVal(v.ArgID(0))
		return fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, physT, 0, intrName, negA, b, c), true
	}
	if a, b, ok := matchMul(v.ArgID(0)); ok {
		negC := fl.lirFn.AddValue(fl.curBlk, lir.OpFNeg, physT, 0, "", fl.getVal(v.ArgID(1)))
		return fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, physT, 0, intrName, a, b, negC), true
	}
	return ssa.NoValue, false
}

func signExtendConst(val int64, width int64) int64 {
	if width <= 0 || width >= 64 {
		return val
	}
	shift := uint(64 - width)
	return (val << shift) >> shift
}

func maskConst(val int64, width int64) uint64 {
	if width <= 0 || width >= 64 {
		return uint64(val)
	}
	return uint64(val) & ((uint64(1) << uint(width)) - 1)
}

func (fl *funcLowerer) finishPanicBlock(bPanic ssa.BlockID, pCall ssa.ValueID, src goir.Value) {
	fl.setValDebug(pCall, src)
	fl.lirFn.Value(pCall).AddFlags(lir.FlagCold)
	if fl.hasDefer {
		fl.markSafepoint(pCall, nil)
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bPanic, lir.BlockInvoke, []ssa.ValueID{pCall}, []ssa.BlockID{bNorm, bLPad})
		fl.lirFn.SetBlock(bNorm, lir.BlockUnreachable, nil, nil)
		ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
		fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		fl.routeUnwindToDeferDrain(bLPad, ex)
	} else {
		fl.lirFn.SetBlock(bPanic, lir.BlockUnreachable, nil, nil)
	}
}

func (fl *funcLowerer) emitPanicGuard(cond ssa.ValueID, sym string, src goir.Value) {
	if fl.lirFn.Value(cond).Op != lir.OpConstInt {
		fl.lirFn.Value(cond).AddFlags(lir.FlagUnlikely)
	}
	bPanic := fl.lirFn.AddBlock()
	bCont := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bPanic, bCont})

	pCall := fl.lirFn.AddValue(bPanic, lir.OpCall, fl.tl.voidT, 0, sym)
	fl.finishPanicBlock(bPanic, pCall, src)
	fl.curBlk = bCont
}

// lowerIntDivRem lowers integer OpDiv/OpRem honoring Go spec guards so LLVM
// never sees UB/poison or hardware SIGFPE:
//  1. Division/remainder by zero traps via runtime.panicdivide.
//  2. Signed MinInt / -1 wraps to MinInt (computed via -x) and MinInt % -1 == 0.
func (fl *funcLowerer) lowerIntDivRem(v goir.Value, physT lir.TypeID, x, y ssa.ValueID, k goir.TypeKind, isSigned, isRem bool) ssa.ValueID {
	w := intBitWidth(k, fl.tl.wordSize)
	yGo := v.Arg(1)
	yIsConst := yGo.Op() == goir.OpConstInt
	var ySigned int64
	var yUnsigned uint64
	if yIsConst {
		ySigned = signExtendConst(yGo.AuxInt(), w)
		yUnsigned = maskConst(yGo.AuxInt(), w)
	}

	// 1. Guard division/remainder by zero unless divisor is a non-zero constant.
	if !yIsConst || yUnsigned == 0 {
		zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
		isZero := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", y, zero)
		fl.emitPanicGuard(isZero, "runtime.panicdivide", v)
	}

	if !isSigned {
		if isRem {
			return fl.lirFn.AddValue(fl.curBlk, lir.OpURem, physT, 0, "", x, y)
		}
		return fl.lirFn.AddValue(fl.curBlk, lir.OpUDiv, physT, 0, "", x, y)
	}

	// 2. Signed divisor == -1 fast-path or branchless guard against MinInt / -1 UB.
	if yIsConst {
		if ySigned == -1 {
			zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
			if isRem {
				return zero
			}
			return fl.lirFn.AddValue(fl.curBlk, lir.OpISub, physT, 0, "", zero, x)
		}
		if isRem {
			return fl.lirFn.AddValue(fl.curBlk, lir.OpSRem, physT, 0, "", x, y)
		}
		return fl.lirFn.AddValue(fl.curBlk, lir.OpSDiv, physT, 0, "", x, y)
	}

	negOne := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, -1, "")
	one := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 1, "")
	zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
	isNegOne := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", y, negOne)
	// Replace -1 with 1 before sdiv/srem so LLVM never observes MinInt / -1 UB or SIGFPE.
	safeY := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, physT, 0, "", isNegOne, one, y)
	if isRem {
		r := fl.lirFn.AddValue(fl.curBlk, lir.OpSRem, physT, 0, "", x, safeY)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, physT, 0, "", isNegOne, zero, r)
	}
	q := fl.lirFn.AddValue(fl.curBlk, lir.OpSDiv, physT, 0, "", x, safeY)
	negX := fl.lirFn.AddValue(fl.curBlk, lir.OpISub, physT, 0, "", zero, x)
	return fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, physT, 0, "", isNegOne, negX, q)
}

// lowerIntShift lowers integer OpShl/OpShr honoring Go's shift semantics:
//  1. Negative signed shift counts panic at run time via runtime.panicshift.
//  2. Non-negative overshifts (shift >= W) yield 0 for shl/lshr and sign-bit
//     fill x >> (W-1) for signed ashr.
//  3. Operand bitwidths match so LLVM never produces shift poison.
func (fl *funcLowerer) lowerIntShift(v goir.Value, physT lir.TypeID, x, y ssa.ValueID, k goir.TypeKind, isRight, isSigned bool) ssa.ValueID {
	w := intBitWidth(k, fl.tl.wordSize)
	yGo := v.Arg(1)
	yk := yGo.Type().Kind()
	yw := intBitWidth(yk, fl.tl.wordSize)
	ySigned := isSignedIntKind(yk)

	// Constant shift amount: panic on negative signed count, fold overshift, or
	// emit a poison-free constant shift directly.
	if yGo.Op() == goir.OpConstInt {
		amt := yGo.AuxInt()
		var overshift bool
		if ySigned {
			sAmt := signExtendConst(amt, yw)
			if sAmt < 0 {
				always := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
				fl.emitPanicGuard(always, "runtime.panicshift", v)
				return fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
			}
			overshift = sAmt >= w
			amt = sAmt
		} else {
			uAmt := maskConst(amt, yw)
			overshift = uAmt >= uint64(w)
			amt = int64(uAmt)
		}
		if overshift {
			if isRight && isSigned {
				maxShift := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, w-1, "")
				return fl.lirFn.AddValue(fl.curBlk, lir.OpAShr, physT, 0, "", x, maxShift)
			}
			return fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
		}
		cAmt := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, amt, "")
		if !isRight {
			return fl.lirFn.AddValue(fl.curBlk, lir.OpShl, physT, 0, "", x, cAmt)
		}
		if isSigned {
			return fl.lirFn.AddValue(fl.curBlk, lir.OpAShr, physT, 0, "", x, cAmt)
		}
		return fl.lirFn.AddValue(fl.curBlk, lir.OpLShr, physT, 0, "", x, cAmt)
	}

	// Dynamic shift amount: guard negative signed shift count before overshift clamp.
	yPhys := fl.lirFn.Value(y).TypeID
	if ySigned {
		zeroY := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, yPhys, 0, "")
		isNeg := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpSLT, "", y, zeroY)
		fl.emitPanicGuard(isNeg, "runtime.panicshift", v)
	}

	// Compare unsigned y < W at max(W, yW) width BEFORE truncation.
	cmpT := physT
	yCmp := y
	if yw > w {
		cmpT = yPhys
	} else if yw < w {
		if ySigned {
			yCmp = fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, physT, 0, "", y)
		} else {
			yCmp = fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, physT, 0, "", y)
		}
	}
	wConst := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, cmpT, w, "")
	inRange := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpULT, "", yCmp, wConst)

	// Coerce y to x's physical type physT.
	yAsX := y
	switch {
	case yw < w:
		yAsX = yCmp
	case yw > w:
		yAsX = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, physT, 0, "", y)
	}

	if isRight && isSigned {
		maxShift := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, w-1, "")
		clamped := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, physT, 0, "", inRange, yAsX, maxShift)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpAShr, physT, 0, "", x, clamped)
	}
	zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, physT, 0, "")
	clamped := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, physT, 0, "", inRange, yAsX, zero)
	var shifted ssa.ValueID
	if !isRight {
		shifted = fl.lirFn.AddValue(fl.curBlk, lir.OpShl, physT, 0, "", x, clamped)
	} else {
		shifted = fl.lirFn.AddValue(fl.curBlk, lir.OpLShr, physT, 0, "", x, clamped)
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, physT, 0, "", inRange, shifted, zero)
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
		if isComplexTypeKind(k) {
			lid = fl.lowerComplexNeg(physT, x, k)
		} else if isFloatTypeKind(k) {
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
		fl.registerBaseOf(sPtr, src)
		sLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
		var newPtr, outLen ssa.ValueID
		if dstT.Elem().Kind() == goir.TypeInt32 {
			outLenPtr := fl.preWordSlot[v.ID()]
			newPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.stringtoslicerune", sPtr, sLen, outLenPtr)
			fl.setValDebug(newPtr, v)
			fl.markSafepoint(newPtr, nil)
			fl.wrapDeferInvokeIfNeeded(newPtr)
			outLen = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outLenPtr)
		} else if v.HasFlag(goir.FlagDStack) {
			// Zero-copy read-only string -> []byte view proved non-escaping & unmutated by escape.
			// Preserve Go's non-nil invariant for []byte("") when the source string has a nil pointer.
			nullPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
			isNil := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", sPtr, nullPtr)
			zeroBase := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "runtime.gcZeroBase")
			newPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, fl.tl.ptrT, 0, "", isNil, zeroBase, sPtr)
			outLen = sLen
		} else {
			newPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.stringtoslicebyte", sPtr, sLen)
			fl.lirFn.Value(newPtr).AddFlags(lir.FlagNoUnwind)
			fl.markSafepoint(newPtr, nil)
			outLen = sLen
		}
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.sliceHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 1, "", s1, outLen)
		s3 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.sliceHdrT, 2, "", s2, outLen)
		if v.HasFlag(goir.FlagDStack) && dstT.Elem().Kind() != goir.TypeInt32 {
			fl.registerBaseOf(s3, src)
		}
		fl.registerGCRoot(s3, dstT.ID())
		fl.bindSingleOrTuple(v, s3)
		return nil
	}
	if sk == goir.TypeSlice && dk == goir.TypeString {
		bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		fl.registerBaseOf(bPtr, src)
		bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
		var newPtr, outLen ssa.ValueID
		if srcT.Elem().Kind() == goir.TypeInt32 {
			outLenPtr := fl.preWordSlot[v.ID()]
			newPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.slicerunetostring", bPtr, bLen, outLenPtr)
			fl.setValDebug(newPtr, v)
			fl.markSafepoint(newPtr, nil)
			fl.wrapDeferInvokeIfNeeded(newPtr)
			outLen = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outLenPtr)
		} else if v.HasFlag(goir.FlagDStack) {
			// Zero-copy temporary []byte -> string view proved safe by escape.
			newPtr = bPtr
			outLen = bLen
		} else {
			newPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.slicebytetostring", bPtr, bLen)
			fl.lirFn.Value(newPtr).AddFlags(lir.FlagNoUnwind)
			fl.markSafepoint(newPtr, nil)
			outLen = bLen
		}
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, outLen)
		if v.HasFlag(goir.FlagDStack) && srcT.Elem().Kind() != goir.TypeInt32 {
			fl.registerBaseOf(s2, src)
		}
		fl.registerGCRoot(s2, dstT.ID())
		fl.bindSingleOrTuple(v, s2)
		return nil
	}
	if isIntTypeKind(sk) && dk == goir.TypeString {
		r64 := fl.coerceToI64(srcGo, src, isSignedIntKind(sk))
		outLenPtr := fl.preWordSlot[v.ID()]
		newPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.intstring", r64, outLenPtr)
		fl.lirFn.Value(newPtr).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(newPtr, nil)
		newLen := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.wordT, fl.tl.wordSize, "", outLenPtr)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, fl.tl.strHdrT, 0, "")
		s1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 0, "", z, newPtr)
		s2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, fl.tl.strHdrT, 1, "", s1, newLen)
		fl.registerGCRoot(s2, dstT.ID())
		fl.bindSingleOrTuple(v, s2)
		return nil
	}

	// Go 1.17+ slice -> *[N]T and Go 1.20+ slice -> [N]T conversions.
	if sk == goir.TypeSlice && dk == goir.TypePointer && dstT.Elem().Kind() == goir.TypeArray {
		bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
		if arrLen := dstT.Elem().ArrayLen(); arrLen > 0 {
			need := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, arrLen, "")
			oob := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpULT, "", bLen, need)
			fl.lirFn.Value(oob).AddFlags(lir.FlagUnlikely)
			bTrap := fl.lirFn.AddBlock()
			bOK := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
			chk := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.panicSliceConvert", bLen, need)
			fl.finishPanicBlock(bTrap, chk, v)
			fl.curBlk = bOK
		}
		fl.registerBaseOf(bPtr, src)
		fl.bindSingleOrTuple(v, bPtr)
		return nil
	}
	if sk == goir.TypeSlice && dk == goir.TypeArray {
		bPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", src)
		fl.registerBaseOf(bPtr, src)
		bLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, 1, "", src)
		if arrLen := dstT.ArrayLen(); arrLen > 0 {
			need := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, arrLen, "")
			oob := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpULT, "", bLen, need)
			fl.lirFn.Value(oob).AddFlags(lir.FlagUnlikely)
			bTrap := fl.lirFn.AddBlock()
			bOK := fl.lirFn.AddBlock()
			fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{oob}, []ssa.BlockID{bTrap, bOK})
			chk := fl.lirFn.AddValue(bTrap, lir.OpCall, fl.tl.voidT, 0, "runtime.panicSliceConvert", bLen, need)
			fl.finishPanicBlock(bTrap, chk, v)
			fl.curBlk = bOK
		}
		if dstT.Size() == 0 {
			z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, dstPhys, 0, "")
			fl.bindSingleOrTuple(v, z)
			return nil
		}
		if isLargeAggregate(dstT) {
			slot := fl.preBoxSlot[v.ID()]
			if slot == ssa.NoValue {
				slot = fl.emitHeapTempAlloc(fl.curBlk, dstT, v)
			}
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, dstT.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(dstT.Align(), 1), "", slot, bPtr, sz)
			fl.bindSingleOrTuple(v, slot)
			return nil
		}
		res := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, dstPhys, max(dstT.Align(), 1), "", bPtr)
		if dstT.HasPointers() {
			fl.registerGCRoot(res, dstT.ID())
		}
		fl.bindSingleOrTuple(v, res)
		return nil
	}

	// Go function -> native cdecl/stdcall callback function pointer trampoline.
	if dstT.IsNativeFunc() && sk == goir.TypeFunc {
		return fl.lowerFuncToNativeCallback(v, srcGo, srcT, dstT)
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

	// Complex <-> Complex (complex64 <-> complex128).
	if (sk == goir.TypeComplex64 || sk == goir.TypeComplex128) && (dk == goir.TypeComplex64 || dk == goir.TypeComplex128) {
		if sk == dk {
			fl.valMap[v.ID()] = src
			return nil
		}
		srcElemT, dstElemT, convOp := fl.tl.f32T, fl.tl.f64T, lir.OpFPExt
		if sk == goir.TypeComplex128 {
			srcElemT, dstElemT, convOp = fl.tl.f64T, fl.tl.f32T, lir.OpFPTrunc
		}
		re := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, srcElemT, 0, "", src)
		im := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, srcElemT, 1, "", src)
		reC := fl.lirFn.AddValue(fl.curBlk, convOp, dstElemT, 0, "", re)
		imC := fl.lirFn.AddValue(fl.curBlk, convOp, dstElemT, 0, "", im)
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, dstPhys, 0, "")
		c1 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, dstPhys, 0, "", z, reC)
		c2 := fl.lirFn.AddValue(fl.curBlk, lir.OpInsertValue, dstPhys, 1, "", c1, imC)
		fl.valMap[v.ID()] = c2
		return nil
	}

	// Float <-> Float.
	// Same-kind float OpConvert covers explicit Go float32(x)/float64(x)
	// conversions as well as conversions to/from named float types; emit
	// llvm.arithmetic.fence conservatively so LLVM obeys Go 1.20+
	// non-contraction across every explicit conversion.
	if isFloatTypeKind(sk) && isFloatTypeKind(dk) {
		var lid ssa.ValueID
		switch {
		case sk == dk:
			if srcGo.Op() == goir.OpConstFloat {
				lid = src
			} else if sk == goir.TypeFloat64 {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, dstPhys, 0, "llvm.arithmetic.fence.f64", src)
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, dstPhys, 0, "llvm.arithmetic.fence.f32", src)
			}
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
	// Use saturating LLVM intrinsics (fptosi.sat / fptoui.sat) so out-of-range
	// inputs never trigger LLVM fptosi/fptoui poison and match Go's ARM64/portable
	// semantics:
	//  - signed <= 32-bit, uint8, uint16: fptosi.sat.i32 (+ trunc if < 32-bit)
	//  - signed 64-bit:                   fptosi.sat.i64
	//  - uint32:                          fptosi.sat.i64 + trunc
	//  - uint64:                          fptoui.sat.i64
	if isFloatTypeKind(sk) && isIntTypeKind(dk) {
		dw := intBitWidth(dk, fl.tl.wordSize)
		if isSignedIntKind(dk) {
			if dw <= 32 {
				sat32 := fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.i32T, int64(lir.HWFPToSISat), "fptosi.sat", src)
				if dw < 32 {
					fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", sat32)
				} else {
					fl.valMap[v.ID()] = sat32
				}
				return nil
			}
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, dstPhys, int64(lir.HWFPToSISat), "fptosi.sat", src)
			return nil
		}
		if dw < 32 {
			sat32 := fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.i32T, int64(lir.HWFPToSISat), "fptosi.sat", src)
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", sat32)
			return nil
		}
		if dw < 64 {
			sat64 := fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.i64T, int64(lir.HWFPToSISat), "fptosi.sat", src)
			fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", sat64)
			return nil
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, dstPhys, int64(lir.HWFPToUISat), "fptoui.sat", src)
		return nil
	}

	if srcPhys == dstPhys {
		fl.valMap[v.ID()] = src
		return nil
	}
	fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, dstPhys, 0, "", src)
	return nil
}
