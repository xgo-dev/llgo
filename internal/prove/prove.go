// Package prove implements Stage 4.4 bounds-check and nil-check elimination
// over a mutable working GoIR package using dominator-tree scoped interval
// bounds, an endpoint-indexed relational inequality graph, and natural-loop
// induction-variable analysis (mirroring cmd/compile/internal/ssa/prove.go
// and loopbce.go).
package prove

import (
	"fmt"
	"io"
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// Options configures -d=prove diagnostics and per-worker scratch cache reuse.
type Options struct {
	Cache      *ssa.Cache
	Debug      int       // -d=prove diagnostic verbosity (0=off)
	DiagWriter io.Writer // Optional destination for -d=prove diagnostics
}

// Run proves in-bounds and non-nil facts using dominator trees, scoped
// branch/relational facts, and natural loop induction variables inside the
// mutable working package pkg (cloning only modified functions via
// fn.CloneInto(pkg) + pkg.ReplaceFunc). Ownership of Derive/Freeze belongs to opt.Run.
func Run(pkg *goir.Package, opts Options) error {
	if pkg == nil {
		return fmt.Errorf("prove: nil package")
	}
	if pkg.IsFrozen() {
		return fmt.Errorf("prove: expected mutable working package from opt.Run")
	}

	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.IsDefined() {
			continue
		}
		if err := proveFunc(pkg, fn, opts); err != nil {
			return err
		}
	}
	return nil
}

type intRange struct {
	min int64
	max int64
}

type relEdge struct {
	a        ssa.ValueID
	b        ssa.ValueID
	strict   bool // true: a < b; false: a <= b
	unsigned bool // true: unsigned comparison
}

type boundUndo struct {
	v    ssa.ValueID
	had  bool
	prev intRange
}

type mapValUndo struct {
	key  ssa.ValueID
	had  bool
	prev ssa.ValueID
}

type scopeMark struct {
	nonNilLen int
	boundLen  int
	relLen    int
	lenMapLen int
	capMapLen int
}

type factsTable struct {
	fn         goir.Func
	nonNil     map[ssa.ValueID]bool
	bounds     map[ssa.ValueID]intRange
	rels       []relEdge
	outRels    map[ssa.ValueID][]int // ValueID -> indices in rels with e.a == v
	inRels     map[ssa.ValueID][]int // ValueID -> indices in rels with e.b == v
	undoNonNil []ssa.ValueID
	undoBounds []boundUndo
	undoLenMap []mapValUndo
	undoCapMap []mapValUndo
	sliceLenOf map[ssa.ValueID]ssa.ValueID // slice/string value -> OpSliceLen/OpStringLen value
	sliceCapOf map[ssa.ValueID]ssa.ValueID // slice value -> OpSliceCap value
}

func newFactsTable(fn goir.Func) *factsTable {
	return &factsTable{
		fn:         fn,
		nonNil:     make(map[ssa.ValueID]bool),
		bounds:     make(map[ssa.ValueID]intRange),
		outRels:    make(map[ssa.ValueID][]int),
		inRels:     make(map[ssa.ValueID][]int),
		sliceLenOf: make(map[ssa.ValueID]ssa.ValueID),
		sliceCapOf: make(map[ssa.ValueID]ssa.ValueID),
	}
}

func (ft *factsTable) push() scopeMark {
	return scopeMark{
		nonNilLen: len(ft.undoNonNil),
		boundLen:  len(ft.undoBounds),
		relLen:    len(ft.rels),
		lenMapLen: len(ft.undoLenMap),
		capMapLen: len(ft.undoCapMap),
	}
}

