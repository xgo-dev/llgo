package cl

import (
	"go/types"

	"github.com/xgo-dev/llgo/internal/llvmfmv"
	"github.com/xgo-dev/llgo/internal/midway"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
)

// Identify the actual archsimd declarations, including those in another package.
// The lane pair describes which uint64 each operand contributes to the product.
func simdFMVMethod(fn *ssa.Function, arch string) (query, multiplyLanes string) {
	obj, ok := fn.Object().(*types.Func)
	sig := fn.Signature
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "simd/archsimd" ||
		sig.Recv() == nil || !types.Identical(obj.Type(), sig) {
		return "", ""
	}
	recv, ok := sig.Recv().Type().(*types.Named)
	if !ok || recv.Obj().Pkg() != obj.Pkg() || sig.Variadic() || sig.Results().Len() != 1 {
		return "", ""
	}
	result := sig.Results().At(0).Type()
	if sig.Params().Len() == 0 && types.Identical(result, types.Typ[types.Bool]) {
		switch {
		case arch == "amd64" && recv.Obj().Name() == "X86Features":
			return llvmfmv.X86Query(obj.Name()), ""
		case arch == "arm64" && recv.Obj().Name() == "ARM64Features" && obj.Name() == "PMULL":
			return llvmfmv.ARM64PMULLQuery, ""
		}
	}
	name := recv.Obj().Name()
	arm64Multiply := arch == "arm64" && name == "Uint64x2"
	x86Multiply := arch == "amd64" && (name == "Uint64x2" || name == "Uint64x4" || name == "Uint64x8")
	if (arm64Multiply || x86Multiply) && sig.Params().Len() == 1 &&
		types.Identical(sig.Params().At(0).Type(), recv) && types.Identical(result, recv) {
		switch obj.Name() {
		case "carrylessMultiplyWidenLo":
			if arm64Multiply {
				return "", "00"
			}
		case "CarrylessMultiplyEven":
			return "", "00"
		case "CarrylessMultiplyEvenOdd":
			return "", "01"
		case "CarrylessMultiplyOddEven":
			return "", "10"
		case "CarrylessMultiplyOdd":
			return "", "11"
		}
	}
	return "", ""
}

// The fixed-width bridge methods convert their Go storage to archsimd
// vectors and unconditionally perform the hardware multiply. Keep those
// conversions in the Go body; the bridge signature is a storage ABI.
func nativeARM64PMULLBridge(fn *types.Func) bool {
	if fn.Pkg() == nil || fn.Pkg().Path() != "simd/internal/bridge" ||
		(fn.Name() != "CarrylessMultiplyEven" && fn.Name() != "CarrylessMultiplyOdd") {
		return false
	}
	sig := fn.Signature()
	if sig.Recv() == nil || sig.Params().Len() != 1 || sig.Results().Len() != 1 {
		return false
	}
	recv, ok := sig.Recv().Type().(*types.Named)
	return ok && recv.Obj().Pkg() == fn.Pkg() && recv.Obj().Name() == "Uint64x2" &&
		types.Identical(sig.Params().At(0).Type(), recv) && types.Identical(sig.Results().At(0).Type(), recv)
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
	if fn.Signature.Recv() == nil {
		return false
	}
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

func (p *context) markSIMDFMV(fn llssa.Function, source *ssa.Function) {
	arch := p.prog.Target().GOARCH
	if fn == nil || (arch != "amd64" && arch != "arm64") {
		return
	}
	if arch == "amd64" && source.Signature.Recv() != nil {
		p.markGuardedX86Method(fn, source)
	}
	query, lanes := simdFMVMethod(source, arch)
	if lanes != "" {
		if arch == "amd64" {
			fn.MarkX86VPCLMUL512(lanes)
		} else {
			fn.MarkARM64PMULL(lanes)
		}
	}
	if origin := source.Origin(); origin != nil {
		source = origin
	}
	var width int
	if obj, ok := source.Object().(*types.Func); ok && source.Synthetic == "" {
		width = midway.ImplementationWidth(obj)
		if arch == "arm64" && nativeARM64PMULLBridge(obj) {
			fn.EnableARM64PMULL()
		}
	}
	fn.MarkSIMDFMV(width, query)
}

// Low Windows baselines retain the fused Go runtime fallback until a local
// feature guard establishes that LLVM can issue a hardware instruction.
func (p *context) guardedWindowsFMA(op llssa.SIMDOp) bool {
	switch op {
	case llssa.SIMDFMA, llssa.SIMDMulAddEvenSubOdd, llssa.SIMDMulAddOddSubEven:
		return p.prog.Target().UsesSIMDFMAFallback()
	}
	return false
}

func (p *context) markGuardedX86Method(fn llssa.Function, source *ssa.Function) {
	op, ok := lookupSIMD(source, "amd64")
	if !ok {
		return
	}
	switch {
	case guardedX86Permute(source, op.op):
		fn.MarkX86Permute(source.Name())
	case guardedX86Packed(source, op.op) || p.guardedWindowsFMA(op.op):
		method := source.Name()
		if op.op == llssa.SIMDConvert {
			// Win64 passes XMM arguments indirectly. A conversion can change the source shape.
			method = source.Signature.Recv().Type().(*types.Named).Obj().Name() + "." + method
		}
		fn.MarkX86Packed(method)
	default:
		return
	}
	// Expose the original portable lowering to the caller's optimizer.
	// Constant index shuffles, for example, still fold without LTO.
	if source.Pkg != p.goPkg && !p.options.DeclarationsOnly && !p.options.DisableInlineBodyImports && !fn.HasBody() {
		p.buildSIMDMethodBody(fn, source, op)
		p.pkg.Module().NamedFunction(fn.Name()).SetLinkage(llvm.AvailableExternallyLinkage)
		if !disableInline && !hasNoInlineDirective(source) {
			fn.Inline(llssa.AlwaysInline)
		}
	}
}
