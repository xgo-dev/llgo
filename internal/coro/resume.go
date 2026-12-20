package coro

import (
	"slices"

	"github.com/xgo-dev/llvm"
)

// The runtime defines one native TLS word. Other packages reference that
// same symbol even when the caller and callee have different LLVM contexts.
func handoffSlot(mod llvm.Module) llvm.Value {
	const name = runtimePrefix + "coroHandoff"
	slot := mod.NamedGlobal(name)
	if slot.IsNil() {
		layout := llvm.NewTargetData(mod.DataLayout())
		word := mod.Context().IntType(8 * layout.PointerSize())
		layout.Dispose()
		slot = llvm.AddGlobal(mod, word, name)
		slot.SetThreadLocal(true)
	}
	return slot
}

// A → B → C: B consumes C's handoff before publishing its own. An ordinary
// target leaves zero in the slot, including an unknown indirect callee.
func takeHandoff(b llvm.Builder, call llvm.Value, name string) llvm.Value {
	bb := call.InstructionParent()
	mod := bb.Parent().GlobalParent()
	slot := handoffSlot(mod)
	word := slot.GlobalValueType()
	zero := llvm.ConstNull(word)
	b.SetInsertPointBefore(call)
	b.CreateStore(zero, slot)
	b.SetInsertPointAtEnd(bb)
	return consumeHandoff(b, slot, name)
}

func consumeHandoff(b llvm.Builder, slot llvm.Value, name string) llvm.Value {
	word := slot.GlobalValueType()
	handle := b.CreateLoad(word, slot, name+".word")
	b.CreateStore(llvm.ConstNull(word), slot)
	return b.CreateIntToPtr(handle, llvm.PointerType(word.Context().Int8Type(), 0), name)
}

// ffi.CallWithEnv -> capture H -> [coro.begin] -> llgo.await(H, sig, ret)
// Capture before splitting the block: frame allocation may itself call Go.
func captureReflectHandoffs(mod llvm.Module) {
	await := mod.NamedFunction("llgo.await")
	if await.IsNil() {
		return
	}
	b := mod.Context().NewBuilder()
	defer b.Dispose()
	for use := await.FirstUse(); !use.IsNil(); use = use.NextUse() {
		call := use.User()
		if !call.IsACallInst().IsNil() && call.ArgOperandsCount() == 3 {
			b.SetInsertPointBeforeInstrAndDbgRecords(call)
			call.SetOperand(0, consumeHandoff(b, handoffSlot(mod), "reflect.child"))
		}
	}
}

// final → end ← park or panic: H = phi [nil,final], [self,other].
// Only the initial call publishes H. Subsequent wakes already have an owner.
func emitHandoff(exit bodyExit) {
	ctx := exit.handle.Type().Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	ptr := exit.handle.Type()
	b.SetInsertPointBeforeInstrAndDbgRecords(exit.block.FirstInstruction())
	h := b.CreatePHI(ptr, "coro.handoff")
	for u := exit.block.AsValue().FirstUse(); !u.IsNil(); u = u.NextUse() {
		pred := u.User().InstructionParent()
		value := exit.handle
		if pred == exit.final {
			value = llvm.ConstNull(ptr)
		}
		h.AddIncoming([]llvm.Value{value}, []llvm.BasicBlock{pred})
	}
	b.SetInsertPointBefore(exit.block.LastInstruction())
	mark := b.CreateSideEffect("llgo.coro.handoff", []llvm.Value{h})
	mark.SetMetadata(ctx.MDKindID("llgo.coro.handoff"), ctx.MDNode(nil))
}

// call @B(sret %out, args...) -> park -> call %resume(sret %out, %h).
// Only the result ABI crosses the suspension, including the hidden destination.
func emitTypedResume(b llvm.Builder, child llvm.Value, result llvm.Type, call llvm.Value) llvm.Value {
	fn := b.CreateLoad(child.Type(), child, "await.resume.fn")
	args := []llvm.Value{child}
	params := []llvm.Type{child.Type()}
	var sret llvm.Attribute
	if !call.IsNil() && call.ArgOperandsCount() != 0 {
		sret = call.GetCallSiteEnumAttribute(1, llvm.AttributeKindID("sret"))
		if !sret.IsNil() {
			args = []llvm.Value{call.Operand(0), child}
			params = []llvm.Type{args[0].Type(), child.Type()}
		}
	}
	resumed := b.CreateCall(llvm.FunctionType(result, params, false), fn, args, "")
	if !sret.IsNil() {
		resumed.AddCallSiteAttribute(1, sret)
	}
	return resumed
}

