package simd

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) lowerShift(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || sh.isFloat {
		return ssa.NoValue, false
	}
	x, count := cs.argVals[0], cs.argVals[1]
	switch cs.name {
	case "ShiftAllLeft":
		return e.emitSafeShiftScalar(x, count, sh, false), true
	case "ShiftAllRight":
		return e.emitSafeShiftScalar(x, count, sh, true), true
	case "ShiftLeft":
		return e.emitSafeShiftVec(x, count, sh, false), true
	case "ShiftRight":
		return e.emitSafeShiftVec(x, count, sh, true), true
	case "Shift", "ShiftSaturated":
		return e.lowerBidirectionalShift(x, count, sh, cs.name == "ShiftSaturated"), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) emitSafeShiftScalar(x, count ssa.ValueID, sh vecShape, right bool) ssa.ValueID {
	vecT := e.LIRFn.Value(x).TypeID
	cntT := e.LIRFn.Value(count).TypeID
	widthC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, cntT, int64(sh.elemBits), "")
	maxC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, cntT, int64(sh.elemBits-1), "")
	large := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpUGE, "", count, widthC)
	safe := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, cntT, 0, "", large, maxC, count)
	safeElem := e.coerceIntScalar(safe, e.intScalarType(sh.elemBits), false)
	safeVec := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDSplat), "", safeElem)
	if right && !sh.isUnsigned {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpAShr, vecT, 0, "", x, safeVec)
	}
	op := lir.OpShl
	if right {
		op = lir.OpLShr
	}
	shifted := e.LIRFn.AddValue(e.CurBlk, op, vecT, 0, "", x, safeVec)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", large, e.zeroVec(vecT), shifted)
}

func (e *Emitter) emitSafeShiftVec(x, count ssa.ValueID, sh vecShape, right bool) ssa.ValueID {
	vecT := e.LIRFn.Value(x).TypeID
	c1T := e.i1VecType(sh.lanes)
	cntV := e.bitcast(count, vecT)
	widthV := e.splatInt(vecT, sh.elemBits, int64(sh.elemBits))
	maxV := e.splatInt(vecT, sh.elemBits, int64(sh.elemBits-1))
	large := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpUGE, "", cntV, widthV)
	safe := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", large, maxV, cntV)
	if right && !sh.isUnsigned {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpAShr, vecT, 0, "", x, safe)
	}
	op := lir.OpShl
	if right {
		op = lir.OpLShr
	}
	shifted := e.LIRFn.AddValue(e.CurBlk, op, vecT, 0, "", x, safe)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", large, e.zeroVec(vecT), shifted)
}

func (e *Emitter) lowerBidirectionalShift(x, count ssa.ValueID, sh vecShape, saturated bool) ssa.ValueID {
	vecT := e.LIRFn.Value(x).TypeID
	if e.isARM64() {
		suf := vecTypeSuffix(sh.elemBits, sh.lanes, false)
		var name string
		switch {
		case saturated && sh.isUnsigned:
			name = "llvm.aarch64.neon.uqshl." + suf
		case saturated:
			name = "llvm.aarch64.neon.sqshl." + suf
		case sh.isUnsigned:
			name = "llvm.aarch64.neon.ushl." + suf
		default:
			name = "llvm.aarch64.neon.sshl." + suf
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, vecT, 0, name, x, e.bitcast(count, vecT))
	}
	// Portable fallback: low signed byte of each lane chooses left (>=0) or right (<0).
	c1T := e.i1VecType(sh.lanes)
	cnt := e.bitcast(count, vecT)
	if sh.elemBits > 8 {
		shiftAmt := e.splatInt(vecT, sh.elemBits, int64(sh.elemBits-8))
		cnt = e.LIRFn.AddValue(e.CurBlk, lir.OpShl, vecT, 0, "", cnt, shiftAmt)
		cnt = e.LIRFn.AddValue(e.CurBlk, lir.OpAShr, vecT, 0, "", cnt, shiftAmt)
	}
	zero := e.zeroVec(vecT)
	isNeg := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpSLT, "", cnt, zero)
	negCnt := e.LIRFn.AddValue(e.CurBlk, lir.OpISub, vecT, 0, "", zero, cnt)
	leftAmt := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", isNeg, zero, cnt)
	rightAmt := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", isNeg, negCnt, zero)
	leftVal := e.emitSafeShiftVec(x, leftAmt, sh, false)
	rightVal := e.emitSafeShiftVec(x, rightAmt, sh, true)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", isNeg, rightVal, leftVal)
}

