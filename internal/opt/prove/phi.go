package prove

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// resolveCanon maps a pure slice/string length or capacity extraction to its
// canonical dominating ValueID in ft when available, enabling equivalence
// across sibling branches and repeated OpSliceLen/OpSliceCap/OpStringLen ops.
func (ft *factsTable) resolveCanon(id ssa.ValueID) ssa.ValueID {
	v := ft.fn.Value(id)
	if !v.Valid() || v.NumArgs() < 1 {
		return id
	}
	switch v.Op() {
	case goir.OpSliceLen, goir.OpStringLen:
		if canon, ok := ft.sliceLenOf[v.ArgID(0)]; ok {
			return canon
		}
	case goir.OpSliceCap:
		if canon, ok := ft.sliceCapOf[v.ArgID(0)]; ok {
			return canon
		}
	}
	return id
}

// applyNonLoopPhi derives sound interval bounds and 2-way min/max relational
// facts for a non-loop-header integer OpPhi.
func (ft *factsTable) applyNonLoopPhi(fn goir.Func, dt *ssa.DomTree, bid ssa.BlockID, p goir.Value) {
	if p.IsMemory() {
		return
	}
	pk := p.Type().Kind()
	signed := isSignedIntKind(pk)
	unsigned := isUnsignedKind(pk)
	if !signed && !unsigned {
		return
	}

	b := fn.Block(bid)
	entry := fn.EntryBlock()
	var reach []int
	for pi := range b.NumPreds() {
		if dt.Dominates(entry, b.Pred(pi)) {
			reach = append(reach, pi)
		}
	}
	if len(reach) == 0 {
		return
	}

	// 1. Sound interval union across all reachable incoming arguments.
	if signed {
		minLo := int64(math.MaxInt64)
		maxHi := int64(math.MinInt64)
		allKnown := true
		for _, pi := range reach {
			arg := p.Arg(pi)
			canon := ft.resolveCanon(arg.ID())
			r, ok := ft.getRange(canon)
			if !ok {
				allKnown = false
				break
			}
			switch arg.Op() {
			case goir.OpSliceLen, goir.OpSliceCap, goir.OpStringLen,
				goir.OpMapLen, goir.OpChanLen, goir.OpChanCap:
				if r.min < 0 {
					r.min = 0
				}
			}
			if r.min < minLo {
				minLo = r.min
			}
			if r.max > maxHi {
				maxHi = r.max
			}
		}
		if allKnown && minLo <= maxHi {
			ft.tightenRange(p.ID(), minLo, maxHi)
		}
	} else {
		minLo := uint64(math.MaxUint64)
		maxHi := uint64(0)
		allKnown := true
		for _, pi := range reach {
			canon := ft.resolveCanon(p.ArgID(pi))
			r, ok := ft.getUintRange(canon)
			if !ok || r.min > r.max {
				allKnown = false
				break
			}
			if r.min < minLo {
				minLo = r.min
			}
			if r.max > maxHi {
				maxHi = r.max
			}
		}
		if allKnown && minLo <= maxHi {
			ft.tightenUintRange(p.ID(), minLo, maxHi)
		}
	}

	// 2. 2-way min(a, b) / max(a, b) relational propagation across a dominating
	//    BlockIf separator (e.g. `n := len(src); if len(dst) < n { n = len(dst) }`
	//    or Go builtin `min(a, b)` / `max(a, b)`).
	if len(reach) != 2 {
		return
	}
	dom := dt.IDom(bid)
	if dom == ssa.NoBlock || dom == bid {
		return
	}
	domBlk := fn.Block(dom)
	if domBlk.Kind() != goir.BlockIf || domBlk.Succ(0) == domBlk.Succ(1) {
		return
	}
	truth0, ok0 := predBranchFromDom(fn, dt, dom, bid, reach[0])
	truth1, ok1 := predBranchFromDom(fn, dt, dom, bid, reach[1])
	if !ok0 || !ok1 || truth0 == truth1 {
		return
	}

	a0 := ft.resolveCanon(p.ArgID(reach[0]))
	a1 := ft.resolveCanon(p.ArgID(reach[1]))
	if a0 == ssa.NoValue || a1 == ssa.NoValue || a0 == a1 {
		return
	}
	if fn.ValueBlock(a0) == bid || fn.ValueBlock(a1) == bid ||
		!dt.Dominates(fn.ValueBlock(a0), bid) || !dt.Dominates(fn.ValueBlock(a1), bid) {
		return
	}
	va0, va1 := fn.Value(a0), fn.Value(a1)
	if !va0.Valid() || !va1.Valid() ||
		va0.Type().Size() != p.Type().Size() || va1.Type().Size() != p.Type().Size() {
		return
	}
	if signed && (!isSignedIntKind(va0.Type().Kind()) || !isSignedIntKind(va1.Type().Kind())) {
		return
	}
	if unsigned && (!isUnsignedKind(va0.Type().Kind()) || !isUnsignedKind(va1.Type().Kind())) {
		return
	}

	op, x, y, ok := ft.extractBranchCmp(domBlk.Control(0), truth0)
	if !ok {
		return
	}
	// Normalize comparison on path 0 so a0 is on the left: a0 <op> a1.
	if x == a0 && y == a1 {
		// already normalized
	} else if x == a1 && y == a0 {
		op = swapCmpOp(op)
	} else {
		return
	}
	switch op {
	case goir.OpCmpLT, goir.OpCmpLE:
		// Path 0: a0 <= a1 and p == a0; Path 1: a1 <= a0 and p == a1 => p == min(a0, a1).
		ft.addRel(p.ID(), a0, false, unsigned)
		ft.addRel(p.ID(), a1, false, unsigned)
	case goir.OpCmpGT, goir.OpCmpGE:
		// Path 0: a1 <= a0 and p == a0; Path 1: a0 <= a1 and p == a1 => p == max(a0, a1).
		ft.addRel(a0, p.ID(), false, unsigned)
		ft.addRel(a1, p.ID(), false, unsigned)
	}
}

