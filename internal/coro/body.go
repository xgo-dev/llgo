package coro

import (
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

type rewrittenBody struct {
	handle        llvm.Value
	blocks        map[llvm.BasicBlock]*mixedBlock // Mixed paths only.
	returns       []llvm.Value
	copies        map[llvm.Value][]llvm.Value
	hasFastReturn bool
}

type rewriteBodyPass struct {
	fn       llvm.Value
	color    coloring.Color
	panicOut llvm.BasicBlock
	exit     bodyExit
}

func (p *rewriteBodyPass) runPass() {
	switch p.color {
	case coloring.Colored:
		p.exit = rewriteBody(p.fn, p.panicOut)
	case coloring.HalfColored:
		p.exit = rewriteHalfColoredBody(p.fn, p.panicOut)
	}
}

func rewriteBody(fn llvm.Value, panicOut llvm.BasicBlock) bodyExit {
	ctx := fn.Type().Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	var slow, exceptional []llvm.Value
	for _, bb := range fn.BasicBlocks() {
		if term := bb.LastInstruction(); term.InstructionOpcode() == llvm.Ret {
			if bb == panicOut {
				exceptional = append(exceptional, term)
			} else {
				slow = append(slow, term)
			}
		}
	}
	body := fn.EntryBasicBlock()
	entry := ctx.InsertBasicBlock(body, "coro.entry")
	handle := emitCoroBegin(b, entry, body)
	return emitCoroExit(b, handle, slow, exceptional)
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
