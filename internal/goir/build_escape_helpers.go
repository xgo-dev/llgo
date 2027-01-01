package goir

import "github.com/xgo-dev/llgo/internal/ssa"

// IsPointerArithUintptr reports whether a ptr->uintptr OpConvert vid flows
// exclusively through integer add/sub offset arithmetic and comparisons into
// pointer reconstructions (`unsafe.Pointer(uintptr(p) + off)`), without ever
// leaking the raw uintptr to memory, calls, phis, returns, or switches.
// When true, reconstructed lists every OpConvert back to pointer/unsafe.Pointer
// so callers can propagate pointer provenance and value flow through them.
func IsPointerArithUintptr(fn Func, vid ssa.ValueID, users [][]ssa.ValueID) (reconstructed []ssa.ValueID, ok bool) {
	if int(vid) >= len(users) {
		return nil, false
	}
	seen := make(map[ssa.ValueID]bool, 8)
	queue := []ssa.ValueID{vid}
	seen[vid] = true
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for _, uid := range users[cur] {
			uv := fn.Value(uid)
			switch uv.Op() {
			case OpCmpEQ, OpCmpNE, OpCmpLT, OpCmpLE, OpCmpGT, OpCmpGE:
				// Pure comparison produces bool; address does not escape.
			case OpAdd, OpSub:
				rt := uv.Type()
				if !rt.Valid() || rt.HasAnyPointer() {
					return nil, false
				}
				if !seen[uid] {
					seen[uid] = true
					queue = append(queue, uid)
				}
			case OpConvert:
				rt := uv.Type()
				if rt.IsTuple() && rt.NumTupleElems() > 0 {
					rt = rt.TupleElem(0)
				}
				if !rt.Valid() {
					return nil, false
				}
				if rt.Kind() == TypeUnsafePtr || rt.Kind() == TypePointer {
					reconstructed = append(reconstructed, uid)
					continue
				}
				if rt.HasAnyPointer() {
					return nil, false
				}
				if !seen[uid] {
					seen[uid] = true
					queue = append(queue, uid)
				}
			default:
				return nil, false
			}
		}
	}
	if len(reconstructed) == 0 {
		return nil, false
	}
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		if blk.Kind() == BlockRet || blk.Kind() == BlockExit || blk.Kind() == BlockSwitch {
			for ci := range blk.NumControls() {
				if seen[blk.Control(ci)] {
					return nil, false
				}
			}
		}
	}
	return reconstructed, true
}

// isLocalCallOnlyClosure reports whether an OpMakeClosure value cloID is
// consumed exclusively as the callee (arg 0) of OpDeferPush or OpCallIndirect
// in f, never escaping as a first-class function value.
func isLocalCallOnlyClosure(f Func, cloID ssa.ValueID, users [][]ssa.ValueID) bool {
	if int(cloID) >= len(users) {
		return false
	}
	cloV := f.Value(cloID)
	if !cloV.Valid() || cloV.Op() != OpMakeClosure || cloV.SymName() == "" {
		return false
	}
	cloVal := cloID
	if cloV.Type().IsTuple() {
		cloVal = ssa.NoValue
		for _, u := range users[cloID] {
			uv := f.Value(u)
			if uv.Op() == OpSelectN && uv.IsMemory() {
				continue
			}
			if uv.Op() == OpSelectN && uv.AuxInt() == 0 && cloVal == ssa.NoValue {
				cloVal = u
				continue
			}
			return false
		}
		if cloVal == ssa.NoValue {
			return false
		}
	}
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for ci := range blk.NumControls() {
			if c := blk.Control(ci); c == cloID || c == cloVal {
				return false
			}
		}
	}
	if int(cloVal) >= len(users) || len(users[cloVal]) == 0 {
		return false
	}
	for _, u := range users[cloVal] {
		uv := f.Value(u)
		if uv.Op() != OpDeferPush && uv.Op() != OpCallIndirect {
			return false
		}
		if uv.NumArgs() < 1 || uv.ArgID(0) != cloVal {
			return false
		}
		for ai := 1; ai < uv.NumArgs(); ai++ {
			if uv.ArgID(ai) == cloVal {
				return false
			}
		}
	}
	return true
}

// resolveLocalClosureVal unwraps a direct OpMakeClosure (or its OpSelectN(0)
// projection) and returns its closure instruction ID and target symbol.
func resolveLocalClosureVal(f Func, valID ssa.ValueID) (ssa.ValueID, string, bool) {
	v := f.Value(valID)
	if !v.Valid() {
		return ssa.NoValue, "", false
	}
	if v.Op() == OpSelectN && !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
		v = v.Arg(0)
	}
	if v.Op() == OpMakeClosure && v.SymName() != "" {
		return v.ID(), v.SymName(), true
	}
	return ssa.NoValue, "", false
}

// collectLocalEscapeDeps appends intra-package OpMakeClosure and OpDeferPush
// target symbols defined in idxBySym so refinePkgLocalEscapes analyzes local
// closure literals and deferred callees before their enclosing functions.
func collectLocalEscapeDeps(f Func, idxBySym map[string]int) []int {
	if !f.Valid() || !f.IsDefined() {
		return nil
	}
	var out []int
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() != OpMakeClosure && v.Op() != OpDeferPush {
				continue
			}
			if sym := v.SymName(); sym != "" {
				if ci, ok := idxBySym[sym]; ok {
					out = append(out, ci)
				}
			}
		}
	}
	return out
}

func trimZeroMasks(masks []uint64) []uint64 {
	end := len(masks)
	for end > 0 && masks[end-1] == 0 {
		end--
	}
	if end == 0 {
		return nil
	}
	return masks[:end]
}
