package coro

import (
	"github.com/xgo-dev/llgo/internal/coro/coloring"
	"github.com/xgo-dev/llvm"
)

type bodyExit struct {
	block    llvm.BasicBlock
	result   llvm.Value
	panicOut llvm.BasicBlock // Entry to final suspend for an escaping panic.
}

type rewriteRetPass struct {
	body        rewrittenBody
	panicReturn llvm.Value
	exit        bodyExit
}

func (p *rewriteRetPass) runPass() {
	body := p.body
	fn := body.handle.InstructionParent().Parent()
	returns := splitMixedReturns(fn, body.outColors, body.copies, p.panicReturn)
	b := fn.Type().Context().NewBuilder()
	defer b.Dispose()
	p.exit = emitCoroExit(b, body.handle, returns, p.panicReturn)
}

// Separate the shared suffix so coro.begin dominates each frame-owned return.
//
//	entry ──────────┐           entry ─────→ P.fast → K.fast: ret
//	      ↳ begin ──┴→ P → K            ↳ begin → P → K: slow
func splitMixedReturns(fn llvm.Value, outColors map[llvm.BasicBlock]coloring.Color, copies map[llvm.Value][]llvm.Value, reservedReturn llvm.Value) []llvm.Value {
	var returns []llvm.Value
	var region []llvm.BasicBlock
	fast := make(map[llvm.BasicBlock]llvm.BasicBlock)
	// entry -> Panic$coro -> panic.out(ret): the new exit has no old color.
	// Follow the current LLVM edges to find it and to exclude disconnected exits.
	entry := fn.EntryBasicBlock()
	seen := map[llvm.BasicBlock]bool{entry: true}
	work := []llvm.BasicBlock{entry}
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			if !seen[succ] {
				seen[succ] = true
				work = append(work, succ)
			}
		}
		if term.InstructionOpcode() != llvm.Ret {
			continue
		}
		switch outColors[bb] {
		case coloring.BeforeInit:
			continue
		case coloring.Mixed:
			region = append(region, bb)
			fast[bb] = llvm.BasicBlock{}
		}
		returns = append(returns, term)
	}
	// entry -> park -> ret, isolated K: wire K to final before await adds its edge.
	if !reservedReturn.IsNil() && !seen[reservedReturn.InstructionParent()] {
		returns = append(returns, reservedReturn)
	}
	if len(region) == 0 {
		return returns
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
			if _, seen := fast[pred]; !seen && outColors[pred] == coloring.Mixed {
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
	vmap := llvm.NewValueToValueMap()
	defer vmap.Dispose()
	clones := make([]llvm.BasicBlock, 0, len(region))
	for _, bb := range region {
		clone := bb.CloneBasicBlock(vmap, ".fast")
		vmap.Set(bb.AsValue(), clone.AsValue())
		clones = append(clones, clone)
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
			if pred != bb || outColors[bb] == coloring.BeforeInit {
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
	// P.fast -> K.fast: the store in P.fast must save blockaddress(@f, %K.fast)
	// as well as listing K.fast in the indirectbr.
	llvm.RemapInstructionsInBlocks(clones, vmap)
	return returns
}

func emitCoroExit(b llvm.Builder, handle llvm.Value, returns []llvm.Value, panicReturn llvm.Value) bodyExit {
	fn := handle.InstructionParent().Parent()
	mod := fn.GlobalParent()
	ctx := mod.Context()
	intrinsic := func(name string) llvm.Value {
		return mod.IntrinsicDeclaration(llvm.LookupIntrinsicID(name), nil)
	}
	none := llvm.ConstNull(ctx.TokenType())
	no := llvm.ConstNull(ctx.Int1Type())
	yes := llvm.ConstInt(ctx.Int1Type(), 1, false)
	var panicOut llvm.BasicBlock
	if !panicReturn.IsNil() {
		panicOut = panicReturn.InstructionParent()
	}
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
	if len(returns) != 0 {
		final = ctx.InsertBasicBlock(end, "coro.final")
		b.SetInsertPointAtEnd(final)
		// normal, recover -> final -> end
		// panic.out -------> final -> publish (outward edge only) -> end
		panicked := yes
		if !panicOut.IsNil() && len(returns) > 1 {
			panicked = b.CreatePHI(ctx.Int1Type(), "coro.panicked")
			for _, ret := range returns {
				value := no
				if ret == panicReturn {
					value = yes
				}
				panicked.AddIncoming([]llvm.Value{value}, []llvm.BasicBlock{ret.InstructionParent()})
			}
		}
		if directResult {
			result = b.CreatePHI(retType, "coro.result")
			// ret %v → final(%result) → suspend. The bundle keeps the complete
			// return operand, including a tuple, available after CoroSplit.
			b.CreateSideEffect("llgo.coro.result", []llvm.Value{result})
		}
		state := b.CreateCall(suspend.GlobalValueType(), suspend, []llvm.Value{none, yes}, "")
		if !panicOut.IsNil() {
			publish = ctx.InsertBasicBlock(end, "coro.publish.panic")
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
		}
		b.CreateBr(end)
		redirectReturns(b, final, result, returns)
	}

	b.SetInsertPointAtEnd(end)
	exit := bodyExit{block: end, panicOut: panicOut}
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
