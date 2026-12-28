package goir

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	summaryMaxStackObjBytes  int64 = 64 << 10
	summaryMaxFuncStackBytes int64 = 128 << 10
	allocMultiRoot                 = ^ssa.ValueID(0)
)

func summaryAllocElemType(p *Package, v Value) Type {
	if aux := v.AuxType(); aux != 0 && p.validTypeID(aux) {
		return p.Type(aux)
	}
	t := v.Type()
	if t.IsTuple() && t.NumTupleElems() > 0 {
		t = t.TupleElem(0)
	}
	if t.Valid() && t.Kind() == TypePointer {
		return t.Elem()
	}
	return Type{}
}

func valueHasOversizedTemp(p *Package, v Value) bool {
	if aux := v.AuxType(); aux != 0 && p.validTypeID(aux) {
		if t := p.Type(aux); t.Valid() && t.Size() > summaryMaxStackObjBytes {
			return true
		}
	}
	t := v.Type()
	if !t.Valid() || v.IsMemory() {
		return false
	}
	if t.IsTuple() {
		var total int64
		for i := range t.NumTupleElems() {
			et := t.TupleElem(i)
			if !et.Valid() || et.Kind() == TypeMem || et.Kind() == TypeVoid {
				continue
			}
			sz := et.Size()
			if sz > summaryMaxStackObjBytes {
				return true
			}
			if sz > 0 {
				total += sz
			}
		}
		if total > summaryMaxStackObjBytes {
			switch v.Op() {
			case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall:
				return true
			}
		}
		return false
	}
	return t.Size() > summaryMaxStackObjBytes
}

type allocSummaryState struct {
	p                       *Package
	f                       Func
	knownCallee             map[string]LocalEscape
	nVals                   int
	loops                   []*ssa.Loop
	loopHeaderSet           []bool
	isLocalPtr              []bool
	mayBeNonLocal           []bool
	rootOf                  []ssa.ValueID
	rootLoops               [][]*ssa.Loop
	slotHoldsLocal          []bool
	slotHoldsNonLocal       []bool
	slotHoldsLoopVal        []bool
	slotEscapedToMutCall    []bool
	slotPointsTo            map[ssa.ValueID][]ssa.ValueID
	slotPointsToAll         []bool
	allSlotsMayHoldLocal    bool
	allSlotsMayHoldNonLocal bool
	allSlotsMayHoldLoopVal  bool
	allSlotsMutatedByCall   bool
	anyLoopLocalAlloc       bool
	users                   [][]ssa.ValueID
}

func mergeAllocRoot(cur, add ssa.ValueID) ssa.ValueID {
	if add == ssa.NoValue {
		return cur
	}
	if cur == ssa.NoValue || cur == add {
		return add
	}
	return allocMultiRoot
}

func (s *allocSummaryState) slotMayHoldLocal(root ssa.ValueID) bool {
	if s.allSlotsMayHoldLocal {
		return true
	}
	if root == allocMultiRoot {
		return s.allSlotsMayHoldLocal || anySlotTrue(s.slotHoldsLocal)
	}
	if root == ssa.NoValue {
		return false
	}
	return s.slotHoldsLocal[root]
}

func (s *allocSummaryState) slotMayHoldNonLocal(root ssa.ValueID) bool {
	if s.allSlotsMayHoldNonLocal {
		return true
	}
	if root == allocMultiRoot {
		return s.allSlotsMayHoldNonLocal || anySlotTrue(s.slotHoldsNonLocal)
	}
	if root == ssa.NoValue {
		return false
	}
	return s.slotHoldsNonLocal[root]
}

func (s *allocSummaryState) valEnclosingLoops(vid ssa.ValueID) ([]*ssa.Loop, bool) {
	r := s.rootOf[vid]
	if r == allocMultiRoot {
		return nil, s.anyLoopLocalAlloc
	}
	if r == ssa.NoValue {
		return nil, false
	}
	return s.rootLoops[r], len(s.rootLoops[r]) > 0
}

