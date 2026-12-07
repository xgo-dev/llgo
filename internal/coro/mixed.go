package coro

import "github.com/xgo-dev/llvm"

func rewriteHalfColoredBody(mod llvm.Module, fn llvm.Value) bodyExit {
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.InstructionOpcode() == llvm.Call && inst.TailCallKind() == llvm.TailCallKindMustTail {
				return bodyExit{}
			}
		}
	}

	ctx := mod.Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	entry, dispatch, slowReturns := mixedBodyEntry(b, fn)
	if entry.IsNil() {
		return bodyExit{}
	}

	handle := emitCoroBegin(b, entry, dispatch)
	return emitCoroExit(b, fn, handle, slowReturns)
}

// mixedBodyEntry separates paths before and after the first suspension.
// Stop each search path at its first park:
//
//	entry → park A                  stop at A
//	entry → middle → park B         stop at B
//	entry → middle → done           no park
//
// Here the first sites are {A, B}. After removing the park blocks,
// prefix contains {entry, middle, done}.
func mixedBodyEntry(b llvm.Builder, fn llvm.Value) (init, dispatch llvm.BasicBlock, returns []llvm.Value) {
	entry := fn.EntryBasicBlock()
	work := []llvm.BasicBlock{entry}
	prefix := make(map[llvm.BasicBlock]bool)
	var sites []llvm.Value
	for len(work) != 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		if prefix[bb] {
			continue
		}
		prefix[bb] = true
		var site llvm.Value
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if isBodyOperation(inst) {
				site = inst
				break
			}
		}
		if !site.IsNil() {
			sites = append(sites, site)
			continue
		}
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			work = append(work, term.Successor(i))
		}
	}
	if len(sites) == 0 {
		return
	}

	// The original terminator of a block containing a first park runs only
	// after that park, e.g. A → B when both are also possible first sites.
	for _, site := range sites {
		delete(prefix, site.InstructionParent())
	}
	firstEdges := make([][]initEdge, len(sites))
	claimed := make(map[llvm.BasicBlock]bool)
	// For sites[i] = park B, firstEdges[i] records which edge to redirect:
	//
	//     test → B: park()           use the edge from test
	//     test → B: setup(); park()  split: test → setup → B, use setup → B
	for i, site := range sites {
		if edges := directInitEdges(site, prefix, claimed); len(edges) != 0 {
			firstEdges[i] = edges
			for _, edge := range edges {
				claimed[edge.from] = true
			}
			continue
		}
		start := site.InstructionParent()
		before := splitBeforePark(b, site)
		b.SetInsertPointAtEnd(before)
		b.CreateBr(start)
		prefix[before] = true
		firstEdges[i] = []initEdge{{from: before, operand: 0}}
	}

	// The Go binding clones whole functions. Keep only reachable blocks of
	// each copy below, so e.g. tick is duplicated only if both paths use it.
	// Both sets of blocks ultimately belong to the same debug subprogram.
	sp := fn.Subprogram()
	fn.SetSubprogram(llvm.Metadata{})
	fast := fn.CloneFunction()
	fn.SetSubprogram(sp)
	blocks, copies := fn.BasicBlocks(), fast.BasicBlocks()
	entry = fn.EntryBasicBlock()
	fastBlocks := make(map[llvm.BasicBlock]llvm.BasicBlock, len(prefix))
	//                 entry
	//                /     \
	//            park A     |
	//                \     /
	//             middle: %v = tick()
	//                /     \
	//            park B     |
	//                \     /
	//              done: use(%v)
	//
	// Cloning middle also clones the definition of %v:
	//
	//     original                    clone
	//     middle: %v = tick()         middle.fast: %v.fast = tick()
	//
	//     fastBlocks[middle] = middle.fast
	//     fastValues[%v]     = %v.fast
	fastValues := make(map[llvm.Value]llvm.Value)
	for i, bb := range blocks {
		copy := copies[i]
		if prefix[bb] {
			fastBlocks[bb] = copy
			v := copy.FirstInstruction()
			for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				if inst.Type().TypeKind() != llvm.VoidTypeKind {
					fastValues[inst] = v
				}
				v = llvm.NextInstruction(v)
			}
		}
		// Move all cloned blocks together so their edges stay valid until rewiring.
		//
		//     Before:  fn     [middle → B]       clone [middle.fast → B.fast]
		//     After:   fn     [middle → B              middle.fast → B.fast]
		copy.RemoveFromParent()
		llvm.AppendExistingBasicBlock(fn, copy)
		copy.MoveBefore(entry)
	}
	for i := range fn.ParamsCount() {
		fast.Param(i).ReplaceAllUsesWith(fn.Param(i))
	}
	fast.ReplaceAllUsesWith(fn)
	fast.EraseFromParentAsFunction()

	ctx := fn.Type().Context()
	init = ctx.InsertBasicBlock(entry, "coro.entry")
	dispatch = ctx.InsertBasicBlock(entry, "coro.dispatch")
	b.SetInsertPointAtEnd(init)
	// Only the first visit goes through init. The incoming edge selects the park:
	//
	//     first A:  entry.fast  → init (site A) → dispatch → A
	//     first B:  middle.fast → init (site B) → dispatch → B
	//     after A:  middle → B
	var selector llvm.Value
	if len(sites) > 1 {
		selector = b.CreatePHI(ctx.Int32Type(), "coro.site")
	}
	b.CreateBr(dispatch)
	for i, edges := range firstEdges {
		for _, edge := range edges {
			bb := fastBlocks[edge.from]
			bb.LastInstruction().SetOperand(edge.operand, init.AsValue())
			if !selector.IsNil() {
				selector.AddIncoming([]llvm.Value{llvm.ConstInt(ctx.Int32Type(), uint64(i), false)}, []llvm.BasicBlock{bb})
			}
		}
	}
	b.SetInsertPointAtEnd(dispatch)
	if len(sites) == 1 {
		b.CreateBr(sites[0].InstructionParent())
	} else {
		sw := b.CreateSwitch(selector, sites[0].InstructionParent(), len(sites)-1)
		for i := 1; i < len(sites); i++ {
			sw.AddCase(llvm.ConstInt(ctx.Int32Type(), uint64(i), false), sites[i].InstructionParent())
		}
	}

	// Both copies can define a value used after init, e.g. the result of
	// tick() used after park2. Reconnect those uses before pruning either copy.
	mergePrefixValues(b, fn, blocks, fastValues)
	fn.RemoveUnreachableBlocks()
	// done.fast → ret %v.fast    ordinary return
	// done      → ret %merged    collected for final suspend
	ordinary := make(map[llvm.BasicBlock]bool, len(fastBlocks))
	for _, bb := range fastBlocks {
		ordinary[bb] = true
	}
	var needsFrame bool
	for bb := fn.FirstBasicBlock(); !bb.IsNil(); bb = llvm.NextBasicBlock(bb) {
		if bb == init {
			needsFrame = true
		}
		if ret := bb.LastInstruction(); !ordinary[bb] && ret.InstructionOpcode() == llvm.Ret {
			returns = append(returns, ret)
		}
	}
	if !needsFrame {
		// LLVM may fold "if false { park() }" while deleting dead blocks.
		return llvm.BasicBlock{}, llvm.BasicBlock{}, nil
	}
	// The allocation test follows the site selector.
	init.LastInstruction().EraseFromParentAsInstruction()
	return
}