func (ft *factsTable) pop(m scopeMark) {
	for i := len(ft.undoNonNil) - 1; i >= m.nonNilLen; i-- {
		delete(ft.nonNil, ft.undoNonNil[i])
	}
	ft.undoNonNil = ft.undoNonNil[:m.nonNilLen]

	for i := len(ft.undoBounds) - 1; i >= m.boundLen; i-- {
		u := ft.undoBounds[i]
		if u.had {
			ft.bounds[u.v] = u.prev
		} else {
			delete(ft.bounds, u.v)
		}
	}
	ft.undoBounds = ft.undoBounds[:m.boundLen]

	for i := len(ft.undoLenMap) - 1; i >= m.lenMapLen; i-- {
		u := ft.undoLenMap[i]
		if u.had {
			ft.sliceLenOf[u.key] = u.prev
		} else {
			delete(ft.sliceLenOf, u.key)
		}
	}
	ft.undoLenMap = ft.undoLenMap[:m.lenMapLen]

	for i := len(ft.undoCapMap) - 1; i >= m.capMapLen; i-- {
		u := ft.undoCapMap[i]
		if u.had {
			ft.sliceCapOf[u.key] = u.prev
		} else {
			delete(ft.sliceCapOf, u.key)
		}
	}
	ft.undoCapMap = ft.undoCapMap[:m.capMapLen]
	for i := len(ft.rels) - 1; i >= m.relLen; i-- {
		e := ft.rels[i]
		out := ft.outRels[e.a]
		ft.outRels[e.a] = out[:len(out)-1]
		in := ft.inRels[e.b]
		ft.inRels[e.b] = in[:len(in)-1]
	}
	ft.rels = ft.rels[:m.relLen]
}

func (ft *factsTable) setSliceLen(s, lenVal ssa.ValueID) {
	prev, had := ft.sliceLenOf[s]
	ft.undoLenMap = append(ft.undoLenMap, mapValUndo{key: s, had: had, prev: prev})
	ft.sliceLenOf[s] = lenVal
}

func (ft *factsTable) setSliceCap(s, capVal ssa.ValueID) {
	prev, had := ft.sliceCapOf[s]
	ft.undoCapMap = append(ft.undoCapMap, mapValUndo{key: s, had: had, prev: prev})
	ft.sliceCapOf[s] = capVal
}

func (ft *factsTable) markNonNil(v ssa.ValueID) {
	if v == ssa.NoValue || ft.nonNil[v] {
		return
	}
	ft.nonNil[v] = true
	ft.undoNonNil = append(ft.undoNonNil, v)
}

func (ft *factsTable) isNonNil(v ssa.ValueID) bool {
	return v != ssa.NoValue && ft.nonNil[v]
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
		// Signed int64 representation clamps max to MaxInt64 for signed queries;
		// unsigned comparisons handle full uint64 range separately.
		return intRange{0, math.MaxInt64}, true
	}
	return intRange{}, false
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

func (ft *factsTable) getRange(v ssa.ValueID) (intRange, bool) {
	if r, ok := ft.bounds[v]; ok {
		return r, true
	}
	val := ft.fn.Value(v)
	if !val.Valid() {
		return intRange{}, false
	}
	if val.Op() == goir.OpConstInt {
		c := val.AuxInt()
		return intRange{c, c}, true
	}
	return typeIntRange(val.Type())
}

func (ft *factsTable) tightenRange(v ssa.ValueID, newMin, newMax int64) {
	if v == ssa.NoValue {
		return
	}
	cur, ok := ft.getRange(v)
	if !ok {
		cur = intRange{math.MinInt64, math.MaxInt64}
	}
	if newMin < cur.min {
		newMin = cur.min
	}
	if newMax > cur.max {
		newMax = cur.max
	}
	if newMin == cur.min && newMax == cur.max {
		if _, stored := ft.bounds[v]; stored {
			return
		}
	}
	prev, had := ft.bounds[v]
	ft.undoBounds = append(ft.undoBounds, boundUndo{v: v, had: had, prev: prev})
	ft.bounds[v] = intRange{min: newMin, max: newMax}
}