func (ft *factsTable) extractBranchCmp(cond ssa.ValueID, truth bool) (goir.Op, ssa.ValueID, ssa.ValueID, bool) {
	for depth := 0; depth < 4 && cond != ssa.NoValue; depth++ {
		v := ft.fn.Value(cond)
		if !v.Valid() {
			return 0, ssa.NoValue, ssa.NoValue, false
		}
		if v.Op() == goir.OpNot && v.NumArgs() == 1 {
			cond = v.ArgID(0)
			truth = !truth
			continue
		}
		switch v.Op() {
		case goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
			if v.NumArgs() != 2 {
				return 0, ssa.NoValue, ssa.NoValue, false
			}
			op := v.Op()
			if !truth {
				op = invertCmp(op)
			}
			return op, ft.resolveCanon(v.ArgID(0)), ft.resolveCanon(v.ArgID(1)), true
		default:
			return 0, ssa.NoValue, ssa.NoValue, false
		}
	}
	return 0, ssa.NoValue, ssa.NoValue, false
}

func swapCmpOp(op goir.Op) goir.Op {
	switch op {
	case goir.OpCmpLT:
		return goir.OpCmpGT
	case goir.OpCmpLE:
		return goir.OpCmpGE
	case goir.OpCmpGT:
		return goir.OpCmpLT
	case goir.OpCmpGE:
		return goir.OpCmpLE
	default:
		return op
	}
}

// predBranchFromDom reports whether incoming predecessor edge pi into bid is
// guaranteed to originate from dom.Succ(0) (truth=true) or dom.Succ(1)
// (truth=false), walking up single-predecessor chains bounded to depth 8.
func predBranchFromDom(fn goir.Func, dt *ssa.DomTree, dom, bid ssa.BlockID, pi int) (truth bool, ok bool) {
	pe := fn.Block(bid).PredEdge(pi)
	p := pe.Block()
	domBlk := fn.Block(dom)
	if p == dom {
		if pe.Index() == 0 {
			return true, true
		}
		if pe.Index() == 1 {
			return false, true
		}
		return false, false
	}
	cur := p
	for step := 0; step < 8 && cur != dom; step++ {
		parent := dt.IDom(cur)
		if parent == ssa.NoBlock || parent == cur {
			return false, false
		}
		if !hasSingleReachablePred(fn, dt, cur, parent) {
			return false, false
		}
		if parent == dom {
			if domBlk.Succ(0) == cur && domBlk.Succ(1) != cur {
				return true, true
			}
			if domBlk.Succ(1) == cur && domBlk.Succ(0) != cur {
				return false, true
			}
			return false, false
		}
		cur = parent
	}
	return false, false
}

