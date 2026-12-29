package lower

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// lowerFloatToInt lowers Go float32/float64 -> integer conversions.
//
// On amd64, Go's gc compiler uses SSE CVTTSS2SI/CVTTSD2SI (returning MinInt
// on NaN or out-of-range inputs) with wider signed conversion + truncation for
// uint8/uint16/uint32 and a split-at-2^63 sequence for uint64/uint/uintptr.
// When SaturatingFloatToInt (-d=converthash=...) is enabled on amd64, Go 1.27
// adjusts CVTT overflow/NaN outputs using the input float sign bit (+qNaN/+inf
// -> MaxInt, -qNaN/-inf -> MinInt) and clamps negative values to 0 on uint32/
// uint64 while preserving sign-dependent NaN behavior. Guarding OpFPToSI with
// range checks avoids LLVM fptosi poison while matching gc bit-for-bit.
//
// On arm64 and other architectures, saturating LLVM intrinsics
// (llvm.fptosi.sat / llvm.fptoui.sat) match Go's arm64/portable semantics.
func (fl *funcLowerer) lowerFloatToInt(v goir.Value, sk, dk goir.TypeKind, src ssa.ValueID, dstPhys lir.TypeID) {
	dw := intBitWidth(dk, fl.tl.wordSize)
	saturating := fl.pl.opts.SaturatingFloatToInt
	if fl.pl.opts.Target != nil && fl.pl.opts.Target.GOARCH == "amd64" {
		if saturating {
			fl.valMap[v.ID()] = fl.lowerFloatToIntAMD64Saturating(sk, dk, src, dstPhys, dw)
		} else {
			fl.valMap[v.ID()] = fl.lowerFloatToIntAMD64(sk, dk, src, dstPhys, dw)
		}
		return
	}
	if isSignedIntKind(dk) {
		if dw <= 32 {
			sat32 := fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.i32T, int64(lir.HWFPToSISat), "fptosi.sat", src)
			if dw < 32 {
				fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", sat32)
			} else {
				fl.valMap[v.ID()] = sat32
			}
			return
		}
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, dstPhys, int64(lir.HWFPToSISat), "fptosi.sat", src)
		return
	}
	if dw < 32 {
		sat32 := fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.i32T, int64(lir.HWFPToSISat), "fptosi.sat", src)
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", sat32)
		return
	}
	if dw < 64 && !saturating {
		sat64 := fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, fl.tl.i64T, int64(lir.HWFPToSISat), "fptosi.sat", src)
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", sat64)
		return
	}
	fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpHWIntrinsic, dstPhys, int64(lir.HWFPToUISat), "fptoui.sat", src)
}

func (fl *funcLowerer) lowerFloatToIntAMD64Saturating(sk, dk goir.TypeKind, src ssa.ValueID, dstPhys lir.TypeID, dw int64) ssa.ValueID {
	if isSignedIntKind(dk) {
		if dw <= 32 {
			i32v := fl.emitAMD64FloatToSignedIntSaturating(sk, src, fl.tl.i32T, 32)
			if dw < 32 {
				return fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", i32v)
			}
			return i32v
		}
		return fl.emitAMD64FloatToSignedIntSaturating(sk, src, dstPhys, 64)
	}
	if dw < 32 {
		i32v := fl.emitAMD64FloatToSignedIntSaturating(sk, src, fl.tl.i32T, 32)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", i32v)
	}
	return fl.emitAMD64FloatToUnsignedIntSaturating(sk, src, dstPhys, uint(dw))
}

// emitAMD64FloatToSignedIntSaturating mirrors Go 1.27 AMD64.rules converthash:
//
//	y = CVTT(x)
//	res = y ^ ((y & ^signBits(x)) >> (bits-1))
//
// Mapping +overflow/+inf/+qNaN to MaxInt and -overflow/-inf/-qNaN to MinInt.
func (fl *funcLowerer) emitAMD64FloatToSignedIntSaturating(sk goir.TypeKind, src ssa.ValueID, dstT lir.TypeID, bits uint) ssa.ValueID {
	return fl.emitAMD64FloatToSignedIntSaturatingWithSign(sk, src, src, dstT, bits)
}

