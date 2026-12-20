package coro

import (
	"github.com/xgo-dev/llgo/internal/callgraph"
	"github.com/xgo-dev/llvm"
)

// targetCallPass materializes $coro clones from go-reachable path analysis and
// rewrites direct calls inside coroutine bodies before rebuilding the call graph.
//
//	go W -> D -> Read (llgo:coro Read$coro), main -> D -> Read
//	D clones to D$coro; W calls D$coro; D$coro calls Read$coro.
type targetCallPass struct {
	mods        []llvm.Module
	graph       *callgraph.Graph
	targets     map[*callgraph.Node]bodyTarget
	tables      []interfaceTable
	coroFuncs   map[llvm.Value]bool
	clones      map[string]string
	handwritten map[string]bool
	changed     bool
}

func (p *targetCallPass) runPass() {
	definitions := make(map[*callgraph.Node][]llvm.Value)
	for _, mod := range p.mods {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			if node := p.graph.Nodes[fn]; node != nil && !fn.IsDeclaration() {
				definitions[node] = append(definitions[node], fn)
			}
		}
	}

	p.coroFuncs = make(map[llvm.Value]bool)
	p.clones = make(map[string]string)
	p.handwritten = make(map[string]bool)
	var bodies []llvm.Value
	symbols := make(map[*callgraph.Node]string)
	ready := make(map[bodyTarget]bool)
	seen := make(map[bodyTarget]bool)
	visitSCCs(p.graph, func(node *callgraph.Node) {
		target, ok := p.targets[node]
		if !ok {
			return
		}
		if target.source != node {
			p.handwritten[target.symbol] = true
		}
		if !seen[target] {
			seen[target] = true
			for _, source := range definitions[target.source] {
				if hasMustTailCall(source) {
					continue
				}
				fn := source
				if source.Name() != target.symbol {
					mod := source.GlobalParent()
					fn = source.CloneFunction()
					if decl := mod.NamedFunction(target.symbol); !decl.IsNil() && decl.IsDeclaration() {
						decl.ReplaceAllUsesWith(fn)
						decl.EraseFromParentAsFunction()
					}
					fn.SetName(target.symbol)
					if sp := fn.Subprogram(); !sp.IsNil() && sp != source.Subprogram() {
						sp.SetSubprogramLinkageName(target.symbol)
					}
					p.clones[target.symbol] = source.Name()
					p.changed = true
				}
				p.coroFuncs[fn] = true
				bodies = append(bodies, fn)
				ready[target] = true
			}
		}
		if ready[target] && target.symbol != node.Func.Name() {
			symbols[node] = target.symbol
		}
	})

	for _, fn := range bodies {
		for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
			for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				if inst.IsACallInst().IsNil() {
					continue
				}
				callee := inst.CalledValue()
				// defer F -> StartRecoverFrame(F) -> F -> BindRecoverFrame(F).
				// The token and the callee must both identify F$coro.
				switch callee.Name() {
				case runtimePrefix + "StartRecoverFrame", runtimePrefix + "BindRecoverFrame", runtimePrefix + "StartRecoverFrameAlias":
					for i := range inst.ArgOperandsCount() {
						arg := inst.Operand(i)
						if name, ok := symbols[p.graph.Nodes[arg]]; ok {
							inst.SetOperand(i, targetEntry(arg, name))
							p.changed = true
						}
					}
				}
				name, ok := symbols[p.graph.Nodes[callee]]
				if !ok || callee.Name() == name {
					continue
				}
				inst.SetOperand(inst.OperandsCount()-1, targetEntry(callee, name))
				p.changed = true
			}
		}
	}
	for _, table := range p.tables {
		if table.rewrite(p.graph, symbols) {
			p.changed = true
		}
	}
	for _, mod := range p.mods {
		for fn := mod.FirstFunction(); !fn.IsNil(); fn = llvm.NextFunction(fn) {
			node := p.graph.Nodes[fn]
			if name, ok := symbols[node]; ok && closureEntry(node.Func) {
				if rewriteClosureEntries(fn, name) {
					p.changed = true
				}
			}
		}
	}
}

