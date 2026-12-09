package llvmfmv

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llvm"
)

// Only a private call boundary can have different operands. The application
// callee and its calling convention are identical in every machine-code body.
type outlineKey struct {
	callee    llvm.Value
	required  uint64
	signature llvm.Type
}

type guardedOperation struct {
	call     llvm.Value
	required uint64
}

// Check every guarded intrinsic before mutating any public definition.
// Go calls with bundles or musttail keep their original callee.
func (a *wideABI) validateOutlines(fn llvm.Value, queries map[llvm.Value]uint64, enabled uint64) error {
	for _, s := range a.guardedOperations(fn, queries, enabled, false) {
		call := s.call
		if hasOutlineBundles(call) {
			return fmt.Errorf("SIMD FMV cannot outline call with an operand bundle in %s", fn.Name())
		}
		if call.TailCallKind() == llvm.TailCallKindMustTail {
			return fmt.Errorf("SIMD FMV cannot outline musttail call in %s", fn.Name())
		}
	}
	return nil
}

func (a *wideABI) outlineBody(fn llvm.Value, baseline string, queries map[llvm.Value]uint64, enabled uint64, mixed bool) {
	floor := a.registerFloor(fn, baseline)
	for _, s := range a.guardedOperations(fn, queries, enabled, mixed) {
		// A call to the hardware helper must fit this version's register ABI.
		if a.signature(s.call.CalledFunctionType()) <= floor {
			a.outlineOperation(s.call, s.required, baseline)
		}
	}
}

func (a *wideABI) guardedOperations(fn llvm.Value, queries map[llvm.Value]uint64, enabled uint64, mixed bool) []guardedOperation {
	facts := blockGuards(fn, queries)
	var sites []guardedOperation
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		if facts[bb] == 0 {
			continue
		}
		for i := bb.FirstInstruction(); !i.IsNil(); i = llvm.NextInstruction(i) {
			// Keep exceptional control flow at the original call site.
			if i.IsACallInst().IsNil() {
				continue
			}
			c := i.CalledValue().IsAFunction()
			if c.IsNil() || (!mixed && c.IntrinsicID() == 0) {
				continue
			}
			req := a.operation(i, c).isa
			// Even a dominated VPCLMUL call needs the independent PCLMULQDQ
			// check. Only the version selected by the resolver can specialize it.
			if req&predicateBits[vpclmul512Query] != 0 {
				continue
			}
			if req&^enabled != 0 && req&^(facts[bb]|enabled) == 0 {
				sites = append(sites, guardedOperation{call: i, required: req})
			}
		}
	}
	return sites
}

// A vector mask crosses an ISA boundary as its scalar bits: the two targets
// can otherwise choose different register classes for the same mask.
func outlineType(t llvm.Type) llvm.Type {
	if t.TypeKind() == llvm.VectorTypeKind && t.ElementType() == t.Context().Int1Type() {
		return t.Context().IntType(t.VectorSize())
	}
	return t
}

// Pure overloaded intrinsics have the same ABI and semantics at every use.
// Per-site wrappers retain immediate operands and call-site attributes.
func reusableOperation(c llvm.Value) bool {
	if c.IsNil() {
		return false
	}
	for _, prefix := range []string{"llvm.fma.", "llvm.fmuladd.", "llvm.ctpop.", "llvm.experimental.vector.compress."} {
		if strings.HasPrefix(c.Name(), prefix) {
			return true
		}
	}
	return false
}

func (a *wideABI) outlineOperation(inst llvm.Value, required uint64, baseline string) {
	ctx := a.mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	caller := inst.InstructionParent().Parent()
	b.SetInsertPointBefore(inst)
	result := inst.Type()
	ret := outlineType(result)
	var args []llvm.Value
	callee := inst.CalledValue()
	// An intrinsic immediate is part of its opcode. Preserve constants in
	// per-site wrappers, including immediate and metadata operands.
	op, method := a.guardedMethods[callee]
	share := method || (reusableOperation(callee) && !hasOutlineAttrs(inst))
	operands := make([]int, inst.ArgOperandsCount())
	for i := range operands {
		v := inst.Operand(i)
		if method {
			v = op.argument(b, v, i, len(operands))
		}
		if !share && !v.IsAConstant().IsNil() {
			operands[i] = -1
			continue
		}
		operands[i] = len(args)
		if t := outlineType(v.Type()); t != v.Type() {
			v = b.CreateBitCast(v, t, "")
		}
		args = append(args, v)
	}
	ts := make([]llvm.Type, len(args))
	for i, v := range args {
		ts[i] = v.Type()
	}
	ft := llvm.FunctionType(ret, ts, false)
	key := outlineKey{callee, required, ft}
	leaf := llvm.Value{}
	if share {
		leaf = a.outlines[key]
	}
	if leaf.IsNil() {
		name := caller.Name() + symbolPrefix + "call"
		if share {
			name = symbolPrefix + "op_" + strings.TrimPrefix(callee.Name(), "llvm.")
		}
		leaf = llvm.AddFunction(a.mod, name, ft)
		leaf.SetLinkage(llvm.InternalLinkage)
		leaf.AddFunctionAttr(ctx.CreateEnumAttribute(llvm.AttributeKindID("noinline"), 0))
		profile{width: a.signature(ft), isa: required}.attributes(leaf)
		a.abi.applyWideCallingConvention(leaf)
		if share {
			if a.outlines == nil {
				a.outlines = map[outlineKey]llvm.Value{}
			}
			a.outlines[key] = leaf
		}
		b.SetInsertPointAtEnd(ctx.AddBasicBlock(leaf, "entry"))
		var innerArgs []llvm.Value
		for i, index := range operands {
			original := inst.Operand(i)
			if index < 0 {
				innerArgs = append(innerArgs, original)
				continue
			}
			t := original.Type()
			v := leaf.Param(index)
			if !method && v.Type() != t {
				v = b.CreateBitCast(v, t, "")
			}
			innerArgs = append(innerArgs, v)
		}
		var call llvm.Value
		switch {
		case method:
			call = op.emit(b, innerArgs, hasAVX512VL(leaf, baseline))
		case useZMMCompress(leaf, baseline, required) && narrowVBMI2Compress(callee):
			call = emitZMMCompress(b, innerArgs[0], innerArgs[1], innerArgs[2])
		default:
			call = b.CreateCall(inst.CalledFunctionType(), callee, innerArgs, "")
			copyOutlineCallAttrs(inst, call)
		}
		switch {
		case result.TypeKind() == llvm.VoidTypeKind:
			b.CreateRetVoid()
		case ret != result:
			b.CreateRet(b.CreateBitCast(call, ret, ""))
		default:
			b.CreateRet(call)
		}
	}
	if method && ft == inst.CalledFunctionType() {
		// The tagged method and its hardware leaf share the same vector ABI.
		// Reuse this call so that its operands, attributes and location survive.
		inst.SetOperand(inst.OperandsCount()-1, leaf)
		inst.SetInstructionCallConv(leaf.FunctionCallConv())
		return
	}
	b.SetInsertPointBefore(inst)
	replacement := b.CreateCall(ft, leaf, args, "")
	replacement.SetInstructionCallConv(leaf.FunctionCallConv())
	replacement.InstructionSetDebugLoc(inst.InstructionDebugLoc())
	if ret != result {
		replacement = b.CreateBitCast(replacement, result, "")
	}
	if result.TypeKind() != llvm.VoidTypeKind {
		inst.ReplaceAllUsesWith(replacement)
	}
	inst.EraseFromParentAsInstruction()
}