// B(dst0) -> park -> B.resume(dst1, h) -> return
// A libffi call can lend its destination only until that native call returns.
// Keep partial writes local and publish them to the completing entry's dst.
func markSretReturns(b llvm.Builder, fn, panicReturn llvm.Value) {
	sret := fn.GetEnumAttributeAtIndex(1, llvm.AttributeKindID("sret"))
	if sret.IsNil() {
		return
	}
	ctx := fn.Type().Context()
	b.SetInsertPointBeforeInstrAndDbgRecords(fn.EntryBasicBlock().FirstInstruction())
	slot := b.CreateAlloca(sret.GetTypeValue(), "coro.sret")
	fn.Param(0).ReplaceAllUsesWith(slot)
	for _, bb := range fn.BasicBlocks() {
		ret := bb.LastInstruction()
		if ret.InstructionOpcode() == llvm.Ret && ret != panicReturn {
			b.SetInsertPointBefore(ret)
			mark := b.CreateSideEffect("llgo.coro.sret", []llvm.Value{slot})
			mark.SetMetadata(ctx.MDKindID("llgo.coro.sret"), ctx.MDNode(nil))
		}
	}
}

// B.resume(H) → coro.end(%out) → ret void
// B.resume(H) → coro.end(%out) → ret T %out
// Retype only switch resumes. A destroy has the same marker but no user result.
func rewriteResumes(mod llvm.Module, ramps []llvm.Value, opts llvm.PassBuilderOptions) error {
	ctx := mod.Context()
	kind := ctx.MDKindID("llgo.coro.result")
	sretKind := ctx.MDKindID("llgo.coro.sret")
	handoffKind := ctx.MDKindID("llgo.coro.handoff")
	var sretReturns []llvm.Value
	handoffs := make(map[llvm.Value]llvm.Value)
	results := make(map[llvm.Value]llvm.Value)
	if side := mod.NamedFunction("llvm.sideeffect"); !side.IsNil() {
		for use := side.FirstUse(); !use.IsNil(); {
			mark := use.User()
			use = use.NextUse()
			if !mark.Metadata(handoffKind).IsNil() {
				handoffs[mark.InstructionParent().Parent()] = mark
			} else if !mark.Metadata(sretKind).IsNil() {
				sretReturns = append(sretReturns, mark)
			} else if !mark.Metadata(kind).IsNil() {
				results[mark.InstructionParent().Parent()] = mark.Operand(0)
				mark.EraseFromParentAsInstruction()
			}
		}
	}

	b := ctx.NewBuilder()
	defer b.Dispose()
	for _, ramp := range ramps {
		if mark := handoffs[ramp]; !mark.IsNil() {
			b.SetInsertPointBefore(mark)
			slot := handoffSlot(mod)
			h := b.CreatePtrToInt(mark.Operand(0), slot.GlobalValueType(), "coro.handoff.word")
			b.CreateStore(h, slot)
		}
		result := ramp.GlobalValueType().ReturnType()
		sret := ramp.GetEnumAttributeAtIndex(1, llvm.AttributeKindID("sret"))
		if result.TypeKind() == llvm.VoidTypeKind && sret.IsNil() {
			continue
		}
		table := mod.NamedGlobal(ramp.Name() + ".resumers")
		if table.IsNil() {
			continue // A body with no surviving suspension has no resume function.
		}
		old := table.Initializer().Operand(0)
		name := old.Name()
		old.SetName("")
		params := []llvm.Type{old.Param(0).Type()}
		if !sret.IsNil() {
			params = []llvm.Type{ramp.Param(0).Type(), old.Param(0).Type()}
		}
		typed := llvm.AddFunction(mod, name, llvm.FunctionType(result, params, false))
		typed.SetFunctionCallConv(old.FunctionCallConv())
		typed.SetLinkage(old.Linkage())
		if !sret.IsNil() {
			typed.AddAttributeAtIndex(1, sret)
		}
		for _, attr := range old.GetAttributesAtIndex(-1) {
			typed.AddAttributeAtIndex(-1, attr)
		}
		for _, attr := range old.GetAttributesAtIndex(1) {
			typed.AddAttributeAtIndex(len(params), attr)
		}
		if sp := old.Subprogram(); !sp.IsNil() {
			old.SetSubprogram(llvm.Metadata{})
			typed.SetSubprogram(sp)
		}
		value := results[old]
		if sret.IsNil() && value.IsNil() {
			value = llvm.ConstNull(result) // Zero-sized result or a park-only resume.
		}
		for _, bb := range old.BasicBlocks() {
			bb.RemoveFromParent()
			llvm.AppendExistingBasicBlock(typed, bb)
			if term := bb.LastInstruction(); sret.IsNil() && term.InstructionOpcode() == llvm.Ret {
				b.SetInsertPointBefore(term)
				b.CreateRet(value)
				term.EraseFromParentAsInstruction()
			}
		}
		old.Param(0).ReplaceAllUsesWith(typed.Param(len(params) - 1))
		old.ReplaceAllUsesWith(typed)
		old.EraseFromParentAsFunction()
	}
	if len(sretReturns) > 0 {
		layout := llvm.NewTargetData(mod.DataLayout())
		defer layout.Dispose()
		word := ctx.IntType(8 * layout.PointerSize())
		for _, mark := range sretReturns {
			fn := mark.InstructionParent().Parent()
			sret := fn.GetEnumAttributeAtIndex(1, llvm.AttributeKindID("sret"))
			// B -> B.resume(dst, h) | B.destroy(h) | B.cleanup(h).
			// Only the ramp and retyped resume have a result destination.
			if !sret.IsNil() {
				size := llvm.ConstInt(word, layout.TypeAllocSize(sret.GetTypeValue()), false)
				b.SetInsertPointBefore(mark)
				b.CreateIntrinsic(ctx.VoidType(), llvm.LookupIntrinsicID("llvm.memcpy"), []llvm.Value{
					fn.Param(0), mark.Operand(0), size, llvm.ConstNull(ctx.Int1Type()),
				}, "")
			}
			mark.EraseFromParentAsInstruction()
		}
	}
	for _, mark := range handoffs {
		mark.EraseFromParentAsInstruction()
	}
	if err := mod.RunPasses("function(unreachableblockelim)", llvm.TargetMachine{}, opts); err != nil {
		return err
	}

	// CoroSplit copies a pre-begin alloca into its frame slot before dispatch.
	//
	//	entry -> A -----------+
	//	      -> B: %x = alloca -> begin -> copy %x to %slot
	//
	// %p = phi [null, A], [%x, B]. Read %slot on A, where %x never existed.
	begin := mod.NamedFunction("llvm.coro.begin")
	if begin.IsNil() {
		return nil
	}
	for use := begin.FirstUse(); !use.IsNil(); use = use.NextUse() {
		frame := use.User()
		bb := frame.InstructionParent()
		fn := bb.Parent()
		if !slices.Contains(ramps, fn) {
			continue
		}
		entry := fn.EntryBasicBlock()
		var uses []repairUse
		for inst := llvm.NextInstruction(frame); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			var source llvm.Use
			var dst llvm.Value
			switch inst.InstructionOpcode() {
			case llvm.Load:
				if inst.IsVolatile() || inst.Ordering() != llvm.AtomicOrderingNotAtomic {
					continue
				}
				store := llvm.NextInstruction(inst)
				if store.InstructionOpcode() != llvm.Store || store.Operand(0) != inst ||
					store.IsVolatile() || store.Ordering() != llvm.AtomicOrderingNotAtomic || store.Alignment() < inst.Alignment() {
					continue
				}
				source, dst = inst.OperandUse(0), store.Operand(1)
			case llvm.Call:
				// LLVM 23 emits memcpy(%slot, %x, size, false) for the same copy.
				if inst.IsAMemCpyInst().IsNil() || !inst.Operand(3).IsNull() {
					continue
				}
				source, dst = inst.OperandUse(1), inst.Operand(0)
			default:
				continue
			}
			src := source.UsedValue().IsAAllocaInst()
			if src.IsNil() || src.InstructionParent() == entry || src.InstructionParent() == bb {
				continue
			}
			slot := dst.IsAGetElementPtrInst()
			if slot.IsNil() || slot.Operand(0) != frame || slot.Type() != src.Type() {
				continue
			}
			uses = append(uses, repairUse{source, llvm.ConstNull(src.Type())})
		}
		if len(uses) == 0 {
			continue
		}
		repairUses(b, fn, uses)
		for _, use := range uses {
			ptr := use.operand.UsedValue()
			if !ptr.IsAAllocaInst().IsNil() {
				continue
			}
			inst := use.operand.User()
			var slot llvm.Value
			var index int
			if inst.InstructionOpcode() == llvm.Load {
				slot = llvm.NextInstruction(inst).Operand(1)
			} else {
				slot, index = inst.Operand(0), 1
			}
			b.SetInsertPointBefore(inst)
			present := b.CreateIsNotNull(ptr, "coro.copy.present")
			inst.SetOperand(index, b.CreateSelect(present, ptr, slot, "coro.copy.src"))
		}
	}
	return nil
}