type initEdge struct {
	from    llvm.BasicBlock
	operand int
}

// directInitEdges reuses a predecessor when it identifies one first site.
// If a switch S can reach both A and B first, its two edges need distinct
// predecessor labels in init. For example, if A has already claimed S:
//
//	case A: S → init               site A from S
//	case B: S → B.first → init     site B from B.first
func directInitEdges(site llvm.Value, prefix, claimed map[llvm.BasicBlock]bool) []initEdge {
	bb := site.InstructionParent()
	if bb.FirstInstruction() != site || bb == bb.Parent().EntryBasicBlock() {
		return nil
	}
	dest := bb.AsValue()
	var edges []initEdge
	for use := dest.FirstUse(); !use.IsNil(); use = use.NextUse() {
		term := use.User().IsAInstruction()
		if term.IsNil() { // A blockaddress still needs the original entry.
			return nil
		}
		from := term.InstructionParent()
		if !prefix[from] {
			continue
		}
		if claimed[from] || (term.InstructionOpcode() != llvm.Br && term.InstructionOpcode() != llvm.Switch) {
			return nil
		}
		for i := range term.OperandsCount() {
			if term.OperandUse(i) == use {
				edges = append(edges, initEdge{from: from, operand: i})
				break
			}
		}
	}
	return edges
}

