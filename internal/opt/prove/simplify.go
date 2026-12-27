package prove

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// indVarFact records a proved loop induction-variable bound valid at loop header.
type indVarFact struct {
	iv        ssa.ValueID
	hasMin    bool
	minVal    int64
	initVals  []ssa.ValueID // deferred outside-loop inits resolved from dominating facts
	hasMaxRel bool
	maxRelVal ssa.ValueID // iv < maxRelVal
}

// findLoopIndVars identifies simple countable ascending and descending loop
// induction variables over natural loops computed by fn.Loops().
func findLoopIndVars(fn goir.Func, dt *ssa.DomTree, loops []*ssa.Loop) map[ssa.BlockID][]indVarFact {
	if len(loops) == 0 {
		return nil
	}
	result := make(map[ssa.BlockID][]indVarFact)

	for _, L := range loops {
		hb := fn.Block(L.Header)
		inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
		for _, b := range L.Blocks {
			inLoop[b] = true
		}

		for vi := range hb.NumValues() {
			vid := hb.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpPhi {
				break
			}
			if !isSignedIntKind(v.Type().Kind()) {
				continue
			}

			// Partition Phi inputs into loop-entry (outside L) vs back-edge (inside L).
			var initVals []ssa.ValueID
			var backVals []ssa.ValueID
			for pi := range hb.NumPreds() {
				pred := hb.Pred(pi)
				arg := v.ArgID(pi)
				if inLoop[pred] {
					backVals = append(backVals, arg)
				} else {
					initVals = append(initVals, arg)
				}
			}
			if len(initVals) == 0 || len(backVals) == 0 {
				continue
			}

			// Check if all back-edges update iv by the same constant non-zero step.
			step, stepOK := commonIndStep(fn, vid, backVals)
			if !stepOK || step == 0 {
				continue
			}

			if step > 0 {
				// Ascending IV: compute conservative lower bound across all outside inits.
				minInit := int64(math.MaxInt64)
				allKnown := true
				for _, iv0 := range initVals {
					v0 := fn.Value(iv0)
					switch v0.Op() {
					case goir.OpConstInt:
						if v0.AuxInt() < minInit {
							minInit = v0.AuxInt()
						}
					case goir.OpSliceLen, goir.OpStringLen, goir.OpSliceCap, goir.OpMapLen, goir.OpChanLen, goir.OpChanCap:
						if 0 < minInit {
							minInit = 0
						}
					default:
						allKnown = false
					}
				}
				// Verify every latch is guarded against signed overflow on iv + step.
				if latchesGuardedAscending(fn, dt, L, vid, step) {
					if allKnown {
						result[L.Header] = append(result[L.Header], indVarFact{
							iv:     vid,
							hasMin: true,
							minVal: minInit,
						})
					} else {
						result[L.Header] = append(result[L.Header], indVarFact{
							iv:       vid,
							initVals: initVals,
						})
					}
				}
			} else {
				// Descending IV (step == -1): e.g., `for i := n - 1; i >= 0; i--`.
				// Require a proven lower bound `limit > minSigned` so `limit - 1`
				// cannot wrap to MaxSigned (which would break `iv < limit`).
				if step != -1 || len(initVals) != 1 {
					continue
				}
				v0 := fn.Value(initVals[0])
				if v0.Op() == goir.OpSub && v0.NumArgs() == 2 {
					if c1 := v0.Arg(1); c1.Op() == goir.OpConstInt && c1.AuxInt() == 1 {
						limit := v0.ArgID(0)
						minS := minSignedForType(v.Type())
						if isProvablyAboveMinSigned(fn, dt, L.Header, limit, minS) &&
							latchesGuardedDescending(fn, dt, L, vid) {
							result[L.Header] = append(result[L.Header], indVarFact{
								iv:        vid,
								hasMaxRel: true,
								maxRelVal: limit,
							})
						}
					}
				}
			}
		}
	}
	return result
}

