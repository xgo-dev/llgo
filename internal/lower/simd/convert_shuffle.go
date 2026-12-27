package simd

import (
	"math"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (e *Emitter) tryLowerConvertShuffleOp(cs callSpec) (ssa.ValueID, bool) {
	sh, ok := shapeOf(cs.argTypes[0])
	if !ok {
		return ssa.NoValue, false
	}
	switch {
	case cs.name == "ToBits" || strings.HasPrefix(cs.name, "BitsTo") || strings.HasPrefix(cs.name, "ReshapeTo"):
		return e.lowerBitcastIdentity(cs)
	case strings.HasPrefix(cs.name, "ConvertTo") || cs.name == "ConvertLo2ToFloat64":
		return e.lowerConvert(cs, sh)
	case strings.HasPrefix(cs.name, "Extend"):
		return e.lowerExtend(cs, sh)
	case strings.HasPrefix(cs.name, "TruncTo"):
		return e.lowerNarrow(cs, sh, false)
	case strings.HasPrefix(cs.name, "SaturateTo"):
		if strings.Contains(cs.name, "Concat") {
			return e.lowerSaturateConcat(cs, sh)
		}
		return e.lowerNarrow(cs, sh, true)
	case cs.name == "GetLo" || cs.name == "GetHi" || cs.name == "SetLo" || cs.name == "SetHi":
		return e.lowerHalf(cs, sh)
	case cs.name == "InterleaveLo" || cs.name == "InterleaveHi" ||
		cs.name == "InterleaveLoGrouped" || cs.name == "InterleaveHiGrouped" ||
		cs.name == "InterleaveEven" || cs.name == "InterleaveOdd" ||
		cs.name == "ConcatEven" || cs.name == "ConcatOdd":
		return e.lowerInterleave(cs, sh)
	case cs.name == "ConcatShiftBytesRight" || cs.name == "ConcatShiftBytesRightGrouped":
		return e.lowerConcatShiftBytes(cs, sh)
	case cs.name == "LookupOrZero" || cs.name == "Permute" || cs.name == "PermuteOrZero" ||
		cs.name == "PermuteOrZeroGrouped" || cs.name == "ConcatPermute":
		return e.lowerPermute(cs, sh)
	case cs.name == "ConcatPermute128Scalars":
		return e.lowerConcatPermute128(cs, sh)
	case cs.name == "concatSelectedConstant" || cs.name == "concatSelectedConstantGrouped":
		return e.lowerConcatSelectedConstant(cs, sh)
	case cs.name == "permuteScalars" || cs.name == "permuteScalarsGrouped" ||
		cs.name == "permuteScalarsHi" || cs.name == "permuteScalarsHiGrouped" ||
		cs.name == "permuteScalarsLo" || cs.name == "permuteScalarsLoGrouped":
		return e.lowerPermuteScalars(cs, sh)
	case cs.name == "Compress" || cs.name == "Expand":
		return e.lowerCompressExpand(cs, sh)
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerConvert(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 {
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
	x := cs.argVals[0]
	xT := e.LIRFn.Value(x).TypeID
	// Narrow input lane count first if ConvertLo* selects low lanes.
	input := x
	inLanes := sh.lanes
	if resSh.lanes < sh.lanes {
		mask := make([]int, resSh.lanes)
		for i := range mask {
			mask[i] = i
		}
		subInT := e.vecType(e.CGU.Type(xT).Elem().ID(), resSh.lanes)
		input = e.shuffle(subInT, x, e.undefVec(xT), mask)
		inLanes = resSh.lanes
	}

	convElemT := e.CGU.Type(dstT).Elem().ID()
	convT := e.vecType(convElemT, inLanes)
	var v ssa.ValueID
	switch {
	case sh.isFloat && !resSh.isFloat:
		hw := lir.HWFPToSISat
		if resSh.isUnsigned {
			hw = lir.HWFPToUISat
		}
		v = e.LIRFn.AddValue(e.CurBlk, lir.OpHWIntrinsic, convT, int64(hw), "", input)
		if e.isAMD64() {
			// Match x86 CVTTPS2DQ/CVTTPD2QQ invalid sentinel (MinInt for signed, MaxUint for unsigned).
			w := resSh.elemBits
			upper := math.Ldexp(1, w-1)
			lower := -upper
			sentinel := int64(uint64(1) << (w - 1))
			predBelow := lir.FCmpOLT
			if resSh.isUnsigned {
				upper, lower, sentinel, predBelow = math.Ldexp(1, w), -1, -1, lir.FCmpOLE
			}
			inElemT := e.CGU.Type(e.LIRFn.Value(input).TypeID).Elem().ID()
			inVecT := e.LIRFn.Value(input).TypeID
			var upV, loV ssa.ValueID
			if sh.elemBits == 32 {
				upV = e.splatFloat(inVecT, inElemT, int64(math.Float32bits(float32(upper))))
				loV = e.splatFloat(inVecT, inElemT, int64(math.Float32bits(float32(lower))))
			} else {
				upV = e.splatFloat(inVecT, inElemT, int64(math.Float64bits(upper)))
				loV = e.splatFloat(inVecT, inElemT, int64(math.Float64bits(lower)))
			}
			c1T := e.i1VecType(inLanes)
			above := e.LIRFn.AddValue(e.CurBlk, lir.OpFCmp, c1T, lir.FCmpUGE, "", input, upV)
			below := e.LIRFn.AddValue(e.CurBlk, lir.OpFCmp, c1T, predBelow, "", input, loV)
			invalid := e.LIRFn.AddValue(e.CurBlk, lir.OpOr, c1T, 0, "", above, below)
			v = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, convT, 0, "", invalid, e.splatInt(convT, w, sentinel), v)
		}
	case sh.isFloat && resSh.isFloat:
		if sh.elemBits < resSh.elemBits {
			v = e.LIRFn.AddValue(e.CurBlk, lir.OpFPExt, convT, 0, "", input)
		} else if sh.elemBits > resSh.elemBits {
			v = e.LIRFn.AddValue(e.CurBlk, lir.OpFPTrunc, convT, 0, "", input)
		} else {
			v = input
		}
	case !sh.isFloat && resSh.isFloat:
		if sh.isUnsigned {
			v = e.LIRFn.AddValue(e.CurBlk, lir.OpUIToFP, convT, 0, "", input)
		} else {
			v = e.LIRFn.AddValue(e.CurBlk, lir.OpSIToFP, convT, 0, "", input)
		}
	default:
		v = e.bitcast(input, convT)
	}

	if inLanes < resSh.lanes {
		// Zero-fill upper lanes (e.g. Float64x2.ConvertToFloat32() -> Float32x4).
		mask := make([]int, resSh.lanes)
		for i := range mask {
			if i < inLanes {
				mask[i] = i
			} else {
				mask[i] = inLanes
			}
		}
		v = e.shuffle(dstT, v, e.zeroVec(convT), mask)
	}
	return v, true
}

func (e *Emitter) lowerExtend(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 || sh.isFloat {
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
	x := cs.argVals[0]
	xT := e.LIRFn.Value(x).TypeID
	src := x
	if resSh.lanes < sh.lanes {
		mask := make([]int, resSh.lanes)
		for i := range mask {
			mask[i] = i
		}
		subT := e.intVecType(sh.elemBits, resSh.lanes)
		src = e.shuffle(subT, x, e.undefVec(xT), mask)
	}
	if sh.isUnsigned {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpZExt, dstT, 0, "", src), true
	}
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSExt, dstT, 0, "", src), true
}

func (e *Emitter) lowerNarrow(cs callSpec, sh vecShape, saturate bool) (ssa.ValueID, bool) {
	if len(cs.argVals) != 1 || len(cs.resTypes) != 1 || sh.isFloat {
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
	narrowed := e.narrowVec(cs.argVals[0], sh, resSh.elemBits, resSh.isUnsigned, saturate)
	if sh.lanes < resSh.lanes {
		narrowT := e.LIRFn.Value(narrowed).TypeID
		mask := make([]int, resSh.lanes)
		for i := range mask {
			if i < sh.lanes {
				mask[i] = i
			} else {
				mask[i] = sh.lanes
			}
		}
		return e.shuffle(dstT, narrowed, e.zeroVec(narrowT), mask), true
	}
	return narrowed, true
}

func (e *Emitter) narrowVec(v ssa.ValueID, srcSh vecShape, dstBits int, dstUnsigned, saturate bool) ssa.ValueID {
	srcT := e.LIRFn.Value(v).TypeID
	dstT := e.intVecType(dstBits, srcSh.lanes)
	if !saturate {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, dstT, 0, "", v)
	}
	c1T := e.i1VecType(srcSh.lanes)
	upper := (uint64(1) << dstBits) - 1
	lower := int64(0)
	if !dstUnsigned {
		upper >>= 1
		lower = -int64(upper) - 1
	}
	cur := v
	if !srcSh.isUnsigned {
		loV := e.splatInt(srcT, srcSh.elemBits, lower)
		lt := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpSLT, "", cur, loV)
		cur = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, srcT, 0, "", lt, loV, cur)
	}
	hiV := e.splatInt(srcT, srcSh.elemBits, int64(upper))
	gtPred := lir.ICmpSGT
	if srcSh.isUnsigned {
		gtPred = lir.ICmpUGT
	}
	gt := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, gtPred, "", cur, hiV)
	cur = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, srcT, 0, "", gt, hiV, cur)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpTrunc, dstT, 0, "", cur)
}