func (e *Emitter) lowerRotate(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || sh.isFloat {
		return ssa.NoValue, false
	}
	x, amt := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	var amtVec ssa.ValueID
	if cs.name == "RotateAllLeft" || cs.name == "RotateAllRight" {
		sElem := e.coerceIntScalar(amt, e.intScalarType(sh.elemBits), false)
		amtVec = e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDSplat), "", sElem)
	} else {
		amtVec = e.bitcast(amt, vecT)
	}
	hw := lir.HWFshl
	if cs.name == "RotateRight" || cs.name == "RotateAllRight" {
		hw = lir.HWFshr
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", x, x, amtVec), true
}

func (e *Emitter) lowerFunnelShift(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 || sh.isFloat {
		return ssa.NoValue, false
	}
	x, y, shift := cs.argVals[0], cs.argVals[1], cs.argVals[2]
	vecT := e.LIRFn.Value(x).TypeID
	var shiftVec ssa.ValueID
	if strings.HasPrefix(cs.name, "ShiftAll") {
		sElem := e.coerceIntScalar(shift, e.intScalarType(sh.elemBits), false)
		shiftVec = e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDSplat), "", sElem)
	} else {
		shiftVec = e.bitcast(shift, vecT)
	}
	hw := lir.HWFshl
	if strings.Contains(cs.name, "Right") {
		hw = lir.HWFshr
		// Go archsimd ShiftRightConcatMod* takes (x, y, shift) = (high=y, low=x) or (high=x, low=y)?
		// VSHRD: concat(y, x) >> shift => fshr(y, x, shift).
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", y, x, shiftVec), true
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", x, y, shiftVec), true
}

func (e *Emitter) lowerBitCounts(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || sh.isFloat {
		return ssa.NoValue, false
	}
	x := cs.argVals[0]
	vecT := e.LIRFn.Value(x).TypeID
	switch cs.name {
	case "OnesCount":
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWCtpop), "", x), true
	case "LeadingZeros":
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWCtlz), "", x), true
	case "LeadingSignBits":
		if e.isARM64() {
			suf := vecTypeSuffix(sh.elemBits, sh.lanes, false)
			return e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, vecT, 0, "llvm.aarch64.neon.cls."+suf, x), true
		}
		// Portable cls(x) = ctlz(x ^ (x >> (width-1))) - 1.
		signMask := e.LIRFn.AddValue(e.CurBlk, lir.OpAShr, vecT, 0, "", x, e.splatInt(vecT, sh.elemBits, int64(sh.elemBits-1)))
		flipped := e.LIRFn.AddValue(e.CurBlk, lir.OpXor, vecT, 0, "", x, signMask)
		lz := e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(lir.HWCtlz), "", flipped)
		return e.LIRFn.AddValue(e.CurBlk, lir.OpISub, vecT, 0, "", lz, e.splatInt(vecT, sh.elemBits, 1)), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerReduce(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
		return ssa.NoValue, false
	}
	x := cs.argVals[0]
	vecT := e.LIRFn.Value(x).TypeID
	elemT := e.CGU.Type(vecT).Elem().ID()
	var op lir.SIMDOp
	switch cs.name {
	case "reduceSum":
		op = lir.SIMDReduceAdd
	case "reduceMin":
		switch {
		case sh.isFloat:
			op = lir.SIMDReduceFMin
		case sh.isUnsigned:
			op = lir.SIMDReduceUMin
		default:
			op = lir.SIMDReduceSMin
		}
	case "reduceMax":
		switch {
		case sh.isFloat:
			op = lir.SIMDReduceFMax
		case sh.isUnsigned:
			op = lir.SIMDReduceUMax
		default:
			op = lir.SIMDReduceSMax
		}
	default:
		return ssa.NoValue, false
	}
	scalar := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, elemT, int64(op), "", x)
	c0 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, 0, "")
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDInsert), "", e.zeroVec(vecT), scalar, c0), true
}