func (s *allocSummaryState) loopEscapesToHeader(arg ssa.ValueID, hdr ssa.BlockID) bool {
	if len(s.loops) == 0 || !s.loopHeaderSet[hdr] {
		return false
	}
	ls, hasLoop := s.valEnclosingLoops(arg)
	if !hasLoop {
		return false
	}
	if ls == nil {
		return true
	}
	for _, L := range ls {
		if L.Header == hdr {
			return true
		}
	}
	return false
}

func (s *allocSummaryState) loopEscapesToStoreDst(val, dst ssa.ValueID) bool {
	if len(s.loops) == 0 {
		return false
	}
	ls, hasLoop := s.valEnclosingLoops(val)
	if !hasLoop {
		return false
	}
	dstRoot := s.rootOf[dst]
	if ls == nil || dstRoot == allocMultiRoot || dstRoot == ssa.NoValue {
		return true
	}
	dstBlk := s.f.ValueBlock(dstRoot)
	for _, L := range ls {
		if !L.Contains(dstBlk) {
			return true
		}
	}
	return false
}

func (s *allocSummaryState) markNonLocal(vid ssa.ValueID) bool {
	if s.mayBeNonLocal[vid] {
		return false
	}
	s.mayBeNonLocal[vid] = true
	return true
}

func (s *allocSummaryState) markLocal(vid, root ssa.ValueID, nonLocal bool) bool {
	changed := false
	if !s.isLocalPtr[vid] {
		s.isLocalPtr[vid] = true
		changed = true
	}
	nr := mergeAllocRoot(s.rootOf[vid], root)
	if nr != s.rootOf[vid] {
		s.rootOf[vid] = nr
		changed = true
	}
	if nonLocal && !s.mayBeNonLocal[vid] {
		s.mayBeNonLocal[vid] = true
		changed = true
	}
	return changed
}

func (s *allocSummaryState) markSlotHolds(root ssa.ValueID, fromLoop bool) bool {
	changed := false
	if root == allocMultiRoot || root == ssa.NoValue {
		if !s.allSlotsMayHoldLocal {
			s.allSlotsMayHoldLocal = true
			changed = true
		}
		if fromLoop && !s.allSlotsMayHoldLoopVal {
			s.allSlotsMayHoldLoopVal = true
			changed = true
		}
		if s.allSlotsMutatedByCall && !s.allSlotsMayHoldNonLocal {
			s.allSlotsMayHoldNonLocal = true
			changed = true
		}
		return changed
	}
	if !s.slotHoldsLocal[root] {
		s.slotHoldsLocal[root] = true
		changed = true
	}
	if fromLoop && !s.slotHoldsLoopVal[root] {
		s.slotHoldsLoopVal[root] = true
		changed = true
	}
	return changed
}

func (s *allocSummaryState) markSlotHoldsNonLocal(root ssa.ValueID) bool {
	if root == allocMultiRoot || root == ssa.NoValue {
		if !s.allSlotsMayHoldNonLocal {
			s.allSlotsMayHoldNonLocal = true
			return true
		}
		return false
	}
	if !s.slotHoldsNonLocal[root] {
		s.slotHoldsNonLocal[root] = true
		return true
	}
	return false
}

func (s *allocSummaryState) markAllSlotsMutated() bool {
	changed := false
	if !s.allSlotsMutatedByCall {
		s.allSlotsMutatedByCall = true
		changed = true
	}
	if !s.allSlotsMayHoldNonLocal {
		s.allSlotsMayHoldNonLocal = true
		changed = true
	}
	return changed
}

