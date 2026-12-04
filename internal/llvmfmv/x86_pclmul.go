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

func emitVPCLMUL512(b llvm.Builder, x, y llvm.Value, selector uint64) llvm.Value {
	return b.CreateIntrinsic(x.Type(), llvm.LookupIntrinsicID("llvm.x86.pclmulqdq.512"), []llvm.Value{
		x, y, llvm.ConstInt(x.Type().Context().Int8Type(), selector, false),
	}, "")
}

// Replace tagged Go calls in a profile selected by the effective VPCLMUL
// predicate. Mixed profiles use the same instruction in a guarded leaf.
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
				product := emitVPCLMUL512(b, call.Operand(0), call.Operand(1), imm)
				product.InstructionSetDebugLoc(call.InstructionDebugLoc())
				call.ReplaceAllUsesWith(product)
				call.EraseFromParentAsInstruction()
			}
			call = next
		}
	}
}