func (ft *factsTable) addRel(a, b ssa.ValueID, strict, unsigned bool) {
	if a == ssa.NoValue || b == ssa.NoValue {
		return
	}
	idx := len(ft.rels)
	ft.rels = append(ft.rels, relEdge{a: a, b: b, strict: strict, unsigned: unsigned})
	ft.outRels[a] = append(ft.outRels[a], idx)
	ft.inRels[b] = append(ft.inRels[b], idx)

	if !unsigned {
		ra, okA := ft.getRange(a)
		rb, okB := ft.getRange(b)
		if okA && okB {
			if strict {
				if rb.max > math.MinInt64 {
					ft.tightenRange(a, ra.min, rb.max-1)
				}
				if ra.min < math.MaxInt64 {
					ft.tightenRange(b, ra.min+1, rb.max)
				}
			} else {
				ft.tightenRange(a, ra.min, rb.max)
				ft.tightenRange(b, ra.min, rb.max)
			}
		}
	}
}

func (ft *factsTable) isNonNeg(v ssa.ValueID) bool {
	if v == ssa.NoValue {
		return false
	}
	val := ft.fn.Value(v)
	if !val.Valid() {
		return false
	}
	if isUnsignedKind(val.Type().Kind()) {
		return true
	}
	if r, ok := ft.getRange(v); ok && r.min >= 0 {
		return true
	}
	// Walk incoming signed relations via endpoint adjacency index.
	visited := make(map[ssa.ValueID]bool, 8)
	queue := []ssa.ValueID{v}
	visited[v] = true
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, idx := range ft.inRels[cur] {
			e := ft.rels[idx]
			if e.unsigned {
				continue
			}
			if r, ok := ft.getRange(e.a); ok {
				if r.min >= 0 || (e.strict && r.min >= -1) {
					return true
				}
			}
			if !visited[e.a] {
				visited[e.a] = true
				queue = append(queue, e.a)
			}
		}
	}
	return false
}

// isLess proves a < b (if strict) or a <= b (if !strict) using interval bounds
// and transitive BFS over endpoint-indexed relational facts.
func (ft *factsTable) isLess(a, b ssa.ValueID, strict, unsigned bool) bool {
	if a == ssa.NoValue || b == ssa.NoValue {
		return false
	}
	if a == b {
		return !strict
	}

	var nonNegMemo map[ssa.ValueID]bool
	cachedNonNeg := func(v ssa.ValueID) bool {
		if nonNegMemo == nil {
			nonNegMemo = make(map[ssa.ValueID]bool, 8)
		}
		if res, ok := nonNegMemo[v]; ok {
			return res
		}
		res := ft.isNonNeg(v)
		nonNegMemo[v] = res
		return res
	}

	// Direct constant/interval check.
	if !unsigned {
		ra, okA := ft.getRange(a)
		rb, okB := ft.getRange(b)
		if okA && okB {
			if strict && ra.max < rb.min {
				return true
			}
			if !strict && ra.max <= rb.min {
				return true
			}
		}
	} else {
		va, vb := ft.fn.Value(a), ft.fn.Value(b)
		if va.Op() == goir.OpConstInt && vb.Op() == goir.OpConstInt {
			ua, ub := uint64(va.AuxInt()), uint64(vb.AuxInt())
			if strict {
				return ua < ub
			}
			return ua <= ub
		}
		if cachedNonNeg(a) && cachedNonNeg(b) {
			ra, okA := ft.getRange(a)
			rb, okB := ft.getRange(b)
			if okA && okB && ra.min >= 0 && rb.min >= 0 {
				if strict && ra.max < rb.min {
					return true
				}
				if !strict && ra.max <= rb.min {
					return true
				}
			}
		}
	}

	// Transitive BFS over endpoint-indexed outgoing relational edges.
	type state struct {
		v         ssa.ValueID
		sawStrict bool
	}
	// Bit 0: reached non-strict; bit 1: reached strict.
	seen := make(map[ssa.ValueID]uint8, 16)
	seen[a] = 1
	queue := []state{{v: a, sawStrict: false}}

	rb, okB := ft.getRange(b)
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, idx := range ft.outRels[cur.v] {
			e := ft.rels[idx]
			if unsigned {
				// Unsigned query can use unsigned edges, or signed edges whose endpoints are non-negative.
				if !e.unsigned && (!cachedNonNeg(e.a) || !cachedNonNeg(e.b)) {
					continue
				}
			} else if e.unsigned {
				continue
			}

			nextStrict := cur.sawStrict || e.strict
			if e.b == b && (!strict || nextStrict) {
				return true
			}
			if !unsigned && okB {
				if rw, okW := ft.getRange(e.b); okW {
					if rw.max < rb.min {
						return true
					}
					if rw.max <= rb.min && (!strict || nextStrict) {
						return true
					}
				}
			}
			bit := uint8(1)
			if nextStrict {
				bit = 2
			}
			if seen[e.b]&bit == 0 {
				seen[e.b] |= bit
				queue = append(queue, state{v: e.b, sawStrict: nextStrict})
			}
		}
	}
	return false
}

