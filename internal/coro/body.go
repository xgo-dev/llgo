package coro

import (
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

type bodyExit struct {
	block  llvm.BasicBlock
	result llvm.Value
}

type rewriteBodyPass struct {
	mod         llvm.Module
	colors      map[llvm.Value]coloring.Color
	targets     map[llvm.Value]bodyTarget
	halfColored []llvm.Value
	exits       []bodyExit
}

func (p *rewriteBodyPass) runPass() {
	for fn, target := range p.targets {
		color := p.colors[fn]
		if fn.GlobalParent() != p.mod || color&coloring.Colored == 0 {
			continue
		}
		// targets[f] = {f$coro, bothCalls}
		//     before: define @f { body }     declare @f$coro
		//     after:  define @f { body }     define @f$coro { cloned body }
		if target.value.IsDeclaration() {
			name := target.value.Name()
			body := fn.CloneFunction()
			target.value.ReplaceAllUsesWith(body)
			target.value.EraseFromParentAsFunction()
			body.SetName(name)
			if sp := body.Subprogram(); !sp.IsNil() && sp != fn.Subprogram() {
				sp.SetSubprogramLinkageName(name)
			}
			target.value = body
			p.targets[fn] = target
		}
		// Colored:     entry → begin → body
		// HalfColored: entry ─┬→ ordinary return
		//                     └→ begin → first park
		var exit bodyExit
		switch color {
		case coloring.Colored:
			exit = rewriteBody(p.mod, target.value)
		case coloring.HalfColored:
			exit = rewriteHalfColoredBody(p.mod, target.value)
		}
		if !exit.block.IsNil() {
			p.exits = append(p.exits, exit)
		}
	}
}

func rewriteBody(mod llvm.Module, fn llvm.Value) bodyExit {
	var returns []llvm.Value
	for block := fn.FirstBasicBlock(); !block.IsNil(); block = llvm.NextBasicBlock(block) {
		for inst := block.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			switch inst.InstructionOpcode() {
			case llvm.Call:
				// A musttail call owns its ret. Keep that body intact until
				// tail forwarding across a previous park is implemented.
				if inst.TailCallKind() == llvm.TailCallKindMustTail {
					return bodyExit{}
				}
			case llvm.Ret:
				returns = append(returns, inst)
			}
		}
	}

	ctx := mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	body := fn.EntryBasicBlock()
	entry := ctx.InsertBasicBlock(body, "coro.entry")
	handle := emitCoroBegin(b, entry, body)
	return emitCoroExit(b, fn, handle, returns)
}

func emitCoroBegin(b llvm.Builder, entry, body llvm.BasicBlock) llvm.Value {
	fn := entry.Parent()
	mod := fn.GlobalParent()
	ctx := mod.Context()
	intrinsic := func(name string, overloads ...llvm.Type) llvm.Value {
		return mod.IntrinsicDeclaration(llvm.LookupIntrinsicID(name), overloads)
	}
	call := func(f llvm.Value, args ...llvm.Value) llvm.Value {
		return b.CreateCall(f.GlobalValueType(), f, args, "")
	}
	layout := llvm.NewTargetData(mod.DataLayout())
	defer layout.Dispose()
	word := ctx.IntType(8 * layout.PointerSize())
	ptr := llvm.PointerType(ctx.Int8Type(), 0)
	null := llvm.ConstNull(ptr)
	fn.AddFunctionAttr(ctx.CreateEnumAttribute(llvm.AttributeKindID("presplitcoroutine"), 0))

	// entry ── needs storage ─→ coro.alloc: %p = AllocZAligned(size, align) ─┐
	//       └─ elided ────────────────────────────────────────────────────────┴→ body
	// body: %storage = phi [null, entry], [%p, coro.alloc] → coro.begin(id, %storage)
	alloc := ctx.InsertBasicBlock(body, "coro.alloc")
	b.SetInsertPointAtEnd(entry)
	id := call(intrinsic("llvm.coro.id"), llvm.ConstNull(ctx.Int32Type()), null, null, null)
	b.CreateCondBr(call(intrinsic("llvm.coro.alloc"), id), alloc, body)
	b.SetInsertPointAtEnd(alloc)
	allocator := mod.NamedFunction(runtimePrefix + "AllocZAligned")
	if allocator.IsNil() {
		allocator = llvm.AddFunction(mod, runtimePrefix+"AllocZAligned", llvm.FunctionType(ptr, []llvm.Type{word, word}, false))
	}
	size := call(intrinsic("llvm.coro.size", word))
	align := call(intrinsic("llvm.coro.align", word))
	storage := call(allocator, size, align)
	if sp := fn.Subprogram(); !sp.IsNil() && storage.InstructionDebugLoc().IsNil() {
		// A shared frame allocation has no single Go source line.
		b.SetCurrentDebugLocation(0, 0, sp, llvm.Metadata{})
		b.SetInstDebugLocation(storage)
		b.SetCurrentDebugLocation(0, 0, llvm.Metadata{}, llvm.Metadata{})
	}
	b.CreateBr(body)
	b.SetInsertPointBefore(body.FirstInstruction())
	mem := b.CreatePHI(ptr, "coro.storage")
	mem.AddIncoming([]llvm.Value{null, storage}, []llvm.BasicBlock{entry, alloc})
	return call(intrinsic("llvm.coro.begin"), id, mem)
}

