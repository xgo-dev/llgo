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
	return goir.IsTupleWithTrailingMem(t)
}

func rebuildFuncWithoutChecks(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	eliminate map[ssa.ValueID]bool,
	replaceTupleData map[ssa.ValueID]ssa.ValueID,
	addFlags map[ssa.ValueID]goir.ValueFlags,
) {
	rw := goir.NewCFGRewriter(pkg, fn, dt.RPO())
	fb := rw.Builder()
	phiOpts := goir.PhiEmitOpts{
		ExtraFlags: func(oldID ssa.ValueID) goir.ValueFlags { return addFlags[oldID] },
	}

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		nb := rw.Block(oldBid)
		_, _, _ = rw.EmitPhisWith(oldBid, phiOpts)

		for vi := range ob.NumValues() {
			oldID := ob.ValueID(vi)
			v := fn.Value(oldID)
			if v.Op() == goir.OpPhi {
				continue
			}

			if elem, ok := rw.ResolveSelectN(v); ok {
				rw.MapValue(oldID, elem)
				continue
			}

			if eliminate[oldID] {
				if v.IsMemory() {
					rw.MapValue(oldID, rw.Lookup(v.MemoryArg()))
				} else if goir.IsTupleWithTrailingMem(v.Type()) {
					// Tuple-returning check/load (e.g. (val, mem)): forward replacement or arg0 and incoming mem.
					elems := make([]ssa.ValueID, v.Type().NumTupleElems())
					if repl, ok := replaceTupleData[oldID]; ok {
						elems[0] = rw.Lookup(repl)
					} else {
						for ri := range len(elems) - 1 {
							if ri < v.NumArgs() {
								elems[ri] = rw.Lookup(v.ArgID(ri))
							}
						}
					}
					elems[len(elems)-1] = rw.Lookup(v.MemoryArg())
					rw.MapTuple(oldID, elems)
				} else if repl, ok := replaceTupleData[oldID]; ok {
					rw.MapValue(oldID, rw.Lookup(repl))
				} else if v.NumArgs() > 0 {
					rw.MapValue(oldID, rw.Lookup(v.ArgID(0)))
				}
				continue
			}

			newID := rw.CloneValue(nb, v)
			if fl := addFlags[oldID]; fl != 0 && v.Op() != goir.OpInitMem && v.Op() != goir.OpParam {
				fb.Value(newID).AddFlags(fl)
			}
		}

		rw.WireTerminator(oldBid, nb)
	}

	rw.Finish(pkg, nil, "")
}

func typeIntRange(t goir.Type) (intRange, bool) {
	if !t.Valid() {
		return intRange{}, false
	}
	switch t.Kind() {
	case goir.TypeInt8:
		return intRange{math.MinInt8, math.MaxInt8}, true
	case goir.TypeInt16:
		return intRange{math.MinInt16, math.MaxInt16}, true
	case goir.TypeInt32:
		return intRange{math.MinInt32, math.MaxInt32}, true
	case goir.TypeInt64:
		return intRange{math.MinInt64, math.MaxInt64}, true
	case goir.TypeInt:
		if t.Size() == 4 {
			return intRange{math.MinInt32, math.MaxInt32}, true
		}
		return intRange{math.MinInt64, math.MaxInt64}, true
	case goir.TypeUint8:
		return intRange{0, math.MaxUint8}, true
	case goir.TypeUint16:
		return intRange{0, math.MaxUint16}, true
	case goir.TypeUint32:
		return intRange{0, math.MaxUint32}, true
	case goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		if t.Size() == 4 {
			return intRange{0, math.MaxUint32}, true
		}
		// 64-bit unsigned types exceed signed MaxInt64; do not fabricate a
		// signed upper bound. Unsigned bounds live in typeUintRange / ubounds.
		return intRange{}, false
	}
	return intRange{}, false
}