// F -> {F, undef} -> insertvalue env, 1 -> queue -> indirect call
// Change only the code slot in a Go function value. Direct calls and raw
// addresses keep their own entry. Constants are shared across cloned bodies.
func rewriteClosureEntries(fn llvm.Value, name string) bool {
	var slots []llvm.Value
	for use := fn.FirstUse(); !use.IsNil(); use = use.NextUse() {
		user := use.User()
		switch {
		case !user.IsAConstantStruct().IsNil():
			if user.OperandsCount() == 2 && use == user.OperandUse(0) && user.Operand(1).Type() == fn.Type() {
				slots = append(slots, user)
			}
		case !user.IsAInsertValueInst().IsNil():
			if indices := user.Indices(); len(indices) == 1 && indices[0] == 0 && user.Type().TypeKind() == llvm.StructTypeKind &&
				user.Type().StructElementTypesCount() == 2 && user.Type().StructElementTypes()[1] == fn.Type() {
				slots = append(slots, user)
			}
		case closureCodeInput(user) == fn:
			slots = append(slots, user)
		}
	}
	if len(slots) == 0 {
		return false
	}
	entry := targetEntry(fn, name)
	for _, slot := range slots {
		switch {
		case !slot.IsAConstantStruct().IsNil():
			slot.ReplaceAllUsesWith(llvm.ConstNamedStruct(slot.Type(), []llvm.Value{entry, slot.Operand(1)}))
		case !slot.IsAInsertValueInst().IsNil():
			slot.SetOperand(1, entry)
		default:
			slot.SetOperand(0, entry)
		}
	}
	return true
}

// q -> p.Read or q.itab -> p.Read: declare p.Read$coro with q's local ABI.
func targetEntry(callee llvm.Value, name string) llvm.Value {
	mod := callee.GlobalParent()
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
	return entry
}

// pruneClonePass reverts tentative $coro clones whose post-replacement chains
// neither suspend nor reach a handwritten //llgo:coro implementation.
//
//	go W -> Add$coro (BeforeInit): revert W to Add and erase Add$coro.
//	go W -> D$coro -> Read$coro (BeforeInit, handwritten): keep D$coro.
type pruneClonePass struct {
	mods        []llvm.Module
	graph       *callgraph.Graph
	clones      map[string]string
	handwritten map[string]bool
	colored     map[*callgraph.Node]bool
}

func (p pruneClonePass) runPass() {
	if len(p.clones) == 0 {
		return
	}
	keep := make(map[*callgraph.Node]bool)
	var work []*callgraph.Node
	for fn, node := range p.graph.Nodes {
		if fn != node.Func {
			continue
		}
		if p.colored[node] || p.handwritten[fn.Name()] {
			keep[node] = true
			work = append(work, node)
		}
	}
	for len(work) > 0 {
		n := work[len(work)-1]
		work = work[:len(work)-1]
		if n.Func.Name() == newProc {
			continue
		}
		for _, edge := range n.In {
			caller := edge.Caller
			if !keep[caller] {
				keep[caller] = true
				work = append(work, caller)
			}
		}
	}
	keepNames := make(map[string]bool, len(keep))
	for node := range keep {
		keepNames[node.Func.Name()] = true
	}
	for clone, orig := range p.clones {
		if keepNames[clone] {
			continue
		}
		for _, mod := range p.mods {
			fn := mod.NamedFunction(clone)
			if fn.IsNil() {
				continue
			}
			fn.ReplaceAllUsesWith(mod.NamedFunction(orig))
			fn.EraseFromParentAsFunction()
		}
	}
}

type rewriteCallPass struct {
	fn            llvm.Value
	exit          bodyExit
	isAwaitCall   func(llvm.Value) bool
	hasAwaitEdges bool
}

// LLGo emits each channel temporary scope in one block, before splitting:
//
//	save → ChanRecv → load → restore      (ordinary call)
//	save → ChanRecv → park → resume → load (different native stack)
//
// The frame owns the fixed-size slots in the latter case. Restoring the
// ramp's SP on a wake would also restore a stale return address.
func removeSuspendedStackRestores(fn llvm.Value, await func(llvm.Value) bool) {
	saveID := llvm.LookupIntrinsicID("llvm.stacksave")
	restoreID := llvm.LookupIntrinsicID("llvm.stackrestore")
	for _, bb := range fn.BasicBlocks() {
		var save llvm.Value
		var suspends bool
		for inst := bb.FirstInstruction(); !inst.IsNil(); {
			next := llvm.NextInstruction(inst)
			if !inst.IsAIntrinsicInst().IsNil() {
				switch inst.CalledValue().IntrinsicID() {
				case saveID:
					save, suspends = inst, false
				case restoreID:
					if suspends && inst.Operand(0) == save {
						inst.EraseFromParentAsInstruction()
						if save.FirstUse().IsNil() {
							save.EraseFromParentAsInstruction()
						}
					}
					save, suspends = llvm.Value{}, false
				}
			} else if !save.IsNil() && await(inst) {
				suspends = true
			}
			inst = next
		}
	}
}

// entry: plain -> B -> C -> ret, Calls = {B, C}.
// Snapshot await sites first so block splitting or terminator erasure in
// expandAwaitCall cannot invalidate the instruction cursor.
func (p rewriteCallPass) runPass() {
	var sites []llvm.Value
	for bb := p.fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if p.isAwaitCall(inst) {
				sites = append(sites, inst)
			}
		}
	}
	if len(sites) == 0 {
		return
	}
	b := p.fn.Type().Context().NewBuilder()
	defer b.Dispose()
	for _, inst := range sites {
		var propagate llvm.BasicBlock
		if p.hasAwaitEdges {
			propagate = inst.InstructionParent().LastInstruction().Successor(0)
		}
		expandAwaitCall(b, inst, p.exit, propagate)
	}
}