func (ft *factsTable) isInBounds(idx, length ssa.ValueID) bool {
	idxVal := ft.fn.Value(idx)
	if !idxVal.Valid() {
		return false
	}
	if isUnsignedKind(idxVal.Type().Kind()) {
		return ft.isLess(idx, length, true, true)
	}
	return ft.isNonNeg(idx) && ft.isLess(idx, length, true, false)
}

func (ft *factsTable) isSliceInBounds(low, high, limit ssa.ValueID) bool {
	if low == ssa.NoValue {
		// 2-arg form: 0 <= high <= limit
		highVal := ft.fn.Value(high)
		if !highVal.Valid() {
			return false
		}
		if isUnsignedKind(highVal.Type().Kind()) {
			return ft.isLess(high, limit, false, true)
		}
		return ft.isNonNeg(high) && ft.isLess(high, limit, false, false)
	}
	// 3-arg form: 0 <= low <= high <= limit
	lowVal := ft.fn.Value(low)
	if !lowVal.Valid() {
		return false
	}
	if isUnsignedKind(lowVal.Type().Kind()) {
		return ft.isLess(low, high, false, true) && ft.isLess(high, limit, false, true)
	}
	return ft.isNonNeg(low) && ft.isLess(low, high, false, false) && ft.isLess(high, limit, false, false)
}

// applyCond adds facts derived from assuming boolean condition cond evaluates to truth.
func (ft *factsTable) applyCond(cond ssa.ValueID, truth bool) {
	if cond == ssa.NoValue {
		return
	}
	v := ft.fn.Value(cond)
	if !v.Valid() {
		return
	}
	switch v.Op() {
	case goir.OpNot:
		if v.NumArgs() == 1 {
			ft.applyCond(v.ArgID(0), !truth)
		}
	case goir.OpAnd:
		if truth && v.NumArgs() == 2 {
			ft.applyCond(v.ArgID(0), true)
			ft.applyCond(v.ArgID(1), true)
		}
	case goir.OpOr:
		if !truth && v.NumArgs() == 2 {
			ft.applyCond(v.ArgID(0), false)
			ft.applyCond(v.ArgID(1), false)
		}
	case goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		if v.NumArgs() != 2 {
			return
		}
		a, b := v.ArgID(0), v.ArgID(1)
		va, vb := ft.fn.Value(a), ft.fn.Value(b)
		op := v.Op()
		if !truth {
			op = invertCmp(op)
		}

		// Pointer/interface/slice/map/chan/func nil comparisons.
		if op == goir.OpCmpNE {
			if vb.Op() == goir.OpConstNil {
				ft.markNonNil(a)
				return
			}
			if va.Op() == goir.OpConstNil {
				ft.markNonNil(b)
				return
			}
		}

		unsigned := isUnsignedKind(va.Type().Kind()) || isUnsignedKind(vb.Type().Kind())
		switch op {
		case goir.OpCmpEQ:
			ft.addRel(a, b, false, unsigned)
			ft.addRel(b, a, false, unsigned)
		case goir.OpCmpNE:
			// If a >= 0 and b == 0, then a != 0 implies 0 < a.
			if unsigned {
				if vb.Op() == goir.OpConstInt && vb.AuxInt() == 0 {
					ft.addRel(b, a, true, true)
				} else if va.Op() == goir.OpConstInt && va.AuxInt() == 0 {
					ft.addRel(a, b, true, true)
				}
			} else {
				if vb.Op() == goir.OpConstInt && vb.AuxInt() == 0 && ft.isNonNeg(a) {
					ft.addRel(b, a, true, false)
					ft.tightenRange(a, 1, math.MaxInt64)
				} else if va.Op() == goir.OpConstInt && va.AuxInt() == 0 && ft.isNonNeg(b) {
					ft.addRel(a, b, true, false)
					ft.tightenRange(b, 1, math.MaxInt64)
				}
			}
		case goir.OpCmpLT:
			ft.addRel(a, b, true, unsigned)
		case goir.OpCmpLE:
			ft.addRel(a, b, false, unsigned)
		case goir.OpCmpGT:
			ft.addRel(b, a, true, unsigned)
		case goir.OpCmpGE:
			ft.addRel(b, a, false, unsigned)
		}
	}
}