func (e *Emitter) lowerProducts(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 || len(cs.resTypes) != 1 || sh.isFloat {
		return ssa.NoValue, false
	}
	resSh, ok := shapeOf(cs.resTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	dstT, err := e.LowerSSAType(cs.resTypes[0].ID())
	if err != nil {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	xT := e.LIRFn.Value(x).TypeID
	ySh, _ := shapeOf(cs.argTypes[1])

	switch cs.name {
	case "MulSign":
		zero := e.zeroVec(xT)
		c1T := e.i1VecType(sh.lanes)
		neg := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpSLT, "", y, zero)
		pos := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpSGT, "", y, zero)
		negX := e.LIRFn.AddValue(e.CurBlk, lir.OpISub, xT, 0, "", zero, x)
		posOrZero := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, xT, 0, "", pos, x, zero)
		return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, xT, 0, "", neg, negX, posOrZero), true

	case "MulWidenLo", "MulWidenHi", "MulWidenEven":
		mask := make([]int, resSh.lanes)
		for i := range mask {
			switch cs.name {
			case "MulWidenEven":
				mask[i] = 2 * i
			case "MulWidenHi":
				mask[i] = resSh.lanes + i
			default:
				mask[i] = i
			}
		}
		narrowT := e.intVecType(sh.elemBits, resSh.lanes)
		extOp := lir.OpSExt
		if sh.isUnsigned {
			extOp = lir.OpZExt
		}
		hx := e.shuffle(narrowT, x, e.undefVec(xT), mask)
		hy := e.shuffle(narrowT, y, e.undefVec(xT), mask)
		wx := e.LIRFn.AddValue(e.CurBlk, extOp, dstT, 0, "", hx)
		wy := e.LIRFn.AddValue(e.CurBlk, extOp, dstT, 0, "", hy)
		return e.LIRFn.AddValue(e.CurBlk, lir.OpIMul, dstT, 0, "", wx, wy), true

	case "MulHigh", "DotProductPairs", "DotProductPairsSaturated":
		wideT := e.intVecType(2*sh.elemBits, sh.lanes)
		extXOp := lir.OpSExt
		if sh.isUnsigned {
			extXOp = lir.OpZExt
		}
		extYOp := lir.OpSExt
		if ySh.isUnsigned {
			extYOp = lir.OpZExt
		}
		wx := e.LIRFn.AddValue(e.CurBlk, extXOp, wideT, 0, "", x)
		wy := e.LIRFn.AddValue(e.CurBlk, extYOp, wideT, 0, "", y)
		prod := e.LIRFn.AddValue(e.CurBlk, lir.OpIMul, wideT, 0, "", wx, wy)
		if cs.name == "MulHigh" {
			shr := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, wideT, 0, "", prod, e.splatInt(wideT, 2*sh.elemBits, int64(sh.elemBits)))
			return e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, dstT, 0, "", shr), true
		}
		evenMask := make([]int, sh.lanes/2)
		oddMask := make([]int, sh.lanes/2)
		for i := range evenMask {
			evenMask[i] = 2 * i
			oddMask[i] = 2*i + 1
		}
		even := e.shuffle(dstT, prod, e.undefVec(wideT), evenMask)
		odd := e.shuffle(dstT, prod, e.undefVec(wideT), oddMask)
		if cs.name == "DotProductPairsSaturated" {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, dstT, int64(lir.HWSAddSat), "", even, odd), true
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, dstT, 0, "", even, odd), true

	case "SumOf8AbsDiff":
		return e.lowerSumOf8AbsDiff(x, y, sh, dstT), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerSumOf8AbsDiff(x, y ssa.ValueID, sh vecShape, dstT lir.TypeID) ssa.ValueID {
	// Baseline-safe x86 psad.bw (SSE2 128-bit chunks; FMV upgrades 256/512-bit!).
	if e.isAMD64() {
		chunkBytes := 16
		intr := "llvm.x86.sse2.psad.bw"
		if sh.lanes == 64 && e.targetHasFeature("+avx512bw") {
			chunkBytes, intr = 64, "llvm.x86.avx512.psad.bw.512"
		} else if sh.lanes >= 32 && e.targetHasFeature("+avx2") {
			chunkBytes, intr = 32, "llvm.x86.avx2.psad.bw"
		}
		if chunkBytes == sh.lanes {
			return e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, dstT, 0, intr, x, y)
		}
		inSubT := e.intVecType(8, chunkBytes)
		outSubT := e.intVecType(64, chunkBytes/8)
		acc := e.undefVec(dstT)
		for off := 0; off < sh.lanes; off += chunkBytes {
			cOff := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I64T, int64(off), "")
			cx := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, inSubT, int64(lir.SIMDExtractSubvec), "", x, cOff)
			cy := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, inSubT, int64(lir.SIMDExtractSubvec), "", y, cOff)
			sad := e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, outSubT, 0, intr, cx, cy)
			cOut := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I64T, int64(off/8), "")
			acc = e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDInsertSubvec), "", acc, sad, cOut)
		}
		return acc
	}
	// Portable fallback: abs(zext(x) - zext(y)) summed in groups of 8 bytes.
	xT := e.LIRFn.Value(x).TypeID
	u16T := e.intVecType(16, sh.lanes)
	zx := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, u16T, 0, "", x)
	zy := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, u16T, 0, "", y)
	diff := e.LIRFn.AddValue(e.CurBlk, lir.OpISub, u16T, 0, "", zx, zy)
	absDiff := e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, u16T, int64(lir.HWAbs), "", diff)
	_ = xT
	res := e.zeroVec(dstT)
	for g := 0; g < sh.lanes/8; g++ {
		var sum ssa.ValueID
		for k := range 8 {
			ci := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, int64(g*8+k), "")
			el := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, e.I16T, int64(lir.SIMDExtract), "", absDiff, ci)
			el64 := e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, e.I64T, 0, "", el)
			if k == 0 {
				sum = el64
			} else {
				sum = e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, e.I64T, 0, "", sum, el64)
			}
		}
		cg := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, int64(g), "")
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, dstT, int64(lir.SIMDInsert), "", res, sum, cg)
	}
	return res
}

