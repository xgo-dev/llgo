package prove

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// bsearchBoundFact records a mutually-bounded binary-search PHI pair (iPhi, jPhi)
// at a loop header where every latch is guarded by iPhi < jPhi and updates
// preserve 0 <= minInit <= iPhi and jPhi <= jInit whenever all outside-loop
// initializers of iPhi are proven non-negative.
type bsearchBoundFact struct {
	iPhi   ssa.ValueID
	jPhi   ssa.ValueID
	iInits []ssa.ValueID
	jInit  ssa.ValueID
}

// findBSearchLoopBounds detects binary-search style loop PHI pairs (i, j) where
// every loop latch is strictly guarded by `i < j`, `i` is updated only from
// `{i, i+1, mid, mid+1}`, and `j` is updated only from `{j, j-1, mid}` with
// `mid = int(uint(i+j) >> 1)` (or `int((uint(i)+uint(j)) >> 1)`).
func findBSearchLoopBounds(fn goir.Func, dt *ssa.DomTree, loops []*ssa.Loop) map[ssa.BlockID][]bsearchBoundFact {
	if len(loops) == 0 {
		return nil
	}
	var result map[ssa.BlockID][]bsearchBoundFact

	for _, L := range loops {
		if len(L.Latches) == 0 {
			continue
		}
		hb := fn.Block(L.Header)
		inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
		for _, b := range L.Blocks {
			inLoop[b] = true
		}

		// Collect signed integer header Phis with partitioned entry/back-edge inputs.
		type hdrPhi struct {
			id    ssa.ValueID
			kind  goir.TypeKind
			size  int64
			inits []ssa.ValueID
			backs []ssa.ValueID
		}
		var phis []hdrPhi
		for vi := range hb.NumValues() {
			vid := hb.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpPhi {
				break
			}
			if v.IsMemory() || !isSignedIntKind(v.Type().Kind()) {
				continue
			}
			var inits, backs []ssa.ValueID
			for pi := range hb.NumPreds() {
				pred := hb.Pred(pi)
				arg := v.ArgID(pi)
				if inLoop[pred] {
					backs = append(backs, arg)
				} else {
					inits = append(inits, arg)
				}
			}
			if len(inits) == 0 || len(backs) == 0 {
				continue
			}
			phis = append(phis, hdrPhi{
				id:    vid,
				kind:  v.Type().Kind(),
				size:  v.Type().Size(),
				inits: inits,
				backs: backs,
			})
		}
		if len(phis) < 2 {
			continue
		}

		for aIdx := range phis {
			pi := &phis[aIdx]
			for bIdx := range phis {
				if aIdx == bIdx {
					continue
				}
				pj := &phis[bIdx]
				if pi.kind != pj.kind || pi.size != pj.size {
					continue
				}
				// Require a single unique outside-loop initializer for jPhi so
				// jPhi <= jInit holds directly across all loop entries.
				jInit := pj.inits[0]
				sameJ := true
				for _, x := range pj.inits[1:] {
					if x != jInit {
						sameJ = false
						break
					}
				}
				if !sameJ {
					continue
				}
				// Every latch must be dominated by strict `iPhi < jPhi`.
				if !latchesGuardedPairLT(fn, dt, L, pi.id, pj.id) {
					continue
				}
				iLeaves, okI := collectLoopBackLeaves(fn, L.Header, inLoop, pi.backs)
				jLeaves, okJ := collectLoopBackLeaves(fn, L.Header, inLoop, pj.backs)
				if !okI || !okJ || len(iLeaves) == 0 || len(jLeaves) == 0 {
					continue
				}
				usedMid := false
				validI := true
				for _, lv := range iLeaves {
					if lv == pi.id || isAddConstOne(fn.Value(lv), pi.id) {
						continue
					}
					if isSignedMidpointOf(fn, lv, pi.id, pj.id) {
						usedMid = true
						continue
					}
					if base, ok := extractAddOne(fn.Value(lv)); ok && isSignedMidpointOf(fn, base, pi.id, pj.id) {
						usedMid = true
						continue
					}
					validI = false
					break
				}
				if !validI {
					continue
				}
				validJ := true
				for _, lv := range jLeaves {
					if lv == pj.id {
						continue
					}
					if base, ok := extractSubOne(fn.Value(lv)); ok && base == pj.id {
						continue
					}
					if isSignedMidpointOf(fn, lv, pi.id, pj.id) {
						usedMid = true
						continue
					}
					validJ = false
					break
				}
				if !validJ || !usedMid {
					continue
				}
				if result == nil {
					result = make(map[ssa.BlockID][]bsearchBoundFact)
				}
				result[L.Header] = append(result[L.Header], bsearchBoundFact{
					iPhi:   pi.id,
					jPhi:   pj.id,
					iInits: pi.inits,
					jInit:  jInit,
				})
			}
		}
	}
	return result
}

