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
	pushes []deferPushDesc,
	pushByVal map[ssa.ValueID]int,
	facts *ipa.ProgramFacts,
	localMaySusp map[string]bool,
) []deferEmbeddedLocal {
	if len(pushes) == 0 {
		return nil
	}
	wordSize := work.WordSize()

	// Exclude explicit named-result slots so recover() return-slot metadata stays exact.
	excluded := goir.ResultSlotExclusions(fn)
	useIdx := goir.BuildUseIndex(fn, rpo)
	users, usedInCtrl := useIdx.Users, useIdx.UsedInCtrl
	inCycle := computeCycleBlocks(fn, rpo)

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
			ptrID, memID := goir.FindAdjacentTupleProjs(b, pos, vid)
			if ptrID == ssa.NoValue || memID == ssa.NoValue || excluded[ptrID] || usedInCtrl[ptrID] {
				continue
			}
			ptrTID := fn.Value(ptrID).TypeID()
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
						if !goir.IsTupleWithTrailingMem(loadT) {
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

func isCrossPkgKnownNoRecover(pkg *goir.Package, facts *ipa.ProgramFacts, sym string) bool {
	if pkg == nil || facts == nil || sym == "" {
		return false
	}
	pp := pkg.PkgPath()
	if pp != "" && (strings.HasPrefix(sym, pp+".") || strings.HasPrefix(sym, "("+pp+".") || strings.HasPrefix(sym, "(*"+pp+".")) {
		return false
	}
	ff := facts.Func(sym)
	return ff.Reachable() && !ff.MayRecover()
}

// coroDeferMayRecover reports whether any deferred call in deferUnwindSym may
// directly invoke recover() (indirect or unknown external callees return true).
func coroDeferMayRecover(pkg *goir.Package, facts *ipa.ProgramFacts, deferUnwindSym string) bool {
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
				if !callee.Valid() || !callee.IsDefined() {
					if isCrossPkgKnownNoRecover(pkg, facts, sym) {
						continue
					}
					return true
				}
				if coroFuncHasRecover(callee) || callee.HasFeature(goir.FeatHasDefer) {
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
		case "runtime.gorecover", "runtime.gorecoverDefer", "runtime.ehRecoverDirect",
			"runtime.reflectcall", "runtime.reflectcall$resume",
			"runtime.rtReflectCallDispatch", "runtime.rtReflectCallDispatch$resume",
			"runtime.rtReflectCallDispatchWide", "runtime.rtReflectCallDispatchWide$resume",
			"runtime.rtReflectMakeFuncCall", "runtime.rtReflectMakeFuncResume",
			"runtime.rtWasmMakeFuncCall", "runtime.rtWasmMakeFuncResume",
			"runtime.rtWasmInvokeReflectCallback", "runtime.rtWasmCallInvoker4",
			"runtime.rtWasmReflectCallInvoke", "runtime.rtWasmReflectCallResume",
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