func invertCmp(op goir.Op) goir.Op {
	switch op {
	case goir.OpCmpEQ:
		return goir.OpCmpNE
	case goir.OpCmpNE:
		return goir.OpCmpEQ
	case goir.OpCmpLT:
		return goir.OpCmpGE
	case goir.OpCmpLE:
		return goir.OpCmpGT
	case goir.OpCmpGT:
		return goir.OpCmpLE
	case goir.OpCmpGE:
		return goir.OpCmpLT
	default:
		return op
	}
}

// indVarFact records a proved loop induction-variable bound valid at loop header.
type indVarFact struct {
	iv        ssa.ValueID
	hasMin    bool
	minVal    int64
	hasMaxRel bool
	maxRelVal ssa.ValueID // iv < maxRelVal
}

// findLoopIndVars identifies simple countable ascending and descending loop
// induction variables over natural loops computed by dt.Loops(fn).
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
				if !allKnown {
					continue
				}
				// Verify every latch is guarded against signed overflow on iv + step.
				if latchesGuardedAscending(fn, dt, L, vid, step) {
					result[L.Header] = append(result[L.Header], indVarFact{
						iv:     vid,
						hasMin: true,
						minVal: minInit,
					})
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
				if matched && condGuardsAscendingStep(fn, pb.Control(0), branchTruth, iv, step, maxSigned) {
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

func condGuardsAscendingStep(fn goir.Func, cond ssa.ValueID, truth bool, iv ssa.ValueID, step, maxSigned int64) bool {
	v := fn.Value(cond)
	if !v.Valid() {
		return false
	}
	switch v.Op() {
	case goir.OpNot:
		if v.NumArgs() == 1 {
			return condGuardsAscendingStep(fn, v.ArgID(0), !truth, iv, step, maxSigned)
		}
	case goir.OpAnd:
		if truth && v.NumArgs() == 2 {
			return condGuardsAscendingStep(fn, v.ArgID(0), true, iv, step, maxSigned) ||
				condGuardsAscendingStep(fn, v.ArgID(1), true, iv, step, maxSigned)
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

func proveFunc(pkg *goir.Package, fn goir.Func, opts Options) error {
	dt := ssa.BuildDomTreeWithCache(fn, opts.Cache)
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil
	}

	// Quick scan: if function has no checks or dereferences/indexing, skip zero-clone.
	interesting := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch fn.Value(b.ValueID(vi)).Op() {
			case goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
				goir.OpLoad, goir.OpStore, goir.OpIndexAddr, goir.OpStringIndex:
				interesting = true
			}
			if interesting {
				break
			}
		}
		if interesting {
			break
		}
	}
	if !interesting {
		return nil
	}

	loops := dt.Loops(fn)
	ivFacts := findLoopIndVars(fn, dt, loops)

	ft := newFactsTable(fn)
	eliminate := make(map[ssa.ValueID]bool)
	addFlags := make(map[ssa.ValueID]goir.ValueFlags)

	var dfs func(bid ssa.BlockID)
	dfs = func(bid ssa.BlockID) {
		mark := ft.push()
		defer ft.pop(mark)

		// Apply loop induction variable facts on loop header entry.
		for _, ivf := range ivFacts[bid] {
			if ivf.hasMin {
				ft.tightenRange(ivf.iv, ivf.minVal, math.MaxInt64)
			}
			if ivf.hasMaxRel {
				ft.addRel(ivf.iv, ivf.maxRelVal, true, false)
			}
		}

		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)

			switch v.Op() {
			case goir.OpAlloc, goir.OpHeapAlloc, goir.OpGlobalAddr, goir.OpFuncAddr,
				goir.OpMapMake, goir.OpChanMake, goir.OpMakeClosure, goir.OpMakeIface:
				ft.markNonNil(vid)

			case goir.OpSelectN:
				if v.NumArgs() == 1 && !v.IsMemory() {
					src := v.Arg(0)
					switch src.Op() {
					case goir.OpAlloc, goir.OpHeapAlloc, goir.OpMapMake, goir.OpChanMake,
						goir.OpMakeClosure, goir.OpMakeIface:
						if v.AuxInt() == 0 {
							ft.markNonNil(vid)
						}
					}
				}

			case goir.OpFieldAddr, goir.OpIndexAddr:
				if v.NumArgs() > 0 && ft.isNonNil(v.ArgID(0)) {
					ft.markNonNil(vid)
				}
				if v.Op() == goir.OpIndexAddr && v.NumArgs() >= 2 {
					if lenVal, ok := ft.sliceLenOf[v.ArgID(0)]; ok && ft.isInBounds(v.ArgID(1), lenVal) {
						if !v.HasFlag(goir.FlagInBounds) {
							addFlags[vid] |= goir.FlagInBounds
						}
					}
				}

			case goir.OpStringIndex:
				if v.NumArgs() >= 2 {
					if lenVal, ok := ft.sliceLenOf[v.ArgID(0)]; ok && ft.isInBounds(v.ArgID(1), lenVal) {
						if !v.HasFlag(goir.FlagInBounds) {
							addFlags[vid] |= goir.FlagInBounds
						}
					}
				}

			case goir.OpSliceLen:
				ft.tightenRange(vid, 0, math.MaxInt64)
				if v.NumArgs() >= 1 {
					s := v.ArgID(0)
					ft.setSliceLen(s, vid)
					if capVal, ok := ft.sliceCapOf[s]; ok {
						ft.addRel(vid, capVal, false, false)
					}
				}

			case goir.OpSliceCap:
				ft.tightenRange(vid, 0, math.MaxInt64)
				if v.NumArgs() >= 1 {
					s := v.ArgID(0)
					ft.setSliceCap(s, vid)
					if lenVal, ok := ft.sliceLenOf[s]; ok {
						ft.addRel(lenVal, vid, false, false)
					}
				}

			case goir.OpStringLen, goir.OpMapLen, goir.OpChanLen, goir.OpChanCap:
				ft.tightenRange(vid, 0, math.MaxInt64)
				if v.Op() == goir.OpStringLen && v.NumArgs() >= 1 {
					ft.setSliceLen(v.ArgID(0), vid)
				}

			case goir.OpAnd:
				if v.NumArgs() == 2 {
					a, c := v.Arg(0), v.Arg(1)
					if c.Op() == goir.OpConstInt && c.AuxInt() >= 0 {
						ft.tightenRange(vid, 0, c.AuxInt())
					} else if a.Op() == goir.OpConstInt && a.AuxInt() >= 0 {
						ft.tightenRange(vid, 0, a.AuxInt())
					}
				}

			case goir.OpRem:
				if v.NumArgs() == 2 && ft.isNonNeg(v.ArgID(0)) {
					if d := v.Arg(1); d.Op() == goir.OpConstInt && d.AuxInt() > 0 {
						ft.tightenRange(vid, 0, d.AuxInt()-1)
						ft.addRel(vid, v.ArgID(1), true, false)
					}
				}

			case goir.OpAdd:
				if v.NumArgs() == 2 && isSignedIntKind(v.Type().Kind()) {
					maxS := maxSignedForType(v.Type())
					ra, okA := ft.getRange(v.ArgID(0))
					rb, okB := ft.getRange(v.ArgID(1))
					if okA && okB {
						if ra.min >= 0 && rb.min >= 0 && ra.max <= maxS-rb.max {
							ft.tightenRange(vid, ra.min+rb.min, ra.max+rb.max)
							if rb.min > 0 {
								ft.addRel(v.ArgID(0), vid, true, false)
							}
							if ra.min > 0 {
								ft.addRel(v.ArgID(1), vid, true, false)
							}
						}
					}
				}

			case goir.OpSub:
				if v.NumArgs() == 2 && isSignedIntKind(v.Type().Kind()) {
					ra, okA := ft.getRange(v.ArgID(0))
					rb, okB := ft.getRange(v.ArgID(1))
					if okA && okB && rb.min > 0 && ra.min >= rb.max {
						ft.tightenRange(vid, ra.min-rb.max, ra.max-rb.min)
						ft.addRel(vid, v.ArgID(0), true, false)
					}
				}

			case goir.OpLoad, goir.OpStore:
				if v.NumArgs() >= 1 {
					ptr := v.ArgID(0)
					if ft.isNonNil(ptr) {
						if !v.HasFlag(goir.FlagNonNil) {
							addFlags[vid] |= goir.FlagNonNil
						}
					} else {
						// Dereferencing ptr proves it non-nil for all dominated uses.
						ft.markNonNil(ptr)
					}
				}

			case goir.OpNilCheck:
				if v.NumArgs() >= 1 {
					ptr := v.ArgID(0)
					if ft.isNonNil(ptr) {
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant NilCheck %s on %s\n", fn.Sym(), vid, ptr)
						}
					} else {
						// Surviving NilCheck proves ptr non-nil for subsequent dominated ops.
						ft.markNonNil(ptr)
					}
				}

			case goir.OpBoundsCheck:
				if v.NumArgs() >= 2 {
					idx, length := v.ArgID(0), v.ArgID(1)
					if ft.isInBounds(idx, length) {
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant BoundsCheck %s (%s < %s)\n", fn.Sym(), vid, idx, length)
						}
					} else {
						// Surviving BoundsCheck proves 0 <= idx < length for dominated ops.
						unsigned := isUnsignedKind(fn.Value(idx).Type().Kind())
						if !unsigned {
							ft.tightenRange(idx, 0, math.MaxInt64)
							ft.tightenRange(length, 1, math.MaxInt64)
						}
						ft.addRel(idx, length, true, unsigned)
					}
				}

			case goir.OpSliceBoundsCheck:
				switch v.NumArgs() {
				case 2:
					high, limit := v.ArgID(0), v.ArgID(1)
					if ft.isSliceInBounds(ssa.NoValue, high, limit) {
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant SliceBoundsCheck %s (%s <= %s)\n", fn.Sym(), vid, high, limit)
						}
					} else {
						unsigned := isUnsignedKind(fn.Value(high).Type().Kind())
						if !unsigned {
							ft.tightenRange(high, 0, math.MaxInt64)
							ft.tightenRange(limit, 0, math.MaxInt64)
						}
						ft.addRel(high, limit, false, unsigned)
					}
				case 3:
					low, high, limit := v.ArgID(0), v.ArgID(1), v.ArgID(2)
					if ft.isSliceInBounds(low, high, limit) {
						eliminate[vid] = true
						if opts.Debug > 0 && opts.DiagWriter != nil {
							fmt.Fprintf(opts.DiagWriter, "%s: eliminated redundant SliceBoundsCheck %s (%s <= %s <= %s)\n", fn.Sym(), vid, low, high, limit)
						}
					} else {
						unsigned := isUnsignedKind(fn.Value(low).Type().Kind())
						if !unsigned {
							ft.tightenRange(low, 0, math.MaxInt64)
							ft.tightenRange(high, 0, math.MaxInt64)
							ft.tightenRange(limit, 0, math.MaxInt64)
						}
						ft.addRel(low, high, false, unsigned)
						ft.addRel(high, limit, false, unsigned)
					}
				}
			}
		}

		// Recurse into dominator-tree children, attaching branch facts when an edge
		// from bid uniquely dominates child.
		for _, child := range dt.Children(bid) {
			childMark := ft.push()
			if b.Kind() == goir.BlockIf && b.Succ(0) != b.Succ(1) && hasSingleReachablePred(fn, dt, child, bid) {
				if b.Succ(0) == child {
					ft.applyCond(b.Control(0), true)
				} else if b.Succ(1) == child {
					ft.applyCond(b.Control(0), false)
				}
			}
			dfs(child)
			ft.pop(childMark)
		}
	}

	dfs(fn.EntryBlock())

	if len(eliminate) == 0 && len(addFlags) == 0 {
		return nil
	}

	// Fast path: only flag updates, zero CFG rebuild.
	if len(eliminate) == 0 {
		fb := fn.CloneInto(pkg)
		for vid, flags := range addFlags {
			fb.Value(vid).AddFlags(flags)
		}
		pkg.ReplaceFunc(fb)
		return nil
	}

	// Full RPO rebuild omitting eliminated checks and rewiring memory/data tokens cleanly.
	rebuildFuncWithoutChecks(pkg, fn, dt, eliminate, addFlags)
	return nil
}

