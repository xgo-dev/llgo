package coro

import (
	"strings"

	"github.com/xgo-dev/llvm"
)

type deferPanicPass struct {
	fn            llvm.Value
	panicReturn   llvm.Value
	needRecolor   bool
	isAwaitCall   func(llvm.Value) bool
	hasAwaitEdges bool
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
	var init, unwind llvm.BasicBlock
	native := mod.NamedFunction(runtimePrefix + "Panic")
	var sites []llvm.Value
	for _, bb := range fn.BasicBlocks() {
		switch bb.AsValue().Name() {
		case "__llgo_defer_init":
			init = bb
		case "__llgo_defer_unwind":
			unwind = bb
		}
		if site := explicitPanicSite(bb, native); !site.IsNil() {
			sites = append(sites, site)
		}
	}
	var awaits []llvm.Value
	if !init.IsNil() && !unwind.IsNil() && p.isAwaitCall != nil {
		for _, bb := range fn.BasicBlocks() {
			for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				if p.isAwaitCall(inst) {
					awaits = append(awaits, inst)
				}
			}
		}
	}
	// init -> body, init -> unwind -> run. With no panic or await edge,
	// folding init leaves unwind unreachable. Prune it before reserving panic.out.
	p.needRecolor = len(sites) != 0
	check := !unwind.IsNil() && (len(sites) != 0 || len(awaits) != 0)
	if !init.IsNil() && !check && rewriteDeferInit(init) {
		fn.RemoveUnreachableBlocks()
		p.needRecolor = true
	}
	out := ctx.AddBasicBlock(fn, "panic.out")
	b.SetInsertPointAtEnd(out)
	retType := fn.GlobalValueType().ReturnType()
	if retType.TypeKind() == llvm.VoidTypeKind {
		p.panicReturn = b.CreateRetVoid()
	} else {
		p.panicReturn = b.CreateRet(llvm.ConstNull(retType))
	}
	// park -> ret, isolated panic.out: the existing colors still apply.
	// Panic$coro -> panic.out: the new edge carries the panic site's color.
	if init.IsNil() {
		for _, site := range sites {
			rewriteExplicitPanic(b, site, out)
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
	for _, rethrow := range fn.BasicBlocks() {
		if rethrow.AsValue().Name() != "__llgo_defer_unwind.rethrow" {
			continue
		}
		call := llvm.PrevInstruction(rethrow.LastInstruction())
		if !call.IsNil() && !call.IsACallInst().IsNil() && call.CalledValue() == mod.NamedFunction(runtimePrefix+"Rethrow") {
			rewriteDeferRethrow(b, call, slot, out)
			p.needRecolor = true
		}
		break
	}
	if check {
		rewriteOwnedPanic(b, init, unwind, slot, sites, awaits, out)
		p.hasAwaitEdges = len(awaits) != 0
		rewriteDeferInit(init)
		p.needRecolor = true
	} else {
		for _, site := range sites {
			rewriteExplicitPanic(b, site, out)
		}
	}
}

// Only an invocation whose published Defer is still at the head may unwind.
//
//	entry -> init: publish frame -> bad: Panic$coro -> check -> unwind
//	    \--------------------------^                       \-> panic.out
//
// At bad, mine = phi [null, entry], [frame, init]. The same edges carry the
// values that native unwinding originally received from init.
func rewriteOwnedPanic(b llvm.Builder, init, unwind llvm.BasicBlock, slot llvm.Value, sites, awaits []llvm.Value, out llvm.BasicBlock) {
	fn := init.Parent()
	ctx := fn.GlobalParent().Context()
	ptr := slot.Type()
	null := llvm.ConstNull(ptr)
	// The head after registration identifies this invocation even if the
	// frame itself was allocated before init.
	b.SetInsertPointBefore(init.LastInstruction())
	frame := b.CreateLoad(ptr, slot, "defer.frame")
	check := ctx.InsertBasicBlock(out, "panic.check")
	for _, site := range sites {
		rewriteExplicitPanic(b, site, check)
	}

	b.SetInsertPointAtEnd(check)
	getSlot := slot.CalledValue()
	currentSlot := b.CreateCall(getSlot.GlobalValueType(), getSlot, nil, "defer.slot")
	currentSlot.SetInstructionCallConv(slot.InstructionCallConv())
	head := b.CreateLoad(ptr, currentSlot, "defer.head")
	registered := b.CreateICmp(llvm.IntNE, frame, null, "defer.registered")
	owns := b.CreateICmp(llvm.IntEQ, head, frame, "defer.owns")
	b.CreateCondBr(b.CreateAnd(registered, owns, "defer.active"), unwind, out)
	for phi := unwind.FirstInstruction(); phi.InstructionOpcode() == llvm.PHI; phi = llvm.NextInstruction(phi) {
		for i := range phi.IncomingCount() {
			if phi.IncomingBlock(i) == init {
				phi.AddIncoming([]llvm.Value{phi.IncomingValue(i)}, []llvm.BasicBlock{check})
				break
			}
		}
	}
	// L: call -> {await.panic, next}. Collect before splitting L so the
	// new exception edges are all present when we repair the uses below.
	for _, site := range awaits {
		propagate := ctx.InsertBasicBlock(check, "await.panic")
		b.SetInsertPointAtEnd(propagate)
		b.CreateBr(check)
		next := site.InstructionParent()
		prefix := splitBeforePark(b, llvm.NextInstruction(site))
		b.SetInsertPointAtEnd(prefix)
		b.CreateCondBr(llvm.ConstNull(ctx.Int1Type()), propagate, next)
	}
	// init -> check <- bypass: a missing defer frame means unregistered.
	// Other values from init are unused on the bypass path.
	var uses []repairUse
	for def := init.FirstInstruction(); !def.IsNil(); def = llvm.NextInstruction(def) {
		checkForAllUses(def, func(use llvm.Use, _ *bool) bool {
			missing := llvm.Undef(def.Type())
			if def == frame {
				missing = llvm.ConstNull(def.Type())
			}
			uses = append(uses, repairUse{use, missing})
			return true
		}, nil)
	}
	repairUses(b, fn, uses)
}

type repairUse struct {
	operand llvm.Use
	missing llvm.Value
}

// As in StructurizeCFG::rebuildSSA, only repair uses that lost dominance.
//
//	entry -> def -> A -> K -> use
//	  +-----> H --------^
//
// A keeps the original value. K gets phi [value, A], [missing, H].
func repairUses(b llvm.Builder, fn llvm.Value, uses []repairUse) {
	entry := fn.EntryBasicBlock()
	preds := make(map[llvm.BasicBlock][]llvm.BasicBlock)
	for _, bb := range fn.BasicBlocks() {
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			preds[succ] = append(preds[succ], bb)
		}
	}

	// A path from entry that skips the defining block proves non-dominance.
	// All values from the same block share that reachability result.
	bypasses := make(map[llvm.BasicBlock]map[llvm.BasicBlock]bool)
	variables := make(map[llvm.Value]*ssaVariable)
	for _, use := range uses {
		def := use.operand.UsedValue()
		init := def.InstructionParent()
		bypass := bypasses[init]
		if bypass == nil {
			bypass = make(map[llvm.BasicBlock]bool)
			bypasses[init] = bypass
			work := []llvm.BasicBlock{entry}
			for len(work) > 0 {
				bb := work[len(work)-1]
				work = work[:len(work)-1]
				if bb == init || bypass[bb] {
					continue
				}
				bypass[bb] = true
				term := bb.LastInstruction()
				for i := range term.SuccessorsCount() {
					work = append(work, term.Successor(i))
				}
			}
		}

		// K: phi [v, A], [v, H] reads v on the incoming edges.
		// Only the H operand needs repair.
		user := use.operand.User()
		bb := user.InstructionParent()
		if !bypass[bb] {
			continue
		}
		index := 0
		for user.OperandUse(index) != use.operand {
			index++
		}
		if user.InstructionOpcode() == llvm.PHI {
			bb = user.IncomingBlock(index)
			if !bypass[bb] {
				continue
			}
		}
		v := variables[def]
		if v == nil {
			v = &ssaVariable{
				typ:  def.Type(),
				defs: map[llvm.BasicBlock][]ssaDefinition{init: {{value: def}}},
				top:  map[llvm.BasicBlock]llvm.Value{entry: use.missing},
			}
			variables[def] = v
		}
		user.SetOperand(index, findDefFromTop(b, bb, preds, v))
	}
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
// If the last defer panicked, defer_unwind bypassed defer_exit, so Rethrow$coro
// advances g.defer_ to link before this frame returns @panic_marker.
//
//	rethrow: Rethrow$coro(link)
//	         top == outer == eligible -> recover.return
//	         top == inner != eligible -> panic.out
func rewriteDeferRethrow(b llvm.Builder, call, slot llvm.Value, panicOut llvm.BasicBlock) {
	native := call.CalledValue().IsAFunction()
	mod := native.GlobalParent()
	name := runtimePrefix + "Rethrow$coro"
	rethrow := mod.NamedFunction(name)
	if rethrow.IsNil() {
		rethrow = llvm.AddFunction(mod, name, native.GlobalValueType())
		rethrow.SetFunctionCallConv(native.FunctionCallConv())
		for index := range native.ParamsCount() + 1 {
			for _, attr := range native.GetAttributesAtIndex(index) {
				rethrow.AddAttributeAtIndex(index, attr)
			}
		}
	}
	args := make([]llvm.Value, call.ArgOperandsCount())
	for i := range args {
		args[i] = call.Operand(i)
	}
	term := call.InstructionParent().LastInstruction()
	recovered := term.Successor(0)
	ctx := slot.Type().Context()
	ptr := slot.Type()
	b.SetInsertPointBefore(call)
	rethrowCall := b.CreateCall(call.CalledFunctionType(), rethrow, args, "")
	rethrowCall.SetInstructionCallConv(call.InstructionCallConv())
	for index := range native.ParamsCount() + 1 {
		for _, attr := range rethrow.GetAttributesAtIndex(index) {
			rethrowCall.AddCallSiteAttribute(index, attr)
		}
	}
	rethrowCall.InstructionSetDebugLoc(call.InstructionDebugLoc())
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

// The frontend publishes the logical Defer and uses a private buffer for
// nonlocal native control flow. Only the latter disappears in a coroutine.
//
//	init: Defer.Addr = buf; setjmp(buf) == 0 ? body : unwind
//	  ->  Defer.Addr = null; br body
func rewriteDeferInit(init llvm.BasicBlock) bool {
	if init.AsValue().Name() != "__llgo_defer_init" {
		return false
	}
	term := init.LastInstruction()
	if term.InstructionOpcode() != llvm.CondBr || term.SuccessorsCount() != 2 {
		return false
	}
	cmp := term.Operand(0).IsAICmpInst()
	if cmp.IsNil() || !cmp.Operand(1).IsNull() {
		return false
	}
	var unwind int
	switch cmp.IntPredicate() {
	case llvm.IntEQ:
		unwind = 1
	case llvm.IntNE:
		unwind = 0
	default:
		return false
	}
	if term.Successor(unwind).AsValue().Name() != "__llgo_defer_unwind" {
		return false
	}
	jmp := cmp.Operand(0).IsACallInst()
	if jmp.IsNil() || jmp.InstructionParent() != init || jmp.ArgOperandsCount() == 0 {
		return false
	}
	f := jmp.CalledValue().IsAFunction()
	if f.IsNil() || f.GetEnumFunctionAttribute(llvm.AttributeKindID("returns_twice")).IsNil() {
		return false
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
	return init.ConstantFoldTerminator(true)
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
