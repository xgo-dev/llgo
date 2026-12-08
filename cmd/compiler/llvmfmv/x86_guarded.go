package llvmfmv

import "github.com/xgo-dev/llvm"

// Lower operations in a whole-function ISA version. A mixed version retains
// the source guard and can issue the same instruction in its outlined leaf.
func (a *wideABI) lowerGuardedX86(fn llvm.Value, baseline string, enabled uint64) {
	methods := len(a.guardedMethods) != 0
	compress := useZMMCompress(fn, baseline, enabled)
	if !methods && !compress {
		return
	}
	b := fn.Type().Context().NewBuilder()
	defer b.Dispose()
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for call := bb.FirstInstruction(); !call.IsNil(); {
			next := llvm.NextInstruction(call)
			callee := directGuardCallee(call)
			if !callee.IsNil() && replaceableSIMDCall(call, callee) {
				op, marked := a.guardedMethods[callee]
				var v llvm.Value
				switch {
				case marked && op.feature&enabled != 0:
					b.SetInsertPointBefore(call)
					args := make([]llvm.Value, call.ArgOperandsCount())
					for i := range args {
						args[i] = op.argument(b, call.Operand(i), i, len(args))
					}
					v = op.emit(b, args, hasAVX512VL(fn, baseline))
				case compress && narrowVBMI2Compress(callee):
					b.SetInsertPointBefore(call)
					v = emitZMMCompress(b, call.Operand(0), call.Operand(1), call.Operand(2))
				}
				if !v.IsNil() {
					v.InstructionSetDebugLoc(call.InstructionDebugLoc())
					call.ReplaceAllUsesWith(v)
					call.EraseFromParentAsInstruction()
				}
			}
			call = next
		}
	}
}