// markSlotMutatedByCall taints root and every local slot transitively
// reachable through pointer edges stored inside root (e.g. mutate(&q) where
// q=&p and p=&tmp can overwrite *q = &G, making loads from p non-local).
func (s *allocSummaryState) markSlotMutatedByCall(root ssa.ValueID) bool {
	if root == allocMultiRoot || root == ssa.NoValue {
		return s.markAllSlotsMutated()
	}
	changed := false
	queue := []ssa.ValueID{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if !s.slotHoldsNonLocal[cur] {
			s.slotHoldsNonLocal[cur] = true
			changed = true
		}
		if s.slotPointsToAll[cur] || s.allSlotsMayHoldLocal {
			if s.markAllSlotsMutated() {
				changed = true
			}
			continue
		}
		if s.slotEscapedToMutCall[cur] {
			continue
		}
		s.slotEscapedToMutCall[cur] = true
		changed = true
		queue = append(queue, s.slotPointsTo[cur]...)
	}
	return changed
}

func (s *allocSummaryState) addSlotEdge(dstRoot, targetRoot ssa.ValueID) bool {
	if dstRoot == allocMultiRoot || dstRoot == ssa.NoValue {
		if s.allSlotsMutatedByCall || anySlotTrue(s.slotEscapedToMutCall) {
			return s.markAllSlotsMutated()
		}
		return false
	}
	if targetRoot == allocMultiRoot || targetRoot == ssa.NoValue {
		changed := false
		if !s.slotPointsToAll[dstRoot] {
			s.slotPointsToAll[dstRoot] = true
			changed = true
		}
		if s.allSlotsMutatedByCall || s.slotEscapedToMutCall[dstRoot] {
			if s.markAllSlotsMutated() {
				changed = true
			}
		}
		return changed
	}
	if dstRoot == targetRoot {
		return false
	}
	if s.slotPointsTo == nil {
		s.slotPointsTo = make(map[ssa.ValueID][]ssa.ValueID)
	}
	if slices.Contains(s.slotPointsTo[dstRoot], targetRoot) {
		return false
	}
	s.slotPointsTo[dstRoot] = append(s.slotPointsTo[dstRoot], targetRoot)
	changed := true
	if s.allSlotsMutatedByCall || s.slotEscapedToMutCall[dstRoot] {
		s.markSlotMutatedByCall(targetRoot)
	}
	return changed
}

func (s *allocSummaryState) copySlotEdges(dstRoot, srcRoot ssa.ValueID) bool {
	if srcRoot == allocMultiRoot || srcRoot == ssa.NoValue || s.slotPointsToAll[srcRoot] {
		return s.addSlotEdge(dstRoot, allocMultiRoot)
	}
	changed := false
	for _, target := range s.slotPointsTo[srcRoot] {
		if s.addSlotEdge(dstRoot, target) {
			changed = true
		}
	}
	return changed
}

// argCanMutatePointers reports whether passing v to a mutable call could write
// a pointer value into v's root slot or into a sibling pointer field reachable
// through slotPointsTo[root]. Strictly scalar OpFieldAddr/OpIndexAddr/OpAlloc
// pointers (e.g. &s.n of *int) return false so mutating s.n does not taint
// sibling pointer fields in s.
func argCanMutatePointers(p *Package, v Value) bool {
	if !v.Valid() {
		return true
	}
	switch v.Op() {
	case OpFieldAddr, OpIndexAddr, OpAlloc:
		pt := v.Type()
		if !pt.Valid() || pt.Kind() != TypePointer {
			return true
		}
		return typeMayHoldPointer(p, pt.Elem())
	default:
		return true
	}
}

func typeMayHoldPointer(p *Package, t Type) bool {
	budget := 64
	return typeMayHoldPointerWalk(p, t, 0, &budget)
}

