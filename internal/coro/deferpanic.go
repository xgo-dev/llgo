package coro

import (
	"strings"

	"github.com/xgo-dev/llvm"
)

type deferPanicPass struct {
	fn       llvm.Value
	panicOut llvm.BasicBlock
}

func (p *deferPanicPass) runPass() {
	fn := p.fn
	mod := fn.GlobalParent()
	if strings.HasPrefix(mod.Target(), "wasm") {
		return
	}
	ctx := mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	var init, unwind, rethrow llvm.BasicBlock
	for _, bb := range fn.BasicBlocks() {
		switch bb.AsValue().Name() {
		case "__llgo_defer_init":
			init = bb
		case "__llgo_defer_unwind":
			unwind = bb
		case "__llgo_defer_unwind.rethrow":
			rethrow = bb
		}
	}
	native := mod.NamedFunction(runtimePrefix + "Panic")
	var sites []llvm.Value
	for _, bb := range fn.BasicBlocks() {
		if site := explicitPanicSite(bb, native); !site.IsNil() {
			sites = append(sites, site)
		}
	}
	if len(sites) == 0 && init.IsNil() {
		return
	}
	p.panicOut = ctx.AddBasicBlock(fn, "panic.out")
	b.SetInsertPointAtEnd(p.panicOut)
	ret := fn.GlobalValueType().ReturnType()
	if ret.TypeKind() == llvm.VoidTypeKind {
		b.CreateRetVoid()
	} else {
		b.CreateRet(llvm.ConstNull(ret))
	}
	if init.IsNil() {
		for _, site := range sites {
			rewriteExplicitPanic(b, site, p.panicOut)
		}
		return
	}

	var slot llvm.Value
	for inst := init.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
		if !inst.IsACallInst().IsNil() && inst.CalledValue() == mod.NamedFunction(runtimePrefix+"ThreadDeferSlot") {
			slot = inst
			break
		}
	}
	if !rethrow.IsNil() {
		call := llvm.PrevInstruction(rethrow.LastInstruction())
		if !call.IsNil() && !call.IsACallInst().IsNil() && call.CalledValue() == mod.NamedFunction(runtimePrefix+"Rethrow") {
			rewriteDeferRethrow(b, call, slot, p.panicOut)
		}
	}
	if len(sites) != 0 && !unwind.IsNil() {
		rewriteOwnedPanic(b, init, unwind, slot, sites, p.panicOut)
	} else {
		for _, site := range sites {
			rewriteExplicitPanic(b, site, p.panicOut)
		}
	}
	rewriteDeferInit(init)
}

