package simd

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) tryLowerArithOp(cs callSpec) (ssa.ValueID, bool) {
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	switch cs.name {
	case "Add", "Sub", "Mul", "Div", "And", "Or", "Xor", "AndNot", "OrNot":
		return e.lowerBinaryArith(cs, sh)
	case "Neg", "Not", "Abs", "Sqrt", "Ceil", "Floor", "Trunc", "Round":
		return e.lowerUnaryArith(cs, sh)
	case "AddSaturated", "SubSaturated", "Min", "Max", "Average":
		return e.lowerSatMinMaxAvg(cs, sh)
	case "BitSelect", "bitSelect", "bitSelectNot", "blend", "blendMasked":
		return e.lowerBitSelectBlend(cs, sh)
	case "tern":
		return e.lowerTernaryLogic(cs, sh)
	case "MulAdd", "AddOddSubEven", "MulAddEvenSubOdd", "MulAddOddSubEven":
		return e.lowerFMAOrAlt(cs, sh)
	case "ShiftAllLeft", "ShiftAllRight", "ShiftLeft", "ShiftRight", "Shift", "ShiftSaturated":
		return e.lowerShift(cs, sh)
	case "RotateAllLeft", "RotateAllRight", "RotateLeft", "RotateRight":
		return e.lowerRotate(cs, sh)
	case "OnesCount", "LeadingZeros", "LeadingSignBits":
		return e.lowerBitCounts(cs, sh)
	case "reduceSum", "reduceMin", "reduceMax":
		return e.lowerReduce(cs, sh)
	case "MulSign", "MulHigh", "MulWidenLo", "MulWidenHi", "MulWidenEven",
		"DotProductPairs", "DotProductPairsSaturated", "SumOf8AbsDiff":
		return e.lowerProducts(cs, sh)
	case "ConcatAddPairs", "ConcatAddPairsGrouped",
		"ConcatSubPairs", "ConcatSubPairsGrouped",
		"ConcatAddPairsSaturated", "ConcatAddPairsSaturatedGrouped",
		"ConcatSubPairsSaturated", "ConcatSubPairsSaturatedGrouped":
		return e.lowerConcatPairs(cs, sh)
	default:
		if strings.HasPrefix(cs.name, "ShiftAllLeftConcatMod") ||
			strings.HasPrefix(cs.name, "ShiftAllRightConcatMod") ||
			strings.HasPrefix(cs.name, "ShiftLeftConcatMod") ||
			strings.HasPrefix(cs.name, "ShiftRightConcatMod") {
			return e.lowerFunnelShift(cs, sh)
		}
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerBinaryArith(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	switch cs.name {
	case "Add":
		if sh.isFloat {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpFAdd, vecT, 0, "", x, y), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, vecT, 0, "", x, y), true
	case "Sub":
		if sh.isFloat {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpFSub, vecT, 0, "", x, y), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpISub, vecT, 0, "", x, y), true
	case "Mul":
		if sh.isFloat {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpFMul, vecT, 0, "", x, y), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpIMul, vecT, 0, "", x, y), true
	case "Div":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpFDiv, vecT, 0, "", x, y), true
	case "And":
		return e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, vecT, 0, "", x, y), true
	case "Or":
		return e.LIRFn.AddValue(e.CurBlk, lir.OpOr, vecT, 0, "", x, y), true
	case "Xor":
		return e.LIRFn.AddValue(e.CurBlk, lir.OpXor, vecT, 0, "", x, y), true
	case "AndNot":
		notY := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, vecT, 0, "", y, e.allOnesVec(vecT, sh.elemBits))
		return e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, vecT, 0, "", x, notY), true
	case "OrNot":
		notY := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, vecT, 0, "", y, e.allOnesVec(vecT, sh.elemBits))
		return e.LIRFn.AddValue(e.CurBlk, lir.OpOr, vecT, 0, "", x, notY), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerUnaryArith(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 {
		return ssa.NoValue, false
	}
	x := cs.argVals[0]
	vecT := e.LIRFn.Value(x).TypeID
	switch cs.name {
	case "Neg":
		if sh.isFloat {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpFNeg, vecT, 0, "", x), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpISub, vecT, 0, "", e.zeroVec(vecT), x), true
	case "Not":
		return e.LIRFn.AddValue(e.CurBlk, lir.OpXor, vecT, 0, "", x, e.allOnesVec(vecT, sh.elemBits)), true
	case "Abs":
		if sh.isFloat {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWFAbs), "", x), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWAbs), "", x), true
	case "Sqrt":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWSqrt), "", x), true
	case "Ceil":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWCeil), "", x), true
	case "Floor":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWFloor), "", x), true
	case "Trunc":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWTrunc), "", x), true
	case "Round":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		if e.isAMD64() && !e.targetHasFeature("+sse4.1") && !e.targetHasFeature("+avx") {
			// Baseline SSE2 has no roundps/roundpd and LLVM's roundeven libcall
			// targets C23 roundevenf unavailable on older CRTs; emulate bit-exactly.
			return e.lowerRoundEvenBitwise(x, sh), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWRoundEven), "", x), true
	}
	return ssa.NoValue, false
}

