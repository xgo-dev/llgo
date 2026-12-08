package cl

import (
	"go/types"

	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

func x86GuardedSIMDMethod(target *llssa.Target, source *ssa.Function, op llssa.SIMDOp) (simdMethodMarker, string) {
	switch {
	case guardedX86Permute(source, op):
		return llssa.Function.MarkX86Permute, source.Name()
	case guardedX86Packed(source, op) || guardedWindowsFMA(target, op):
		method := source.Name()
		if op == llssa.SIMDConvert {
			// Win64 passes XMM arguments indirectly. A conversion can change the source shape.
			method = source.Signature.Recv().Type().(*types.Named).Obj().Name() + "." + method
		}
		return llssa.Function.MarkX86Packed, method
	}
	return nil, ""
}

// Only full dynamic permutations that have a target intrinsic need to remain
// calls during frontend lowering. Small dword/qword single-table permutations
// continue through the existing inline shuffle lowering.
func guardedX86Permute(fn *ssa.Function, op llssa.SIMDOp) bool {
	switch op {
	case llssa.SIMDConcatPermute:
		return true
	case llssa.SIMDPermute:
		recv := fn.Signature.Recv().Type()
		lanes, _ := llssa.SIMDNumericShape(recv)
		return simdVectorBits(recv) > 128 || lanes.Len() > 4
	}
	return false
}

// lookupSIMD has already checked the archsimd method signature. For example,
// Go 1.27 declares wide saturating concatenations only in their grouped form.
// Keep these calls for the instruction tables in llvmfmv/x86_packed.go and x86_convert.go.
func guardedX86Packed(fn *ssa.Function, op llssa.SIMDOp) bool {
	switch op {
	case llssa.SIMDExpand:
		recv := fn.Signature.Recv().Type()
		lanes, _ := llssa.SIMDNumericShape(recv)
		return simdVectorBits(recv) == 512 && lanes.Len() >= 32
	case llssa.SIMDRound, llssa.SIMDConvert:
		recv, ok := fn.Signature.Recv().Type().(*types.Named)
		if !ok || recv.Obj().Pkg().Path() != "simd/archsimd" {
			return false
		}
		lanes, ok := llssa.SIMDNumericShape(recv)
		if !ok || lanes.Elem().Underlying().(*types.Basic).Info()&types.IsFloat == 0 {
			return false
		}
		switch fn.Name() {
		case "Round", "ConvertToInt32", "ConvertToUint32", "ConvertToInt64", "ConvertToUint64":
			return true
		}
	case llssa.SIMDSaturateConcat, llssa.SIMDSaturateConcatGrouped, llssa.SIMDMulSign, llssa.SIMDDotProductPairsSaturated, llssa.SIMDPermuteOrZero, llssa.SIMDPermuteOrZeroGrouped,
		llssa.SIMDAddOddSubEven, llssa.SIMDConcatAddPairs, llssa.SIMDConcatSubPairs,
		llssa.SIMDConcatAddPairsSaturated, llssa.SIMDConcatSubPairsSaturated:
		return true
	}
	return false
}

// Low Windows baselines retain the fused Go runtime fallback until a local
// feature guard establishes that LLVM can issue a hardware instruction.
func guardedWindowsFMA(target *llssa.Target, op llssa.SIMDOp) bool {
	switch op {
	case llssa.SIMDFMA, llssa.SIMDMulAddEvenSubOdd, llssa.SIMDMulAddOddSubEven:
		return target.UsesSIMDFMAFallback()
	}
	return false
}
