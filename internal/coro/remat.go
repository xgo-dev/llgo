package coro

import (
	"fmt"
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// isBackendGCPtrType reports whether t is a true GC pointer-bearing type traced
// by Stage 6 / LLVM GC stack roots. Crucially, goir.TypeUintptr returns false
// even under PolicyUintptrEscapes because uintptr lowers to an integer register
// and is NOT traced across synchronous runtime.GC() calls between suspends.
func isBackendGCPtrType(t goir.Type) bool {
	return t.Valid() && t.HasPointers()
}

// typeContainsUintptr reports whether t is or contains a goir.TypeUintptr field.
func typeContainsUintptr(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	switch t.Kind() {
	case goir.TypeUintptr:
		return true
	case goir.TypeArray:
		return t.ArrayLen() > 0 && typeContainsUintptr(t.Elem())
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if typeContainsUintptr(t.FieldType(i)) {
				return true
			}
		}
	}
	return false
}

// typeHasFramePtrs reports whether a coroutine frame slot of type t must be
// placed in the GC-scanned pointer prefix of FrameLayout. Under
// PolicyUintptrEscapes, TypeUintptr values/fields are conservatively scanned.
func typeHasFramePtrs(t goir.Type, uintptrEscapes bool) bool {
	if !t.Valid() {
		return false
	}
	if t.HasPointers() {
		return true
	}
	return uintptrEscapes && typeContainsUintptr(t)
}

// visitFramePtrWords invokes visit(wordIdx) for every pointer-bearing word in a
// value of type t placed at byte offset baseOffset, treating TypeUintptr words
// as pointer-bearing when uintptrEscapes is true.
func visitFramePtrWords(t goir.Type, baseOffset, wordSize int64, uintptrEscapes bool, visit func(wordIdx int64)) {
	if !t.Valid() || wordSize <= 0 {
		return
	}
	if !uintptrEscapes {
		goir.VisitPtrWords(t, baseOffset, wordSize, visit)
		return
	}
	switch t.Kind() {
	case goir.TypeUintptr, goir.TypePointer, goir.TypeUnsafePtr,
		goir.TypeMap, goir.TypeChan, goir.TypeString, goir.TypeSlice:
		visit(baseOffset / wordSize)
	case goir.TypeFunc:
		if !t.IsNativeFunc() {
			visit(baseOffset / wordSize)
		}
	case goir.TypeInterface:
		// Interfaces are {itable/type, data}; both words can point to heap data
		// (or static type descriptors ignored by the GC). Match goir.VisitPtrWords.
		goir.VisitPtrWords(t, baseOffset, wordSize, visit)
	case goir.TypeArray:
		elem := t.Elem()
		if !typeHasFramePtrs(elem, true) {
			return
		}
		elemSz := elem.Size()
		for i := range t.ArrayLen() {
			visitFramePtrWords(elem, baseOffset+i*elemSz, wordSize, true, visit)
		}
	case goir.TypeStruct:
		for i := range t.NumFields() {
			ft := t.FieldType(i)
			if typeHasFramePtrs(ft, true) {
				visitFramePtrWords(ft, baseOffset+t.Field(i).Offset, wordSize, true, visit)
			}
		}
	}
}

// trailingNonPtrBytes returns the number of non-pointer bytes at the tail of a
// pointer-bearing frame slot of type t (e.g. 0 for *T, 8 for string, 16 for []T).
// Ordering pointer slots with smallest trailingNonPtr first shrinks PtrData!
func trailingNonPtrBytes(t goir.Type, size, wordSize int64, uintptrEscapes bool, singlePtr bool) int64 {
	if singlePtr || size <= wordSize {
		return 0
	}
	lastWord := int64(-1)
	visitFramePtrWords(t, 0, wordSize, uintptrEscapes, func(w int64) {
		if w > lastWord {
			lastWord = w
		}
	})
	if lastWord < 0 {
		return size
	}
	ptrEnd := (lastWord + 1) * wordSize
	if ptrEnd >= size {
		return 0
	}
	return size - ptrEnd
}

