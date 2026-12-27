package llvmfmv

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type rewriteResult struct {
	valID     ssa.ValueID
	invCallID ssa.ValueID
	retSlot   ssa.ValueID
}

type instRewriter func(cgu *lir.CGU, dst *lir.Func, b ssa.BlockID, orig *lir.Value, valMap []ssa.ValueID, isInvoke bool) (rewriteResult, bool)

// cloneFuncFolded clones src into a fresh detached *lir.Func bound to cgu,
// folding CPU feature query calls in foldMap to constant booleans, pruning
// provably dead branches and trimming OpPhi predecessors accordingly.
func cloneFuncFolded(
	cgu *lir.CGU,
	src *lir.Func,
	newSym string,
	extraFeatures string,
	foldMap map[string]bool,
	rewrite instRewriter,
) *lir.Func {
	spec := src.Spec
	spec.Sym = newSym
	spec.Linkage = lir.LinkInternal
	spec.Vis = lir.VisHidden
	spec.Attr |= lir.AttrNoInline
	spec.Section = lir.SectionAttr{}
	spec.Platform.TargetFeatures = mergeFeatureStrings(spec.Platform.TargetFeatures, extraFeatures)

	dst := cgu.NewDetachedFunc(spec)
	nBlocks := src.NumBlocks()
	nVals := src.NumValues()
	if nBlocks == 0 {
		return dst
	}

	// Step 1: Propagate constant booleans induced by foldMap across src.
	constBool := make([]int8, nVals) // 0=unknown, 1=false, 2=true
	if len(foldMap) > 0 {
		propagateFoldedBools(src, foldMap, constBool)
	}

	// Step 2: Compute reachable blocks & surviving edges under folded branches.
	reachable := make([]bool, nBlocks)
	reachable[0] = true
	order := make([]ssa.BlockID, 0, nBlocks)
	order = append(order, 0)
	for head := 0; head < len(order); head++ {
		bid := order[head]
		b := src.Block(bid)
		for _, succ := range foldedSuccs(b, constBool) {
			if !reachable[succ] {
				reachable[succ] = true
				order = append(order, succ)
			}
		}
	}

	// Assign dense destination BlockIDs in RPO-friendly reachable order.
	blkMap := make([]ssa.BlockID, nBlocks)
	for i := range blkMap {
		blkMap[i] = ^ssa.BlockID(0)
	}
	for _, oldB := range order {
		blkMap[oldB] = dst.AddBlock()
	}

	// Step 3: Emit instructions for every reachable block; track pending Phis.
	valMap := make([]ssa.ValueID, nVals)
	for i := range valMap {
		valMap[i] = ssa.NoValue
	}
	type phiPending struct {
		oldBlk ssa.BlockID
		oldPhi *lir.Value
		newPhi ssa.ValueID
	}
	var pendingPhis []phiPending
	survivingPreds := make([][]int, nBlocks) // dstBlock -> slice of original pred indices in oldBlk

	// Emit OpPhi placeholders first, then non-Phi instructions per block in
	// dominator-safe order (src RPO filtered by reachable).
	rpo := src.DomTree().RPO()
	emitOrder := make([]ssa.BlockID, 0, len(order))
	for _, bid := range rpo {
		if reachable[bid] {
			emitOrder = append(emitOrder, bid)
		}
	}
	for _, oldB := range emitOrder {
		sb := src.Block(oldB)
		newB := blkMap[oldB]
		for vi := range sb.NumValues() {
			sv := src.Value(sb.ValueID(vi))
			if sv.Op != lir.OpPhi {
				continue
			}
			nid := dst.AddValue(newB, lir.OpPhi, sv.TypeID, sv.AuxInt, sv.AuxSym)
			dst.Value(nid).SetFlags(sv.Flags)
			dst.Value(nid).SetLoc(sv.Loc)
			dst.Value(nid).InlSite = sv.InlSite
			valMap[sv.ID] = nid
			pendingPhis = append(pendingPhis, phiPending{oldBlk: oldB, oldPhi: sv, newPhi: nid})
		}
	}

	for _, oldB := range emitOrder {
		sb := src.Block(oldB)
		newB := blkMap[oldB]
		var (
			invokeOrigVal *lir.Value
			invokeCallID  ssa.ValueID
			invokeRetSlot ssa.ValueID
		)
		for vi := range sb.NumValues() {
			sv := src.Value(sb.ValueID(vi))
			if sv.Op == lir.OpPhi {
				continue
			}
			// Replace folded feature queries directly with OpConstInt(i1, 0/1).
			if sv.Op == lir.OpCall && len(foldMap) > 0 {
				if val, folded := foldMap[sv.AuxSym]; folded {
					var iv int64
					if val {
						iv = 1
					}
					nid := dst.AddValue(newB, lir.OpConstInt, sv.TypeID, iv, "")
					dst.Value(nid).SetLoc(sv.Loc)
					dst.Value(nid).InlSite = sv.InlSite
					valMap[sv.ID] = nid
					continue
				}
			}
			isInvoke := sb.Kind() == lir.BlockInvoke && sb.NumControls() > 0 && sb.Control(0) == sv.ID
			if rewrite != nil {
				if rr, ok := rewrite(cgu, dst, newB, sv, valMap, isInvoke); ok {
					if rr.retSlot != ssa.NoValue && isInvoke {
						dst.Value(rr.invCallID).SetLoc(sv.Loc)
						dst.Value(rr.invCallID).InlSite = sv.InlSite
						invokeOrigVal = sv
						invokeCallID = rr.invCallID
						invokeRetSlot = rr.retSlot
						continue
					}
					dst.Value(rr.valID).SetLoc(sv.Loc)
					dst.Value(rr.valID).InlSite = sv.InlSite
					valMap[sv.ID] = rr.valID
					continue
				}
			}
			var args []ssa.ValueID
			if sv.NumArgs() > 0 {
				args = make([]ssa.ValueID, sv.NumArgs())
				for ai := range sv.NumArgs() {
					args[ai] = valMap[sv.ArgID(ai)]
				}
			}
			nid := dst.AddValue(newB, sv.Op, sv.TypeID, sv.AuxInt, sv.AuxSym, args...)
			dst.Value(nid).SetFlags(sv.Flags)
			dst.Value(nid).SetLoc(sv.Loc)
			dst.Value(nid).InlSite = sv.InlSite
			if csig, hasSig := src.CallSig(sv.ID); hasSig {
				dst.SetCallSig(nid, csig)
			}
			valMap[sv.ID] = nid
		}

		// Emit terminator (folding constant BlockIf to BlockPlain).
		if sb.Kind() == lir.BlockInvoke && invokeRetSlot != ssa.NoValue {
			oldNorm, oldUnw := sb.Succ(0), sb.Succ(1)
			bReload := dst.AddBlock()
			loaded := dst.AddValue(bReload, lir.OpLoad, invokeOrigVal.TypeID, 8, "", invokeRetSlot)
			dst.Value(loaded).SetLoc(invokeOrigVal.Loc)
			dst.Value(loaded).InlSite = invokeOrigVal.InlSite
			valMap[invokeOrigVal.ID] = loaded
			dst.SetBlock(newB, lir.BlockInvoke, []ssa.ValueID{invokeCallID}, []ssa.BlockID{bReload, blkMap[oldUnw]})
			dst.Block(newB).SetTermLoc(sb.TermLoc())
			dst.Block(newB).SetTermInlSite(sb.TermInlSite())
			dst.SetBlock(bReload, lir.BlockPlain, nil, []ssa.BlockID{blkMap[oldNorm]})
			dst.Block(bReload).SetTermLoc(sb.TermLoc())
			dst.Block(bReload).SetTermInlSite(sb.TermInlSite())
			recordSurvivingEdge(src, oldB, oldNorm, survivingPreds)
			recordSurvivingEdge(src, oldB, oldUnw, survivingPreds)
			continue
		}
		newCtrls := make([]ssa.ValueID, sb.NumControls())
		for ci := range sb.NumControls() {
			newCtrls[ci] = valMap[sb.Control(ci)]
		}
		switch sb.Kind() {
		case lir.BlockIf:
			if sb.NumControls() > 0 && constBool[sb.Control(0)] != 0 {
				succIdx := 1
				if constBool[sb.Control(0)] == 2 {
					succIdx = 0
				}
				oldSucc := sb.Succ(succIdx)
				dst.SetBlock(newB, lir.BlockPlain, nil, []ssa.BlockID{blkMap[oldSucc]})
				recordSurvivingEdge(src, oldB, oldSucc, survivingPreds)
			} else {
				s0, s1 := sb.Succ(0), sb.Succ(1)
				dst.SetBlock(newB, lir.BlockIf, newCtrls, []ssa.BlockID{blkMap[s0], blkMap[s1]})
				recordSurvivingEdge(src, oldB, s0, survivingPreds)
				recordSurvivingEdge(src, oldB, s1, survivingPreds)
			}
		case lir.BlockSwitch:
			succs := make([]ssa.BlockID, sb.NumSuccs())
			for si := range sb.NumSuccs() {
				os := sb.Succ(si)
				succs[si] = blkMap[os]
				recordSurvivingEdge(src, oldB, os, survivingPreds)
			}
			cases := make([]int64, sb.NumSwitchCases())
			for ci := range sb.NumSwitchCases() {
				cases[ci] = sb.SwitchCase(ci)
			}
			dst.SetBlock(newB, lir.BlockSwitch, newCtrls, succs, cases...)
		default:
			succs := make([]ssa.BlockID, sb.NumSuccs())
			for si := range sb.NumSuccs() {
				os := sb.Succ(si)
				succs[si] = blkMap[os]
				recordSurvivingEdge(src, oldB, os, survivingPreds)
			}
			dst.SetBlock(newB, sb.Kind(), newCtrls, succs)
		}
		dst.Block(newB).SetTermLoc(sb.TermLoc())
		dst.Block(newB).SetTermInlSite(sb.TermInlSite())
	}

	// Step 4: Wire OpPhi operands matching exact surviving LIR predecessor order.
	for _, pp := range pendingPhis {
		keep := survivingPreds[pp.oldBlk]
		args := make([]ssa.ValueID, len(keep))
		for i, origPredIdx := range keep {
			args[i] = valMap[pp.oldPhi.ArgID(origPredIdx)]
		}
		dst.SetValueArgs(pp.newPhi, args...)
	}

	// Update or clone DWARF subprogram metadata, preserving original source display
	// name and inlined call-site trees while clearing remapped SSA variable bindings.
	if cgu.Debug != nil {
		for i := range cgu.Debug.Subprograms {
			sp := cgu.Debug.Subprograms[i]
			if sp.Sym != src.Spec.Sym {
				continue
			}
			remappedInl := remapInlSites(sp.InlSites, valMap)
			if newSym != src.Spec.Sym {
				cloneSP := sp
				cloneSP.Sym = newSym
				if cloneSP.Name == "" {
					cloneSP.Name = sp.Sym
				}
				cloneSP.LinkageName = newSym
				cloneSP.Vars = nil
				cloneSP.InlSites = remappedInl
				cgu.Debug.Subprograms = append(cgu.Debug.Subprograms, cloneSP)
			} else {
				cgu.Debug.Subprograms[i].Vars = nil
				cgu.Debug.Subprograms[i].InlSites = remappedInl
			}
			break
		}
	}
	return dst
}