// isProvablyAboveMinSigned reports whether limit is provably > minSigned at blk
// so `limit - 1` cannot underflow/wrap to MaxSigned.
func isProvablyAboveMinSigned(fn goir.Func, dt *ssa.DomTree, blk ssa.BlockID, limit ssa.ValueID, minSigned int64) bool {
	lv := fn.Value(limit)
	if !lv.Valid() {
		return false
	}
	switch lv.Op() {
	case goir.OpSliceLen, goir.OpStringLen, goir.OpSliceCap, goir.OpMapLen, goir.OpChanLen, goir.OpChanCap:
		return 0 > minSigned
	case goir.OpConstInt:
		return lv.AuxInt() > minSigned
	case goir.OpAnd:
		if lv.NumArgs() == 2 {
			if (lv.Arg(0).Op() == goir.OpConstInt && lv.Arg(0).AuxInt() >= 0) ||
				(lv.Arg(1).Op() == goir.OpConstInt && lv.Arg(1).AuxInt() >= 0) {
				return 0 > minSigned
			}
		}
	}
	// Check dominating conditional guards along blk's dominator chain.
	cur := blk
	for cur != ssa.NoBlock {
		parent := dt.IDom(cur)
		if parent == ssa.NoBlock || parent == cur {
			break
		}
		pb := fn.Block(parent)
		if pb.Kind() == goir.BlockIf && pb.Succ(0) != pb.Succ(1) && hasSingleReachablePred(fn, dt, cur, parent) {
			if pb.Succ(0) == cur && condProvesAboveMin(fn, pb.Control(0), true, limit, minSigned) {
				return true
			}
			if pb.Succ(1) == cur && condProvesAboveMin(fn, pb.Control(0), false, limit, minSigned) {
				return true
			}
		}
		cur = parent
	}
	return false
}

func condProvesAboveMin(fn goir.Func, cond ssa.ValueID, truth bool, limit ssa.ValueID, minSigned int64) bool {
	v := fn.Value(cond)
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case goir.OpNot:
		if v.NumArgs() == 1 {
			return condProvesAboveMin(fn, v.ArgID(0), !truth, limit, minSigned)
		}
	case goir.OpAnd:
		if truth && v.NumArgs() == 2 {
			return condProvesAboveMin(fn, v.ArgID(0), true, limit, minSigned) ||
				condProvesAboveMin(fn, v.ArgID(1), true, limit, minSigned)
		}
	case goir.OpCmpGE, goir.OpCmpGT, goir.OpCmpLE, goir.OpCmpLT, goir.OpCmpNE, goir.OpCmpEQ:
		if v.NumArgs() != 2 {
			return false
		}
		op := v.Op()
		if !truth {
			op = invertCmp(op)
		}
		a, b := v.ArgID(0), v.ArgID(1)
		va, vb := fn.Value(a), fn.Value(b)
		switch op {
		case goir.OpCmpGE:
			return a == limit && vb.Op() == goir.OpConstInt && vb.AuxInt() > minSigned
		case goir.OpCmpGT:
			return a == limit && vb.Op() == goir.OpConstInt && vb.AuxInt() >= minSigned
		case goir.OpCmpLE:
			return b == limit && va.Op() == goir.OpConstInt && va.AuxInt() > minSigned
		case goir.OpCmpLT:
			return b == limit && va.Op() == goir.OpConstInt && va.AuxInt() >= minSigned
		case goir.OpCmpNE:
			return (a == limit && vb.Op() == goir.OpConstInt && vb.AuxInt() == minSigned) ||
				(b == limit && va.Op() == goir.OpConstInt && va.AuxInt() == minSigned)
		case goir.OpCmpEQ:
			return (a == limit && vb.Op() == goir.OpConstInt && vb.AuxInt() > minSigned) ||
				(b == limit && va.Op() == goir.OpConstInt && va.AuxInt() > minSigned)
		}
	}
	return false
}