// lowerRoundEvenBitwise performs IEEE-754 round-to-nearest-even using pure
// integer vector ops (safe on SSE2 with zero libm dependency).
func (e *Emitter) lowerRoundEvenBitwise(x ssa.ValueID, sh vecShape) ssa.ValueID {
	vecT := e.LIRFn.Value(x).TypeID
	width, frac, bias := 32, uint64(23), uint64(127)
	if sh.elemBits == 64 {
		width, frac, bias = 64, 52, 1023
	}
	ivT := e.intVecType(width, sh.lanes)
	c1T := e.i1VecType(sh.lanes)
	kv := func(u uint64) ssa.ValueID { return e.splatInt(ivT, width, int64(u)) }

	bits := e.bitcast(x, ivT)
	sign := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", bits, kv(uint64(1)<<(width-1)))
	mag := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", bits, kv((uint64(1)<<(width-1))-1))
	exp := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, ivT, 0, "", mag, kv(frac))
	small := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpULT, "", exp, kv(bias))
	hasFrac := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpULT, "", exp, kv(bias+frac))
	notSmall := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, c1T, 0, "", small, e.allOnesVec(c1T, 1))
	valid := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, c1T, 0, "", notSmall, hasFrac)

	expSub := e.LIRFn.AddValue(e.CurBlk, lir.OpISub, ivT, 0, "", exp, kv(bias))
	ev := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, ivT, 0, "", valid, expSub, e.zeroVec(ivT))
	fracSubE := e.LIRFn.AddValue(e.CurBlk, lir.OpISub, ivT, 0, "", kv(frac), ev)
	oddShift := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, ivT, 0, "", bits, fracSubE)
	odd := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", oddShift, kv(1))
	halfOdd := e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, ivT, 0, "", kv((uint64(1)<<(frac-1))-1), odd)
	inc := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, ivT, 0, "", halfOdd, ev)
	fmask := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, ivT, 0, "", kv((uint64(1)<<frac)-1), ev)
	notMask := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, ivT, 0, "", fmask, e.allOnesVec(ivT, width))
	added := e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, ivT, 0, "", bits, inc)
	rounded := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", added, notMask)

	gtHalf := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpUGT, "", mag, kv((bias-1)<<frac))
	oneOrZero := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, ivT, 0, "", gtHalf, kv(bias<<frac), e.zeroVec(ivT))
	smallRes := e.LIRFn.AddValue(e.CurBlk, lir.OpOr, ivT, 0, "", sign, oneOrZero)
	midRes := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, ivT, 0, "", valid, rounded, bits)
	resBits := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, ivT, 0, "", small, smallRes, midRes)
	return e.bitcast(resBits, vecT)
}

