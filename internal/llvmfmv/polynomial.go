package llvmfmv

import "github.com/xgo-dev/llvm"

func replaceableMultiplyCall(call, callee llvm.Value) bool {
	// Keep exceptional edges, musttail transfers and operand bundles intact.
	return !call.IsACallInst().IsNil() && call.CalledValue() == callee && call.CalledFunctionType() == callee.GlobalValueType() &&
		call.TailCallKind() != llvm.TailCallKindMustTail && !hasOutlineBundles(call)
}

func binaryUint64Vector(fn llvm.Value, lanes int) bool {
	ft := fn.GlobalValueType()
	vector := llvm.VectorType(fn.Type().Context().Int64Type(), lanes)
	params := ft.ParamTypes()
	return !ft.IsFunctionVarArg() && ft.ReturnType() == vector && len(params) == 2 && params[0] == vector && params[1] == vector
}
