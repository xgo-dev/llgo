package prove

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// pureLoadKey identifies a memory address within a strictly store-free,
// call-free, atomic-free region. Struct field loads canonicalize through
// (resolved base pointer, field index, loaded type) so repeated field
// dereferences such as `if p.a == nil || p.i >= len(p.a.s) { return }; x := p.a.s[p.i]`
// unify across separate OpFieldAddr instructions and unlock BCE/NCE.
type pureLoadKey struct {
	base     ssa.ValueID
	fieldIdx int64
	isField  bool
	elemTID  goir.TypeID
}

type pureLoadUndo struct {
	isClear  bool
	key      pureLoadKey
	had      bool
	prev     ssa.ValueID
	savedMap map[pureLoadKey]ssa.ValueID
}

type pureLoadScope struct {
	enabled  bool
	fn       goir.Func
	byAddr   map[pureLoadKey]ssa.ValueID
	aliasOf  map[ssa.ValueID]ssa.ValueID
	undo     []pureLoadUndo
	safeLoop map[ssa.BlockID]bool // loop header -> true if single-preheader & strictly read-only
}

func newPureLoadScope(fn goir.Func, hasUnsafe bool, dt *ssa.DomTree, loops []*ssa.Loop, irred map[ssa.BlockID]bool) *pureLoadScope {
	if hasUnsafe {
		return &pureLoadScope{fn: fn}
	}
	return &pureLoadScope{
		enabled:  true,
		fn:       fn,
		safeLoop: findStrictlyReadOnlyLoops(fn, dt, loops, irred),
	}
}

func (s *pureLoadScope) hasEntries() bool {
	return s.enabled && len(s.byAddr) > 0
}

func (s *pureLoadScope) push() int {
	if !s.enabled {
		return 0
	}
	return len(s.undo)
}

func (s *pureLoadScope) pop(mark int) {
	if !s.enabled {
		return
	}
	for i := len(s.undo) - 1; i >= mark; i-- {
		u := s.undo[i]
		if u.isClear {
			s.byAddr = u.savedMap
		} else if u.had {
			s.byAddr[u.key] = u.prev
		} else {
			delete(s.byAddr, u.key)
		}
	}
	s.undo = s.undo[:mark]
}

func (s *pureLoadScope) clear() {
	if !s.enabled || len(s.byAddr) == 0 {
		return
	}
	s.undo = append(s.undo, pureLoadUndo{isClear: true, savedMap: s.byAddr})
	s.byAddr = nil
}

func (s *pureLoadScope) recordAlias(oldVal, canonVal ssa.ValueID) {
	if !s.enabled || oldVal == ssa.NoValue || canonVal == ssa.NoValue || oldVal == canonVal {
		return
	}
	if s.aliasOf == nil {
		s.aliasOf = make(map[ssa.ValueID]ssa.ValueID, 4)
	}
	s.aliasOf[oldVal] = canonVal
}

func (s *pureLoadScope) resolve(id ssa.ValueID) ssa.ValueID {
	if !s.enabled || len(s.aliasOf) == 0 || id == ssa.NoValue {
		return id
	}
	for range 4 {
		next, ok := s.aliasOf[id]
		if !ok || next == id {
			break
		}
		id = next
	}
	return id
}

func (s *pureLoadScope) makeKey(ptrID ssa.ValueID, elemTID goir.TypeID) pureLoadKey {
	p := s.resolve(ptrID)
	pv := s.fn.Value(p)
	if pv.Valid() && pv.Op() == goir.OpFieldAddr && pv.NumArgs() >= 1 {
		return pureLoadKey{
			base:     s.resolve(pv.ArgID(0)),
			fieldIdx: pv.AuxInt(),
			isField:  true,
			elemTID:  elemTID,
		}
	}
	return pureLoadKey{
		base:    p,
		elemTID: elemTID,
	}
}

func (s *pureLoadScope) lookup(key pureLoadKey) (ssa.ValueID, bool) {
	if !s.enabled {
		return ssa.NoValue, false
	}
	v, ok := s.byAddr[key]
	return v, ok
}

func (s *pureLoadScope) set(key pureLoadKey, dataVal ssa.ValueID) {
	if !s.enabled || dataVal == ssa.NoValue {
		return
	}
	if s.byAddr == nil {
		s.byAddr = make(map[pureLoadKey]ssa.ValueID, 8)
	}
	prev, had := s.byAddr[key]
	s.undo = append(s.undo, pureLoadUndo{key: key, had: had, prev: prev})
	s.byAddr[key] = dataVal
}

