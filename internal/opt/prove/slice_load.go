package prove

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// sliceLoadScope tracks dominating loads of pointer-free-element slice/string
// headers (e.g. closure-captured `[]byte`/`[]float32` cells) across strictly
// dominated, alias-free regions and pure scalar-element-store loops so
// redundant cell reloads can be forwarded and bounds checks eliminated.
type slcUndoEntry struct {
	isClear  bool
	ptrUndo  mapValUndo
	savedMap map[ssa.ValueID]ssa.ValueID
}

type sliceLoadScope struct {
	enabled  bool
	fn       goir.Func
	byPtr    map[ssa.ValueID]ssa.ValueID
	aliasOf  map[ssa.ValueID]ssa.ValueID
	undo     []slcUndoEntry
	safeLoop map[ssa.BlockID]bool // loop header -> true if single-preheader & slice-header-preserving
}

func newSliceLoadScope(fn goir.Func, dt *ssa.DomTree, loops []*ssa.Loop, irred map[ssa.BlockID]bool) *sliceLoadScope {
	if funcHasUnsafePointer(fn) {
		return &sliceLoadScope{fn: fn}
	}
	return &sliceLoadScope{
		enabled:  true,
		fn:       fn,
		byPtr:    make(map[ssa.ValueID]ssa.ValueID, 8),
		aliasOf:  make(map[ssa.ValueID]ssa.ValueID, 8),
		safeLoop: findSliceHeaderPreservingLoops(fn, dt, loops, irred),
	}
}

func (s *sliceLoadScope) push() int {
	if !s.enabled {
		return 0
	}
	return len(s.undo)
}

func (s *sliceLoadScope) pop(mark int) {
	if !s.enabled {
		return
	}
	for i := len(s.undo) - 1; i >= mark; i-- {
		u := s.undo[i]
		if u.isClear {
			s.byPtr = u.savedMap
		} else if u.ptrUndo.had {
			s.byPtr[u.ptrUndo.key] = u.ptrUndo.prev
		} else {
			delete(s.byPtr, u.ptrUndo.key)
		}
	}
	s.undo = s.undo[:mark]
}

func (s *sliceLoadScope) clear() {
	if !s.enabled || len(s.byPtr) == 0 {
		return
	}
	s.undo = append(s.undo, slcUndoEntry{isClear: true, savedMap: s.byPtr})
	s.byPtr = make(map[ssa.ValueID]ssa.ValueID, 4)
}

func (s *sliceLoadScope) set(ptr, dataVal ssa.ValueID) {
	if !s.enabled || ptr == ssa.NoValue || dataVal == ssa.NoValue {
		return
	}
	prev, had := s.byPtr[ptr]
	s.undo = append(s.undo, slcUndoEntry{ptrUndo: mapValUndo{key: ptr, had: had, prev: prev}})
	s.byPtr[ptr] = dataVal
}

func (s *sliceLoadScope) lookup(ptr ssa.ValueID) (ssa.ValueID, bool) {
	if !s.enabled || ptr == ssa.NoValue {
		return ssa.NoValue, false
	}
	v, ok := s.byPtr[ptr]
	return v, ok
}

func (s *sliceLoadScope) recordAlias(oldData, canonData ssa.ValueID) {
	if !s.enabled || oldData == ssa.NoValue || canonData == ssa.NoValue {
		return
	}
	s.aliasOf[oldData] = canonData
}

func (s *sliceLoadScope) resolveSlice(id ssa.ValueID) ssa.ValueID {
	if !s.enabled || len(s.aliasOf) == 0 {
		return id
	}
	for step := 0; step < 4; step++ {
		next, ok := s.aliasOf[id]
		if !ok || next == id {
			break
		}
		id = next
	}
	return id
}

func funcHasUnsafePointer(fn goir.Func) bool {
	var hasUnsafe func(t goir.Type, depth int) bool
	hasUnsafe = func(t goir.Type, depth int) bool {
		if !t.Valid() || depth > 4 {
			return false
		}
		switch t.Kind() {
		case goir.TypeUnsafePtr:
			return true
		case goir.TypePointer, goir.TypeSlice, goir.TypeArray:
			return hasUnsafe(t.Elem(), depth+1)
		case goir.TypeStruct:
			for fi := range t.NumFields() {
				if hasUnsafe(t.FieldType(fi), depth+1) {
					return true
				}
			}
		}
		return false
	}
	sig := fn.Sig()
	for i := range sig.NumParams() {
		if hasUnsafe(sig.Param(i), 0) {
			return true
		}
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if hasUnsafe(v.Type(), 0) {
				return true
			}
			if v.Type().IsTuple() {
				for ti := range v.Type().NumTupleElems() {
					if hasUnsafe(v.Type().TupleElem(ti), 0) {
						return true
					}
				}
			}
		}
	}
	return false
}

