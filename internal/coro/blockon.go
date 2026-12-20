package coro

import (
	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llvm"
)

// Ordinary → shared → child: only the crossing into shared needs a driver.
// An ordinary implementation selected by dualPass keeps its own calls.
func rewriteBlockingCalls(mods []llvm.Module, graph *callgraph.Graph, colored map[*callgraph.Node]bool) {
	for _, mod := range mods {
		var sites []llvm.Value
		await := mod.NamedFunction("llgo.await")
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			node := graph.Nodes[fn]
			// runCoroG -> startfn -> coroStep: the worker consumes H itself.
			if fn.IsDeclaration() || colored[node] || fn.Name() == runtimePrefix+"runCoroG" || hasMustTailCall(fn) {
				continue
			}
			// f = phi [plain, L], [child, R] -> f(): check H once at
			// the call site, even when several edges need the same driver.
			calls := unresolvedCalls(node)
			for _, edge := range node.Out {
				if colored[edge.Callee] {
					calls[edge.Site] = true
				}
			}
			for _, bb := range fn.BasicBlocks() {
				for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
					if inst.InstructionOpcode() == llvm.Call && (calls[inst] || inst.CalledValue() == await) {
						sites = append(sites, inst)
					}
				}
			}
		}
		for _, site := range sites {
			emitBlockOn(site)
		}
	}
}

func runtimeCall(mod llvm.Module, name string, result llvm.Type, params ...llvm.Type) llvm.Value {
	fn := mod.NamedFunction(runtimePrefix + name)
	if fn.IsNil() {
		fn = llvm.AddFunction(mod, runtimePrefix+name, llvm.FunctionType(result, params, false))
	}
	return fn
}

func panicMarker(mod llvm.Module) llvm.Value {
	marker := mod.NamedGlobal("panic_marker")
	if marker.IsNil() {
		marker = llvm.AddGlobal(mod, mod.Context().Int8Type(), "panic_marker")
		marker.SetInitializer(llvm.ConstNull(mod.Context().Int8Type()))
		marker.SetLinkage(llvm.LinkOnceODRLinkage)
	}
	return marker
}

// initial ── nil ────────────────────→ next
//
//	└→ inspect ← wake ← wait         ↑
//	      ├── complete → destroy ────┘
//	      └── panic → destroy → native rethrow
//
// The caller's stack stays live. Only wait releases its P.
func emitBlockOn(call llvm.Value) {
	next := call.InstructionParent()
	mod := next.Parent().GlobalParent()
	ctx := mod.Context()
	ptr := llvm.PointerType(ctx.Int8Type(), 0)
	null := llvm.ConstNull(ptr)
	b := ctx.NewBuilder()
	defer b.Dispose()
	first := splitBeforePark(b, llvm.NextInstruction(call))
	check := ctx.InsertBasicBlock(next, "block.on")
	wait := ctx.InsertBasicBlock(next, "block.wait")
	done := ctx.InsertBasicBlock(next, "block.done")
	failed := ctx.InsertBasicBlock(next, "block.panic")
	// The synchronous copy of reflect.callProvider already captured H
	// at the native return: ffi -> llgo.await(H, sig, ret) -> unpack.
	explicit := call.CalledValue() == mod.NamedFunction("llgo.await")
	var h llvm.Value
	if explicit {
		h = call.Operand(0)
		b.SetInsertPointAtEnd(first)
	} else {
		h = takeHandoff(b, call, "block.root")
	}
	b.CreateCondBr(b.CreateICmp(llvm.IntEQ, h, null, ""), next, check)
	b.SetInsertPointAtEnd(check)
	fn := b.CreateLoad(ptr, h, "block.fn")
	b.CreateCondBr(b.CreateICmp(llvm.IntEQ, fn, panicMarker(mod), ""), failed, wait)

	b.SetInsertPointAtEnd(wait)
	sleep := runtimeCall(mod, "coroBlockOn", ctx.VoidType())
	park := b.CreateCall(sleep.GlobalValueType(), sleep, nil, "")
	park.InstructionSetDebugLoc(call.InstructionDebugLoc())
	var resumed llvm.Value
	if explicit && call.ArgOperandsCount() == 3 {
		emitReflectResume(b, h, call.Operand(1), call.Operand(2))
	} else {
		resumed = emitTypedResume(b, h, call.Type(), call)
		resumed.InstructionSetDebugLoc(call.InstructionDebugLoc())
	}
	b.CreateCondBr(b.CreateICmp(llvm.IntEQ, b.CreateLoad(ptr, h, ""), null, ""), done, check)

	destroy := mod.IntrinsicDeclaration(llvm.LookupIntrinsicID("llvm.coro.destroy"), nil)
	b.SetInsertPointAtEnd(done)
	b.CreateCall(destroy.GlobalValueType(), destroy, []llvm.Value{h}, "")
	b.CreateBr(next)
	if call.Type().TypeKind() != llvm.VoidTypeKind {
		b.SetInsertPointBeforeInstrAndDbgRecords(next.FirstInstruction())
		v := b.CreatePHI(call.Type(), "block.result")
		call.ReplaceAllUsesWith(v)
		v.AddIncoming([]llvm.Value{call, resumed}, []llvm.BasicBlock{first, done})
	}

	b.SetInsertPointAtEnd(failed)
	b.CreateStore(null, h)
	b.CreateCall(destroy.GlobalValueType(), destroy, []llvm.Value{h}, "")
	slot := runtimeCall(mod, "ThreadDeferSlot", ptr)
	head := b.CreateCall(slot.GlobalValueType(), slot, nil, "")
	head.InstructionSetDebugLoc(call.InstructionDebugLoc())
	rethrow := runtimeCall(mod, "Rethrow", ctx.VoidType(), ptr)
	r := b.CreateCall(rethrow.GlobalValueType(), rethrow, []llvm.Value{b.CreateLoad(ptr, head, "")}, "")
	r.InstructionSetDebugLoc(call.InstructionDebugLoc())
	b.CreateUnreachable()
	if explicit {
		call.EraseFromParentAsInstruction()
	}
}

