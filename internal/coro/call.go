package coro

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llvm"
)

type rewriteCallPass struct {
	fn            llvm.Value
	exit          bodyExit
	isAwaitCall   func(llvm.Value) bool
	hasAwaitEdges bool
	symbols       map[llvm.Value]string
	abi           string
}

// entry: plain -> B -> C -> ret, Calls = {B, C}.
// Expand in IR order. Splitting after B leaves C in the original block.
func (p rewriteCallPass) runPass() error {
	b := p.fn.Type().Context().NewBuilder()
	defer b.Dispose()
	for _, bb := range p.fn.BasicBlocks() {
		for inst := bb.FirstInstruction(); !inst.IsNil(); {
			next := llvm.NextInstruction(inst)
			if p.isAwaitCall(inst) {
				callee := inst.CalledValue()
				if name, paired := p.symbols[callee]; paired {
					mod := p.fn.GlobalParent()
					entry := mod.NamedFunction(name)
					if entry.IsNil() {
						entry = llvm.AddFunction(mod, name, callee.GlobalValueType())
						entry.SetFunctionCallConv(callee.FunctionCallConv())
						for index := range callee.ParamsCount() + 1 {
							for _, attr := range callee.GetAttributesAtIndex(index) {
								entry.AddAttributeAtIndex(index, attr)
							}
						}
					}
					inst.SetOperand(inst.OperandsCount()-1, entry)
				}
				var propagate llvm.BasicBlock
				if p.hasAwaitEdges {
					propagate = inst.InstructionParent().LastInstruction().Successor(0)
				}
				if _, _, err := expandAwaitCall(b, inst, p.exit, propagate, p.abi); err != nil {
					return err
				}
			}
			inst = next
		}
	}
	return nil
}

// expandAwaitCall expands an eager call whose callee implements the handoff ABI.
//
//	B(args); use(v) -> B(args); capture H -> await(H) -> use(v)
//
// abi is the resolved target ABI (e.g. ilp32e or Xtensa windowed).
// Keep the call and capture in the same block. The physical return value and
// sret arguments stay on B; emitAwait returns the sites for resumed results.
func expandAwaitCall(b llvm.Builder, call llvm.Value, exit bodyExit, propagate llvm.BasicBlock, abi string) (resume, destroy llvm.Value, err error) {
	mod := call.InstructionParent().Parent().GlobalParent()
	explicit := call.CalledValue() == mod.NamedFunction("llgo.await")
	var reg string
	if !explicit {
		reg = callerHandleRegister(mod.Target(), abi)
		if reg == "" {
			return resume, destroy, fmt.Errorf("no coroutine handoff register for %s ABI %q", mod.Target(), abi)
		}
	}
	next := call.InstructionParent()
	var first llvm.BasicBlock
	if propagate.IsNil() {
		first = splitBeforePark(b, llvm.NextInstruction(call))
	} else {
		// call -> {await.panic, next}: keep await.panic's PHIs in panic.check
		// valid when the real marker dispatch replaces the reserved branch.
		first = next
		branch := first.LastInstruction()
		next = branch.Successor(1)
		branch.EraseFromParentAsInstruction()
	}
	first.AsValue().SetName("await.call")
	b.SetInsertPointAtEnd(first)
	var child llvm.Value
	if explicit {
		child = call.Operand(0)
		call.EraseFromParentAsInstruction()
	} else {
		ptr := llvm.PointerType(mod.Context().Int8Type(), 0)
		typ := llvm.FunctionType(ptr, nil, false)
		capture := llvm.InlineAsm(typ, "", "={"+reg+"}", true, false, llvm.InlineAsmDialectATT, false)
		child = b.CreateCall(typ, capture, nil, "await.child")
	}
	resume, destroy = emitAwait(b, child, exit, next, propagate)
	return resume, destroy, nil
}

func callerHandleRegister(triple, abi string) string {
	arch, _, _ := strings.Cut(triple, "-")
	switch arch {
	case "x86_64", "x86_64h", "amd64":
		return "r11"
	case "i386", "i486", "i586", "i686", "x86":
		return "ecx"
	case "aarch64", "aarch64_be", "arm64", "arm64e":
		return "x12"
	case "riscv32", "riscv64":
		if abi == "ilp32e" {
			return "x6"
		}
		return "x28"
	case "avr":
		return "R27R26"
	case "xtensa":
		// call8 rotates the callee's a6 into a14 in the caller's window.
		switch abi {
		case "windowed":
			return "a14"
		case "call0":
			return "a9"
		}
	case "mips", "mipsel", "mips64", "mips64el":
		return "$15"
	case "powerpc64", "powerpc64le", "ppc64", "ppc64le":
		return "r11"
	case "s390x":
		return "r1"
	case "loongarch64":
		return "r16"
	}
	if arch == "arm" || arch == "armeb" || strings.HasPrefix(arch, "armv") || strings.HasPrefix(arch, "thumb") {
		return "r12"
	}
	return ""
}