func (e *Emitter) lowerConcatPairs(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	n := sh.lanes
	group := n
	if strings.HasSuffix(cs.name, "Grouped") {
		group = 128 / sh.elemBits
	}
	leftMask := make([]int, n)
	rightMask := make([]int, n)
	half := group / 2
	for base := 0; base < n; base += group {
		for i := range group {
			var idx int
			if i < half {
				idx = base + 2*i
			} else {
				idx = n + base + 2*(i-half)
			}
			leftMask[base+i] = idx
			rightMask[base+i] = idx + 1
		}
	}
	left := e.shuffle(vecT, x, y, leftMask)
	right := e.shuffle(vecT, x, y, rightMask)

	isSub := strings.Contains(cs.name, "Sub")
	isSat := strings.Contains(cs.name, "Saturated")
	switch {
	case sh.isFloat && isSub:
		return e.LIRFn.AddValue(e.CurBlk, lir.OpFSub, vecT, 0, "", left, right), true
	case sh.isFloat:
		return e.LIRFn.AddValue(e.CurBlk, lir.OpFAdd, vecT, 0, "", left, right), true
	case isSat && isSub:
		hw := lir.HWSSubSat
		if sh.isUnsigned {
			hw = lir.HWUSubSat
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", left, right), true
	case isSat:
		hw := lir.HWSAddSat
		if sh.isUnsigned {
			hw = lir.HWUAddSat
		}
		return e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, vecT, int64(hw), "", left, right), true
	case isSub:
		return e.LIRFn.AddValue(e.CurBlk, lir.OpISub, vecT, 0, "", left, right), true
	default:
		return e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, vecT, 0, "", left, right), true
	}
}

var _ = fmt.Sprintf