// isAddrChainRematOp reports whether v is a 1-base pointer-preserving address
// derivation step (OpFieldAddr, OpPtrAdd with constant offset, or GC-ptr ->
// GC-ptr OpConvert) that preserves GC reachability of its base object.
// NEVER rematerializes a backend-traced GC pointer from uintptr!
func isAddrChainRematOp(v goir.Value) (base ssa.ValueID, ok bool) {
	if !v.Valid() || v.IsMemory() || v.MemoryArg() != ssa.NoValue {
		return ssa.NoValue, false
	}
	switch v.Op() {
	case goir.OpFieldAddr:
		if v.NumArgs() == 1 && isBackendGCPtrType(v.Type()) && isBackendGCPtrType(v.Arg(0).Type()) {
			return v.ArgID(0), true
		}
	case goir.OpPtrAdd:
		if v.NumArgs() == 2 && v.Arg(1).Op() == goir.OpConstInt &&
			isBackendGCPtrType(v.Type()) && isBackendGCPtrType(v.Arg(0).Type()) {
			return v.ArgID(0), true
		}
	case goir.OpConvert:
		if isPureConvertOp(v) && v.NumArgs() == 1 &&
			isBackendGCPtrType(v.Type()) && isBackendGCPtrType(v.Arg(0).Type()) {
			return v.ArgID(0), true
		}
	}
	return ssa.NoValue, false
}

// isCondRematExprStep reports whether v is a strictly pure, non-trapping,
// non-memory-reading expression eligible for bounded-depth rematerialization.
// CRITICAL GC SOUNDNESS: OpLoad and all memory/side-effect ops are strictly
// rejected, and non-GC-ptr -> GC-ptr OpConvert (including uintptr ->
// unsafe.Pointer / *T under PolicyUintptrEscapes) is strictly rejected!
func isCondRematExprStep(v goir.Value) bool {
	if !isPureNonTrappingOp(v) || v.NumArgs() == 0 {
		return false
	}
	if v.Op() == goir.OpConvert {
		if isBackendGCPtrType(v.Type()) && !isBackendGCPtrType(v.Arg(0).Type()) {
			return false
		}
		return true
	}
	switch v.Op() {
	case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
		goir.OpSlicePtr, goir.OpSliceLen, goir.OpSliceCap,
		goir.OpStringPtr, goir.OpStringLen,
		goir.OpIfaceData, goir.OpIfaceType,
		goir.OpClosureEnv,
		goir.OpAdd, goir.OpSub, goir.OpMul, goir.OpNeg,
		goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot, goir.OpNot,
		goir.OpShl, goir.OpShr,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE:
		return true
	}
	return false
}