// Only an invocation whose published Defer is still at the head may unwind.
//
//	entry -> init: publish frame -> bad: Panic$coro -> check -> unwind
//	    \--------------------------^                       \-> panic.out
//
// At bad, mine = phi [null, entry], [frame, init]. The same edges carry the
// values that native unwinding originally received from init.
func rewriteOwnedPanic(b llvm.Builder, init, unwind llvm.BasicBlock, slot llvm.Value, sites []llvm.Value, out llvm.BasicBlock) {
	fn := init.Parent()
	ctx := fn.GlobalParent().Context()
	ptr := slot.Type()
	null := llvm.ConstNull(ptr)
	// The head after registration identifies this invocation even if the
	// frame itself was allocated before init.
	b.SetInsertPointBefore(init.LastInstruction())
	frame := b.CreateLoad(ptr, slot, "defer.frame")
	inputs := liveOnEdge(init, unwind)

	preds := make(map[llvm.BasicBlock][]llvm.BasicBlock)
	blocks := fn.BasicBlocks()
	for _, bb := range blocks {
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			preds[succ] = append(preds[succ], bb)
		}
	}
	// A disconnected component can feed a PHI without ever passing init.
	reachable := map[llvm.BasicBlock]bool{init: true}
	work := []llvm.BasicBlock{init}
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			if !reachable[succ] {
				reachable[succ] = true
				work = append(work, succ)
			}
		}
	}
	check := ctx.InsertBasicBlock(out, "panic.check")
	from := make([]llvm.BasicBlock, len(sites))
	for i, site := range sites {
		from[i] = site.InstructionParent()
		rewriteExplicitPanic(b, site, check)
	}

	// init: prev -> L --+
	// bypass ------> L  +-> check -> unwind: use(prev)
	// L supplies phi [prev, init], [undef, bypass]. Only the owned edge
	// uses prev. A definition in check also covers multiple panic sites.
	carry := func(value, missing llvm.Value) llvm.Value {
		v := ssaVariable{
			typ:  value.Type(),
			defs: map[llvm.BasicBlock][]ssaDefinition{init: {{value: value}}},
			top:  make(map[llvm.BasicBlock]llvm.Value),
		}
		for _, bb := range blocks {
			if !reachable[bb] {
				v.top[bb] = missing
			}
		}
		incoming := make([]llvm.Value, len(from))
		allDefined := true
		for i, bb := range from {
			incoming[i] = value
			if bb != init {
				incoming[i] = findDefFromTop(b, bb, preds, &v)
			}
			if incoming[i] != value {
				allDefined = false
			}
		}
		if allDefined {
			return value
		}
		b.SetInsertPointAtEnd(check)
		phi := b.CreatePHI(v.typ, "defer.in")
		phi.AddIncoming(incoming, from)
		return phi
	}

	mine := carry(frame, null)
	copies := make(map[llvm.Value][]llvm.Value)
	for _, value := range inputs {
		if value.IsAInstruction().IsNil() || value.InstructionParent() == fn.EntryBasicBlock() {
			continue
		}
		if carried := carry(value, llvm.Undef(value.Type())); carried != value {
			copies[value] = []llvm.Value{carried}
		}
	}
	b.SetInsertPointAtEnd(check)
	getSlot := slot.CalledValue()
	currentSlot := b.CreateCall(getSlot.GlobalValueType(), getSlot, nil, "defer.slot")
	currentSlot.SetInstructionCallConv(slot.InstructionCallConv())
	head := b.CreateLoad(ptr, currentSlot, "defer.head")
	registered := b.CreateICmp(llvm.IntNE, mine, null, "defer.registered")
	owns := b.CreateICmp(llvm.IntEQ, head, mine, "defer.owns")
	b.CreateCondBr(b.CreateAnd(registered, owns, "defer.active"), unwind, out)
	for phi := unwind.FirstInstruction(); phi.InstructionOpcode() == llvm.PHI; phi = llvm.NextInstruction(phi) {
		for i := range phi.IncomingCount() {
			if phi.IncomingBlock(i) == init {
				phi.AddIncoming([]llvm.Value{phi.IncomingValue(i)}, []llvm.BasicBlock{check})
				break
			}
		}
	}
	rebuildSSA(fn, copies)
}

func explicitPanicSite(bb llvm.BasicBlock, native llvm.Value) llvm.Value {
	term := bb.LastInstruction()
	if !native.IsNil() && term.InstructionOpcode() == llvm.Unreachable {
		call := llvm.PrevInstruction(term)
		if !call.IsNil() && !call.IsACallInst().IsNil() && call.CalledValue() == native {
			return call
		}
	}
	return llvm.Value{}
}

