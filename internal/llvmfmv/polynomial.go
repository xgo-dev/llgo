package llvmfmv

import "github.com/xgo-dev/llvm"

func replaceableSIMDCall(call, callee llvm.Value) bool {
	// Keep exceptional edges, musttail transfers and operand bundles intact.
	return !call.IsACallInst().IsNil() && call.CalledValue() == callee && call.CalledFunctionType() == callee.GlobalValueType() &&
		call.TailCallKind() != llvm.TailCallKindMustTail && !hasOutlineBundles(call)
}

// A polynomial multiply takes two uint64 vectors and returns the same type.
func binaryUint64VectorLanes(fn llvm.Value) int {
	ft := fn.GlobalValueType()
	ret := ft.ReturnType()
	params := ft.ParamTypes()
	if ft.IsFunctionVarArg() || len(params) != 2 || params[0] != ret || params[1] != ret ||
		ret.TypeKind() != llvm.VectorTypeKind || ret.ElementType() != ret.Context().Int64Type() {
		return 0
	}
	return ret.VectorSize()
}
