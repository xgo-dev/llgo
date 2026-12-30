package prove

import (
	"math"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type intRange struct {
	min int64
	max int64
}

type uintRange struct {
	min uint64
	max uint64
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

type uBoundUndo struct {
	v    ssa.ValueID
	had  bool
	prev uintRange
}

type mapValUndo struct {
	key  ssa.ValueID
	had  bool
	prev ssa.ValueID
}

type scopeMark struct {
	nonNilLen int
	boundLen  int
	uBoundLen int
	relLen    int
	lenMapLen int
	capMapLen int
}

type factsTable struct {
	fn          goir.Func
	resolve     func(ssa.ValueID) ssa.ValueID
	nonNil      map[ssa.ValueID]bool
	bounds      map[ssa.ValueID]intRange
	ubounds     map[ssa.ValueID]uintRange
	rels        []relEdge
	outRels     map[ssa.ValueID][]int // ValueID -> indices in rels with e.a == v
	inRels      map[ssa.ValueID][]int // ValueID -> indices in rels with e.b == v
	undoNonNil  []ssa.ValueID
	undoBounds  []boundUndo
	undoUBounds []uBoundUndo
	undoLenMap  []mapValUndo
	undoCapMap  []mapValUndo
	sliceLenOf  map[ssa.ValueID]ssa.ValueID // slice/string value -> OpSliceLen/OpStringLen value
	sliceCapOf  map[ssa.ValueID]ssa.ValueID // slice value -> OpSliceCap value
}

func newFactsTable(fn goir.Func) *factsTable {
	return &factsTable{
		fn:         fn,
		nonNil:     make(map[ssa.ValueID]bool),
		bounds:     make(map[ssa.ValueID]intRange),
		ubounds:    make(map[ssa.ValueID]uintRange),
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
		uBoundLen: len(ft.undoUBounds),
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

	for i := len(ft.undoUBounds) - 1; i >= m.uBoundLen; i-- {
		u := ft.undoUBounds[i]
		if u.had {
			ft.ubounds[u.v] = u.prev
		} else {
			delete(ft.ubounds, u.v)
		}
	}
	ft.undoUBounds = ft.undoUBounds[:m.uBoundLen]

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
	if fv := ft.fn.Value(v); fv.Valid() && (fv.Op() == goir.OpConstNil || fv.Op() == goir.OpConstZero) {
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
		if isUnsignedKind(val.Type().Kind()) {
			u := unsignedConstVal(val.Type(), c)
			if u > math.MaxInt64 {
				return intRange{}, false
			}
			return intRange{int64(u), int64(u)}, true
		}
		return intRange{c, c}, true
	}
	return typeIntRange(val.Type())
}

func (ft *factsTable) getUintRange(v ssa.ValueID) (uintRange, bool) {
	val := ft.fn.Value(v)
	if !val.Valid() {
		return uintRange{}, false
	}
	if val.Op() == goir.OpConstInt {
		if isUnsignedKind(val.Type().Kind()) {
			u := unsignedConstVal(val.Type(), val.AuxInt())
			return uintRange{u, u}, true
		}
		if val.AuxInt() >= 0 {
			u := uint64(val.AuxInt())
			return uintRange{u, u}, true
		}
		return uintRange{}, false
	}
	var res uintRange
	has := false
	intersect := func(lo, hi uint64) {
		if !has {
			res = uintRange{min: lo, max: hi}
			has = true
			return
		}
		if lo > res.min {
			res.min = lo
		}
		if hi < res.max {
			res.max = hi
		}
	}
	if ur, ok := typeUintRange(val.Type()); ok {
		intersect(ur.min, ur.max)
	}
	if ur, ok := ft.ubounds[v]; ok {
		intersect(ur.min, ur.max)
	}
	if sr, ok := ft.getRange(v); ok && sr.min >= 0 && sr.min <= sr.max {
		intersect(uint64(sr.min), uint64(sr.max))
	}
	return res, has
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

func (ft *factsTable) tightenUintRange(v ssa.ValueID, newMin, newMax uint64) {
	if v == ssa.NoValue {
		return
	}
	cur, ok := ft.getUintRange(v)
	if !ok {
		cur = uintRange{0, math.MaxUint64}
	}
	if newMin < cur.min {
		newMin = cur.min
	}
	if newMax > cur.max {
		newMax = cur.max
	}
	if newMin == cur.min && newMax == cur.max {
		if _, stored := ft.ubounds[v]; stored {
			return
		}
	}
	prev, had := ft.ubounds[v]
	ft.undoUBounds = append(ft.undoUBounds, uBoundUndo{v: v, had: had, prev: prev})
	ft.ubounds[v] = uintRange{min: newMin, max: newMax}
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
	} else {
		ua, okA := ft.getUintRange(a)
		ub, okB := ft.getUintRange(b)
		if okA && okB && ua.min <= ua.max && ub.min <= ub.max {
			if strict {
				if ub.max > 0 {
					ft.tightenUintRange(a, ua.min, ub.max-1)
				}
				if ua.min < math.MaxUint64 {
					ft.tightenUintRange(b, ua.min+1, ub.max)
				}
			} else {
				ft.tightenUintRange(a, ua.min, ub.max)
				ft.tightenUintRange(b, ua.min, ub.max)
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
	if r, ok := ft.getRange(v); ok && r.min <= r.max && r.min >= 0 {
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

	// Direct constant/interval check (ignore contradictory empty intervals on dead branches).
	if !unsigned {
		ra, okA := ft.getRange(a)
		rb, okB := ft.getRange(b)
		if okA && okB && ra.min <= ra.max && rb.min <= rb.max {
			if strict && ra.max < rb.min {
				return true
			}
			if !strict && ra.max <= rb.min {
				return true
			}
		}
	} else {
		ua, okA := ft.getUintRange(a)
		ub, okB := ft.getUintRange(b)
		if okA && okB && ua.min <= ua.max && ub.min <= ub.max {
			if strict && ua.max < ub.min {
				return true
			}
			if !strict && ua.max <= ub.min {
				return true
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
	ub, okUB := ft.getUintRange(b)
	okUB = okUB && ub.min <= ub.max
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
			if !unsigned && okB && rb.min <= rb.max {
				if rw, okW := ft.getRange(e.b); okW && rw.min <= rw.max {
					if rw.max < rb.min {
						return true
					}
					if rw.max <= rb.min && (!strict || nextStrict) {
						return true
					}
				}
			} else if unsigned && okUB {
				if uw, okW := ft.getUintRange(e.b); okW && uw.min <= uw.max {
					if uw.max < ub.min {
						return true
					}
					if uw.max <= ub.min && (!strict || nextStrict) {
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
	lenVal := ft.fn.Value(length)
	if !idxVal.Valid() || !lenVal.Valid() {
		return false
	}
	if lenVal.Op() == goir.OpConstInt {
		if isUnsignedKind(lenVal.Type().Kind()) {
			if unsignedConstVal(lenVal.Type(), lenVal.AuxInt()) == 0 {
				return false
			}
		} else if lenVal.AuxInt() <= 0 {
			return false
		}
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
		if ft.resolve != nil {
			a = ft.resolve(a)
			b = ft.resolve(b)
		}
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
		ca, cb := ft.resolveCanon(a), ft.resolveCanon(b)
		recordRel := func(x, y ssa.ValueID, strict bool) {
			ft.addRel(x, y, strict, unsigned)
			cx, cy := ft.resolveCanon(x), ft.resolveCanon(y)
			if cx != x || cy != y {
				ft.addRel(cx, cy, strict, unsigned)
			}
		}
		switch op {
		case goir.OpCmpEQ:
			recordRel(a, b, false)
			recordRel(b, a, false)
		case goir.OpCmpNE:
			if unsigned {
				// Unsigned values are non-negative, so x != 0 implies 0 < x (1 <= x).
				if vb.Op() == goir.OpConstInt && vb.AuxInt() == 0 {
					recordRel(b, a, true)
					ft.tightenUintRange(a, 1, math.MaxUint64)
					if ca != a {
						ft.tightenUintRange(ca, 1, math.MaxUint64)
					}
				} else if va.Op() == goir.OpConstInt && va.AuxInt() == 0 {
					recordRel(a, b, true)
					ft.tightenUintRange(b, 1, math.MaxUint64)
					if cb != b {
						ft.tightenUintRange(cb, 1, math.MaxUint64)
					}
				}
			} else {
				// If a >= 0 and b == 0, then a != 0 implies 0 < a.
				if vb.Op() == goir.OpConstInt && vb.AuxInt() == 0 && ft.isNonNeg(a) {
					recordRel(b, a, true)
					ft.tightenRange(a, 1, math.MaxInt64)
					if ca != a {
						ft.tightenRange(ca, 1, math.MaxInt64)
					}
				} else if va.Op() == goir.OpConstInt && va.AuxInt() == 0 && ft.isNonNeg(b) {
					recordRel(a, b, true)
					ft.tightenRange(b, 1, math.MaxInt64)
					if cb != b {
						ft.tightenRange(cb, 1, math.MaxInt64)
					}
				}
			}
		case goir.OpCmpLT:
			recordRel(a, b, true)
		case goir.OpCmpLE:
			recordRel(a, b, false)
		case goir.OpCmpGT:
			recordRel(b, a, true)
		case goir.OpCmpGE:
			recordRel(b, a, false)
		}
	}
}