func (ft *factsTable) applyBSearchLoopFact(fn goir.Func, dt *ssa.DomTree, bid ssa.BlockID, bf bsearchBoundFact) {
	minInit := int64(math.MaxInt64)
	for _, iv0 := range bf.iInits {
		v0 := fn.Value(iv0)
		if !v0.Valid() {
			return
		}
		if v0.Op() != goir.OpConstInt && (v0.BlockID() == bid || !dt.Dominates(v0.BlockID(), bid)) {
			return
		}
		if r, ok := ft.getRange(iv0); ok && r.min >= 0 {
			if r.min < minInit {
				minInit = r.min
			}
			continue
		}
		if ft.isNonNeg(iv0) {
			if 0 < minInit {
				minInit = 0
			}
			continue
		}
		return
	}
	if minInit < 0 || minInit == math.MaxInt64 {
		return
	}
	j0 := fn.Value(bf.jInit)
	if !j0.Valid() {
		return
	}
	if j0.Op() != goir.OpConstInt && (j0.BlockID() == bid || !dt.Dominates(j0.BlockID(), bid)) {
		return
	}
	ft.tightenRange(bf.iPhi, minInit, math.MaxInt64)
	ft.addRel(bf.jPhi, bf.jInit, false, false)
}

// collectLoopBackLeaves expands non-header OpPhis inside L into their leaf
// incoming values (bounded to prevent exponential blowup).
func collectLoopBackLeaves(fn goir.Func, hdr ssa.BlockID, inLoop map[ssa.BlockID]bool, roots []ssa.ValueID) ([]ssa.ValueID, bool) {
	var leaves []ssa.ValueID
	seenPhi := make(map[ssa.ValueID]bool, 4)
	queue := make([]ssa.ValueID, 0, len(roots)+4)
	queue = append(queue, roots...)
	for head := 0; head < len(queue); head++ {
		if len(leaves) > 16 || len(seenPhi) > 8 {
			return nil, false
		}
		id := queue[head]
		v := fn.Value(id)
		if !v.Valid() {
			return nil, false
		}
		if v.Op() == goir.OpPhi && v.BlockID() != hdr && inLoop[v.BlockID()] {
			if seenPhi[id] {
				return nil, false
			}
			seenPhi[id] = true
			for ai := range v.NumArgs() {
				queue = append(queue, v.ArgID(ai))
			}
			continue
		}
		leaves = append(leaves, id)
	}
	return leaves, true
}