func commonIndStep(fn goir.Func, iv ssa.ValueID, backVals []ssa.ValueID) (int64, bool) {
	var step int64
	for i, bv := range backVals {
		v := fn.Value(bv)
		var cur int64
		switch v.Op() {
		case goir.OpAdd:
			if v.NumArgs() != 2 {
				return 0, false
			}
			if v.ArgID(0) == iv && v.Arg(1).Op() == goir.OpConstInt {
				cur = v.Arg(1).AuxInt()
			} else if v.ArgID(1) == iv && v.Arg(0).Op() == goir.OpConstInt {
				cur = v.Arg(0).AuxInt()
			} else {
				return 0, false
			}
		case goir.OpSub:
			if v.NumArgs() != 2 || v.ArgID(0) != iv || v.Arg(1).Op() != goir.OpConstInt {
				return 0, false
			}
			c := v.Arg(1).AuxInt()
			if c == math.MinInt64 {
				return 0, false
			}
			cur = -c
		default:
			return 0, false
		}
		if i == 0 {
			step = cur
		} else if step != cur {
			return 0, false
		}
	}
	return step, true
}

// latchesGuardedAscending verifies that every latch of L is dominated by a
// branch proving iv < limit (with step == 1, or constant limit <= MaxSigned-(step-1))
// so iv + step can never wrap signed negative.
func latchesGuardedAscending(fn goir.Func, dt *ssa.DomTree, L *ssa.Loop, iv ssa.ValueID, step int64) bool {
	maxSigned := maxSignedForType(fn.Value(iv).Type())
	for _, latch := range L.Latches {
		guarded := false
		// Walk dominator chain from latch up to L.Header looking for a single-pred
		// conditional branch entering the latch's dominated region.
		cur := latch
		for cur != ssa.NoBlock {
			parent := dt.IDom(cur)
			if parent == ssa.NoBlock || parent == cur {
				break
			}
			pb := fn.Block(parent)
			if pb.Kind() == goir.BlockIf && pb.Succ(0) != pb.Succ(1) && hasSingleReachablePred(fn, dt, cur, parent) {
				var branchTruth bool
				matched := false
				if pb.Succ(0) == cur {
					branchTruth = true
					matched = true
				} else if pb.Succ(1) == cur {
					branchTruth = false
					matched = true
				}
				if matched && condGuardsAscendingStep(fn, dt, L.Header, pb.Control(0), branchTruth, iv, step, maxSigned) {
					guarded = true
					break
				}
			}
			if parent == L.Header {
				break
			}
			cur = parent
		}
		if !guarded {
			return false
		}
	}
	return true
}

func condGuardsAscendingStep(fn goir.Func, dt *ssa.DomTree, hdr ssa.BlockID, cond ssa.ValueID, truth bool, iv ssa.ValueID, step, maxSigned int64) bool {
	v := fn.Value(cond)
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case goir.OpNot:
		if v.NumArgs() == 1 {
			return condGuardsAscendingStep(fn, dt, hdr, v.ArgID(0), !truth, iv, step, maxSigned)
		}
	case goir.OpAnd:
		if truth && v.NumArgs() == 2 {
			return condGuardsAscendingStep(fn, dt, hdr, v.ArgID(0), true, iv, step, maxSigned) ||
				condGuardsAscendingStep(fn, dt, hdr, v.ArgID(1), true, iv, step, maxSigned)
		}
	case goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		if v.NumArgs() != 2 {
			return false
		}
		op := v.Op()
		if !truth {
			op = invertCmp(op)
		}
		a, b := v.ArgID(0), v.ArgID(1)
		// Normalize so iv is on the left: iv < limit or iv <= limit.
		var limit ssa.ValueID
		var strict bool
		switch op {
		case goir.OpCmpLT:
			if a != iv {
				return false
			}
			limit, strict = b, true
		case goir.OpCmpGT:
			if b != iv {
				return false
			}
			limit, strict = a, true
		case goir.OpCmpLE:
			if a != iv {
				return false
			}
			limit, strict = b, false
		case goir.OpCmpGE:
			if b != iv {
				return false
			}
			limit, strict = a, false
		default:
			return false
		}
		if strict && step == 1 {
			// iv < limit <= maxSigned ==> iv + 1 <= maxSigned (cannot overflow!).
			return true
		}
		lv := fn.Value(limit)
		if lv.Op() == goir.OpConstInt {
			c := lv.AuxInt()
			if strict {
				return c <= maxSigned-(step-1)
			}
			return c <= maxSigned-step
		}
		if !strict && step == 1 && isProvablyBelowMaxSigned(fn, dt, hdr, limit) {
			// iv <= limit < maxSigned ==> iv + 1 <= maxSigned (cannot overflow!).
			return true
		}
	}
	return false
}