// pruneCondRemat trims unnecessary per-site frame spills via two GC-sound phases:
//   - Phase 1 (Address-chain base consolidation): rematerializes 0-leaf address
//     chains off globals/constants, and consolidates >= 2 live address
//     derivations off the same single-word GC pointer base (or >= 1 when base
//     is already live at this site) into a single base spill.
//   - Phase 2 (Bounded-depth <= 3 pure expression remat): rematerializes pure
//     projections, safe conversions, and pure scalar ops whose leaves (<= 4)
//     are already spilled at this site or unconditionally rematerializable,
//     without EVER pulling a new pointer into this site's live set or
//     rematerializing a GC pointer from uintptr.
func pruneCondRemat(
	fn goir.Func,
	dt *ssa.DomTree,
	siteBlock ssa.BlockID,
	rawLive bitvec.BitVec,
	uncondRemat map[ssa.ValueID]bool,
	isTracked func(ssa.ValueID) bool,
	wordSize int64,
	allowNewBase func(ssa.ValueID) bool,
) (spilled []ssa.ValueID, remat []ssa.ValueID) {
	kept := bitvec.New(rawLive.N)
	kept.Copy(rawLive)

	rematSet := make(map[ssa.ValueID]bool)
	pinned := make(map[ssa.ValueID]bool)

	// Phase 1: Pointer-preserving address derivation chains (up to depth 8).
	// Stop as soon as a step hits an already-live base in kept so we never
	// jump past a live intermediate pointer (e.g. &m.mu) to a dead ancestor (m).
	type addrChain struct {
		vid   ssa.ValueID
		base  ssa.ValueID
		steps []ssa.ValueID // all intermediate + terminal chain nodes
	}
	byBase := make(map[ssa.ValueID][]addrChain)
	var baseOrder []ssa.ValueID

	for u := rawLive.Next(0); u >= 0; u = rawLive.Next(u + 1) {
		vid := ssa.ValueID(u)
		var steps []ssa.ValueID
		cur := vid
		for len(steps) < 8 {
			base, ok := isAddrChainRematOp(fn.Value(cur))
			if !ok {
				break
			}
			steps = append(steps, cur)
			cur = base
			if uncondRemat[cur] || kept.Get(int32(cur)) {
				break
			}
		}
		if len(steps) == 0 || cur == vid {
			continue
		}
		if uncondRemat[cur] {
			// Chain anchored on a global/func addr or constant -> 0 frame slots!
			for _, st := range steps {
				rematSet[st] = true
			}
			kept.Unset(int32(vid))
			continue
		}
		if !isTracked(cur) {
			continue
		}
		curV := fn.Value(cur)
		if !isSingleWordGCPtr(curV.Type(), wordSize) {
			continue
		}
		if dt != nil && !dt.Dominates(curV.BlockID(), siteBlock) {
			continue
		}
		if _, exists := byBase[cur]; !exists {
			baseOrder = append(baseOrder, cur)
		}
		byBase[cur] = append(byBase[cur], addrChain{
			vid:   vid,
			base:  cur,
			steps: steps,
		})
	}

	for _, base := range baseOrder {
		chains := byBase[base]
		baseAlreadyLive := kept.Get(int32(base))
		// Spill base once if it is already live OR (when allowed by cross-site
		// resume availability) shared by >= 2 derived addrs!
		if !baseAlreadyLive && (len(chains) < 2 || !allowNewBase(base)) {
			continue
		}
		kept.Set(int32(base))
		pinned[base] = true
		for _, ch := range chains {
			for _, st := range ch.steps {
				rematSet[st] = true
			}
			if ch.vid != base {
				kept.Unset(int32(ch.vid))
			}
		}
	}

	// Phase 2: Bounded-depth (<= 3, <= 4 leaves) pure expression remat.
	// Only uses leaves ALREADY in kept (never pulls new pointers into kept!).
	const (
		maxRematDepth  = 3
		maxRematLeaves = 4
	)
	var collectTree func(cur ssa.ValueID, depth int, leaves *[]ssa.ValueID, nodes *[]ssa.ValueID) bool
	collectTree = func(cur ssa.ValueID, depth int, leaves *[]ssa.ValueID, nodes *[]ssa.ValueID) bool {
		if uncondRemat[cur] {
			return true
		}
		if rematSet[cur] {
			return true
		}
		v := fn.Value(cur)
		if !v.Valid() || v.IsMemory() {
			return false
		}
		t := v.Type()
		if !t.Valid() || t.IsTuple() || t.Kind() == goir.TypeVoid {
			return false
		}
		if t.Size() == 0 {
			return true
		}
		if depth > 0 && kept.Get(int32(cur)) {
			*leaves = append(*leaves, cur)
			return len(*leaves) <= maxRematLeaves
		}
		if depth >= maxRematDepth || !isCondRematExprStep(v) {
			return false
		}
		for ai := range v.NumArgs() {
			if !collectTree(v.ArgID(ai), depth+1, leaves, nodes) {
				return false
			}
		}
		*nodes = append(*nodes, cur)
		return true
	}

	var candidates []ssa.ValueID
	for u := kept.Next(0); u >= 0; u = kept.Next(u + 1) {
		vid := ssa.ValueID(u)
		if !pinned[vid] && isCondRematExprStep(fn.Value(vid)) {
			candidates = append(candidates, vid)
		}
	}

	changed := true
	for changed {
		changed = false
		for _, vid := range candidates {
			if rematSet[vid] || pinned[vid] || !kept.Get(int32(vid)) {
				continue
			}
			var leaves []ssa.ValueID
			var nodes []ssa.ValueID
			if !collectTree(vid, 0, &leaves, &nodes) {
				continue
			}
			for _, lf := range leaves {
				pinned[lf] = true
			}
			for _, nd := range nodes {
				rematSet[nd] = true
			}
			kept.Unset(int32(vid))
			changed = true
		}
	}

	for u := kept.Next(0); u >= 0; u = kept.Next(u + 1) {
		spilled = append(spilled, ssa.ValueID(u))
	}
	remat = topoSortRemat(fn, rematSet)
	return spilled, remat
}