func (e *Emitter) lowerSaturateConcat(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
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
	nx := e.narrowVec(cs.argVals[0], sh, resSh.elemBits, resSh.isUnsigned, true)
	ny := e.narrowVec(cs.argVals[1], sh, resSh.elemBits, resSh.isUnsigned, true)
	n := sh.lanes
	mask := make([]int, resSh.lanes)
	if strings.HasSuffix(cs.name, "Grouped") {
		// Within each 128-bit output lane group (half from x, half from y).
		groupOut := 128 / resSh.elemBits
		halfOut := groupOut / 2
		for base := 0; base < resSh.lanes; base += groupOut {
			inBase := (base / groupOut) * halfOut
			for i := range halfOut {
				mask[base+i] = inBase + i
				mask[base+halfOut+i] = n + inBase + i
			}
		}
	} else {
		for i := range n {
			mask[i] = i
			mask[n+i] = n + i
		}
	}
	return e.shuffle(dstT, nx, ny, mask), true
}

func (e *Emitter) lowerHalf(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.resTypes) != 1 {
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
	x := cs.argVals[0]
	xT := e.LIRFn.Value(x).TypeID
	n := sh.lanes
	switch cs.name {
	case "GetLo", "GetHi":
		if len(cs.argVals) != 1 {
			return ssa.NoValue, false
		}
		off := 0
		if cs.name == "GetHi" {
			off = n / 2
		}
		mask := make([]int, resSh.lanes)
		for i := range mask {
			mask[i] = off + i
		}
		return e.shuffle(dstT, x, e.undefVec(xT), mask), true
	case "SetLo", "SetHi":
		if len(cs.argVals) != 2 {
			return ssa.NoValue, false
		}
		half := cs.argVals[1]
		halfT := e.LIRFn.Value(half).TypeID
		padMask := make([]int, n)
		for i := range padMask {
			if i < n/2 {
				padMask[i] = i
			} else {
				padMask[i] = -1
			}
		}
		padded := e.shuffle(xT, half, e.undefVec(halfT), padMask)
		mask := make([]int, n)
		for i := range mask {
			mask[i] = i
			if cs.name == "SetLo" && i < n/2 {
				mask[i] = n + i
			}
			if cs.name == "SetHi" && i >= n/2 {
				mask[i] = n + i - n/2
			}
		}
		return e.shuffle(dstT, x, padded, mask), true
	}
	return ssa.NoValue, false
}