func emitCoroExit(b llvm.Builder, fn, handle llvm.Value, returns []llvm.Value) bodyExit {
	mod := fn.GlobalParent()
	ctx := mod.Context()
	intrinsic := func(name string) llvm.Value {
		return mod.IntrinsicDeclaration(llvm.LookupIntrinsicID(name), nil)
	}
	none := llvm.ConstNull(ctx.TokenType())
	no := llvm.ConstNull(ctx.Int1Type())
	yes := llvm.ConstInt(ctx.Int1Type(), 1, false)
	end := ctx.AddBasicBlock(fn, "coro.end")
	suspend := intrinsic("llvm.coro.suspend")
	retType := fn.GlobalValueType().ReturnType()
	directResult := retType.TypeKind() != llvm.VoidTypeKind
	var final llvm.BasicBlock
	var result llvm.Value
	// Two native returns feed one final suspend:
	//
	//     L: ret %x ─┐
	//                ├→ coro.final: %result = phi [%x, L], [%y, R] → final suspend → coro.end
	//     R: ret %y ─┘
	//
	// At coro.end, coro.out takes %result from coro.final. parkPass adds
	// the zero input for each ordinary suspension of this value-returning body.
	if len(returns) != 0 {
		final = ctx.InsertBasicBlock(end, "coro.final")
		b.SetInsertPointAtEnd(final)
		if directResult {
			result = b.CreatePHI(retType, "coro.result")
			// ret %v → final(%result) → suspend. The bundle keeps the complete
			// return operand, including a tuple, available after CoroSplit.
			b.CreateSideEffect("llgo.coro.result", []llvm.Value{result})
		}
		b.CreateCall(suspend.GlobalValueType(), suspend, []llvm.Value{none, yes}, "")
		b.CreateBr(end)
		for _, ret := range returns {
			if directResult {
				result.AddIncoming([]llvm.Value{ret.Operand(0)}, []llvm.BasicBlock{ret.InstructionParent()})
			}
			b.SetInsertPointBefore(ret)
			b.CreateBr(final)
			ret.EraseFromParentAsInstruction()
		}
	}

	b.SetInsertPointAtEnd(end)
	exit := bodyExit{block: end}
	if !result.IsNil() {
		exit.result = b.CreatePHI(retType, "coro.out")
		exit.result.AddIncoming([]llvm.Value{result}, []llvm.BasicBlock{final})
	}
	coroEnd := intrinsic("llvm.coro.end")
	b.CreateCall(coroEnd.GlobalValueType(), coroEnd, []llvm.Value{handle, no, none}, "")
	switch {
	case !directResult:
		b.CreateRetVoid()
	case exit.result.IsNil():
		// An infinite path such as for { park(g) } reaches this exit
		// only on suspension, which returns the zero placeholder.
		b.CreateRet(llvm.ConstNull(retType))
	default:
		b.CreateRet(exit.result)
	}
	return exit
}
