package llvmfmv

import "github.com/xgo-dev/llvm"

// X86VPCLMUL512Attribute identifies the two lanes selected by an official
// Uint64x8 carryless multiply. The ordinary Go method remains the fallback.
const X86VPCLMUL512Attribute = "llgo.x86.vpclmul512"
const vpclmul512Query = "x86.avx512vpclmulqdq"

func (a *wideABI) recordVPCLMUL512(fn llvm.Value) {
	lanes := stringAttribute(fn, X86VPCLMUL512Attribute)
	switch lanes {
	case "00", "01", "10", "11":
		if binaryUint64Vector(fn, 8) {
			if a.pclmul512 == nil {
				a.pclmul512 = make(map[llvm.Value]uint64)
			}
			// Bit 0 selects x's input; bit 4 selects y's input.
			a.pclmul512[fn] = uint64(lanes[0]-'0') | uint64(lanes[1]-'0')<<4
		}
	}
}

// Replace the tagged Go calls only in a profile dispatched on the effective
// AVX512VPCLMULQDQ predicate. Raw calls and width-only copies retain the Go
// implementations, including explicitly requested portable SIMD widths.
func (a *wideABI) lowerVPCLMUL512(fn llvm.Value) {
	if len(a.pclmul512) == 0 {
		return
	}
	ctx := a.mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for call := bb.FirstInstruction(); !call.IsNil(); {
			next := llvm.NextInstruction(call)
			callee := directGuardCallee(call)
			if imm, ok := a.pclmul512[callee]; ok && replaceableMultiplyCall(call, callee) {
				b.SetInsertPointBefore(call)
				product := b.CreateIntrinsic(call.Type(), llvm.LookupIntrinsicID("llvm.x86.pclmulqdq.512"), []llvm.Value{
					call.Operand(0), call.Operand(1), llvm.ConstInt(ctx.Int8Type(), imm, false),
				}, "")
				product.InstructionSetDebugLoc(call.InstructionDebugLoc())
				call.ReplaceAllUsesWith(product)
				call.EraseFromParentAsInstruction()
			}
			call = next
		}
	}
}