func (e *Emitter) lowerInterleave(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 {
		return ssa.NoValue, false
	}
	x, y := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	n := sh.lanes
	group := n
	if cs.name == "InterleaveLoGrouped" || cs.name == "InterleaveHiGrouped" {
		group = 128 / sh.elemBits
	}
	mask := make([]int, n)
	for base := 0; base < n; base += group {
		for i := range group {
			var idx int
			switch cs.name {
			case "InterleaveLo", "InterleaveLoGrouped":
				idx = base + i/2 + (i%2)*n
			case "InterleaveHi", "InterleaveHiGrouped":
				idx = base + i/2 + (i%2)*n + group/2
			case "InterleaveEven":
				idx = base + 2*(i/2) + (i%2)*n
			case "InterleaveOdd":
				idx = base + 2*(i/2) + (i%2)*n + 1
			case "ConcatEven":
				idx = base + 2*(i%(group/2)) + (i/(group/2))*n
			case "ConcatOdd":
				idx = base + 2*(i%(group/2)) + (i/(group/2))*n + 1
			}
			mask[base+i] = idx
		}
	}
	return e.shuffle(vecT, x, y, mask), true
}

func (e *Emitter) lowerConcatShiftBytes(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 {
		return ssa.NoValue, false
	}
	x, y, shift := cs.argVals[0], cs.argVals[1], cs.argVals[2]
	vecT := e.LIRFn.Value(x).TypeID
	n := sh.lanes
	var cnt ssa.ValueID
	if e.isARM64() {
		cnt = e.emitCheckedLaneIndex(shift, 16)
	} else {
		cnt = e.coerceIntScalar(shift, e.I8T, false)
	}
	cntT := e.LIRFn.Value(cnt).TypeID

	window := func(lo, hi ssa.ValueID, offset int) ssa.ValueID {
		mask := make([]int, n)
		for i := range mask {
			j := i%16 + offset
			src := (i/16)*16 + j%16
			if j >= 16 {
				src += n
			}
			mask[i] = src
		}
		return e.shuffle(vecT, lo, hi, mask)
	}
	lo, hi, zero := y, x, e.zeroVec(vecT)
	zeroCnt := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, cntT, 0, "")
	for step := 1; step <= 16; step *= 2 {
		stepC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, cntT, int64(step), "")
		bit := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, cntT, 0, "", cnt, stepC)
		set := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpNE, "", bit, zeroCnt)
		lo = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", set, window(lo, hi, step), lo)
		if step < 16 {
			hi = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", set, window(hi, zero, step), hi)
		}
	}
	c32 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, cntT, 32, "")
	valid := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpULT, "", cnt, c32)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", valid, lo, zero), true
}