// isProvablyBelowMaxSigned reports whether limit is provably < maxSigned at
// blk (e.g. because a dominating OpSliceMake succeeded with length limit + 1,
// which proves limit + 1 >= 0 and hence limit < maxSigned in two's complement).
func isProvablyBelowMaxSigned(fn goir.Func, dt *ssa.DomTree, blk ssa.BlockID, limit ssa.ValueID) bool {
	lv := fn.Value(limit)
	if !lv.Valid() || !isSignedIntKind(lv.Type().Kind()) {
		return false
	}
	kind := lv.Type().Kind()
	cur := blk
	for cur != ssa.NoBlock {
		parent := dt.IDom(cur)
		if parent == ssa.NoBlock || parent == cur {
			break
		}
		pb := fn.Block(parent)
		for vi := range pb.NumValues() {
			v := pb.Value(vi)
			if v.Op() != goir.OpSliceMake || v.NumArgs() != 2 {
				continue
			}
			lenV := v.Arg(0)
			if lenV.Op() == goir.OpAdd && lenV.NumArgs() == 2 && lenV.Type().Kind() == kind {
				if (lenV.ArgID(0) == limit && lenV.Arg(1).Op() == goir.OpConstInt && lenV.Arg(1).AuxInt() == 1) ||
					(lenV.ArgID(1) == limit && lenV.Arg(0).Op() == goir.OpConstInt && lenV.Arg(0).AuxInt() == 1) {
					return true
				}
			}
		}
		cur = parent
	}
	return false
}

// latchesGuardedDescending verifies every latch is guarded by iv >= 0 (or iv > -1)
// so iv - 1 never underflows below -1.
func latchesGuardedDescending(fn goir.Func, dt *ssa.DomTree, L *ssa.Loop, iv ssa.ValueID) bool {
	for _, latch := range L.Latches {
		guarded := false
		cur := latch
		for cur != ssa.NoBlock {
			parent := dt.IDom(cur)
			if parent == ssa.NoBlock || parent == cur {
				break
			}
			pb := fn.Block(parent)
			if pb.Kind() == goir.BlockIf && pb.Succ(0) != pb.Succ(1) && hasSingleReachablePred(fn, dt, cur, parent) {
				var branchTruth bool
				matched := false
				if pb.Succ(0) == cur {
					branchTruth = true
					matched = true
				} else if pb.Succ(1) == cur {
					branchTruth = false
					matched = true
				}
				if matched && condGuardsNonNeg(fn, pb.Control(0), branchTruth, iv) {
					guarded = true
					break
				}
			}
			if parent == L.Header {
				break
			}
			cur = parent
		}
		if !guarded {
			return false
		}
	}
	return true
}

