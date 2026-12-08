package cl

import (
	"github.com/xgo-dev/llgo/types"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmfmv"
	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/midway"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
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

type simdMethodMarker func(llvmgen.Function, string)

// A target can keep a recognized method call until FMV knows the caller's
// features. The same marker identifies its declaration to the backend.
func guardedSIMDMethod(target *llvmgen.Target, source *ssa.Function, op llvmgen.SIMDOp) (simdMethodMarker, string) {
	if target.GOARCH == "amd64" && source.Signature.Recv() != nil {
		return x86GuardedSIMDMethod(target, source, op)
	}
	return nil, ""
}

func (p *context) markSIMDFMV(fn llvmgen.Function, source *ssa.Function) {
	arch := p.prog.Target().GOARCH
	if fn == nil || (arch != "amd64" && arch != "arm64") {
		return
	}
	if source.Signature.Recv() != nil {
		p.markGuardedSIMDMethod(fn, source)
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

func (p *context) markGuardedSIMDMethod(fn llvmgen.Function, source *ssa.Function) {
	target := p.prog.Target()
	op, ok := lookupSIMD(source, target.GOARCH)
	if !ok {
		return
	}
	mark, method := guardedSIMDMethod(target, source, op.op)
	if mark == nil {
		return
	}
	mark(fn, method)
	if source.Pkg == p.goPkg || !p.inlineBodyImportsEnabled() || fn.HasBody() || hasNoInlineDirective(source) {
		return
	}
	// An optimizing caller can fold the portable body, for example when
	// permutation indices are constant. FMV only needs the marker above.
	p.buildSIMDMethodBody(fn, source, op)
	p.pkg.Module().NamedFunction(fn.Name()).SetLinkage(llvm.AvailableExternallyLinkage)
	fn.Inline(llvmgen.AlwaysInline)
}