func (e *Emitter) lowerSatMinMaxAvg(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	switch cs.name {
	case "AddSaturated":
		hw := lir.HWSAddSat
		if sh.isUnsigned {
			hw = lir.HWUAddSat
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", x, y), true
	case "SubSaturated":
		hw := lir.HWSSubSat
		if sh.isUnsigned {
			hw = lir.HWUSubSat
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", x, y), true
	case "Min":
		if sh.isFloat {
			if e.isAMD64() {
				// Match x86 MINPS/MINPD: return second operand for unordered or equal lanes.
				cond := e.LIRFn.AddValue(e.CurBlk, lir.OpFCmp, e.i1VecType(sh.lanes), lir.FCmpOLT, "", x, y)
				return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", cond, x, y), true
			}
			return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWMinimum), "", x, y), true
		}
		hw := lir.HWSMin
		if sh.isUnsigned {
			hw = lir.HWUMin
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", x, y), true
	case "Max":
		if sh.isFloat {
			if e.isAMD64() {
				cond := e.LIRFn.AddValue(e.CurBlk, lir.OpFCmp, e.i1VecType(sh.lanes), lir.FCmpOGT, "", x, y)
				return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", cond, x, y), true
			}
			return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWMaximum), "", x, y), true
		}
		hw := lir.HWSMax
		if sh.isUnsigned {
			hw = lir.HWUMax
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", x, y), true
	case "Average":
		// Ceiling halving add without overflow: (x | y) - ((x ^ y) >> 1).
		diff := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, vecT, 0, "", x, y)
		one := e.splatInt(vecT, sh.elemBits, 1)
		shiftOp := lir.OpAShr
		if sh.isUnsigned {
			shiftOp = lir.OpLShr
		}
		half := e.LIRFn.AddValue(e.CurBlk, shiftOp, vecT, 0, "", diff, one)
		either := e.LIRFn.AddValue(e.CurBlk, lir.OpOr, vecT, 0, "", x, y)
		return e.LIRFn.AddValue(e.CurBlk, lir.OpISub, vecT, 0, "", either, half), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerBitSelectBlend(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 {
		return ssa.NoValue, false
	}
	x, y, mask := cs.argVals[0], cs.argVals[1], cs.argVals[2]
	vecT := e.LIRFn.Value(x).TypeID
	switch cs.name {
	case "BitSelect", "bitSelect":
		// Bitwise: (x & mask) | (y & ^mask)
		ivT := e.intVecType(sh.elemBits, sh.lanes)
		xi, yi, mi := e.bitcast(x, ivT), e.bitcast(y, ivT), e.bitcast(mask, ivT)
		notM := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, ivT, 0, "", mi, e.allOnesVec(ivT, sh.elemBits))
		a := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", xi, mi)
		b := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", yi, notM)
		return e.bitcast(e.LIRFn.AddValue(e.CurBlk, lir.OpOr, ivT, 0, "", a, b), vecT), true
	case "bitSelectNot":
		// Bitwise: (y & mask) | (x & ^mask)
		ivT := e.intVecType(sh.elemBits, sh.lanes)
		xi, yi, mi := e.bitcast(x, ivT), e.bitcast(y, ivT), e.bitcast(mask, ivT)
		notM := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, ivT, 0, "", mi, e.allOnesVec(ivT, sh.elemBits))
		a := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", yi, mi)
		b := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", xi, notM)
		return e.bitcast(e.LIRFn.AddValue(e.CurBlk, lir.OpOr, ivT, 0, "", a, b), vecT), true
	case "blend", "blendMasked":
		// Lane-wise: if mask[i] sign bit set -> y[i], else x[i].
		cond := e.signBitMaskI1(mask, sh.lanes)
		return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", cond, y, x), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerTernaryLogic(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 4 {
		return ssa.NoValue, false
	}
	x, table, y, z := cs.argVals[0], cs.argVals[1], cs.argVals[2], cs.argVals[3]
	vecT := e.LIRFn.Value(x).TypeID
	ivT := e.intVecType(sh.elemBits, sh.lanes)
	xi, yi, zi := e.bitcast(x, ivT), e.bitcast(y, ivT), e.bitcast(z, ivT)
	tabT := e.LIRFn.Value(table).TypeID
	zeroTab := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, tabT, 0, "")
	allOnes := e.allOnesVec(ivT, sh.elemBits)
	zeroV := e.zeroVec(ivT)

	var vals [8]ssa.ValueID
	for i := range 8 {
		bitMask := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, tabT, 1<<i, "")
		bit := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, tabT, 0, "", table, bitMask)
		set := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpNE, "", bit, zeroTab)
		vals[i] = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, ivT, 0, "", set, allOnes, zeroV)
	}
	n := 8
	for _, sel := range []ssa.ValueID{zi, yi, xi} {
		n /= 2
		for i := range n {
			diff := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, ivT, 0, "", vals[2*i], vals[2*i+1])
			masked := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", sel, diff)
			vals[i] = e.LIRFn.AddValue(e.CurBlk, lir.OpXor, ivT, 0, "", vals[2*i], masked)
		}
	}
	return e.bitcast(vals[0], vecT), true
}

func (e *Emitter) lowerFMAOrAlt(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	vecT := e.LIRFn.Value(cs.argVals[0]).TypeID
	switch cs.name {
	case "MulAdd":
		if len(cs.argVals) != 3 {
			return ssa.NoValue, false
		}
		x, y, z := cs.argVals[0], cs.argVals[1], cs.argVals[2]
		if sh.isFloat {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWFMA), "", x, y, z), true
		}
		prod := e.LIRFn.AddValue(e.CurBlk, lir.OpIMul, vecT, 0, "", x, y)
		return e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, vecT, 0, "", prod, z), true
	case "AddOddSubEven", "MulAddEvenSubOdd", "MulAddOddSubEven":
		if !sh.isFloat {
			return ssa.NoValue, false
		}
		var addend ssa.ValueID
		if cs.name == "AddOddSubEven" {
			if len(cs.argVals) != 2 {
				return ssa.NoValue, false
			}
			addend = cs.argVals[1]
		} else {
			if len(cs.argVals) != 3 {
				return ssa.NoValue, false
			}
			addend = cs.argVals[2]
		}
		negVals := make([]int64, sh.lanes)
		for i := range negVals {
			bit := int64(i & 1)
			if cs.name != "MulAddOddSubEven" {
				bit = 1 - bit
			}
			negVals[i] = bit
		}
		negMask := e.constIntVec(e.i1VecType(sh.lanes), negVals)
		negAdd := e.LIRFn.AddValue(e.CurBlk, lir.OpFNeg, vecT, 0, "", addend)
		signed := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", negMask, negAdd, addend)
		if cs.name == "AddOddSubEven" {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpFAdd, vecT, 0, "", cs.argVals[0], signed), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWFMA), "", cs.argVals[0], cs.argVals[1], signed), true
	}
	return ssa.NoValue, false
}