func condGuardsNonNeg(fn goir.Func, cond ssa.ValueID, truth bool, iv ssa.ValueID) bool {
	v := fn.Value(cond)
	if !v.Valid() {
		return false
	}
	if v.Op() == goir.OpNot && v.NumArgs() == 1 {
		return condGuardsNonNeg(fn, v.ArgID(0), !truth, iv)
	}
	if v.NumArgs() != 2 {
		return false
	}
	op := v.Op()
	if !truth {
		op = invertCmp(op)
	}
	a, b := v.ArgID(0), v.ArgID(1)
	va, vb := fn.Value(a), fn.Value(b)
	switch op {
	case goir.OpCmpGE:
		return a == iv && vb.Op() == goir.OpConstInt && vb.AuxInt() >= 0
	case goir.OpCmpGT:
		return a == iv && vb.Op() == goir.OpConstInt && vb.AuxInt() >= -1
	case goir.OpCmpLE:
		return b == iv && va.Op() == goir.OpConstInt && va.AuxInt() >= 0
	case goir.OpCmpLT:
		return b == iv && va.Op() == goir.OpConstInt && va.AuxInt() >= -1
	}
	return false
}

func hasSingleReachablePred(fn goir.Func, dt *ssa.DomTree, blk, expectedPred ssa.BlockID) bool {
	entry := fn.EntryBlock()
	b := fn.Block(blk)
	count := 0
	for pi := range b.NumPreds() {
		p := b.Pred(pi)
		if !dt.Dominates(entry, p) {
			continue
		}
		if p != expectedPred {
			return false
		}
		count++
	}
	return count == 1
}

func isTupleWithTrailingMem(t goir.Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
}

