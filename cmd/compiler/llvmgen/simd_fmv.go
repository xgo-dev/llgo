package llvmgen

import "github.com/xgo-dev/llgo/cmd/compiler/llvmfmv"

// SpecializeSIMD runs the guard specialization supported by this target.
func (pkg Package) SpecializeSIMD() error {
	target := pkg.Prog.Target()
	switch target.effectiveGOARCH() {
	case "amd64":
		return llvmfmv.Run(pkg.Module(), target.goArchitectureSetting(target.GOAMD64))
	case "arm64":
		return llvmfmv.Run(pkg.Module(), target.goArchitectureSetting(target.GOARM64))
	default:
		return nil
	}
}

// MarkSIMDFMV records a source query and the execution contract of an
// explicitly selected Midway implementation.
func (f Function) MarkSIMDFMV(width int, query string) {
	switch f.Prog.Target().GOARCH {
	case "amd64":
		llvmfmv.MarkMidwayFloor(f.impl, width)
	case "arm64":
		llvmfmv.MarkARM64MidwayFloor(f.impl, width)
	default:
		return
	}
	if query != "" {
		f.impl.AddFunctionAttr(f.Prog.ctx.CreateStringAttribute(llvmfmv.QueryAttribute, query))
	}
}

// MarkX86VPCLMUL512 identifies a fixed-width archsimd polynomial multiply
// that can be specialized under the AVX512VPCLMULQDQ predicate.
func (f Function) MarkX86VPCLMUL512(lanes string) {
	f.impl.AddTargetDependentFunctionAttr(llvmfmv.X86VPCLMUL512Attribute, lanes)
}

// MarkX86Permute preserves the indexed table lookup for guarded lowering.
func (f Function) MarkX86Permute(method string) {
	f.impl.AddTargetDependentFunctionAttr(llvmfmv.X86PermuteAttribute, method)
}

// MarkX86Packed preserves an archsimd method for local packed lowering.
func (f Function) MarkX86Packed(method string) {
	f.impl.AddTargetDependentFunctionAttr(llvmfmv.X86PackedAttribute, method)
}

// MarkARM64PMULL records the operand lanes of an archsimd polynomial multiply
// so an eligible caller can emit the instruction without importing its body.
func (f Function) MarkARM64PMULL(lanes string) {
	f.impl.AddTargetDependentFunctionAttr(llvmfmv.ARM64PMULLAttribute, lanes)
}

// EnableARM64PMULL permits hardware multiply in a native archsimd or bridge
// body. Its caller retains its own target and Go feature-query semantics.
func (f Function) EnableARM64PMULL() {
	llvmfmv.EnableARM64PMULL(f.impl)
}

// AllowSIMDDispatcherInlining separates a compiler-required physical source
// frame from the synthetic FMV entry. The implementation retains its frame;
// the tail-only dispatcher may inline without changing the source call stack.
// Callers must not set this for an explicit noinline directive or -l.
func (f Function) AllowSIMDDispatcherInlining() {
	switch f.Prog.Target().GOARCH {
	case "amd64", "arm64":
		f.impl.AddFunctionAttr(f.Prog.ctx.CreateStringAttribute(llvmfmv.InlineEntryAttribute, ""))
	}
}
