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

// Separate the shared suffix so coro.begin dominates each frame-owned return.
//
//	entry ──────────┐           entry ─────→ P.fast → K.fast: ret
//	      ↳ begin ──┴→ P → K            ↳ begin → P → K: slow
func splitMixedReturns(fn llvm.Value, panicOut llvm.BasicBlock, blocks map[llvm.BasicBlock]*mixedBlock, returns []llvm.Value, copies map[llvm.Value][]llvm.Value) (slow, exceptional []llvm.Value) {
	var region []llvm.BasicBlock
	fast := make(map[llvm.BasicBlock]llvm.BasicBlock)
	for _, ret := range returns {
		bb := ret.InstructionParent()
		switch blocks[bb].out {
		case mixedFirst:
			continue
		case mixedBoth:
			region = append(region, bb)
			fast[bb] = llvm.BasicBlock{}
		}
		if bb == panicOut {
			exceptional = append(exceptional, ret)
		} else {
			slow = append(slow, ret)
		}
	}
	if len(region) == 0 {
		return
	}

	// H/A → P → K1,K2: both returns reach P. Mark it once on the original CFG.
	for i := 0; i < len(region); i++ {
		bb := region[i]
		for use := bb.AsValue().FirstUse(); !use.IsNil(); use = use.NextUse() {
			term := use.User().IsAInstruction()
			if term.IsNil() || term != term.InstructionParent().LastInstruction() {
				continue
			}
			pred := term.InstructionParent()
			if _, seen := fast[pred]; !seen && blocks[pred] != nil && blocks[pred].out == mixedBoth {
				fast[pred] = llvm.BasicBlock{}
				region = append(region, pred)
			}
		}
	}

	type phiInputs struct {
		replace        bool
		preds, origins []llvm.BasicBlock
	}
	inputs := make(map[llvm.BasicBlock]*phiInputs)
	order := fn.BasicBlocks()
	for _, bb := range region {
		clone := bb.CloneBasicBlock(".fast")
		clone.MoveBefore(bb)
		fast[bb] = clone
		if bb.FirstInstruction().InstructionOpcode() == llvm.PHI {
			inputs[bb] = &phiInputs{replace: true}
			inputs[clone] = &phiInputs{replace: true}
		}
	}

	// P → Q → P: both copies exist before wiring P.fast → Q.fast → P.fast.
	for _, bb := range order {
		for _, pred := range [...]llvm.BasicBlock{bb, fast[bb]} {
			if pred.IsNil() {
				continue
			}
			term := pred.LastInstruction()
			if info := blocks[bb]; pred != bb || (info != nil && info.out == mixedFirst) {
				for i := range term.OperandsCount() {
					dest := term.Operand(i)
					if dest.IsBasicBlock() {
						if next := fast[dest.AsBasicBlock()]; !next.IsNil() {
							term.SetOperand(i, next.AsValue())
						}
					}
				}
			}
			// P.fast → K.fast carries the old input from P. A shared successor
			// outside the region keeps P and only needs the extra P.fast input.
			for i := range term.SuccessorsCount() {
				succ := term.Successor(i)
				in := inputs[succ]
				if pred == bb && (in == nil || !in.replace) {
					continue
				}
				if in == nil {
					if succ.FirstInstruction().InstructionOpcode() != llvm.PHI {
						continue
					}
					in = new(phiInputs)
					inputs[succ] = in
				}
				in.preds = append(in.preds, pred)
				in.origins = append(in.origins, bb)
			}
		}
	}

	b := fn.Type().Context().NewBuilder()
	defer b.Dispose()
	for dest, in := range inputs {
		for phi := dest.FirstInstruction(); phi.InstructionOpcode() == llvm.PHI; {
			next := llvm.NextInstruction(phi)
			old := make(map[llvm.BasicBlock]llvm.Value, phi.IncomingCount())
			for i := range phi.IncomingCount() {
				old[phi.IncomingBlock(i)] = phi.IncomingValue(i)
			}
			values := make([]llvm.Value, len(in.preds))
			for i, origin := range in.origins {
				values[i] = old[origin]
			}
			if in.replace {
				name := phi.Name()
				phi.SetName("")
				b.SetInsertPointBeforeInstrAndDbgRecords(phi)
				replacement := b.CreatePHI(phi.Type(), name)
				replacement.InstructionSetDebugLoc(phi.InstructionDebugLoc())
				replacement.AddIncoming(values, in.preds)
				// P.first → init → B: earlier alternatives live in first-path copies
				// or init. Only a group's original PHI can be in this mixed region.
				if defs, ok := copies[phi]; ok {
					delete(copies, phi)
					copies[replacement] = defs
				}
				phi.ReplaceAllUsesWith(replacement)
				phi.EraseFromParentAsInstruction()
			} else {
				phi.AddIncoming(values, in.preds)
			}
			phi = next
		}
	}
	for _, bb := range region {
		alt := fast[bb].FirstInstruction()
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.Type().TypeKind() != llvm.VoidTypeKind && !inst.FirstUse().IsNil() {
				copies[inst] = append(copies[inst], alt)
			}
			alt = llvm.NextInstruction(alt)
		}
	}
	return
}