func (e *Emitter) lowerPermute(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	nArgs := len(cs.argVals)
	if nArgs < 2 {
		return ssa.NoValue, false
	}
	x := cs.argVals[0]
	indices := cs.argVals[nArgs-1]
	vecT := e.LIRFn.Value(x).TypeID

	if cs.name == "LookupOrZero" && e.isARM64() && sh.lanes == 16 && sh.elemBits == 8 {
		return e.LIRFn.AddValue(e.CurBlk, lir.OpLLVMIntrinsic, vecT, 0, "llvm.aarch64.neon.tbl1.v16i8", x, indices), true
	}

	idxT := e.LIRFn.Value(indices).TypeID
	idxElemT := e.CGU.Type(idxT).Elem().ID()
	elemT := e.CGU.Type(vecT).Elem().ID()
	n := sh.lanes
	group := n
	if cs.name == "PermuteOrZeroGrouped" {
		group = 128 / sh.elemBits
	}
	maskC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, idxElemT, int64(group-1), "")
	zeroIdx := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, idxElemT, 0, "")
	zeroElem := e.LIRFn.AddValue(e.CurBlk, lir.OpConstZero, elemT, 0, "")
	res := e.undefVec(vecT)
	for i := range n {
		laneC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, int64(i), "")
		idx := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, idxElemT, int64(lir.SIMDExtract), "", indices, laneC)
		safe := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, idxElemT, 0, "", idx, maskC)
		if cs.name == "PermuteOrZeroGrouped" && i >= group {
			grpOff := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, idxElemT, int64((i/group)*group), "")
			safe = e.LIRFn.AddValue(e.CurBlk, lir.OpOr, idxElemT, 0, "", safe, grpOff)
		}
		val := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, elemT, int64(lir.SIMDExtract), "", x, safe)
		if cs.name == "ConcatPermute" && nArgs == 3 {
			other := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, elemT, int64(lir.SIMDExtract), "", cs.argVals[1], safe)
			srcBitC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, idxElemT, int64(n), "")
			srcBit := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, idxElemT, 0, "", idx, srcBitC)
			fromY := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpNE, "", srcBit, zeroIdx)
			val = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, elemT, 0, "", fromY, other, val)
		}
		if cs.name == "PermuteOrZero" || cs.name == "PermuteOrZeroGrouped" {
			isNeg := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpSLT, "", idx, zeroIdx)
			val = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, elemT, 0, "", isNeg, zeroElem, val)
		}
		if cs.name == "LookupOrZero" {
			limC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, idxElemT, int64(n), "")
			oob := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpUGE, "", idx, limC)
			val = e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, elemT, 0, "", oob, zeroElem, val)
		}
		res = e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDInsert), "", res, val, laneC)
	}
	return res, true
}