// expandAwaitCall expands an eager call whose callee implements the handoff ABI.
//
//	B(args); use(v) -> B(args); capture H -> await(H) -> use(v)
//
// Keep the call and capture in the same block. The physical return value and
// sret arguments stay on B; emitAwait returns the sites for resumed results.
func expandAwaitCall(b llvm.Builder, call llvm.Value, exit bodyExit, propagate llvm.BasicBlock) {
	mod := call.InstructionParent().Parent().GlobalParent()
	// A call to panic-only B may itself carry noreturn after inlining.
	// B → ret H now reaches inspect, so keep the ABI but drop noreturn.
	if !call.GetCallSiteEnumAttribute(-1, llvm.AttributeKindID("noreturn")).IsNil() {
		args := make([]llvm.Value, call.ArgOperandsCount())
		for i := range args {
			args[i] = call.Operand(i)
		}
		b.SetInsertPointBeforeInstrAndDbgRecords(call)
		callee := call.CalledValue()
		replacement := b.CreateCall(call.CalledFunctionType(), callee, args, "")
		replacement.InstructionSetDebugLoc(call.InstructionDebugLoc())
		replacement.SetInstructionCallConv(call.InstructionCallConv())
		if !callee.IsAFunction().IsNil() {
			for i := range callee.ParamsCount() + 1 {
				for _, attr := range callee.GetAttributesAtIndex(i) {
					replacement.AddCallSiteAttribute(i, attr)
				}
			}
		}
		call.ReplaceAllUsesWith(replacement)
		call.EraseFromParentAsInstruction()
		call = replacement
	}
	explicit := call.CalledValue() == mod.NamedFunction("llgo.await")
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
	var child, resumeSig, resultBuffer llvm.Value
	if explicit {
		child = call.Operand(0)
		if call.ArgOperandsCount() == 3 {
			resumeSig, resultBuffer = call.Operand(1), call.Operand(2)
		}
		call.EraseFromParentAsInstruction()
	} else {
		child = takeHandoff(b, call, "await.child")
	}
	resume, destroy := emitAwait(b, child, exit, next, propagate)
	if !resumeSig.IsNil() {
		b.SetInsertPointBefore(resume)
		emitReflectResume(b, child, resumeSig, resultBuffer)
		resume.EraseFromParentAsInstruction()
	} else if !explicit && call.Type().TypeKind() == llvm.VoidTypeKind {
		if call.ArgOperandsCount() != 0 && !call.GetCallSiteEnumAttribute(1, llvm.AttributeKindID("sret")).IsNil() {
			b.SetInsertPointBefore(resume)
			typed := emitTypedResume(b, child, call.Type(), call)
			typed.InstructionSetDebugLoc(call.InstructionDebugLoc())
			resume.EraseFromParentAsInstruction()
		}
	} else if !explicit {
		// first(%v) ──────────┐
		// wake(%r) → done ────┴→ next: phi [%v,first], [%r,done]
		// Build this join before splitting so the first placeholder never
		// becomes the resumed result, even across a second suspension.
		b.SetInsertPointBefore(resume)
		typed := emitTypedResume(b, child, call.Type(), call)
		typed.InstructionSetDebugLoc(call.InstructionDebugLoc())
		resume.EraseFromParentAsInstruction()
		b.SetInsertPointBeforeInstrAndDbgRecords(next.FirstInstruction())
		merged := b.CreatePHI(call.Type(), "await.result")
		call.ReplaceAllUsesWith(merged)
		merged.AddIncoming([]llvm.Value{call, typed}, []llvm.BasicBlock{first, destroy.InstructionParent()})
	}
}

// await.resume -> ffi_call(sig, *h, ret, [&h]) -> await.inspect / await.done
// The single resume argument has no receiver or closure environment.
func emitReflectResume(b llvm.Builder, child, sig, ret llvm.Value) {
	mod := b.GetInsertBlock().Parent().GlobalParent()
	ptr := child.Type()
	call := mod.NamedFunction("ffi_call")
	if call.IsNil() {
		call = llvm.AddFunction(mod, "ffi_call", llvm.FunctionType(mod.Context().VoidType(), []llvm.Type{ptr, ptr, ptr, ptr}, false))
	}
	fn := b.CreateLoad(ptr, child, "await.resume.fn")
	arg := b.CreateAlloca(ptr, "await.handle")
	args := b.CreateAlloca(ptr, "await.args")
	b.CreateStore(child, arg)
	b.CreateStore(arg, args)
	b.CreateCall(call.GlobalValueType(), call, []llvm.Value{sig, fn, ret, args}, "")
}