func typeUintRange(t goir.Type) (uintRange, bool) {
	if !t.Valid() {
		return uintRange{}, false
	}
	switch t.Kind() {
	case goir.TypeUint8:
		return uintRange{0, math.MaxUint8}, true
	case goir.TypeUint16:
		return uintRange{0, math.MaxUint16}, true
	case goir.TypeUint32:
		return uintRange{0, math.MaxUint32}, true
	case goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		if t.Size() == 4 {
			return uintRange{0, math.MaxUint32}, true
		}
		return uintRange{0, math.MaxUint64}, true
	}
	return uintRange{}, false
}

func unsignedConstVal(t goir.Type, raw int64) uint64 {
	switch t.Kind() {
	case goir.TypeUint8:
		return uint64(uint8(raw))
	case goir.TypeUint16:
		return uint64(uint16(raw))
	case goir.TypeUint32:
		return uint64(uint32(raw))
	case goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		if t.Size() == 4 {
			return uint64(uint32(raw))
		}
		return uint64(raw)
	default:
		return uint64(raw)
	}
}

func isUnsignedKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUint, goir.TypeUintptr:
		return true
	}
	return false
}

func isSignedIntKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64, goir.TypeInt:
		return true
	}
	return false
}

func maxSignedForType(t goir.Type) int64 {
	if r, ok := typeIntRange(t); ok {
		return r.max
	}
	return math.MaxInt64
}

func minSignedForType(t goir.Type) int64 {
	if r, ok := typeIntRange(t); ok {
		return r.min
	}
	return math.MinInt64
}

func scanInterestingProveOps(fn goir.Func, rpo []ssa.BlockID) (interesting, hasCheckOrIndex bool) {
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch fn.Value(b.ValueID(vi)).Op() {
			case goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
				goir.OpIndexAddr, goir.OpStringIndex:
				return true, true
			case goir.OpLoad, goir.OpStore, goir.OpIfaceCall, goir.OpCallIndirect, goir.OpSliceCopy:
				interesting = true
			}
		}
	}
	return interesting, false
}

// hasSignedRelConflict reports whether tightening v to [newMin, newMax]
// contradicts any recorded signed relational edge incident on v (such as
// len(s) <= cap(s) on a dead branch `if len(s) >= 10 { if cap(s) <= 5 {} }`).
func (ft *factsTable) hasSignedRelConflict(v ssa.ValueID, newMin, newMax int64) bool {
	for _, idx := range ft.outRels[v] {
		e := ft.rels[idx]
		if e.unsigned {
			continue
		}
		if rb, ok := ft.getRange(e.b); ok && rb.min <= rb.max {
			if (e.strict && newMin >= rb.max) || (!e.strict && newMin > rb.max) {
				return true
			}
		}
	}
	for _, idx := range ft.inRels[v] {
		e := ft.rels[idx]
		if e.unsigned {
			continue
		}
		if ra, ok := ft.getRange(e.a); ok && ra.min <= ra.max {
			if (e.strict && ra.min >= newMax) || (!e.strict && ra.min > newMax) {
				return true
			}
		}
	}
	return false
}

// hasUintRelConflict reports whether tightening v to unsigned [newMin, newMax]
// contradicts any recorded unsigned relational edge incident on v.
func (ft *factsTable) hasUintRelConflict(v ssa.ValueID, newMin, newMax uint64) bool {
	for _, idx := range ft.outRels[v] {
		e := ft.rels[idx]
		if !e.unsigned {
			continue
		}
		if ub, ok := ft.getUintRange(e.b); ok && ub.min <= ub.max {
			if (e.strict && newMin >= ub.max) || (!e.strict && newMin > ub.max) {
				return true
			}
		}
	}
	for _, idx := range ft.inRels[v] {
		e := ft.rels[idx]
		if !e.unsigned {
			continue
		}
		if ua, ok := ft.getUintRange(e.a); ok && ua.min <= ua.max {
			if (e.strict && ua.min >= newMax) || (!e.strict && ua.min > newMax) {
				return true
			}
		}
	}
	return false
}