func opUsesAuxSym(op goir.Op) bool {
	switch op {
	case goir.OpConstString, goir.OpGlobalAddr, goir.OpFuncAddr, goir.OpGoSpawn,
		goir.OpIfaceCall, goir.OpMakeClosure, goir.OpDeferPush, goir.OpCall,
		goir.OpForeignCall, goir.OpPyCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic:
		return true
	}
	return false
}

func opUsesAuxType(op goir.Op) bool {
	switch op {
	case goir.OpAlloc, goir.OpHeapAlloc, goir.OpConvert, goir.OpSliceMake,
		goir.OpMapMake, goir.OpChanMake, goir.OpMakeIface, goir.OpTypeAssert:
		return true
	}
	return false
}

func isTupleWithTrailingMem(t goir.Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
}

func rebuildFuncWithoutChecks(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	eliminate map[ssa.ValueID]bool,
	addFlags map[ssa.ValueID]goir.ValueFlags,
) {
	rpo := dt.RPO()
	nOldBlocks := fn.NumBlocks()

	fb := fn.CloneInto(pkg)
	fb.ResetCFG()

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
					// Tuple-returning check (e.g. (ptr, mem)): forward arg0 and incoming mem.
					elems := make([]ssa.ValueID, v.Type().NumTupleElems())
					for ri := range len(elems) - 1 {
						if ri < v.NumArgs() {
							elems[ri] = valMap[v.ArgID(ri)]
						}
					}
					elems[len(elems)-1] = valMap[v.MemoryArg()]
					tupleMap[oldID] = elems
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
				if opUsesAuxSym(v.Op()) {
					auxSym = v.AuxSym()
				}
				auxType := goir.TypeID(0)
				if opUsesAuxType(v.Op()) {
					auxType = v.AuxType()
				}
				nv := fb.Block(nb).AddOp(v.Op(), v.TypeID(), memArg, v.AuxInt(), auxSym, auxType, args...)
				nv.SetFlags(flags)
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
	}

	pkg.ReplaceFunc(fb)
}