func emitCoroExit(b llvm.Builder, handle llvm.Value, slow, exceptional []llvm.Value) bodyExit {
	fn := handle.InstructionParent().Parent()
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
	var final, publish llvm.BasicBlock
	var result llvm.Value
	// Two native returns feed one final suspend:
	//
	//     L: ret %x ─┐
	//                ├→ coro.final: %result = phi [%x, L], [%y, R] → final suspend → coro.end
	//     R: ret %y ─┘
	//
	// At coro.end, coro.out takes %result from coro.final. parkPass adds
	// the zero input for each ordinary suspension of this value-returning body.
	if len(slow)+len(exceptional) != 0 {
		final = ctx.InsertBasicBlock(end, "coro.final")
		b.SetInsertPointAtEnd(final)
		var panicked llvm.Value
		if len(slow) != 0 && len(exceptional) != 0 {
			panicked = b.CreatePHI(ctx.Int1Type(), "coro.panicked")
			for _, ret := range slow {
				panicked.AddIncoming([]llvm.Value{no}, []llvm.BasicBlock{ret.InstructionParent()})
			}
		}
		if directResult && len(slow) != 0 {
			result = b.CreatePHI(retType, "coro.result")
			// ret %v → final(%result) → suspend. The bundle keeps the complete
			// return operand, including a tuple, available after CoroSplit.
			b.CreateSideEffect("llgo.coro.result", []llvm.Value{result})
		}
		state := b.CreateCall(suspend.GlobalValueType(), suspend, []llvm.Value{none, yes}, "")
		if len(exceptional) == 0 {
			b.CreateBr(end)
		}
		redirectReturns(b, final, result, slow)
		if len(exceptional) != 0 {
			publish = rewriteDeferReturns(b, exceptional, end, handle, state, result, panicked)
		}
	}

	b.SetInsertPointAtEnd(end)
	exit := bodyExit{block: end}
	if !result.IsNil() {
		exit.result = b.CreatePHI(retType, "coro.out")
		exit.result.AddIncoming([]llvm.Value{result}, []llvm.BasicBlock{final})
		if !publish.IsNil() {
			exit.result.AddIncoming([]llvm.Value{llvm.ConstNull(retType)}, []llvm.BasicBlock{publish})
		}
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

func redirectReturns(b llvm.Builder, final llvm.BasicBlock, result llvm.Value, returns []llvm.Value) {
	for _, ret := range returns {
		if !result.IsNil() {
			result.AddIncoming([]llvm.Value{ret.Operand(0)}, []llvm.BasicBlock{ret.InstructionParent()})
		}
		b.SetInsertPointBefore(ret)
		b.CreateBr(final)
		ret.EraseFromParentAsInstruction()
	}
}

// recover.return ─┬→ final suspend → end
// panic.out ──────┘                ↳ publish → end
// Final suspend clears the resume slot. Only an escaping panic replaces it
// with the marker on the outward (-1) edge.
func rewriteDeferReturns(b llvm.Builder, exceptional []llvm.Value, end llvm.BasicBlock, handle, state, result, panicked llvm.Value) llvm.BasicBlock {
	mod := end.Parent().GlobalParent()
	ctx := mod.Context()
	final := state.InstructionParent()
	yes := llvm.ConstInt(ctx.Int1Type(), 1, false)
	if panicked.IsNil() {
		panicked = yes
	} else {
		for _, ret := range exceptional {
			panicked.AddIncoming([]llvm.Value{yes}, []llvm.BasicBlock{ret.InstructionParent()})
		}
	}
	publish := ctx.InsertBasicBlock(end, "coro.publish.panic")
	b.SetInsertPointAtEnd(final)
	outward := b.CreateICmp(llvm.IntEQ, state, llvm.ConstInt(ctx.Int8Type(), 255, false), "coro.final.out")
	b.CreateCondBr(b.CreateAnd(outward, panicked, ""), publish, end)
	b.SetInsertPointAtEnd(publish)
	marker := mod.NamedGlobal("panic_marker")
	if marker.IsNil() {
		marker = llvm.AddGlobal(mod, ctx.Int8Type(), "panic_marker")
		marker.SetInitializer(llvm.ConstNull(ctx.Int8Type()))
		marker.SetLinkage(llvm.LinkOnceODRLinkage)
	}
	b.CreateStore(marker, handle)
	b.CreateBr(end)
	redirectReturns(b, final, result, exceptional)
	return publish
}