func rebuildFuncWithoutChecks(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	eliminate map[ssa.ValueID]bool,
	replaceTupleData map[ssa.ValueID]ssa.ValueID,
	addFlags map[ssa.ValueID]goir.ValueFlags,
) {
	rpo := dt.RPO()
	nOldBlocks := fn.NumBlocks()

	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	oldToNew := make([]ssa.BlockID, nOldBlocks)
	for _, oldBid := range rpo {
		oldToNew[oldBid] = fb.AddBlock()
	}

	valMap := make(map[ssa.ValueID]ssa.ValueID, fn.NumValues())
	tupleMap := make(map[ssa.ValueID][]ssa.ValueID)

	type wiredEdge struct{ oldPredIdx int }
	wiredPreds := make([][]wiredEdge, nOldBlocks)
	emittedPhis := make([][]ssa.ValueID, nOldBlocks)
	oldPhis := make([][]ssa.ValueID, nOldBlocks)

	findOldPredIdx := func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int {
		tb := fn.Block(oldTgt)
		for pi := range tb.NumPreds() {
			pe := tb.PredEdge(pi)
			if pe.Block() == oldSrc && pe.Index() == oldSuccSlot {
				return pi
			}
		}
		return -1
	}

	for _, oldBid := range rpo {
		ob := fn.Block(oldBid)
		nb := oldToNew[oldBid]

		// 1. Emit OpPhi nodes for oldBid using already-wired forward edges.
		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := fn.Value(oldID)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[v.ArgID(wp.oldPredIdx)]
			}
			newPhi := fb.AddPhi(nb, v.TypeID(), phiArgs...)
			fb.Value(newPhi).SetFlags(v.Flags() | addFlags[oldID])
			valMap[oldID] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], oldID)
		}

		// 2. Emit non-Phi instructions, omitting eliminated checks and rewiring tokens.
		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := fn.Value(oldID)
			if v.Op() == goir.OpPhi {
				continue
			}

			if v.Op() == goir.OpSelectN {
				if elems, ok := tupleMap[v.ArgID(0)]; ok {
					valMap[oldID] = elems[int(v.AuxInt())]
					continue
				}
			}

			if eliminate[oldID] {
				if v.IsMemory() {
					valMap[oldID] = valMap[v.MemoryArg()]
				} else if isTupleWithTrailingMem(v.Type()) {
					// Tuple-returning check/load (e.g. (val, mem)): forward replacement or arg0 and incoming mem.
					elems := make([]ssa.ValueID, v.Type().NumTupleElems())
					if repl, ok := replaceTupleData[oldID]; ok {
						elems[0] = valMap[repl]
					} else {
						for ri := range len(elems) - 1 {
							if ri < v.NumArgs() {
								elems[ri] = valMap[v.ArgID(ri)]
							}
						}
					}
					elems[len(elems)-1] = valMap[v.MemoryArg()]
					tupleMap[oldID] = elems
				} else if repl, ok := replaceTupleData[oldID]; ok {
					valMap[oldID] = valMap[repl]
				} else if v.NumArgs() > 0 {
					valMap[oldID] = valMap[v.ArgID(0)]
				}
				continue
			}

			flags := v.Flags() | addFlags[oldID]
			switch v.Op() {
			case goir.OpInitMem:
				valMap[oldID] = fb.InitMem()
			case goir.OpParam:
				valMap[oldID] = fb.Param(int(v.AuxInt()))
			case goir.OpConstInt:
				id := fb.AddConstInt(nb, v.TypeID(), v.AuxInt())
				fb.Value(id).SetFlags(flags)
				valMap[oldID] = id
			case goir.OpConstNil:
				id := fb.AddConstNil(nb, v.TypeID())
				fb.Value(id).SetFlags(flags)
				valMap[oldID] = id
			case goir.OpConstString:
				id := fb.AddConstString(nb, v.TypeID(), v.SymName())
				fb.Value(id).SetFlags(flags)
				valMap[oldID] = id
			case goir.OpUndef:
				id := fb.AddUndef(nb, v.TypeID())
				fb.Value(id).SetFlags(flags)
				valMap[oldID] = id
			default:
				args := make([]ssa.ValueID, v.NumArgs())
				for ai := range v.NumArgs() {
					args[ai] = valMap[v.ArgID(ai)]
				}
				memArg := ssa.NoValue
				if !v.IsPure() {
					memArg = valMap[v.MemoryArg()]
				}
				auxSym := goir.SymID(0)
				if v.Op().UsesAuxSym() {
					auxSym = v.AuxSym()
				}
				auxType := goir.TypeID(0)
				if v.Op().UsesAuxType() {
					auxType = v.AuxType()
				}
				nv := fb.Block(nb).AddOp(v.Op(), v.TypeID(), memArg, v.AuxInt(), auxSym, auxType, args...)
				nv.SetFlags(flags)
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				valMap[oldID] = nv.ID()
			}
		}

		// 3. Wire block terminator.
		nSuccs := ob.NumSuccs()
		targets := make([]ssa.BlockID, nSuccs)
		for si := range nSuccs {
			targets[si] = oldToNew[ob.Succ(si)]
		}
		controls := make([]ssa.ValueID, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[ob.Control(ci)]
		}
		var cases []int64
		if ob.NumSwitchCases() > 0 {
			cases = make([]int64, ob.NumSwitchCases())
			for ci := range ob.NumSwitchCases() {
				cases[ci] = ob.SwitchCase(ci)
			}
		}
		spec := goir.BlockSpec{
			Kind:     ob.Kind(),
			Controls: controls,
			Targets:  targets,
			Cases:    cases,
		}
		for si := range nSuccs {
			tgtOld := ob.Succ(si)
			oldPredIdx := findOldPredIdx(oldBid, si, tgtOld)
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx})
			if len(emittedPhis[tgtOld]) > 0 {
				incomings := make([]goir.PhiIncoming, len(emittedPhis[tgtOld]))
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := fn.Value(oldPhis[tgtOld][pi])
					incomings[pi] = goir.PhiIncoming{
						Phi:   newPhi,
						Value: valMap[oldPhi.ArgID(oldPredIdx)],
					}
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		fb.SetBlock(nb, spec)
		fb.SetBlockLoc(nb, ob.TermLoc(), ob.TermInlSite())
	}

	fn.RemapResultSlots(fb, func(id ssa.ValueID) ssa.ValueID { return valMap[id] })
	fn.RemapVars(fb, func(id ssa.ValueID) ssa.ValueID { return valMap[id] })
	pkg.ReplaceFunc(fb)
}