// At this point EndRecoverFrame has restored the enclosing defer's scope.
//
//	rethrow: top == outer == eligible -> recover.return
//	         top == inner != eligible -> panic.out
func rewriteDeferRethrow(b llvm.Builder, call, slot llvm.Value, panicOut llvm.BasicBlock) {
	term := call.InstructionParent().LastInstruction()
	recovered := term.Successor(0)
	ctx := slot.Type().Context()
	ptr := slot.Type()
	b.SetInsertPointBefore(call)
	// ThreadDeferSlot points into runtime.g. These four consecutive fields
	// are pointers on every native target:
	//     slot -> [defer_, panic_, recoverFrame, recoverPanic]
	//     GEP ptr indexes 1 and 3 scale with the target pointer size.
	panicAddr := b.CreateGEP(ptr, slot, []llvm.Value{llvm.ConstInt(ctx.Int32Type(), 1, false)}, "g.panic.addr")
	recoverAddr := b.CreateGEP(ptr, slot, []llvm.Value{llvm.ConstInt(ctx.Int32Type(), 3, false)}, "g.recoverPanic.addr")
	top := b.CreateLoad(ptr, panicAddr, "panic.top")
	eligible := b.CreateLoad(ptr, recoverAddr, "panic.eligible")
	active := b.CreateICmp(llvm.IntNE, top, llvm.ConstNull(ptr), "panic.active")
	different := b.CreateICmp(llvm.IntNE, top, eligible, "panic.different")
	escapes := b.CreateAnd(active, different, "panic.escapes")
	b.CreateCondBr(escapes, panicOut, recovered).InstructionSetDebugLoc(term.InstructionDebugLoc())
	call.EraseFromParentAsInstruction()
	term.EraseFromParentAsInstruction()
}

// Normal and recovered returns keep the resume slot cleared by final suspend.
//
//	K, recover.return ─┬→ final suspend → end
//	panic.out ─────────┘                ↳ publish → end
//
// Only panic.out contributes true to %coro.panicked on the outward edge.
func (p *deferPanicPass) publishPanicMarker(handle llvm.Value, exit bodyExit) {
	if p.panicOut.IsNil() {
		return
	}
	toFinal := p.panicOut.LastInstruction()
	if toFinal.InstructionOpcode() == llvm.Ret {
		return // An exit outside the rewritten returns has no final suspend.
	}
	final := toFinal.Successor(0)
	toEnd := final.LastInstruction()
	state := llvm.PrevInstruction(toEnd)
	mod := p.fn.GlobalParent()
	ctx := mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()

	yes := llvm.ConstInt(ctx.Int1Type(), 1, false)
	panicked := yes
	pred := final.AsValue().FirstUse()
	if !pred.NextUse().IsNil() {
		b.SetInsertPointBefore(final.FirstInstruction())
		panicked = b.CreatePHI(ctx.Int1Type(), "coro.panicked")
		for ; !pred.IsNil(); pred = pred.NextUse() {
			branch := pred.User()
			value := llvm.ConstNull(ctx.Int1Type())
			if branch == toFinal {
				value = yes
			}
			panicked.AddIncoming([]llvm.Value{value}, []llvm.BasicBlock{branch.InstructionParent()})
		}
	}

	publish := ctx.InsertBasicBlock(exit.block, "coro.publish.panic")
	b.SetInsertPointBefore(toEnd)
	outward := b.CreateICmp(llvm.IntEQ, state, llvm.ConstInt(ctx.Int8Type(), 255, false), "coro.final.out")
	b.CreateCondBr(b.CreateAnd(outward, panicked, ""), publish, exit.block)
	toEnd.EraseFromParentAsInstruction()
	b.SetInsertPointAtEnd(publish)
	marker := mod.NamedGlobal("panic_marker")
	if marker.IsNil() {
		marker = llvm.AddGlobal(mod, ctx.Int8Type(), "panic_marker")
		marker.SetInitializer(llvm.ConstNull(ctx.Int8Type()))
		marker.SetLinkage(llvm.LinkOnceODRLinkage)
	}
	b.CreateStore(marker, handle)
	b.CreateBr(exit.block)
	if !exit.result.IsNil() {
		exit.result.AddIncoming([]llvm.Value{llvm.ConstNull(exit.result.Type())}, []llvm.BasicBlock{publish})
	}
}