func (fl *funcLowerer) emitAMD64FloatToSignedIntSaturatingWithSign(sk goir.TypeKind, src, signSrc ssa.ValueID, dstT lir.TypeID, bits uint) ssa.ValueID {
	y := fl.emitAMD64FloatToSignedInt(sk, src, dstT, bits)
	var signAligned ssa.ValueID
	switch {
	case sk == goir.TypeFloat32 && bits == 32:
		signAligned = fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.i32T, 0, "", signSrc)
	case sk == goir.TypeFloat64 && bits == 64:
		signAligned = fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.i64T, 0, "", signSrc)
	case sk == goir.TypeFloat64 && bits == 32:
		f64Bits := fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.i64T, 0, "", signSrc)
		sh32 := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i64T, 32, "")
		hi32 := fl.lirFn.AddValue(fl.curBlk, lir.OpLShr, fl.tl.i64T, 0, "", f64Bits, sh32)
		signAligned = fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, fl.tl.i32T, 0, "", hi32)
	default: // float32 -> 64-bit
		f32Bits := fl.lirFn.AddValue(fl.curBlk, lir.OpBitCast, fl.tl.i32T, 0, "", signSrc)
		signAligned = fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, fl.tl.i64T, 0, "", f32Bits)
	}
	allOnes := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstT, -1, "")
	notSign := fl.lirFn.AddValue(fl.curBlk, lir.OpXor, dstT, 0, "", signAligned, allOnes)
	masked := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, dstT, 0, "", y, notSign)
	shiftAmt := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstT, int64(bits-1), "")
	flipMask := fl.lirFn.AddValue(fl.curBlk, lir.OpAShr, dstT, 0, "", masked, shiftAmt)
	return fl.lirFn.AddValue(fl.curBlk, lir.OpXor, dstT, 0, "", y, flipMask)
}

// emitAMD64FloatToUnsignedIntSaturating mirrors Go 1.27 ssagen floatToUint
// with converthash enabled for uint32 (bits=32) and uint64 (bits=64):
//   - finite x < 0 -> 0
//   - finite 0 <= x < 2^(bits-1) -> signedSat(x)
//   - x >= 2^(bits-1) or NaN -> signedSat(x - 2^(bits-1)) | (1 << (bits-1))
//
// Passing original src as signSrc preserves +/-qNaN sign bits regardless of
// whether an optimizer canonicalizes NaN payloads across fsub.
func (fl *funcLowerer) emitAMD64FloatToUnsignedIntSaturating(sk goir.TypeKind, src ssa.ValueID, dstT lir.TypeID, bits uint) ssa.ValueID {
	srcT := fl.floatPhysType(sk)
	cutoff := fl.addFloatConst(srcT, sk, float64(uint64(1)<<(bits-1)))
	zeroF := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, srcT, 0, "")
	low := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpOLT, "", src, cutoff)
	neg := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpOLT, "", src, zeroF)
	adjusted := fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, srcT, 0, "", src, cutoff)
	input := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, srcT, 0, "", low, src, adjusted)
	ret := fl.emitAMD64FloatToSignedIntSaturatingWithSign(sk, input, src, dstT, bits)
	zeroI := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstT, 0, "")
	resLow := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, dstT, 0, "", neg, zeroI, ret)
	highBit := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstT, int64(-1)<<(bits-1), "")
	resHigh := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, dstT, 0, "", ret, highBit)
	return fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, dstT, 0, "", low, resLow, resHigh)
}

