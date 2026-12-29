package coro

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type deferEmbeddedLocal struct {
	allocID  ssa.ValueID
	ptrID    ssa.ValueID
	memID    ssa.ValueID
	elemTID  goir.TypeID
	ptrTID   goir.TypeID
	fieldIdx int // struct field index inside $deferState
}

// collectDeferEmbeddedLocals identifies non-loop local OpAlloc/OpHeapAlloc
// cells in fn whose address is used ONLY by whole loads/stores/MemZero/KeepAlive
// inside fn and as direct arguments to acyclic, non-suspending, non-escaping
// OpDeferPush targets. Embedding such locals directly as value fields inside
// $deferState (recomputing OpFieldAddr at each use and defer-drain site) keeps
// them on the native OS stack on the fast path and copies them inline into the
// coroutine frame on cold suspend with zero self-pointers.
func collectDeferEmbeddedLocals(
	work *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	succAdj [][]ssa.BlockID,
	pushes []deferPushDesc,
	pushByVal map[ssa.ValueID]int,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
) []deferEmbeddedLocal {
	if len(pushes) == 0 {
		return nil
	}
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	wordSize := work.WordSize()

	// Exclude explicit named-result slots so recover() return-slot metadata stays exact.
	excluded := make(map[ssa.ValueID]bool, fn.NumResultSlots()*2)
	for ri := range fn.NumResultSlots() {
		sid := fn.ResultSlot(ri)
		if sid == ssa.NoValue {
			continue
		}
		excluded[sid] = true
		if sv := fn.Value(sid); sv.Op() == goir.OpSelectN && sv.NumArgs() == 1 {
			excluded[sv.ArgID(0)] = true
		}
	}

	users := make([][]ssa.ValueID, nVals)
	usedInCtrl := make([]bool, nVals)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			for ai := range v.NumArgs() {
				if arg := v.ArgID(ai); arg != ssa.NoValue {
					users[arg] = append(users[arg], vid)
				}
			}
		}
		for ci := range b.NumControls() {
			if ctrl := b.Control(ci); ctrl != ssa.NoValue {
				usedInCtrl[ctrl] = true
			}
		}
	}

	// Precompute which reachable blocks lie on any CFG cycle (natural or irreducible).
	inCycle := make([]bool, nBlocks)
	visited := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, 16)
	for _, start := range rpo {
		clear(visited)
		queue = queue[:0]
		for _, succ := range succAdj[start] {
			if succ == start {
				inCycle[start] = true
				break
			}
			if !visited[succ] {
				visited[succ] = true
				queue = append(queue, succ)
			}
		}
		for head := 0; head < len(queue) && !inCycle[start]; head++ {
			cur := queue[head]
			for _, succ := range succAdj[cur] {
				if succ == start {
					inCycle[start] = true
					break
				}
				if !visited[succ] {
					visited[succ] = true
					queue = append(queue, succ)
				}
			}
		}
	}

	// Precompute per-defer-push eligibility (direct, non-closure, non-suspending, known escape).
	pushOK := make([]bool, len(pushes))
	pushEsc := make([]ipa.EscapeSummary, len(pushes))
	for i, d := range pushes {
		if d.symName == "" || d.isClosureCall {
			continue
		}
		if lookupLocalOrFactMaySuspend(work, facts, localMaySusp, d.symName) {
			continue
		}
		es := lookupFuncEscape(work, facts, d.symName)
		if !es.Known() {
			continue
		}
		pushOK[i] = true
		pushEsc[i] = es
	}

	var cands []deferEmbeddedLocal
	for _, bid := range rpo {
		if inCycle[bid] {
			continue
		}
		b := fn.Block(bid)
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if (v.Op() != goir.OpAlloc && v.Op() != goir.OpHeapAlloc) || !v.Type().IsTuple() || excluded[vid] || usedInCtrl[vid] {
				continue
			}
			var ptrID, memID ssa.ValueID
			var ptrTID goir.TypeID
			for j := pos + 1; j < b.NumValues(); j++ {
				sv := b.Value(j)
				if sv.Op() != goir.OpSelectN || sv.NumArgs() != 1 || sv.ArgID(0) != vid {
					break
				}
				if sv.IsMemory() {
					memID = sv.ID()
				} else if sv.AuxInt() == 0 {
					ptrID = sv.ID()
					ptrTID = sv.TypeID()
				}
			}
			if ptrID == ssa.NoValue || memID == ssa.NoValue || excluded[ptrID] || usedInCtrl[ptrID] {
				continue
			}
			onlyProj := true
			for _, uid := range users[vid] {
				if uid != ptrID && uid != memID {
					onlyProj = false
					break
				}
			}
			if !onlyProj {
				continue
			}

			ptrT := work.Type(ptrTID)
			if !ptrT.Valid() || ptrT.Kind() != goir.TypePointer {
				continue
			}
			elemT := ptrT.Elem()
			if !elemT.Valid() || elemT.Size() <= 0 || elemT.Size() > CoroCursorMaxRetBytes ||
				elemT.Align() > CFrameMaxAlign || elemT.Align() > wordSize || isLargeAggregateSlot(elemT) {
				continue
			}

			valid := true
			hasDeferUse := false
			for _, uid := range users[ptrID] {
				uv := fn.Value(uid)
				switch uv.Op() {
				case goir.OpStore:
					if uv.NumArgs() != 2 || uv.ArgID(0) != ptrID || uv.ArgID(1) == ptrID || !uv.Arg(1).Type().Identical(elemT) {
						valid = false
					}
				case goir.OpMemZero, goir.OpKeepAlive:
					if uv.NumArgs() != 1 || uv.ArgID(0) != ptrID {
						valid = false
					}
				case goir.OpLoad:
					if uv.NumArgs() != 1 || uv.ArgID(0) != ptrID {
						valid = false
						break
					}
					loadT := uv.Type()
					if loadT.IsTuple() {
						if loadT.NumTupleElems() < 2 || !loadT.TupleElem(loadT.NumTupleElems()-1).IsMemory() {
							valid = false
							break
						}
						loadT = loadT.TupleElem(0)
					}
					if !loadT.Identical(elemT) {
						valid = false
					}
				case goir.OpDeferPush:
					pIdx, ok := pushByVal[uid]
					if !ok || !pushOK[pIdx] {
						valid = false
						break
					}
					matched := false
					for ai := range uv.NumArgs() {
						if uv.ArgID(ai) != ptrID {
							continue
						}
						matched = true
						if pushEsc[pIdx].ParamEscapes(ai) {
							valid = false
							break
						}
					}
					if !matched {
						valid = false
					} else {
						hasDeferUse = true
					}
				default:
					valid = false
				}
				if !valid {
					break
				}
			}
			if !valid || !hasDeferUse {
				continue
			}
			cands = append(cands, deferEmbeddedLocal{
				allocID: vid,
				ptrID:   ptrID,
				memID:   memID,
				elemTID: elemT.ID(),
				ptrTID:  ptrTID,
			})
		}
	}
	if len(cands) == 0 {
		return nil
	}

	// Greedily accept candidates in deterministic RPO order while keeping the
	// resulting $deferState struct size <= CoroCursorMaxRetBytes (64B) so it
	// remains eligible for zero-alloc inline embedding in F$frame.
	accepted := make([]deferEmbeddedLocal, 0, len(cands))
	acceptedSet := make(map[ssa.ValueID]bool, len(cands))
	for _, cand := range cands {
		acceptedSet[cand.ptrID] = true
		if estimateDeferStateSize(work, fn, pushes, accepted, cand, acceptedSet) <= CoroCursorMaxRetBytes {
			accepted = append(accepted, cand)
		} else {
			delete(acceptedSet, cand.ptrID)
		}
	}
	return accepted
}