// applySubsliceLen records exact length facts for OpSliceLen(OpSliceSub(...))
// using exact modular-ring identities over word-sized Go integer indices:
//   - s[0:high]          => len == high
//   - s[low:low+c]       => len == c   (const c >= 0)
//   - s[b*n:(b+1)*n]     => len == n   (row-strided slice)
func (ft *factsTable) applySubsliceLen(fn goir.Func, lenVal goir.Value, sliceID ssa.ValueID) {
	sv := fn.Value(sliceID)
	if !sv.Valid() || sv.Op() != goir.OpSliceSub || sv.NumArgs() < 3 {
		return
	}
	lenT := lenVal.Type()
	if !lenT.Valid() || !isSignedIntKind(lenT.Kind()) {
		return
	}
	wordSz := lenT.Size()
	low, high := sv.Arg(1), sv.Arg(2)
	if !low.Valid() || !high.Valid() ||
		low.Type().Size() != wordSz || high.Type().Size() != wordSz ||
		!isSignedIntKind(low.Type().Kind()) || !isSignedIntKind(high.Type().Kind()) {
		return
	}

	// Case 1: s[0:high] => len == high (when high is non-negative).
	if low.Op() == goir.OpConstInt && low.AuxInt() == 0 && ft.isNonNeg(high.ID()) {
		ft.addRel(lenVal.ID(), high.ID(), false, false)
		ft.addRel(high.ID(), lenVal.ID(), false, false)
		return
	}

	// Case 2: s[low:low+c] => len == c (for constant 0 <= c <= maxSigned and 0 <= low <= high).
	if ft.isNonNeg(low.ID()) && ft.isLess(low.ID(), high.ID(), false, false) {
		if c, ok := extractOffsetConst(high, low.ID()); ok && c >= 0 && c <= maxSignedForType(lenT) {
			ft.tightenRange(lenVal.ID(), c, c)
			return
		}

		// Case 3: s[b*n:(b+1)*n] => len == n (since 0 <= low <= high <= MaxSigned,
		// high - low lies in [0, MaxSigned] and equals n mod 2^w, so n == high - low).
		if nID, ok := extractRowStrideLen(low, high, wordSz); ok {
			ft.addRel(lenVal.ID(), nID, false, false)
			ft.addRel(nID, lenVal.ID(), false, false)
		}
	}
}

func extractOffsetConst(v goir.Value, base ssa.ValueID) (int64, bool) {
	if v.Op() == goir.OpAdd && v.NumArgs() == 2 {
		if v.ArgID(0) == base && v.Arg(1).Op() == goir.OpConstInt {
			return v.Arg(1).AuxInt(), true
		}
		if v.ArgID(1) == base && v.Arg(0).Op() == goir.OpConstInt {
			return v.Arg(0).AuxInt(), true
		}
	}
	return 0, false
}

func extractRowStrideLen(low, high goir.Value, wordSz int64) (ssa.ValueID, bool) {
	if low.Op() != goir.OpMul || low.NumArgs() != 2 || high.Op() != goir.OpMul || high.NumArgs() != 2 {
		return ssa.NoValue, false
	}
	for li := range 2 {
		bID := low.ArgID(li)
		nID := low.ArgID(1 - li)
		nv := low.Arg(1 - li)
		if !nv.Valid() || !isSignedIntKind(nv.Type().Kind()) || nv.Type().Size() != wordSz {
			continue
		}
		for hi := range 2 {
			if high.ArgID(1-hi) != nID {
				continue
			}
			if c, ok := extractOffsetConst(high.Arg(hi), bID); ok && c == 1 {
				return nID, true
			}
		}
	}
	return ssa.NoValue, false
}

// extractSubOne matches `n - 1` (OpSub(n, 1) or OpAdd(n, -1) / OpAdd(-1, n))
// returning n when n has the same integer type as v.
func extractSubOne(v goir.Value) (ssa.ValueID, bool) {
	if !v.Valid() || v.NumArgs() != 2 {
		return ssa.NoValue, false
	}
	switch v.Op() {
	case goir.OpSub:
		if v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == 1 &&
			v.Arg(0).Type().Kind() == v.Type().Kind() {
			return v.ArgID(0), true
		}
	case goir.OpAdd:
		if v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == -1 &&
			v.Arg(0).Type().Kind() == v.Type().Kind() {
			return v.ArgID(0), true
		}
		if v.Arg(0).Op() == goir.OpConstInt && v.Arg(0).AuxInt() == -1 &&
			v.Arg(1).Type().Kind() == v.Type().Kind() {
			return v.ArgID(1), true
		}
	}
	return ssa.NoValue, false
}

// recordNonNegAddOne derives `x >= -1 && x < x+1` when `v = OpAdd(x, 1)` is
// proven non-negative (e.g. as the length argument of a non-panicking
// OpSliceMake(limit+1, ...)). In two's-complement arithmetic, `x + 1 >= 0`
// implies `x != MaxSigned` and `x >= -1`, so `x < x + 1` holds unconditionally.
func (ft *factsTable) recordNonNegAddOne(v ssa.ValueID) {
	val := ft.fn.Value(v)
	if !val.Valid() || val.Op() != goir.OpAdd || val.NumArgs() != 2 || !isSignedIntKind(val.Type().Kind()) {
		return
	}
	var xID ssa.ValueID
	if val.Arg(1).Op() == goir.OpConstInt && val.Arg(1).AuxInt() == 1 && val.Arg(0).Type().Kind() == val.Type().Kind() {
		xID = val.ArgID(0)
	} else if val.Arg(0).Op() == goir.OpConstInt && val.Arg(0).AuxInt() == 1 && val.Arg(1).Type().Kind() == val.Type().Kind() {
		xID = val.ArgID(1)
	} else {
		return
	}
	maxS := maxSignedForType(val.Type())
	ft.tightenRange(xID, -1, maxS-1)
	ft.addRel(xID, v, true, false)
}
