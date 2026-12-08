package cl

import (
	"github.com/xgo-dev/llgo/types"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/ssa"
)

func x86GuardedSIMDMethod(target *llvmgen.Target, source *ssa.Function, op llvmgen.SIMDOp) (simdMethodMarker, string) {
	switch {
	case guardedX86Permute(source, op):
		return llvmgen.Function.MarkX86Permute, source.Name()
	case guardedX86Packed(source, op) || guardedWindowsFMA(target, op):
		method := source.Name()
		if op == llvmgen.SIMDConvert {
			// Win64 passes XMM arguments indirectly. A conversion can change the source shape.
			method = source.Signature.Recv().Type().(*types.Named).Obj().Name() + "." + method
		}
		return llvmgen.Function.MarkX86Packed, method
	}
	return nil, ""
}

// Only full dynamic permutations that have a target intrinsic need to remain
// calls during frontend lowering. Small dword/qword single-table permutations
// continue through the existing inline shuffle lowering.
func guardedX86Permute(fn *ssa.Function, op llvmgen.SIMDOp) bool {
	switch op {
	case llvmgen.SIMDConcatPermute:
		return true
	case llvmgen.SIMDPermute:
		recv := fn.Signature.Recv().Type()
		lanes, _ := llvmgen.SIMDNumericShape(recv)
		return simdVectorBits(recv) > 128 || lanes.Len() > 4
	}
	return false
}

// lookupSIMD has already checked the archsimd method signature. For example,
// Go 1.27 declares wide saturating concatenations only in their grouped form.
// Keep these calls for the instruction tables in llvmfmv/x86_packed.go and x86_convert.go.
func guardedX86Packed(fn *ssa.Function, op llvmgen.SIMDOp) bool {
	switch op {
	case llvmgen.SIMDExpand:
		recv := fn.Signature.Recv().Type()
		lanes, _ := llvmgen.SIMDNumericShape(recv)
		return simdVectorBits(recv) == 512 && lanes.Len() >= 32
	case llvmgen.SIMDRound, llvmgen.SIMDConvert:
		recv, ok := fn.Signature.Recv().Type().(*types.Named)
		if !ok || recv.Obj().Pkg().Path() != "simd/archsimd" {
			return false
		}
		lanes, ok := llvmgen.SIMDNumericShape(recv)
		if !ok || lanes.Elem().Underlying().(*types.Basic).Info()&types.IsFloat == 0 {
			return false
		}
		switch fn.Name() {
		case "Round", "ConvertToInt32", "ConvertToUint32", "ConvertToInt64", "ConvertToUint64":
			return true
		}
	case llvmgen.SIMDSaturateConcat, llvmgen.SIMDSaturateConcatGrouped, llvmgen.SIMDMulSign, llvmgen.SIMDDotProductPairsSaturated, llvmgen.SIMDPermuteOrZero, llvmgen.SIMDPermuteOrZeroGrouped,
		llvmgen.SIMDAddOddSubEven, llvmgen.SIMDConcatAddPairs, llvmgen.SIMDConcatSubPairs,
		llvmgen.SIMDConcatAddPairsSaturated, llvmgen.SIMDConcatSubPairsSaturated:
		return true
	}
	return false
}

// Low Windows baselines retain the fused Go runtime fallback until a local
// feature guard establishes that LLVM can issue a hardware instruction.
func guardedWindowsFMA(target *llvmgen.Target, op llvmgen.SIMDOp) bool {
	switch op {
	case llvmgen.SIMDFMA, llvmgen.SIMDMulAddEvenSubOdd, llvmgen.SIMDMulAddOddSubEven:
		return target.UsesSIMDFMAFallback()
	}
	return false
}
