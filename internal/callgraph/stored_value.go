// Adapted from llvmorg-22.1.8, llvm/lib/Analysis/AliasAnalysis.cpp (isNoAliasCall).
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

package callgraph

import "github.com/xgo-dev/llvm"

// isNoAliasCall follows LLVM's CallBase::hasRetAttr. For example,
// declare noalias ptr @alloc() supplies noalias even on a plain call ptr @alloc().
func isNoAliasCall(v llvm.Value) bool {
	if v.IsAInstruction().IsNil() {
		return false
	}
	switch v.InstructionOpcode() {
	case llvm.Call, llvm.Invoke, llvm.CallBr:
		kind := llvm.AttributeKindID("noalias")
		if !v.GetCallSiteEnumAttribute(0, kind).IsNil() {
			return true
		}
		fn := v.CalledValue().IsAFunction()
		return !fn.IsNil() && fn.GlobalValueType() == v.CalledFunctionType() && !fn.GetEnumAttributeAtIndex(0, kind).IsNil()
	}
	return false
}
