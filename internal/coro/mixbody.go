package coro

import "github.com/xgo-dev/llvm"

type mixedParkEdge struct {
	term llvm.Value
	arg  int
	site llvm.BasicBlock
	live []llvm.Value
}

// A(park)/H -> P -> B: H -> P.first -> init -> B, A -> P -> B.
func genMixedPaths(fn llvm.Value, blocks map[llvm.BasicBlock]*mixedBlock) (llvm.Value, map[llvm.Value][]llvm.Value, []mixedParkEdge) {
	ctx := fn.Type().Context()
	b := ctx.NewBuilder()
	defer b.Dispose()
	order := fn.BasicBlocks()
	var sites []llvm.BasicBlock
	prefixes := make(map[llvm.BasicBlock]llvm.BasicBlock)
	for _, bb := range order {
		info := blocks[bb]
		if info == nil || info.firstOp.IsNil() || info.in&mixedFirst == 0 {
			continue
		}
		sites = append(sites, bb)
		start := bb.FirstInstruction()
		for start.InstructionOpcode() == llvm.PHI {
			start = llvm.NextInstruction(start)
		}
		if start != info.firstOp || bb == fn.EntryBasicBlock() {
			prefix := splitBeforePark(b, info.firstOp)
			b.SetInsertPointAtEnd(prefix)
			b.CreateBr(bb)
			prefixes[bb] = prefix
			blocks[prefix] = &mixedBlock{out: info.in}
		}
	}

	// H: %x = tick() -> B: park -> use(%x). After splitting, H -> B
	// carries %x. Solve all sites on this CFG before cloning or redirecting.
	live := analyzeLiveness(sites...)
	type edgeKey struct{ from, to llvm.BasicBlock }
	inputs := make(map[edgeKey][]llvm.Value)
	for _, site := range sites {
		preds := blocks[site].preds
		if prefix := prefixes[site]; !prefix.IsNil() {
			preds = []llvm.BasicBlock{prefix}
		}
		for _, pred := range preds {
			key := edgeKey{pred, site}
			if _, seen := inputs[key]; !seen && blocks[pred].out&mixedFirst != 0 {
				inputs[key] = live.onEdge(pred, site)
			}
		}
	}
	first := make(map[llvm.BasicBlock]llvm.BasicBlock)
	original := make(map[llvm.BasicBlock]llvm.BasicBlock)
	for _, bb := range order {
		info := blocks[bb]
		if info == nil {
			continue
		}
		prefix := bb
		if split := prefixes[bb]; !split.IsNil() {
			prefix = split
		}
		if !info.copyPrefix {
			continue
		}
		clone := prefix.CloneBasicBlock(".first")
		clone.MoveBefore(prefix)
		first[prefix], original[clone] = clone, prefix
		blocks[prefix].out = mixedResumed
		blocks[clone] = &mixedBlock{out: mixedFirst}

		// A(park)/H -> P: H enters P.first; A keeps its edge to P.
		// If a predecessor already has a first copy, wire that copy.
		for _, pred := range info.preds {
			if copy := first[pred]; !copy.IsNil() {
				pred = copy
			}
			if blocks[pred].out != mixedFirst {
				continue
			}
			term := pred.LastInstruction()
			for i := range term.OperandsCount() {
				if term.Operand(i) == prefix.AsValue() {
					term.SetOperand(i, clone.AsValue())
				}
			}
		}
		// P -> Q, including P -> P: connect to an existing copy now.
		// A later Q.first wires the same edge when visiting Q's predecessors.
		term := clone.LastInstruction()
		for i := range term.OperandsCount() {
			dest := term.Operand(i)
			if !dest.IsBasicBlock() {
				continue
			}
			if copy := first[dest.AsBasicBlock()]; !copy.IsNil() {
				term.SetOperand(i, copy.AsValue())
			}
		}
	}

	replaced := make(map[llvm.Value]llvm.Value)
	preds := make(map[llvm.BasicBlock][]llvm.BasicBlock)
	for _, bb := range fn.BasicBlocks() {
		term := bb.LastInstruction()
		for i := range term.SuccessorsCount() {
			next := term.Successor(i)
			preds[next] = append(preds[next], bb)
		}
	}
	if len(first) != 0 {
		for _, bb := range fn.BasicBlocks() {
			for phi := bb.FirstInstruction(); !phi.IsNil() && phi.InstructionOpcode() == llvm.PHI; {
				next := llvm.NextInstruction(phi)
				// P -> K and P.first -> K carry the input formerly supplied by P.
				// Existing PHIs in P/P.first keep only their actual incoming edges.
				sources := make(map[llvm.BasicBlock]llvm.Value)
				for i := range phi.IncomingCount() {
					sources[phi.IncomingBlock(i)] = phi.IncomingValue(i)
				}
				changed := phi.IncomingCount() != len(preds[bb])
				values := make([]llvm.Value, len(preds[bb]))
				for i, pred := range preds[bb] {
					source := pred
					if old := original[pred]; !old.IsNil() {
						source = old
					}
					values[i] = sources[source]
					if _, ok := sources[pred]; !ok {
						changed = true
					}
				}
				if changed {
					b.SetInsertPointBeforeInstrAndDbgRecords(phi)
					name := phi.Name()
					phi.SetName("")
					replacement := b.CreatePHI(phi.Type(), name)
					replacement.InstructionSetDebugLoc(phi.InstructionDebugLoc())
					replacement.AddIncoming(values, preds[bb])
					replaced[phi] = replacement
					phi.ReplaceAllUsesWith(replacement)
					phi.EraseFromParentAsInstruction()
				}
				phi = next
			}
		}
	}
	copies := make(map[llvm.Value][]llvm.Value)
	for bb, clone := range first {
		copyInst := clone.FirstInstruction()
		for inst := bb.FirstInstruction(); !inst.IsNil(); inst = llvm.NextInstruction(inst) {
			if inst.Type().TypeKind() != llvm.VoidTypeKind && !inst.FirstUse().IsNil() {
				copies[inst] = []llvm.Value{copyInst}
			}
			copyInst = llvm.NextInstruction(copyInst)
		}
	}

	for _, values := range inputs {
		for i, v := range values {
			if replacement := replaced[v]; !replacement.IsNil() {
				values[i] = replacement
			}
		}
	}
	var edges []mixedParkEdge
	for _, site := range sites {
		for use := site.AsValue().FirstUse(); !use.IsNil(); use = use.NextUse() {
			term := use.User().IsAInstruction()
			if term.IsNil() || term != term.InstructionParent().LastInstruction() {
				continue
			}
			pred := term.InstructionParent()
			if info := blocks[pred]; info == nil || info.out != mixedFirst {
				continue
			}
			if source := original[pred]; !source.IsNil() {
				pred = source
			}
			for i := range term.OperandsCount() {
				if term.OperandUse(i) == use {
					edges = append(edges, mixedParkEdge{term, i, site, inputs[edgeKey{pred, site}]})
					break
				}
			}
		}
	}
	if len(edges) == 0 {
		return llvm.Value{}, copies, edges
	}

	init := ctx.AddBasicBlock(fn, "coro.entry")
	dispatch := ctx.AddBasicBlock(fn, "coro.dispatch")
	// switch k, A, B, B: the two B edges share a bridge. Distinct site
	// numbers then come from distinct predecessors of init.
	direct := make(map[llvm.BasicBlock]llvm.BasicBlock)
	bridges := make(map[edgeKey]llvm.BasicBlock)
	var arrivals []mixedParkEdge
	var incoming []llvm.BasicBlock
	for _, edge := range edges {
		pred := edge.term.InstructionParent()
		key := edgeKey{pred, edge.site}
		if other := direct[pred]; !other.IsNil() && other != edge.site {
			if bridge := bridges[key]; !bridge.IsNil() {
				edge.term.SetOperand(edge.arg, bridge.AsValue())
				continue
			}
			bridge := ctx.InsertBasicBlock(init, "coro.first")
			bridges[key] = bridge
			b.SetInsertPointAtEnd(bridge)
			b.CreateBr(init)
			edge.term.SetOperand(edge.arg, bridge.AsValue())
			pred = bridge
		} else {
			direct[pred] = edge.site
			edge.term.SetOperand(edge.arg, init.AsValue())
		}
		arrivals = append(arrivals, edge)
		incoming = append(incoming, pred)
	}
	selector := emitMixedInit(b, init, sites, arrivals, incoming, copies)
	emitMixedDispatch(b, dispatch, sites, selector)
	handle := emitCoroBegin(b, init, dispatch)

	// B: phi [x, H], [y, L]. Redirecting H and L replaces those inputs
	// with a single [selected, dispatch], including when x or y is constant.
	for _, site := range sites {
		for phi := site.FirstInstruction(); !phi.IsNil() && phi.InstructionOpcode() == llvm.PHI; {
			next := llvm.NextInstruction(phi)
			old := make(map[llvm.BasicBlock]llvm.Value)
			var kept []llvm.Value
			var preds []llvm.BasicBlock
			for i := range phi.IncomingCount() {
				pred, v := phi.IncomingBlock(i), phi.IncomingValue(i)
				if info := blocks[pred]; info != nil && info.out == mixedFirst {
					old[pred] = v
				} else {
					kept, preds = append(kept, v), append(preds, pred)
				}
			}
			ins := make([]llvm.Value, len(arrivals))
			for i, edge := range arrivals {
				ins[i] = llvm.Undef(phi.Type())
				if edge.site == site {
					ins[i] = old[edge.term.InstructionParent()]
				}
			}
			b.SetInsertPointBeforeInstrAndDbgRecords(init.FirstInstruction())
			carried := b.CreatePHI(phi.Type(), phi.Name()+".input")
			carried.AddIncoming(ins, incoming)
			b.SetInsertPointBeforeInstrAndDbgRecords(phi)
			name := phi.Name()
			phi.SetName("")
			result := b.CreatePHI(phi.Type(), name)
			result.InstructionSetDebugLoc(phi.InstructionDebugLoc())
			result.AddIncoming(append(kept, carried), append(preds, dispatch))
			if defs, ok := copies[phi]; ok {
				delete(copies, phi)
				copies[result] = defs
			}
			phi.ReplaceAllUsesWith(result)
			phi.EraseFromParentAsInstruction()
			phi = next
		}
	}
	return handle, copies, edges
}