// latchesGuardedPairLT reports whether every latch of L is dominated by a
// conditional branch edge proving `lo < hi` strictly.
func latchesGuardedPairLT(fn goir.Func, dt *ssa.DomTree, L *ssa.Loop, lo, hi ssa.ValueID) bool {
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
				var truth bool
				matched := false
				if pb.Succ(0) == cur {
					truth, matched = true, true
				} else if pb.Succ(1) == cur {
					truth, matched = false, true
				}
				if matched && condProvesPairLT(fn, pb.Control(0), truth, lo, hi) {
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

func condProvesPairLT(fn goir.Func, cond ssa.ValueID, truth bool, lo, hi ssa.ValueID) bool {
	v := fn.Value(cond)
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case goir.OpNot:
		if v.NumArgs() == 1 {
			return condProvesPairLT(fn, v.ArgID(0), !truth, lo, hi)
		}
	case goir.OpAnd:
		if truth && v.NumArgs() == 2 {
			return condProvesPairLT(fn, v.ArgID(0), true, lo, hi) ||
				condProvesPairLT(fn, v.ArgID(1), true, lo, hi)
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
		return (op == goir.OpCmpLT && a == lo && b == hi) ||
			(op == goir.OpCmpGT && a == hi && b == lo)
	}
	return false
}

func isAddConstOne(v goir.Value, base ssa.ValueID) bool {
	b, ok := extractAddOne(v)
	return ok && b == base
}

func extractAddOne(v goir.Value) (ssa.ValueID, bool) {
	if !v.Valid() || v.Op() != goir.OpAdd || v.NumArgs() != 2 {
		return ssa.NoValue, false
	}
	if v.Arg(1).Op() == goir.OpConstInt && v.Arg(1).AuxInt() == 1 && v.Arg(0).Type().Kind() == v.Type().Kind() {
		return v.ArgID(0), true
	}
	if v.Arg(0).Op() == goir.OpConstInt && v.Arg(0).AuxInt() == 1 && v.Arg(1).Type().Kind() == v.Type().Kind() {
		return v.ArgID(1), true
	}
	return ssa.NoValue, false
}

// matchUnsignedMidpointSum matches an unsigned value equal to `uintW(a + b)` or
// `uintW(a) + uintW(b)` where a and b are signed integers of the same width,
// guaranteeing zero unsigned wraparound whenever `a >= 0 && b >= 0`.
//
// Width soundness:
//   - Form 1 `uintW(a + b)`: requires `u.Size() == a.Size() == b.Size()` so a
//     wrapped signed sum in width W is reinterpreted bit-for-bit as unsigned W
//     rather than sign-extended to a wider unsigned type or truncated to a
//     narrower unsigned type.
//   - Form 2 `uintW(a) + uintW(b)`: requires `u.Size() >= a.Size()` and
//     `u.Size() >= b.Size()` (converting non-negative signed values before
//     adding is exact in any width >= max(a.Size(), b.Size())).
func matchUnsignedMidpointSum(v goir.Value) (ssa.ValueID, ssa.ValueID, bool) {
	if !v.Valid() || !isUnsignedKind(v.Type().Kind()) {
		return ssa.NoValue, ssa.NoValue, false
	}
	uSize := v.Type().Size()
	// Form 1: OpConvert(unsigned, OpAdd(a, b))
	if v.Op() == goir.OpConvert && v.NumArgs() == 1 {
		sum := v.Arg(0)
		if sum.Valid() && sum.Op() == goir.OpAdd && sum.NumArgs() == 2 &&
			isSignedIntKind(sum.Type().Kind()) && sum.Type().Size() == uSize {
			a, b := sum.Arg(0), sum.Arg(1)
			if a.Valid() && b.Valid() &&
				isSignedIntKind(a.Type().Kind()) && isSignedIntKind(b.Type().Kind()) &&
				a.Type().Size() == uSize && b.Type().Size() == uSize {
				return a.ID(), b.ID(), true
			}
		}
		return ssa.NoValue, ssa.NoValue, false
	}
	// Form 2: OpAdd(OpConvert(unsigned, a), OpConvert(unsigned, b))
	if v.Op() == goir.OpAdd && v.NumArgs() == 2 {
		la, lb := v.Arg(0), v.Arg(1)
		if la.Valid() && lb.Valid() &&
			la.Op() == goir.OpConvert && la.NumArgs() == 1 &&
			lb.Op() == goir.OpConvert && lb.NumArgs() == 1 {
			a, b := la.Arg(0), lb.Arg(0)
			if a.Valid() && b.Valid() &&
				isSignedIntKind(a.Type().Kind()) && isSignedIntKind(b.Type().Kind()) &&
				a.Type().Size() == b.Type().Size() && uSize >= a.Type().Size() {
				return a.ID(), b.ID(), true
			}
		}
	}
	return ssa.NoValue, ssa.NoValue, false
}

// isSignedMidpointOf reports whether vid is `signedT(OpShr(uintSum(i, j), 1))`
// with exact matching signed type width so `i <= vid < j` holds whenever
// `0 <= i < j`.
func isSignedMidpointOf(fn goir.Func, vid, iID, jID ssa.ValueID) bool {
	v := fn.Value(vid)
	if !v.Valid() || v.Op() != goir.OpConvert || v.NumArgs() != 1 || !isSignedIntKind(v.Type().Kind()) {
		return false
	}
	shr := v.Arg(0)
	if !shr.Valid() || shr.Op() != goir.OpShr || shr.NumArgs() != 2 || !isUnsignedKind(shr.Type().Kind()) {
		return false
	}
	if shr.Arg(1).Op() != goir.OpConstInt || shr.Arg(1).AuxInt() != 1 {
		return false
	}
	a, b, ok := matchUnsignedMidpointSum(shr.Arg(0))
	if !ok {
		return false
	}
	if !((a == iID && b == jID) || (a == jID && b == iID)) {
		return false
	}
	return v.Type().Size() >= fn.Value(a).Type().Size()
}

// applyShrFacts derives range and midpoint inequality facts for OpShr.
func (ft *factsTable) applyShrFacts(v goir.Value) {
	if v.NumArgs() != 2 {
		return
	}
	shiftV := v.Arg(1)
	if shiftV.Op() != goir.OpConstInt {
		return
	}
	shift := shiftV.AuxInt()
	if shift < 0 {
		return
	}
	vid := v.ID()
	t := v.Type()
	bits := t.Size() * 8

	if isUnsignedKind(t.Kind()) {
		if shift >= bits {
			ft.tightenUintRange(vid, 0, 0)
			ft.tightenRange(vid, 0, 0)
			return
		}
		if ur, ok := ft.getUintRange(v.ArgID(0)); ok && ur.min <= ur.max {
			lo := ur.min >> uint(shift)
			hi := ur.max >> uint(shift)
			ft.tightenUintRange(vid, lo, hi)
			if hi <= math.MaxInt64 {
				ft.tightenRange(vid, int64(lo), int64(hi))
			}
		} else if shift > 0 {
			if tr, ok := typeUintRange(t); ok {
				hi := tr.max >> uint(shift)
				ft.tightenUintRange(vid, 0, hi)
				if hi <= math.MaxInt64 {
					ft.tightenRange(vid, 0, int64(hi))
				}
			}
		}
		// Midpoint shift rule: `uint(a + b) >> 1` or `(uint(a) + uint(b)) >> 1`.
		// When `0 <= a` and `0 <= b`, `0 <= a + b <= 2*MaxSigned < 2^W`, so
		// `mid = (a + b) >> 1` has zero unsigned wraparound, fits in `[0, MaxSigned]`,
		// and satisfies `min(a, b) <= mid <= max(a, b)` (strict `< max` when `a != b`).
		if shift == 1 {
			if a, b, ok := matchUnsignedMidpointSum(v.Arg(0)); ok && ft.isNonNeg(a) && ft.isNonNeg(b) {
				maxS := maxSignedForType(ft.fn.Value(a).Type())
				ft.tightenRange(vid, 0, maxS)
				ft.tightenUintRange(vid, 0, uint64(maxS))
				switch {
				case ft.isLess(a, b, true, false):
					ft.addRel(a, vid, false, false)
					ft.addRel(vid, b, true, false)
					ft.addRel(a, vid, false, true)
					ft.addRel(vid, b, true, true)
				case ft.isLess(b, a, true, false):
					ft.addRel(b, vid, false, false)
					ft.addRel(vid, a, true, false)
					ft.addRel(b, vid, false, true)
					ft.addRel(vid, a, true, true)
				case ft.isLess(a, b, false, false):
					ft.addRel(a, vid, false, false)
					ft.addRel(vid, b, false, false)
					ft.addRel(a, vid, false, true)
					ft.addRel(vid, b, false, true)
				case ft.isLess(b, a, false, false):
					ft.addRel(b, vid, false, false)
					ft.addRel(vid, a, false, false)
					ft.addRel(b, vid, false, true)
					ft.addRel(vid, a, false, true)
				}
			}
		}
		return
	}

	// Signed arithmetic shift right on a provably non-negative operand.
	// Note: signed `(i + j) >> 1` does NOT trigger here when `i + j` may overflow
	// signed MaxSigned because OpAdd does not prove `i + j >= 0`.
	if isSignedIntKind(t.Kind()) && shift > 0 && shift < bits && ft.isNonNeg(v.ArgID(0)) {
		if ra, ok := ft.getRange(v.ArgID(0)); ok && ra.min >= 0 {
			ft.tightenRange(vid, ra.min>>uint(shift), ra.max>>uint(shift))
			ft.addRel(vid, v.ArgID(0), false, false)
		}
	}
}

// hasUniqueEntryPredFrom reports whether expectedPred is the sole reachable
// non-back-edge predecessor of blk (every other reachable predecessor p is
// dominated by blk, so every path from entry to blk must traverse expectedPred -> blk).
func hasUniqueEntryPredFrom(fn goir.Func, dt *ssa.DomTree, blk, expectedPred ssa.BlockID) bool {
	entry := fn.EntryBlock()
	b := fn.Block(blk)
	count := 0
	for pi := range b.NumPreds() {
		p := b.Pred(pi)
		if !dt.Dominates(entry, p) {
			continue
		}
		if p == expectedPred {
			count++
			continue
		}
		if !dt.Dominates(blk, p) {
			return false
		}
	}
	return count == 1
}

// computeNonNilRetFuncs identifies defined, non-weak intra-package functions
// whose first return value is a pointer provably non-nil along every BlockRet
// path (e.g., //go:noinline heap-allocating constructors returning OpHeapAlloc).
func computeNonNilRetFuncs(pkg *goir.Package, externWeakGlobals map[string]bool) map[string]bool {
	var res map[string]bool
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() || fn.IsWeak() {
			continue
		}
		sig := fn.Sig()
		if !sig.Valid() || sig.NumResults() == 0 {
			continue
		}
		rk := sig.Result(0).Kind()
		if rk != goir.TypePointer && rk != goir.TypeUnsafePtr {
			continue
		}
		sawRet := false
		allNonNil := true
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			if b.Kind() != goir.BlockRet {
				continue
			}
			sawRet = true
			if b.NumControls() < 1 || !isGuaranteedNonNilRetVal(pkg, fn, b.Control(0), externWeakGlobals, 0) {
				allNonNil = false
				break
			}
		}
		if sawRet && allNonNil {
			if res == nil {
				res = make(map[string]bool)
			}
			res[fn.Sym()] = true
		}
	}
	return res
}