func topoSortRemat(fn goir.Func, rematSet map[ssa.ValueID]bool) []ssa.ValueID {
	if len(rematSet) == 0 {
		return nil
	}
	keys := make([]ssa.ValueID, 0, len(rematSet))
	for vid := range rematSet {
		keys = append(keys, vid)
	}
	slices.Sort(keys)

	visited := make(map[ssa.ValueID]bool, len(keys))
	out := make([]ssa.ValueID, 0, len(keys))
	var visit func(vid ssa.ValueID)
	visit = func(vid ssa.ValueID) {
		if visited[vid] {
			return
		}
		visited[vid] = true
		v := fn.Value(vid)
		for ai := range v.NumArgs() {
			arg := v.ArgID(ai)
			if rematSet[arg] {
				visit(arg)
			}
		}
		out = append(out, vid)
	}
	for _, k := range keys {
		visit(k)
	}
	return out
}

// verifyFrameLayout validates all structural, pointer-first packing, exact GC
// PtrData/PtrBitmap, and rematerialization soundness invariants on plan.
func verifyFrameLayout(fn goir.Func, plan *funcPlan) error {
	if plan == nil || plan.layout == nil {
		return nil
	}
	fl := plan.layout
	ws := fl.ABI.WordSize
	if fl.HeaderBytes != fl.ABI.HeaderSize || fl.Size < fl.HeaderBytes || fl.Align <= 0 || fl.Size%fl.Align != 0 {
		return fmt.Errorf("coro verify %s: invalid size=%d align=%d hdr=%d", fn.Sym(), fl.Size, fl.Align, fl.HeaderBytes)
	}
	if fl.PtrData < ws || fl.PtrData > fl.Size || fl.PtrData%ws != 0 {
		return fmt.Errorf("coro verify %s: invalid PtrData=%d (Size=%d ws=%d)", fn.Sym(), fl.PtrData, fl.Size, ws)
	}

	uintptrEscapes := fn.HasUintptrEscapes()
	seenScalar := false
	maxWords := fl.Size / ws
	wantWords := make([]bool, maxWords)
	wantWords[0] = true // Child @0

	prevEnd := fl.HeaderBytes
	for i, sl := range fl.Slots {
		if sl.Offset < prevEnd || sl.Size <= 0 || sl.Align <= 0 || sl.Offset%sl.Align != 0 {
			return fmt.Errorf("coro verify %s: slot %d invalid off=%d size=%d align=%d prevEnd=%d",
				fn.Sym(), i, sl.Offset, sl.Size, sl.Align, prevEnd)
		}
		if sl.Offset+sl.Size > fl.Size {
			return fmt.Errorf("coro verify %s: slot %d exceeds frame Size=%d", fn.Sym(), i, fl.Size)
		}
		prevEnd = sl.Offset + sl.Size

		if sl.hasPtr {
			if seenScalar {
				return fmt.Errorf("coro verify %s: pointer slot %d placed after scalar slot", fn.Sym(), i)
			}
			if sl.Offset >= fl.PtrData {
				return fmt.Errorf("coro verify %s: pointer slot %d off=%d >= PtrData=%d", fn.Sym(), i, sl.Offset, fl.PtrData)
			}
			if (plan.slotCast[i] == slotCastValueConvert && isSingleWordGCPtr(sl.Type, ws)) || plan.slotCast[i] == slotCastHeapBox {
				wantWords[sl.Offset/ws] = true
			} else {
				visitFramePtrWords(sl.Type, sl.Offset, ws, uintptrEscapes, func(w int64) {
					wantWords[w] = true
				})
			}
		} else {
			seenScalar = true
			if sl.Offset < fl.PtrData {
				return fmt.Errorf("coro verify %s: scalar slot %d off=%d < PtrData=%d", fn.Sym(), i, sl.Offset, fl.PtrData)
			}
		}
	}

	wantMaxWord := int64(0)
	for w := maxWords - 1; w >= 0; w-- {
		if wantWords[w] {
			wantMaxWord = w
			break
		}
	}
	wantPtrData := (wantMaxWord + 1) * ws
	if fl.PtrData != wantPtrData {
		return fmt.Errorf("coro verify %s: PtrData=%d, want exact %d", fn.Sym(), fl.PtrData, wantPtrData)
	}
	for w := int64(0); w <= wantMaxWord; w++ {
		if fl.HasPtrAtWord(int(w)) != wantWords[w] {
			return fmt.Errorf("coro verify %s: PtrBitmap word %d = %v, want %v", fn.Sym(), w, fl.HasPtrAtWord(int(w)), wantWords[w])
		}
	}

	// Verify remat soundness across every suspend site.
	for si, s := range plan.sites {
		for _, rv := range s.rematValues {
			v := fn.Value(rv)
			if v.Op() == goir.OpLoad || v.IsMemory() || v.MemoryArg() != ssa.NoValue {
				return fmt.Errorf("coro verify %s: site %d unsound remat of memory/side-effect %s (%s)", fn.Sym(), si, rv, v.Op())
			}
			if v.Op() == goir.OpConvert && isBackendGCPtrType(v.Type()) && (v.NumArgs() < 1 || !isBackendGCPtrType(v.Arg(0).Type())) {
				return fmt.Errorf("coro verify %s: site %d unsound remat of non-ptr->GC-ptr OpConvert %s", fn.Sym(), si, rv)
			}
		}
	}
	return nil
}