func isBasicScalarNonPtr(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeBool,
		goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64, goir.TypeInt,
		goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUint, goir.TypeUintptr,
		goir.TypeFloat32, goir.TypeFloat64:
		return true
	}
	return false
}

func isSafeScalarElementStore(v goir.Value) bool {
	if v.Op() != goir.OpStore || v.NumArgs() < 2 {
		return false
	}
	addr := v.Arg(0)
	val := v.Arg(1)
	if !addr.Valid() || addr.Op() != goir.OpIndexAddr {
		return false
	}
	return isBasicScalarNonPtr(val.Type())
}

func isSliceHeaderPreservingOp(v goir.Value) bool {
	if !v.IsMemory() && !isTupleWithTrailingMem(v.Type()) {
		return true
	}
	switch v.Op() {
	case goir.OpPhi, goir.OpInitMem, goir.OpSelectN,
		goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
		goir.OpLoad:
		return true
	case goir.OpStore:
		return isSafeScalarElementStore(v)
	default:
		return false
	}
}

func isForwardableSliceLoad(fn goir.Func, v goir.Value) bool {
	if v.Op() != goir.OpLoad || v.NumArgs() < 1 {
		return false
	}
	elemT := v.Type()
	if isTupleWithTrailingMem(elemT) {
		elemT = elemT.TupleElem(0)
	}
	if !elemT.Valid() {
		return false
	}
	switch elemT.Kind() {
	case goir.TypeString:
	case goir.TypeSlice:
		if !elemT.Elem().Valid() || !isBasicScalarNonPtr(elemT.Elem()) {
			return false
		}
	default:
		return false
	}
	ptr := v.Arg(0)
	if !ptr.Valid() {
		return false
	}
	// Closure capture cell: OpLoad(OpFieldAddr(OpClosureEnv, idx)) (or tuple
	// OpSelectN(OpLoad(...), 0)), pointer parameter (*[]T / *string), or local
	// stack OpAlloc.
	switch ptr.Op() {
	case goir.OpParam, goir.OpAlloc:
		return true
	case goir.OpLoad:
		if ptr.NumArgs() >= 1 {
			fa := ptr.Arg(0)
			if fa.Op() == goir.OpFieldAddr && fa.NumArgs() >= 1 && fa.Arg(0).Op() == goir.OpClosureEnv {
				return true
			}
		}
	case goir.OpSelectN:
		if ptr.AuxInt() != 0 || ptr.NumArgs() != 1 {
			return false
		}
		src := ptr.Arg(0)
		if src.Op() == goir.OpAlloc {
			return true
		}
		if src.Op() == goir.OpLoad && src.NumArgs() >= 1 {
			fa := src.Arg(0)
			if fa.Op() == goir.OpFieldAddr && fa.NumArgs() >= 1 && fa.Arg(0).Op() == goir.OpClosureEnv {
				return true
			}
		}
	}
	return false
}

func findLoadDataSelectN(b goir.Block, loadIdx int, loadID ssa.ValueID) ssa.ValueID {
	for i := loadIdx + 1; i < b.NumValues(); i++ {
		u := b.Value(i)
		if u.Op() == goir.OpSelectN && u.NumArgs() == 1 && u.ArgID(0) == loadID && u.AuxInt() == 0 {
			return u.ID()
		}
	}
	return ssa.NoValue
}

func findSliceHeaderPreservingLoops(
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
		// Require a single outside-loop entry edge from IDom(Header) so no
		// sibling pre-loop branch can overwrite a cached slice header cell.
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
		ok := true
		for _, bid := range L.Blocks {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				if !isSliceHeaderPreservingOp(b.Value(vi)) {
					ok = false
					break
				}
			}
			if !ok {
				break
			}
		}
		if ok {
			safe[L.Header] = true
		}
	}
	return safe
}

// mergePreservesSliceHeaders reports whether every path from IDom(bid) to
// merge block bid (without traversing back through IDom(bid)) executes only
// slice-header-preserving operations (e.g. an `if c >= 'a' && c <= 'z' { c -= 32 }`
// diamond inside an AutoVec loop). If any intervening block contains a call,
// header store, atomic, or other non-preserving op, returns false so callers
// conservatively clear cached slice loads at the merge.
func mergePreservesSliceHeaders(fn goir.Func, dt *ssa.DomTree, bid ssa.BlockID) bool {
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
			if !isSliceHeaderPreservingOp(cb.Value(vi)) {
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