func isGuaranteedNonNilRetVal(pkg *goir.Package, fn goir.Func, vid ssa.ValueID, externWeakGlobals map[string]bool, depth int) bool {
	if vid == ssa.NoValue || depth > 8 {
		return false
	}
	v := fn.Value(vid)
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMapMake, goir.OpChanMake, goir.OpMakeClosure:
		return true
	case goir.OpGlobalAddr:
		return !v.HasFlag(goir.FlagExternWeak) && !externWeakGlobals[v.SymName()]
	case goir.OpFuncAddr:
		if v.HasFlag(goir.FlagExternWeak) {
			return false
		}
		if callee := pkg.Func(v.SymName()); callee.Valid() && callee.IsDecl() && callee.IsWeak() {
			return false
		}
		return true
	case goir.OpFieldAddr, goir.OpIndexAddr:
		return v.NumArgs() > 0 && isGuaranteedNonNilRetVal(pkg, fn, v.ArgID(0), externWeakGlobals, depth+1)
	case goir.OpConvert:
		if v.NumArgs() != 1 {
			return false
		}
		sk := v.Arg(0).Type().Kind()
		if sk != goir.TypePointer && sk != goir.TypeUnsafePtr {
			return false
		}
		return isGuaranteedNonNilRetVal(pkg, fn, v.ArgID(0), externWeakGlobals, depth+1)
	case goir.OpSelectN:
		if v.NumArgs() != 1 || v.IsMemory() || v.AuxInt() != 0 {
			return false
		}
		switch v.Arg(0).Op() {
		case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMapMake, goir.OpChanMake, goir.OpMakeClosure:
			return true
		}
		return false
	case goir.OpPhi:
		if v.NumArgs() == 0 {
			return false
		}
		for i := range v.NumArgs() {
			if !isGuaranteedNonNilRetVal(pkg, fn, v.ArgID(i), externWeakGlobals, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}