func remapInlSites(sites []lir.DebugInlSite, valMap []ssa.ValueID) []lir.DebugInlSite {
	if len(sites) == 0 {
		return nil
	}
	out := slices.Clone(sites)
	for i := range out {
		if out[i].CallVal == ssa.NoValue {
			continue
		}
		if int(out[i].CallVal) < len(valMap) {
			out[i].CallVal = valMap[out[i].CallVal]
		} else {
			out[i].CallVal = ssa.NoValue
		}
	}
	return out
}

func recordSurvivingEdge(src *lir.Func, oldFrom, oldTo ssa.BlockID, survivingPreds [][]int) {
	tb := src.Block(oldTo)
	used := survivingPreds[oldTo]
	for pi := range tb.NumPreds() {
		if tb.Pred(pi) == oldFrom && !slices.Contains(used, pi) {
			survivingPreds[oldTo] = append(used, pi)
			return
		}
	}
}

func foldedSuccs(b *lir.Block, constBool []int8) []ssa.BlockID {
	if b.Kind() == lir.BlockIf && b.NumControls() > 0 && constBool[b.Control(0)] != 0 {
		if constBool[b.Control(0)] == 2 {
			return []ssa.BlockID{b.Succ(0)}
		}
		return []ssa.BlockID{b.Succ(1)}
	}
	out := make([]ssa.BlockID, b.NumSuccs())
	for i := range out {
		out[i] = b.Succ(i)
	}
	return out
}