// verifyLoweredCoroFrameStores is a fail-closed post-lowering check verifying
// that no OpStore to a coroutine frame field (header, pointer slot, scalar
// slot, or sunk dstack anchor) can receive OpUndef directly or through
// OpPhi/OpConvert/OpSelectN/OpMakeTuple plumbing.
func verifyLoweredCoroFrameStores(fn goir.Func, framePtrTID goir.TypeID) error {
	if !fn.Valid() || !fn.IsDefined() || framePtrTID == 0 {
		return nil
	}
	numVals := fn.NumValues()
	// tri-state memo: 0 = unvisited, 1 = visiting/clean, 2 = clean verified
	clean := make([]uint8, numVals+1)
	var findUndef func(vid ssa.ValueID) ssa.ValueID
	findUndef = func(vid ssa.ValueID) ssa.ValueID {
		if vid == ssa.NoValue || int(vid) >= len(clean) {
			return ssa.NoValue
		}
		if clean[vid] != 0 {
			return ssa.NoValue
		}
		clean[vid] = 1
		v := fn.Value(vid)
		switch v.Op() {
		case goir.OpUndef:
			return vid
		case goir.OpPhi, goir.OpConvert, goir.OpSelectN, goir.OpMakeTuple:
			for i := range v.NumArgs() {
				if u := findUndef(v.ArgID(i)); u != ssa.NoValue {
					return u
				}
			}
		}
		clean[vid] = 2
		return ssa.NoValue
	}

	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpStore || v.NumArgs() < 2 {
				continue
			}
			dst := fn.Value(v.ArgID(0))
			if dst.Op() != goir.OpFieldAddr || dst.NumArgs() < 1 {
				continue
			}
			base := fn.Value(dst.ArgID(0))
			if base.TypeID() != framePtrTID {
				continue
			}
			if u := findUndef(v.ArgID(1)); u != ssa.NoValue {
				return fmt.Errorf("coro verify %s: OpUndef (%s) reaches coroutine frame store %s (field %d)",
					fn.Sym(), u, vid, dst.AuxInt())
			}
		}
	}
	return nil
}