// mergePrefixValues repairs uses of definitions duplicated by the prefix clone.
//
//	L: %v = tick()      R: %v.fast = tick()
//	             \      /
//	              B: park()
//	              |
//	              done: use(%v)
//
// Starting at the use in done:
//
//	preds[done] = {B}       atEnd(%v, done) = atEnd(%v, B)
//	preds[B]    = {L, R}    atEnd(%v, B)    = phi [%v, L], [%v.fast, R]
//
// B gets the PHI even though only done uses the result.
func mergePrefixValues(b llvm.Builder, fn llvm.Value, original []llvm.BasicBlock, copies map[llvm.Value]llvm.Value) {
	preds := make(map[llvm.BasicBlock][]llvm.BasicBlock)
	for _, bb := range fn.BasicBlocks() {
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			succ := term.Successor(i)
			preds[succ] = append(preds[succ], bb)
		}
	}
	live := make(map[llvm.BasicBlock]bool)
	work := []llvm.BasicBlock{fn.EntryBasicBlock()}
	for len(work) > 0 {
		bb := work[len(work)-1]
		work = work[:len(work)-1]
		if !live[bb] {
			live[bb] = true
			term := bb.LastInstruction()
			for i := range term.SuccessorsCount() {
				work = append(work, term.Successor(i))
			}
		}
	}

	// Save the original users because inserting PHIs can change a block's first instruction.
	var users []llvm.Value
	for _, bb := range original {
		if live[bb] {
			for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
				users = append(users, inst)
			}
		}
	}

	type location struct {
		def llvm.Value
		bb  llvm.BasicBlock
	}
	values := make(map[location]llvm.Value)
	joins := make(map[llvm.BasicBlock]bool)
	var atEnd func(llvm.Value, llvm.BasicBlock) llvm.Value
	atEnd = func(def llvm.Value, bb llvm.BasicBlock) llvm.Value {
		if !live[bb] {
			return llvm.Undef(def.Type())
		}
		if bb == def.InstructionParent() {
			return def
		}
		if copy := copies[def]; bb == copy.InstructionParent() {
			return copy
		}
		key := location{def, bb}
		if v, ok := values[key]; ok {
			return v
		}
		inputs := preds[bb]
		switch len(inputs) {
		case 0:
			return llvm.Undef(def.Type())
		case 1:
			v := atEnd(def, inputs[0])
			values[key] = v
			return v
		}
		// Cache H's pending PHI before following a loop backedge:
		//     CFG:    entry → H → body → H
		//     lookup: atEnd(v, H) → atEnd(v, body) → cached PHI for H
		b.SetInsertPointBeforeInstrAndDbgRecords(bb.FirstInstruction())
		phi := b.CreatePHI(def.Type(), "coro.merge")
		values[key] = phi
		joins[bb] = true
		for _, pred := range inputs {
			phi.AddIncoming([]llvm.Value{atEnd(def, pred)}, []llvm.BasicBlock{pred})
		}
		return phi
	}
	for _, inst := range users {
		for i := range inst.OperandsCount() {
			if def := inst.Operand(i); !copies[def].IsNil() {
				bb := inst.InstructionParent()
				if inst.InstructionOpcode() == llvm.PHI {
					// join: phi [%v, L], [0, R]  →  look up %v at the end of L
					bb = inst.IncomingBlock(i)
				}
				inst.SetOperand(i, atEnd(def, bb))
			}
		}
	}
	// Both incoming edges can carry the same definition, e.g. an entry alloca.
	for _, bb := range fn.BasicBlocks() {
		if joins[bb] {
			bb.SimplifyInstructionsInBlock()
		}
	}
}