func (e *Emitter) lowerConcatPermute128(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 4 {
		return ssa.NoValue, false
	}
	x, loSel, hiSel, y := cs.argVals[0], cs.argVals[1], cs.argVals[2], cs.argVals[3]
	loSel = e.emitCheckedLaneIndex(loSel, 4)
	hiSel = e.emitCheckedLaneIndex(hiSel, 4)
	vecT := e.LIRFn.Value(x).TypeID
	half := sh.lanes / 2
	halfT := e.vecType(e.CGU.Type(vecT).Elem().ID(), half)

	var cands [4]ssa.ValueID
	for h := range 4 {
		mask := make([]int, half)
		for i := range mask {
			mask[i] = h*half + i
		}
		cands[h] = e.shuffle(halfT, x, y, mask)
	}
	pickHalf := func(sel ssa.ValueID) ssa.ValueID {
		sT := e.LIRFn.Value(sel).TypeID
		c0 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, sT, 0, "")
		c1 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, sT, 1, "")
		c2 := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, sT, 2, "")
		fromX := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpULT, "", sel, c2)
		lowBit := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, sT, 0, "", sel, c1)
		isHi := e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, e.I1T, lir.ICmpNE, "", lowBit, c0)
		xh := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, halfT, 0, "", isHi, cands[1], cands[0])
		yh := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, halfT, 0, "", isHi, cands[3], cands[2])
		return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, halfT, 0, "", fromX, xh, yh)
	}
	loH, hiH := pickHalf(loSel), pickHalf(hiSel)
	joinMask := make([]int, sh.lanes)
	for i := range joinMask {
		joinMask[i] = i
	}
	return e.shuffle(vecT, loH, hiH, joinMask), true
}

func (e *Emitter) lowerConcatSelectedConstant(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 3 {
		return ssa.NoValue, false
	}
	x, imm, y := cs.argVals[0], cs.argVals[1], cs.argVals[2]
	vecT := e.LIRFn.Value(x).TypeID
	n := sh.lanes
	group := 128 / sh.elemBits
	if c, ok := e.constIntVal(imm); ok {
		mask := make([]int, n)
		for base := 0; base < n; base += group {
			for i := range group {
				var sel int
				if group == 2 {
					sel = int((c >> uint(base+i)) & 1)
				} else {
					sel = int((c >> uint(2*i)) & 3)
				}
				if i < group/2 {
					mask[base+i] = base + sel
				} else {
					mask[base+i] = n + base + sel
				}
			}
		}
		return e.shuffle(vecT, x, y, mask), true
	}
	// Dynamic selector fallback via lane-by-lane extract/select.
	elemT := e.CGU.Type(vecT).Elem().ID()
	imm32 := e.coerceIntScalar(imm, e.I32T, false)
	selMaskVal := int64(3)
	if group == 2 {
		selMaskVal = 1
	}
	selMaskC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, selMaskVal, "")
	res := e.undefVec(vecT)
	for base := 0; base < n; base += group {
		baseC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, int64(base), "")
		for i := range group {
			shiftBit := int64(2 * i)
			if group == 2 {
				shiftBit = int64(base + i)
			}
			shC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, shiftBit, "")
			raw := e.LIRFn.AddValue(e.CurBlk, lir.OpLShr, e.I32T, 0, "", imm32, shC)
			sel := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, e.I32T, 0, "", raw, selMaskC)
			idx := e.LIRFn.AddValue(e.CurBlk, lir.OpIAdd, e.I32T, 0, "", baseC, sel)
			src := x
			if i >= group/2 {
				src = y
			}
			val := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, elemT, int64(lir.SIMDExtract), "", src, idx)
			outC := e.LIRFn.AddValue(e.CurBlk, lir.OpConstInt, e.I32T, int64(base+i), "")
			res = e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDInsert), "", res, val, outC)
		}
	}
	return res, true
}