func isStrictlyReadOnlyOp(v goir.Value) bool {
	if v.IsPure() {
		return true
	}
	switch v.Op() {
	case goir.OpPhi, goir.OpInitMem, goir.OpSelectN,
		goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
		goir.OpLoad:
		return true
	default:
		return false
	}
}

// findStrictlyReadOnlyLoops identifies natural loops with a single outside-loop
// entry from IDom(Header) whose blocks contain strictly read-only operations
// (zero stores, calls, atomics, or memory mutations). Cached loads dominated by
// the preheader remain invariant across every iteration of such loops.
func findStrictlyReadOnlyLoops(
	fn goir.Func,
	dt *ssa.DomTree,
	loops []*ssa.Loop,
	irred map[ssa.BlockID]bool,
) map[ssa.BlockID]bool {
	if len(loops) == 0 {
		return nil
	}
	entry := fn.EntryBlock()
	safe := make(map[ssa.BlockID]bool, len(loops))
	for _, L := range loops {
		if irred[L.Header] {
			continue
		}
		inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
		for _, bid := range L.Blocks {
			inLoop[bid] = true
		}
		idom := dt.IDom(L.Header)
		hb := fn.Block(L.Header)
		extPreds := 0
		entryOK := true
		for pi := range hb.NumPreds() {
			p := hb.Pred(pi)
			if !dt.Dominates(entry, p) || inLoop[p] {
				continue
			}
			if p != idom {
				entryOK = false
				break
			}
			extPreds++
		}
		if !entryOK || extPreds != 1 {
			continue
		}
		allRO := true
		for _, bid := range L.Blocks {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				if !isStrictlyReadOnlyOp(b.Value(vi)) {
					allRO = false
					break
				}
			}
			if !allRO {
				break
			}
		}
		if allRO {
			safe[L.Header] = true
		}
	}
	return safe
}

func mergeIsStrictlyReadOnly(fn goir.Func, dt *ssa.DomTree, bid ssa.BlockID) bool {
	idom := dt.IDom(bid)
	if idom == ssa.NoBlock || idom == bid {
		return false
	}
	entry := fn.EntryBlock()
	visited := make(map[ssa.BlockID]bool, 8)
	queue := make([]ssa.BlockID, 0, 8)
	b := fn.Block(bid)
	for pi := range b.NumPreds() {
		p := b.Pred(pi)
		if !dt.Dominates(entry, p) || p == idom {
			continue
		}
		if !dt.Dominates(idom, p) {
			return false
		}
		if !visited[p] {
			visited[p] = true
			queue = append(queue, p)
		}
	}
	for head := 0; head < len(queue); head++ {
		if len(visited) > 64 {
			return false
		}
		cur := queue[head]
		cb := fn.Block(cur)
		for vi := range cb.NumValues() {
			if !isStrictlyReadOnlyOp(cb.Value(vi)) {
				return false
			}
		}
		for pi := range cb.NumPreds() {
			p := cb.Pred(pi)
			if !dt.Dominates(entry, p) || p == idom {
				continue
			}
			if !dt.Dominates(idom, p) {
				return false
			}
			if !visited[p] {
				visited[p] = true
				queue = append(queue, p)
			}
		}
	}
	return true
}

func propagateForwardedLoadFacts(ft *factsTable, elemT goir.Type, dataVal, prevData ssa.ValueID) {
	if ft.isNonNil(prevData) {
		ft.markNonNil(dataVal)
	}
	if !elemT.Valid() {
		return
	}
	k := elemT.Kind()
	if isSignedIntKind(k) {
		ft.addRel(dataVal, prevData, false, false)
		ft.addRel(prevData, dataVal, false, false)
		if r, ok := ft.getRange(prevData); ok {
			ft.tightenRange(dataVal, r.min, r.max)
		}
	} else if isUnsignedKind(k) {
		ft.addRel(dataVal, prevData, false, true)
		ft.addRel(prevData, dataVal, false, true)
		if r, ok := ft.getUintRange(prevData); ok {
			ft.tightenUintRange(dataVal, r.min, r.max)
		}
	}
}