func typeMayHoldPointerWalk(p *Package, t Type, depth int, budget *int) bool {
	if !t.Valid() || depth > 8 || *budget <= 0 {
		return true
	}
	*budget--
	if t.HasPointers() {
		return true
	}
	switch t.Kind() {
	case TypeUintptr, TypeUnsafePtr, TypePointer, TypeInterface, TypeFunc, TypeMap, TypeChan, TypeSlice, TypeString:
		return true
	case TypeArray:
		return typeMayHoldPointerWalk(p, t.Elem(), depth+1, budget)
	case TypeStruct:
		for i := range t.NumFields() {
			if typeMayHoldPointerWalk(p, p.Type(t.Field(i).TypeID), depth+1, budget) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func callResultMayHoldPointer(p *Package, t Type) bool {
	if !t.Valid() {
		return true
	}
	if t.IsTuple() {
		for i := range t.NumTupleElems() {
			et := t.TupleElem(i)
			if !et.Valid() || et.Kind() == TypeMem || et.Kind() == TypeVoid {
				continue
			}
			if typeMayHoldPointer(p, et) {
				return true
			}
		}
		return false
	}
	if t.Kind() == TypeMem || t.Kind() == TypeVoid {
		return false
	}
	return typeMayHoldPointer(p, t)
}

// computeNoUnsafeParamMask returns a bitmask of scalar-pointer parameters of f
// proven by a strict fail-closed allowlist to never undergo unsafe/uintptr
// conversion, pointer arithmetic, address-taken local-slot aliasing, unknown
// calls (including internal/abi.NoEscape), aggregate/pointer extraction leaks,
// or escape. Any unrecognized op or compromised local slot clears the mask.
func computeNoUnsafeParamMask(p *Package, f Func, noUnsafeCallee map[string]uint64) uint64 {
	sig := f.Sig()
	nParams := min(sig.NumParams(), 64)
	if nParams == 0 {
		return 0
	}
	// Fast pre-check on parameter types before allocating per-value slices.
	var candidateMask uint64
	for idx := range nParams {
		pt := sig.Param(idx)
		if pt.Valid() && pt.Kind() == TypePointer && !typeMayHoldPointer(p, pt.Elem()) {
			candidateMask |= uint64(1) << idx
		}
	}
	if candidateMask == 0 {
		return 0
	}
	nVals := f.NumValues()
	if nVals == 0 {
		return 0
	}

	safeMask := candidateMask
	paramTaint := make([]uint64, nVals)
	localRoot := make([]ssa.ValueID, nVals)
	slotTaint := make([]uint64, nVals)
	badSlot := make([]bool, nVals)

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			v := f.Value(vid)
			switch v.Op() {
			case OpParam:
				if idx := int(v.AuxInt()); idx >= 0 && idx < nParams {
					bit := uint64(1) << idx
					if candidateMask&bit != 0 {
						paramTaint[vid] = bit
					}
				}
			case OpSelectN:
				if v.AuxInt() == 0 && v.Arg(0).Op() == OpAlloc {
					localRoot[vid] = vid
				}
			}
		}
	}

	for {
		changed := false
		failParam := func(m uint64) {
			if m != 0 && safeMask&m != 0 {
				safeMask &^= m
				changed = true
			}
		}
		compromiseSlot := func(id ssa.ValueID) {
			if r := localRoot[id]; r != ssa.NoValue {
				if !badSlot[r] {
					badSlot[r] = true
					changed = true
				}
				failParam(slotTaint[r])
			}
		}
		taintVal := func(vid ssa.ValueID, m uint64) {
			if m & ^paramTaint[vid] != 0 {
				paramTaint[vid] |= m
				changed = true
			}
		}
		failAllArgs := func(v Value) {
			for k := range v.NumArgs() {
				a := v.ArgID(k)
				failParam(paramTaint[a])
				compromiseSlot(a)
			}
		}

		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				vid := blk.ValueID(vi)
				v := f.Value(vid)
				switch v.Op() {
				case OpParam, OpInitMem, OpAlloc, OpConstNil, OpConstZero,
					OpConstInt, OpConstFloat, OpConstString, OpUndef, OpGlobalAddr, OpFuncAddr, OpClosureEnv:
					continue
				case OpNilCheck:
					if v.NumArgs() > 0 {
						a0 := v.ArgID(0)
						compromiseSlot(a0)
						taintVal(vid, paramTaint[a0])
					}
					for k := 1; k < v.NumArgs(); k++ {
						a := v.ArgID(k)
						failParam(paramTaint[a])
						compromiseSlot(a)
					}
				case OpCmpEQ, OpCmpNE:
					if typeMayHoldPointer(p, v.Type()) {
						failAllArgs(v)
						continue
					}
					for k := range v.NumArgs() {
						compromiseSlot(v.ArgID(k))
					}
				case OpLoad:
					if v.NumArgs() == 0 {
						continue
					}
					a0 := v.ArgID(0)
					if r := localRoot[a0]; r != ssa.NoValue {
						if badSlot[r] {
							failParam(slotTaint[r])
						}
						taintVal(vid, slotTaint[r])
					} else if typeMayHoldPointer(p, v.Type()) {
						// Loading a pointer or pointer-bearing aggregate through a
						// non-local/parameter pointer fails closed on that param.
						failParam(paramTaint[a0])
						taintVal(vid, paramTaint[a0])
					}
				case OpStore:
					if v.NumArgs() < 2 {
						failAllArgs(v)
						continue
					}
					dst := v.ArgID(0)
					val := v.ArgID(1)
					if localRoot[val] != ssa.NoValue {
						// Taking and storing a local slot's address compromises it.
						compromiseSlot(val)
						compromiseSlot(dst)
						failParam(paramTaint[dst] | paramTaint[val])
						continue
					}
					if r := localRoot[dst]; r != ssa.NoValue {
						if m := paramTaint[val]; m != 0 {
							if badSlot[r] {
								failParam(m)
							} else if m & ^slotTaint[r] != 0 {
								slotTaint[r] |= m
								changed = true
							}
						}
						continue
					}
					// Writing a plain untainted non-pointer scalar into *p is allowed.
					if !typeMayHoldPointer(p, f.Value(val).Type()) && paramTaint[val] == 0 {
						continue
					}
					failParam(paramTaint[dst] | paramTaint[val])
				case OpPhi:
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						compromiseSlot(a)
						taintVal(vid, paramTaint[a])
					}
				case OpMakeTuple:
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						compromiseSlot(a)
						taintVal(vid, paramTaint[a])
					}
				case OpSelectN:
					if v.IsMemory() || v.NumArgs() == 0 {
						continue
					}
					src := v.Arg(0)
					if src.Op() == OpAlloc && v.AuxInt() == 0 {
						continue
					}
					compromiseSlot(src.ID())
					if src.Op() == OpMakeTuple {
						if idx := int(v.AuxInt()); idx >= 0 && idx < src.NumArgs() {
							taintVal(vid, paramTaint[src.ArgID(idx)])
							continue
						}
					}
					taintVal(vid, paramTaint[src.ID()])
				case OpCall:
					// Strict allowlist: never exempt internal/abi.NoEscape or
					// unknown/external callees, never allow calls returning
					// pointers to take tainted params, and compromise any
					// local slot passed by address.
					calleeSafe, ok := noUnsafeCallee[v.SymName()]
					hasPtrRet := callResultMayHoldPointer(p, v.Type())
					for k := range v.NumArgs() {
						a := v.ArgID(k)
						compromiseSlot(a)
						if m := paramTaint[a]; m != 0 {
							if !ok || hasPtrRet || k >= 64 || calleeSafe&(1<<k) == 0 {
								failParam(m)
							}
						}
					}
				default:
					failAllArgs(v)
				}
			}
			for r := range blk.NumControls() {
				if ctrl := blk.Control(r); int(ctrl) < nVals {
					failParam(paramTaint[ctrl])
					compromiseSlot(ctrl)
				}
			}
		}
		if !changed || safeMask == 0 {
			break
		}
	}
	return safeMask
}