func propagateFoldedBools(fn *lir.Func, foldMap map[string]bool, constBool []int8) {
	rpo := fn.DomTree().RPO()
	for pass := 0; pass < 4; pass++ {
		changed := false
		for _, bid := range rpo {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if constBool[v.ID] != 0 {
					continue
				}
				var res int8
				switch v.Op {
				case lir.OpConstInt:
					if v.Type().Kind() == lir.PhysI1 {
						if v.AuxInt != 0 {
							res = 2
						} else {
							res = 1
						}
					}
				case lir.OpCall:
					if val, ok := foldMap[v.AuxSym]; ok {
						if val {
							res = 2
						} else {
							res = 1
						}
					}
				case lir.OpLLVMIntrinsic:
					if v.AuxSym == "llvm.expect.i1" && v.NumArgs() >= 1 {
						res = constBool[v.ArgID(0)]
					}
				case lir.OpXor:
					if v.NumArgs() == 2 && v.Type().Kind() == lir.PhysI1 {
						a, b := constBool[v.ArgID(0)], constBool[v.ArgID(1)]
						if a != 0 && b != 0 {
							if a != b {
								res = 2
							} else {
								res = 1
							}
						}
					}
				case lir.OpAnd:
					if v.NumArgs() == 2 && v.Type().Kind() == lir.PhysI1 {
						a, b := constBool[v.ArgID(0)], constBool[v.ArgID(1)]
						if a == 1 || b == 1 {
							res = 1
						} else if a == 2 && b == 2 {
							res = 2
						}
					}
				case lir.OpOr:
					if v.NumArgs() == 2 && v.Type().Kind() == lir.PhysI1 {
						a, b := constBool[v.ArgID(0)], constBool[v.ArgID(1)]
						if a == 2 || b == 2 {
							res = 2
						} else if a == 1 && b == 1 {
							res = 1
						}
					}
				case lir.OpICmp:
					if v.NumArgs() == 2 && (v.AuxInt == lir.ICmpEQ || v.AuxInt == lir.ICmpNE) {
						a, b := constBool[v.ArgID(0)], constBool[v.ArgID(1)]
						if a != 0 && b != 0 {
							eq := a == b
							if v.AuxInt == lir.ICmpNE {
								eq = !eq
							}
							if eq {
								res = 2
							} else {
								res = 1
							}
						}
					}
				}
				if res != 0 {
					constBool[v.ID] = res
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}
}

func stripDispatcherDebug(cgu *lir.CGU, sym string) {
	if cgu.Debug == nil {
		return
	}
	for i := range cgu.Debug.Subprograms {
		if cgu.Debug.Subprograms[i].Sym == sym {
			cgu.Debug.Subprograms[i].IsArtificial = true
			cgu.Debug.Subprograms[i].Vars = nil
			cgu.Debug.Subprograms[i].InlSites = nil
			return
		}
	}
}

func findOrAddType(cgu *lir.CGU, kind lir.PhysKind, size, align int64) lir.TypeID {
	for i := range cgu.NumTypes() {
		t := cgu.Type(lir.TypeID(i))
		if t.Kind() == kind && t.Size() == size && t.Align() == align {
			return t.ID()
		}
	}
	return cgu.AddType(kind, size, align)
}

func findOrAddVecType(cgu *lir.CGU, elem lir.TypeID, n int64) lir.TypeID {
	for i := range cgu.NumTypes() {
		t := cgu.Type(lir.TypeID(i))
		if t.Kind() == lir.PhysVec && t.Elem().ID() == elem && t.ArrayLen() == n {
			return t.ID()
		}
	}
	return cgu.AddVecType(elem, n)
}

func findOrAddEmptyStructType(cgu *lir.CGU) lir.TypeID {
	for i := range cgu.NumTypes() {
		t := cgu.Type(lir.TypeID(i))
		if t.Kind() == lir.PhysStruct && t.Size() == 0 && t.NumFields() == 0 && !t.IsPacked() {
			return t.ID()
		}
	}
	return cgu.AddStructType(0, 1, false)
}