func (e *Emitter) lowerPermuteScalars(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 {
		return ssa.NoValue, false
	}
	x, selector := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	n := sh.lanes
	group := 128 / sh.elemBits
	start := 0
	if cs.name == "permuteScalarsHi" || cs.name == "permuteScalarsHiGrouped" {
		start = 4
	}
	lane := func(i, sel int) int {
		if i%group < start || i%group >= start+4 {
			return i
		}
		return (i/group)*group + start + sel
	}
	if c, ok := e.constIntVal(selector); ok {
		mask := make([]int, n)
		for i := range mask {
			sel := int(uint64(c)>>uint(2*(i%4))) & 3
			mask[i] = lane(i, sel)
		}
		return e.shuffle(vecT, x, e.undefVec(vecT), mask), true
	}
	// Variable selector: mux 4 fixed shuffles with vector masks (no memory spills).
	var cands [4]ssa.ValueID
	for s := range 4 {
		mask := make([]int, n)
		for i := range mask {
			mask[i] = lane(i, s)
		}
		cands[s] = e.shuffle(vecT, x, e.undefVec(vecT), mask)
	}
	ivT := e.intVecType(sh.elemBits, n)
	c1T := e.i1VecType(n)
	packedElem := e.coerceIntScalar(selector, e.intScalarType(sh.elemBits), false)
	packed := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, ivT, int64(lir.SIMDSplat), "", packedElem)
	zeroV := e.zeroVec(ivT)
	var bits [2]ssa.ValueID
	for b := range 2 {
		maskVals := make([]int64, n)
		for i := range maskVals {
			maskVals[i] = 1 << uint(2*(i%4)+b)
		}
		mv := e.constIntVec(ivT, maskVals)
		masked := e.LIRFn.AddValue(e.CurBlk, lir.OpAnd, ivT, 0, "", packed, mv)
		bits[b] = e.LIRFn.AddValue(e.CurBlk, lir.OpICmp, c1T, lir.ICmpNE, "", masked, zeroV)
	}
	lo := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", bits[0], cands[1], cands[0])
	hi := e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", bits[0], cands[3], cands[2])
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSelect, vecT, 0, "", bits[1], hi, lo), true
}

func (e *Emitter) lowerCompressExpand(cs callSpec, sh vecShape) (ssa.ValueID, bool) {
	if len(cs.argVals) != 2 {
		return ssa.NoValue, false
	}
	x, mask := cs.argVals[0], cs.argVals[1]
	vecT := e.LIRFn.Value(x).TypeID
	active := e.nonZeroMaskI1(mask, sh.lanes)
	if cs.name == "Compress" {
		ivT := e.intVecType(sh.elemBits, sh.lanes)
		bits := e.bitcast(x, ivT)
		comp := e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, ivT, int64(lir.SIMDCompress), "", bits, active, e.zeroVec(ivT))
		return e.bitcast(comp, vecT), true
	}
	// Expand: store to a private stack slot and llvm.masked.expandload.
	slot := e.LIRFn.AddValue(e.LIRFn.EntryBlock(), lir.OpStackAlloc, e.PtrT, int64(sh.totalBits/8), "simd.exp")
	e.LIRFn.Value(slot).AddFlags(lir.EncodeAlignFlag(max(int64(sh.totalBits/8), 16)))
	_ = e.LIRFn.AddValue(e.CurBlk, lir.OpStore, e.VoidT, max(int64(sh.elemBits/8), 1), "", slot, x)
	return e.LIRFn.AddValue(e.CurBlk, lir.OpSIMD, vecT, int64(lir.SIMDMaskedExpandLoad), "", slot, active, e.zeroVec(vecT)), true
}