// entry -> init <- Q.first: v.in = phi [undef, entry], [v.first, Q.first].
// P.first -> K still needs v.first, so both definitions belong to copies[v].
func emitMixedInit(b llvm.Builder, init llvm.BasicBlock, sites []llvm.BasicBlock, edges []mixedParkEdge, incoming []llvm.BasicBlock, copies map[llvm.Value][]llvm.Value) llvm.Value {
	b.SetInsertPointAtEnd(init)
	var order []llvm.Value
	inputs := make(map[llvm.Value][]llvm.Value)
	for i, edge := range edges {
		for _, v := range edge.live {
			if v.IsAInstruction().IsNil() {
				continue // Function arguments already dominate init.
			}
			if inputs[v] == nil {
				inputs[v] = make([]llvm.Value, len(edges))
				order = append(order, v)
			}
			def := v
			if defs := copies[v]; len(defs) != 0 {
				def = defs[0]
			}
			inputs[v][i] = def
		}
	}
	for _, v := range order {
		ins := inputs[v]
		availableEverywhere := true
		for i, def := range ins {
			if def.IsNil() {
				ins[i] = llvm.Undef(v.Type())
				availableEverywhere = false
			}
		}
		if availableEverywhere && len(copies[v]) == 0 {
			continue
		}
		phi := b.CreatePHI(v.Type(), v.Name()+".in")
		phi.AddIncoming(ins, incoming)
		copies[v] = append(copies[v], phi)
	}
	if len(sites) == 1 {
		return llvm.Value{}
	}
	i32 := init.Parent().Type().Context().Int32Type()
	ids := make(map[llvm.BasicBlock]llvm.Value, len(sites))
	for i, site := range sites {
		ids[site] = llvm.ConstInt(i32, uint64(i), false)
	}
	idsIn := make([]llvm.Value, len(edges))
	for i, edge := range edges {
		idsIn[i] = ids[edge.site]
	}
	selector := b.CreatePHI(i32, "coro.site")
	selector.AddIncoming(idsIn, incoming)
	return selector
}

func emitMixedDispatch(b llvm.Builder, dispatch llvm.BasicBlock, sites []llvm.BasicBlock, selector llvm.Value) {
	b.SetInsertPointAtEnd(dispatch)
	if len(sites) == 1 {
		b.CreateBr(sites[0])
		return
	}
	sw := b.CreateSwitch(selector, sites[0], len(sites)-1)
	for i, site := range sites[1:] {
		sw.AddCase(llvm.ConstInt(selector.Type(), uint64(i+1), false), site)
	}
}
