package coro

import "github.com/xgo-dev/llvm"

// emitAwait ends the first-return block, where child has already been captured.
// A caller with a defer supplies the await.panic predecessor prepared for this site.
//
//	first --nil--> next                  resume --complete--> done -> next
//	  '-> inspect --parked--> wait --0--> resume --parked--> wait
//	         '-------------- marker (first or resumed) --> propagate -> unwind
//
// The resume call is the site to retype after CoroSplit. The normal destroy
// marks where to consume its result; its block supplies next's resumed input.
func emitAwait(b llvm.Builder, child llvm.Value, exit bodyExit, next, propagate llvm.BasicBlock) (resume, destroy llvm.Value) {
	mod := next.Parent().GlobalParent()
	ctx := mod.Context()
	ptr := child.Type()
	null := llvm.ConstNull(ptr)
	marker := mod.NamedGlobal("panic_marker")
	first := ctx.InsertBasicBlock(next, "await.first")
	check := ctx.InsertBasicBlock(next, "await.inspect")
	wait := ctx.InsertBasicBlock(next, "await.wait")
	wake := ctx.InsertBasicBlock(next, "await.resume")
	done := ctx.InsertBasicBlock(next, "await.done")
	intrinsic := func(name string) llvm.Value {
		return mod.IntrinsicDeclaration(llvm.LookupIntrinsicID(name), nil)
	}
	b.CreateCondBr(b.CreateICmp(llvm.IntNE, child, null, "await.handoff"), first, next)
	if propagate.IsNil() {
		propagate = ctx.InsertBasicBlock(next, "await.panic")
		b.SetInsertPointAtEnd(propagate)
		b.CreateBr(exit.panicOut)
	}

	b.SetInsertPointAtEnd(first)
	firstFn := b.CreateLoad(ptr, child, "await.first.fn")
	b.CreateBr(check)

	b.SetInsertPointAtEnd(wait)
	suspend := intrinsic("llvm.coro.suspend")
	state := b.CreateCall(suspend.GlobalValueType(), suspend, []llvm.Value{llvm.ConstNull(ctx.TokenType()), llvm.ConstNull(ctx.Int1Type())}, "")
	sw := b.CreateSwitch(state, exit.block, 1)
	sw.AddCase(llvm.ConstNull(ctx.Int8Type()), wake)
	if !exit.result.IsNil() {
		exit.result.AddIncoming([]llvm.Value{llvm.ConstNull(exit.result.Type())}, []llvm.BasicBlock{wait})
	}

	b.SetInsertPointAtEnd(wake)
	resumer := intrinsic("llvm.coro.resume")
	resume = b.CreateCall(resumer.GlobalValueType(), resumer, []llvm.Value{child}, "")
	resumedFn := b.CreateLoad(ptr, child, "await.resumed.fn")
	b.CreateCondBr(b.CreateICmp(llvm.IntEQ, resumedFn, null, "await.complete"), done, check)

	b.SetInsertPointAtEnd(check)
	fn := b.CreatePHI(ptr, "await.fn")
	fn.AddIncoming([]llvm.Value{firstFn, resumedFn}, []llvm.BasicBlock{first, wake})
	b.CreateCondBr(b.CreateICmp(llvm.IntEQ, fn, marker, "await.panicked"), propagate, wait)

	b.SetInsertPointAtEnd(done)
	destroyer := intrinsic("llvm.coro.destroy")
	destroy = b.CreateCall(destroyer.GlobalValueType(), destroyer, []llvm.Value{child}, "")
	b.CreateBr(next)

	b.SetInsertPointBefore(propagate.LastInstruction())
	// Child defer.exit -> restore parent head -> await.panic. ThreadDeferSlot
	// addresses g.defer_; the next pointer is g.panic_, as in rewriteDeferRethrow.
	runtimeFn := func(name string, typ llvm.Type) llvm.Value {
		f := mod.NamedFunction(runtimePrefix + name)
		if f.IsNil() {
			f = llvm.AddFunction(mod, runtimePrefix+name, typ)
		}
		return f
	}
	getPtr := llvm.FunctionType(ptr, nil, false)
	getg := runtimeFn("getg", getPtr)
	gp := b.CreateCall(getPtr, getg, nil, "await.g")
	gp.SetInstructionCallConv(getg.FunctionCallConv())
	getSlot := runtimeFn("ThreadDeferSlot", getPtr)
	slot := b.CreateCall(getPtr, getSlot, nil, "await.defer.slot")
	slot.SetInstructionCallConv(getSlot.FunctionCallConv())
	link := b.CreateLoad(ptr, slot, "await.defer")
	panicAddr := b.CreateGEP(ptr, slot, []llvm.Value{llvm.ConstInt(ctx.Int32Type(), 1, false)}, "await.panic.addr")
	top := b.CreateLoad(ptr, panicAddr, "await.top")
	move := runtimeFn("(*g).movePanicToDefer", llvm.FunctionType(ctx.VoidType(), []llvm.Type{ptr, ptr, ptr}, false))
	b.CreateCall(move.GlobalValueType(), move, []llvm.Value{gp, top, link}, "").SetInstructionCallConv(move.FunctionCallConv())
	b.CreateStore(null, child)
	b.CreateCall(destroyer.GlobalValueType(), destroyer, []llvm.Value{child}, "")
	return resume, destroy
}