func estimateDeferStateSize(
	work *goir.Package,
	fn goir.Func,
	pushes []deferPushDesc,
	existing []deferEmbeddedLocal,
	extra deferEmbeddedLocal,
	embeddedPtrs map[ssa.ValueID]bool,
) int64 {
	var off, maxAlign int64
	addField := func(sz, al int64) {
		if al < 1 {
			al = 1
		}
		if al > maxAlign {
			maxAlign = al
		}
		off = (off + al - 1) &^ (al - 1)
		off += sz
	}
	nMaskWords := (len(pushes) + 63) / 64
	for range nMaskWords {
		addField(8, 8)
	}
	for _, d := range pushes {
		dv := fn.Value(d.val)
		for j, z := range d.argZeroSized {
			if z || embeddedPtrs[dv.ArgID(j)] {
				continue
			}
			at := work.Type(d.argTypes[j])
			addField(at.Size(), at.Align())
		}
	}
	for _, el := range existing {
		et := work.Type(el.elemTID)
		addField(et.Size(), et.Align())
	}
	et := work.Type(extra.elemTID)
	addField(et.Size(), et.Align())
	if maxAlign > 1 {
		off = (off + maxAlign - 1) &^ (maxAlign - 1)
	}
	return off
}

// coroDeferMayRecover reports whether any deferred call in deferUnwindSym may
// directly invoke recover() (indirect or external callees return true).
func coroDeferMayRecover(pkg *goir.Package, deferUnwindSym string) bool {
	if pkg == nil || deferUnwindSym == "" {
		return true
	}
	unw := pkg.Func(deferUnwindSym)
	if !unw.Valid() || !unw.IsDefined() {
		return true
	}
	for bi := range unw.NumBlocks() {
		b := unw.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpCallIndirect, goir.OpIfaceCall:
				return true
			case goir.OpCall:
				sym := v.SymName()
				if sym == deferUnwindSym || isKnownNoRecoverDeferSym(sym) {
					continue
				}
				if strings.HasSuffix(sym, ".$deferChain") {
					return true
				}
				callee := pkg.Func(sym)
				if !callee.Valid() || !callee.IsDefined() || coroFuncHasRecover(callee) || callee.HasFeature(goir.FeatHasDefer) {
					return true
				}
			}
		}
	}
	return false
}

func isKnownNoRecoverDeferSym(sym string) bool {
	if strings.HasPrefix(sym, "runtime.") {
		switch sym {
		case "runtime.gorecover", "runtime.gorecoverDefer", "runtime.ehRecoverDirect", "runtime.ehWinRecoverDirect",
			"runtime.reflectcall", "runtime.reflectcall$resume",
			"runtime.rtReflectCallDispatch", "runtime.rtReflectCallDispatch$resume",
			"runtime.rtReflectMakeFuncCall", "runtime.rtReflectMakeFuncResume",
			"runtime.rtCallRawFn4":
			return false
		}
		return true
	}
	if strings.HasPrefix(sym, "sync.") || strings.HasPrefix(sym, "(*sync.") {
		return strings.HasSuffix(sym, ").Lock") || strings.HasSuffix(sym, ").Unlock") ||
			strings.HasSuffix(sym, ").RLock") || strings.HasSuffix(sym, ").RUnlock") ||
			strings.HasSuffix(sym, ").Add") || strings.HasSuffix(sym, ").Done")
	}
	if strings.HasPrefix(sym, "sync/atomic.") || strings.HasPrefix(sym, "(*sync/atomic.") {
		return true
	}
	return false
}

func coroFuncHasRecover(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpRecover {
				return true
			}
		}
	}
	return false
}