// The frontend publishes the logical Defer and uses a private buffer for
// nonlocal native control flow. Only the latter disappears in a coroutine.
//
//	init: Defer.Addr = buf; setjmp(buf) == 0 ? body : unwind
//	  ->  Defer.Addr = null; br body
func rewriteDeferInit(init llvm.BasicBlock) {
	if init.AsValue().Name() != "__llgo_defer_init" {
		return
	}
	term := init.LastInstruction()
	if term.InstructionOpcode() != llvm.Br || term.SuccessorsCount() != 2 {
		return
	}
	cmp := term.Operand(0).IsAICmpInst()
	if cmp.IsNil() || !cmp.Operand(1).IsNull() {
		return
	}
	var unwind int
	switch cmp.IntPredicate() {
	case llvm.IntEQ:
		unwind = 1
	case llvm.IntNE:
		unwind = 0
	default:
		return
	}
	if term.Successor(unwind).AsValue().Name() != "__llgo_defer_unwind" {
		return
	}
	jmp := cmp.Operand(0).IsACallInst()
	if jmp.IsNil() || jmp.InstructionParent() != init || jmp.ArgOperandsCount() == 0 {
		return
	}
	f := jmp.CalledValue().IsAFunction()
	if f.IsNil() || f.GetEnumFunctionAttribute(llvm.AttributeKindID("returns_twice")).IsNil() {
		return
	}
	buf := jmp.Operand(0)
	for use := buf.FirstUse(); !use.IsNil(); {
		next := use.NextUse()
		store := use.User().IsAStoreInst()
		if !store.IsNil() && store.InstructionParent() == init && store.Operand(0) == buf {
			store.SetOperand(0, llvm.ConstNull(buf.Type()))
		}
		use = next
	}
	jmp.ReplaceAllUsesWith(llvm.ConstNull(jmp.Type()))
	jmp.EraseFromParentAsInstruction()
	if !buf.IsAAllocaInst().IsNil() && buf.FirstUse().IsNil() {
		buf.EraseFromParentAsInstruction()
	}
	// The zero result takes the original first-return edge. Let LLVM repair
	// successor PHIs when removing init -> unwind.
	cmp.ReplaceAllUsesWith(llvm.ConstInt(cmp.Type(), uint64(unwind), false))
	cmp.EraseFromParentAsInstruction()
	init.ConstantFoldTerminator(true)
}

// The unwind destination belongs to the raising invocation:
//
//	Panic(v); unreachable  ->  Panic$coro(v); br unwind  (active local defer)
//	                       ->  Panic$coro(v); br panic.out  (no local defer)
func rewriteExplicitPanic(b llvm.Builder, site llvm.Value, dest llvm.BasicBlock) {
	bb := site.InstructionParent()
	term := bb.LastInstruction()
	if term.InstructionOpcode() != llvm.Unreachable || llvm.PrevInstruction(term) != site || site.IsACallInst().IsNil() {
		return
	}
	native := site.CalledValue().IsAFunction()
	if native.IsNil() || native.Name() != runtimePrefix+"Panic" {
		return
	}
	mod := native.GlobalParent()
	name := runtimePrefix + "Panic$coro"
	record := mod.NamedFunction(name)
	if record.IsNil() {
		record = llvm.AddFunction(mod, name, native.GlobalValueType())
		record.SetFunctionCallConv(native.FunctionCallConv())
		for index := range native.ParamsCount() + 1 {
			for _, attr := range native.GetAttributesAtIndex(index) {
				record.AddAttributeAtIndex(index, attr)
			}
		}
	}
	// Rebuild the frontend Panic call with its lowered ABI, leaving behind
	// any noreturn attribute inferred for the native panic path.
	args := make([]llvm.Value, site.ArgOperandsCount())
	for i := range args {
		args[i] = site.Operand(i)
	}
	b.SetInsertPointBefore(site)
	call := b.CreateCall(site.CalledFunctionType(), record, args, "")
	call.SetInstructionCallConv(site.InstructionCallConv())
	for index := range native.ParamsCount() + 1 {
		for _, attr := range record.GetAttributesAtIndex(index) {
			call.AddCallSiteAttribute(index, attr)
		}
	}
	call.InstructionSetDebugLoc(site.InstructionDebugLoc())
	b.CreateBr(dest).InstructionSetDebugLoc(term.InstructionDebugLoc())
	term.EraseFromParentAsInstruction()
	site.EraseFromParentAsInstruction()
}