func (fl *funcLowerer) lowerFloatToIntAMD64(sk, dk goir.TypeKind, src ssa.ValueID, dstPhys lir.TypeID, dw int64) ssa.ValueID {
	if isSignedIntKind(dk) {
		if dw <= 32 {
			i32v := fl.emitAMD64FloatToSignedInt(sk, src, fl.tl.i32T, 32)
			if dw < 32 {
				return fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", i32v)
			}
			return i32v
		}
		return fl.emitAMD64FloatToSignedInt(sk, src, dstPhys, 64)
	}
	if dw < 32 {
		i32v := fl.emitAMD64FloatToSignedInt(sk, src, fl.tl.i32T, 32)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", i32v)
	}
	if dw < 64 {
		i64v := fl.emitAMD64FloatToSignedInt(sk, src, fl.tl.i64T, 64)
		return fl.lirFn.AddValue(fl.curBlk, lir.OpTrunc, dstPhys, 0, "", i64v)
	}

	// uint64 / uint / uintptr on amd64: mirror gc's split-at-2^63 sequence.
	// Values < 2^63 (and NaN) convert directly via signed 64-bit CVTT; values
	// >= 2^63 subtract 2^63, convert via signed 64-bit CVTT, and OR in 1<<63.
	srcT := fl.floatPhysType(sk)
	cutoff := fl.addFloatConst(srcT, sk, float64(uint64(1)<<63))
	high := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpOGE, "", src, cutoff)
	adjusted := fl.lirFn.AddValue(fl.curBlk, lir.OpFSub, srcT, 0, "", src, cutoff)
	input := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, srcT, 0, "", high, adjusted, src)
	ret := fl.emitAMD64FloatToSignedInt(sk, input, dstPhys, 64)
	highBit := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstPhys, math.MinInt64, "")
	zero := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstPhys, 0, "")
	hiMask := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, dstPhys, 0, "", high, highBit, zero)
	return fl.lirFn.AddValue(fl.curBlk, lir.OpOr, dstPhys, 0, "", ret, hiMask)
}

// emitAMD64FloatToSignedInt lowers float -> signed i32/i64 with x86 CVTT
// overflow semantics (NaN or out-of-range -> MinInt) while keeping OpFPToSI
// inputs strictly in [-2^(bits-1), 2^(bits-1)) so LLVM never produces poison.
func (fl *funcLowerer) emitAMD64FloatToSignedInt(sk goir.TypeKind, src ssa.ValueID, dstT lir.TypeID, bits uint) ssa.ValueID {
	srcT := fl.floatPhysType(sk)
	bound := float64(uint64(1) << (bits - 1))
	lower := fl.addFloatConst(srcT, sk, -bound)
	upper := fl.addFloatConst(srcT, sk, bound)
	tooLow := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpULT, "", src, lower)
	tooHigh := fl.lirFn.AddValue(fl.curBlk, lir.OpFCmp, fl.tl.i1T, lir.FCmpUGE, "", src, upper)
	invalid := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i1T, 0, "", tooLow, tooHigh)
	zeroF := fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, srcT, 0, "")
	safe := fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, srcT, 0, "", invalid, zeroF, src)
	cvt := fl.lirFn.AddValue(fl.curBlk, lir.OpFPToSI, dstT, 0, "", safe)
	minInt := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, dstT, int64(-1)<<(bits-1), "")
	return fl.lirFn.AddValue(fl.curBlk, lir.OpSelect, dstT, 0, "", invalid, minInt, cvt)
}

func (fl *funcLowerer) floatPhysType(sk goir.TypeKind) lir.TypeID {
	if sk == goir.TypeFloat32 {
		return fl.tl.f32T
	}
	return fl.tl.f64T
}

func (fl *funcLowerer) addFloatConst(physT lir.TypeID, sk goir.TypeKind, val float64) ssa.ValueID {
	var bits int64
	if sk == goir.TypeFloat32 {
		bits = int64(math.Float32bits(float32(val)))
	} else {
		bits = int64(math.Float64bits(val))
	}
	return fl.lirFn.AddValue(fl.curBlk, lir.OpConstFloat, physT, bits, "")
}