// The worker calls the startup wrapper once, then resumes the root on wake.
// A callable slot after a wake means another suspension.
//
// start ─┬→ inspect → parked(1)
// wake ──┘      └──→ destroy → complete(0) or panic(2)
func lowerScheduler(mod llvm.Module) {
	ctx := mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	if park := mod.NamedFunction("llgo.park"); !park.IsNil() {
		// All suspendable sites were consumed by parkPass. A remaining
		// native park keeps the live call stack on the current M.
		for use := park.FirstUse(); !use.IsNil(); use = park.FirstUse() {
			inst := use.User()
			b.SetInsertPointBefore(inst)
			sleep := runtimeCall(mod, "coroBlockOn", ctx.VoidType())
			call := b.CreateCall(sleep.GlobalValueType(), sleep, nil, "")
			call.InstructionSetDebugLoc(inst.InstructionDebugLoc())
			inst.EraseFromParentAsInstruction()
		}
	}
	step := mod.NamedFunction("llgo_coro_step")
	if step.IsNil() {
		return
	}
	step.SetLinkage(llvm.InternalLinkage)
	h := step.Param(0)
	null := llvm.ConstNull(h.Type())
	entry := ctx.AddBasicBlock(step, "entry")
	wake := ctx.AddBasicBlock(step, "wake")
	check := ctx.AddBasicBlock(step, "check")
	parked := ctx.AddBasicBlock(step, "parked")
	done := ctx.AddBasicBlock(step, "done")
	b.SetInsertPointAtEnd(entry)
	b.CreateCondBr(step.Param(1), wake, check)
	b.SetInsertPointAtEnd(wake)
	emitTypedResume(b, h, h.Type(), llvm.Value{})
	b.CreateBr(check)
	b.SetInsertPointAtEnd(check)
	fn := b.CreateLoad(h.Type(), h, "")
	panicked := b.CreateICmp(llvm.IntEQ, fn, panicMarker(mod), "")
	b.CreateCondBr(b.CreateOr(panicked, b.CreateICmp(llvm.IntEQ, fn, null, ""), ""), done, parked)
	res := step.GlobalValueType().ReturnType()
	b.SetInsertPointAtEnd(parked)
	b.CreateRet(llvm.ConstInt(res, 1, false))
	b.SetInsertPointAtEnd(done)
	b.CreateStore(null, h)
	destroy := mod.IntrinsicDeclaration(llvm.LookupIntrinsicID("llvm.coro.destroy"), nil)
	b.CreateCall(destroy.GlobalValueType(), destroy, []llvm.Value{h}, "")
	b.CreateRet(b.CreateSelect(panicked, llvm.ConstInt(res, 2, false), llvm.ConstNull(res), ""))
}
