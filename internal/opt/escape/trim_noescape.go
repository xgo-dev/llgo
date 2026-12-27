package escape

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type noEscapeTrimPlan struct {
	allocBlk  ssa.BlockID
	ptrID     ssa.ValueID
	elemTID   goir.TypeID
	afterPos  int // emit OpLoad(ptrID) immediately after instruction index afterPos in allocBlk
	replLoads []ssa.ValueID
}

// trimNoEscapeAllocLoads shortens the live range of a local OpAlloc whose
// address is only passed through internal/abi.NoEscape inside its allocation
// block (such as &key in internal/sync.(*HashTrieMap).Load) followed by pure
// whole-object OpLoad reads in post-loop blocks. Reloading the value into SSA
// immediately after the abi.NoEscape consumer call ends the pointer's lifetime
// before subsequent loops or PreemptCheck polls so the allocation stays on the
// stack.
func trimNoEscapeAllocLoads(pkg *goir.Package, fn goir.Func) bool {
	if !fn.HasFeature(goir.FeatHasAllocSite) {
		return false
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return false
	}

	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}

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
	valPos := make([]int, nVals)
	hasNoEscapeCall := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			valPos[vid] = vi
			v := fn.Value(vid)
			if v.Op() == goir.OpCall && v.SymName() == "internal/abi.NoEscape" {
				hasNoEscapeCall = true
			}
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
	if !hasNoEscapeCall {
		return false
	}

	var plans []noEscapeTrimPlan
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpAlloc || !v.Type().IsTuple() || excluded[vid] || usedInCtrl[vid] {
				continue
			}
			elemT := allocElemType(pkg, v)
			if !elemT.Valid() || elemT.Size() <= 0 || isLargeAggregateType(elemT) {
				continue
			}
			var ptrID ssa.ValueID
			for j := vi + 1; j < b.NumValues(); j++ {
				sv := b.Value(j)
				if sv.Op() != goir.OpSelectN || sv.NumArgs() != 1 || sv.ArgID(0) != vid {
					break
				}
				if !sv.IsMemory() && sv.AuxInt() == 0 {
					ptrID = sv.ID()
				}
			}
			if ptrID == ssa.NoValue || excluded[ptrID] || usedInCtrl[ptrID] {
				continue
			}
			if p, ok := planNoEscapeTrim(fn, dt, bid, ptrID, elemT, users, usedInCtrl, valPos); ok {
				plans = append(plans, p)
			}
		}
	}
	if len(plans) == 0 {
		return false
	}

	rebuildWithNoEscapeTrim(pkg, fn, rpo, reachable, plans)
	return true
}

func planNoEscapeTrim(
	fn goir.Func,
	dt *ssa.DomTree,
	allocBlk ssa.BlockID,
	ptrID ssa.ValueID,
	elemT goir.Type,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
	valPos []int,
) (noEscapeTrimPlan, bool) {
	b := fn.Block(allocBlk)
	lastAddrPos := -1
	maxStorePos := -1
	sawNoEsc := false
	var sameBlkLoads []ssa.ValueID
	var otherBlkLoads []ssa.ValueID

	// Verify an address derived from ptrID flows exclusively through
	// internal/abi.NoEscape into same-block calls with non-pointer results.
	var traceNoEscResult func(valID ssa.ValueID) bool
	traceNoEscResult = func(valID ssa.ValueID) bool {
		if fn.ValueBlock(valID) != allocBlk || usedInCtrl[valID] {
			return false
		}
		for _, uid := range users[valID] {
			if fn.ValueBlock(uid) != allocBlk {
				return false
			}
			uv := fn.Value(uid)
			switch uv.Op() {
			case goir.OpConvert:
				if !traceNoEscResult(uid) {
					return false
				}
			case goir.OpCall, goir.OpCallIndirect, goir.OpIfaceCall:
				endPos := valPos[uid]
				if uv.Type().IsTuple() {
					for j := endPos + 1; j < b.NumValues(); j++ {
						pv := b.Value(j)
						if pv.Op() != goir.OpSelectN || pv.NumArgs() != 1 || pv.ArgID(0) != uid {
							break
						}
						if !pv.IsMemory() && pv.Type().HasPointers() && (len(users[pv.ID()]) > 0 || usedInCtrl[pv.ID()]) {
							return false
						}
						endPos = j
					}
				} else if !uv.IsMemory() && uv.Type().HasPointers() && (len(users[uid]) > 0 || usedInCtrl[uid]) {
					return false
				}
				if endPos > lastAddrPos {
					lastAddrPos = endPos
				}
			default:
				return false
			}
		}
		return true
	}

	var traceAddrToNoEsc func(addrID ssa.ValueID) bool
	traceAddrToNoEsc = func(addrID ssa.ValueID) bool {
		if fn.ValueBlock(addrID) != allocBlk || usedInCtrl[addrID] {
			return false
		}
		for _, uid := range users[addrID] {
			if fn.ValueBlock(uid) != allocBlk {
				return false
			}
			uv := fn.Value(uid)
			switch uv.Op() {
			case goir.OpConvert:
				dstT := resultDataType(uv)
				if !dstT.Valid() || dstT.Kind() == goir.TypeUintptr {
					return false
				}
				if !traceAddrToNoEsc(uid) {
					return false
				}
			case goir.OpCall:
				if uv.SymName() != "internal/abi.NoEscape" {
					return false
				}
				sawNoEsc = true
				endPos := valPos[uid]
				if uv.Type().IsTuple() {
					for j := endPos + 1; j < b.NumValues(); j++ {
						pv := b.Value(j)
						if pv.Op() != goir.OpSelectN || pv.NumArgs() != 1 || pv.ArgID(0) != uid {
							break
						}
						if !pv.IsMemory() {
							if !traceNoEscResult(pv.ID()) {
								return false
							}
						}
						endPos = j
					}
				} else if !uv.IsMemory() {
					if !traceNoEscResult(uid) {
						return false
					}
				}
				if endPos > lastAddrPos {
					lastAddrPos = endPos
				}
			default:
				return false
			}
		}
		return true
	}

	for _, uid := range users[ptrID] {
		uv := fn.Value(uid)
		ub := uv.BlockID()
		switch {
		case isWholeStoreTo(uv, ptrID, elemT):
			if ub != allocBlk {
				return noEscapeTrimPlan{}, false
			}
			if valPos[uid] > maxStorePos {
				maxStorePos = valPos[uid]
			}
		case isWholeLoadFrom(uv, ptrID, elemT) && !uv.Type().IsTuple():
			if ub == allocBlk {
				sameBlkLoads = append(sameBlkLoads, uid)
			} else {
				if !dt.Dominates(allocBlk, ub) {
					return noEscapeTrimPlan{}, false
				}
				otherBlkLoads = append(otherBlkLoads, uid)
			}
		case uv.Op() == goir.OpConvert:
			if ub != allocBlk {
				return noEscapeTrimPlan{}, false
			}
			dstT := resultDataType(uv)
			if !dstT.Valid() || dstT.Kind() == goir.TypeUintptr || !traceAddrToNoEsc(uid) {
				return noEscapeTrimPlan{}, false
			}
		case uv.Op() == goir.OpCall && uv.SymName() == "internal/abi.NoEscape":
			if ub != allocBlk {
				return noEscapeTrimPlan{}, false
			}
			sawNoEsc = true
			endPos := valPos[uid]
			if uv.Type().IsTuple() {
				for j := endPos + 1; j < b.NumValues(); j++ {
					pv := b.Value(j)
					if pv.Op() != goir.OpSelectN || pv.NumArgs() != 1 || pv.ArgID(0) != uid {
						break
					}
					if !pv.IsMemory() && !traceNoEscResult(pv.ID()) {
						return noEscapeTrimPlan{}, false
					}
					endPos = j
				}
			} else if !uv.IsMemory() && !traceNoEscResult(uid) {
				return noEscapeTrimPlan{}, false
			}
			if endPos > lastAddrPos {
				lastAddrPos = endPos
			}
		default:
			return noEscapeTrimPlan{}, false
		}
	}

	if !sawNoEsc || len(otherBlkLoads) == 0 || lastAddrPos < 0 || maxStorePos > lastAddrPos {
		return noEscapeTrimPlan{}, false
	}

	// Ensure no pending tuple memory extraction at lastAddrPos+1.
	pending := false
	for vi := 0; vi <= lastAddrPos; vi++ {
		v := b.Value(vi)
		if isTupleWithTrailingMem(v.Type()) {
			pending = true
		} else if v.Op() == goir.OpSelectN && v.IsMemory() {
			pending = false
		}
	}
	if pending {
		return noEscapeTrimPlan{}, false
	}

	replLoads := make([]ssa.ValueID, 0, len(otherBlkLoads)+len(sameBlkLoads))
	replLoads = append(replLoads, otherBlkLoads...)
	for _, lid := range sameBlkLoads {
		if valPos[lid] > lastAddrPos {
			replLoads = append(replLoads, lid)
		}
	}

	return noEscapeTrimPlan{
		allocBlk:  allocBlk,
		ptrID:     ptrID,
		elemTID:   elemT.ID(),
		afterPos:  lastAddrPos,
		replLoads: replLoads,
	}, true
}

func rebuildWithNoEscapeTrim(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	plans []noEscapeTrimPlan,
) {
	nBlocks := fn.NumBlocks()
	origInMem := computeOrigBlockInMem(fn, rpo, reachable)

	type posKey struct {
		blk ssa.BlockID
		pos int
	}
	emitAfter := make(map[posKey][]*noEscapeTrimPlan, len(plans))
	loadPlan := make(map[ssa.ValueID]*noEscapeTrimPlan, len(plans)*2)
	reloadedVal := make([]goir.Value, len(plans))
	planIndex := make(map[*noEscapeTrimPlan]int, len(plans))
	for i := range plans {
		p := &plans[i]
		planIndex[p] = i
		k := posKey{blk: p.allocBlk, pos: p.afterPos}
		emitAfter[k] = append(emitAfter[k], p)
		for _, lid := range p.replLoads {
			loadPlan[lid] = p
		}
	}

	fb := fn.CloneInto(pkg)
	fb.ResetCFG()
	fn.CopyInlSites(fb)

	oldToNew := make([]goir.Block, nBlocks)
	for _, bid := range rpo {
		oldToNew[bid] = fb.NewBlock()
	}

	valMap := make(map[ssa.ValueID]goir.Value, fn.NumValues())
	type wiredEdge struct {
		oldPredIdx int
		oldPredBid ssa.BlockID
	}
	wiredPreds := make([][]wiredEdge, nBlocks)
	emittedPhis := make([][]goir.Value, nBlocks)
	oldPhis := make([][]goir.Value, nBlocks)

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
		curBlk := oldToNew[oldBid]

		var origLiveMem, curLiveMem ssa.ValueID
		if oldBid != 0 && origInMem[oldBid] != ssa.NoValue {
			origLiveMem = origInMem[oldBid]
			if mv, ok := valMap[origLiveMem]; ok {
				curLiveMem = mv.ID()
			}
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() != goir.OpPhi {
				break
			}
			preds := wiredPreds[oldBid]
			phiArgs := make([]ssa.ValueID, len(preds))
			for k, wp := range preds {
				phiArgs[k] = valMap[v.ArgID(wp.oldPredIdx)].ID()
			}
			newPhi := curBlk.AddPhi(v.TypeID(), phiArgs...)
			newPhi.SetFlags(v.Flags())
			valMap[v.ID()] = newPhi
			emittedPhis[oldBid] = append(emittedPhis[oldBid], newPhi)
			oldPhis[oldBid] = append(oldPhis[oldBid], v)
			if v.IsMemory() {
				origLiveMem = v.ID()
				curLiveMem = newPhi.ID()
			}
		}

		resolveArg := func(arg ssa.ValueID) ssa.ValueID {
			return valMap[arg].ID()
		}
		resolveMem := func(oldMem ssa.ValueID) ssa.ValueID {
			if oldMem == origLiveMem && curLiveMem != ssa.NoValue {
				return curLiveMem
			}
			return valMap[oldMem].ID()
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()

			if p, ok := loadPlan[vid]; ok {
				valMap[vid] = reloadedVal[planIndex[p]]
				continue
			}

			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveMem)
			valMap[vid] = nv
			if v.IsMemory() {
				origLiveMem = vid
				curLiveMem = nv.ID()
			}

			if list := emitAfter[posKey{blk: oldBid, pos: vi}]; len(list) > 0 {
				for _, p := range list {
					ld := curBlk.AddOp(goir.OpLoad, p.elemTID, curLiveMem, 0, 0, 0, valMap[p.ptrID].ID())
					reloadedVal[planIndex[p]] = ld
				}
			}
		}

		nSuccs := ob.NumSuccs()
		targets := make([]ssa.BlockID, nSuccs)
		for si := range nSuccs {
			targets[si] = oldToNew[ob.Succ(si)].BlockID()
		}
		controls := make([]ssa.ValueID, ob.NumControls())
		for ci := range ob.NumControls() {
			controls[ci] = valMap[ob.Control(ci)].ID()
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
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: oldPredIdx, oldPredBid: oldBid})
			if len(emittedPhis[tgtOld]) > 0 {
				incomings := make([]goir.PhiIncoming, len(emittedPhis[tgtOld]))
				for pi, newPhi := range emittedPhis[tgtOld] {
					oldPhi := oldPhis[tgtOld][pi]
					incomings[pi] = goir.PhiIncoming{
						Phi:   newPhi.ID(),
						Value: valMap[oldPhi.ArgID(oldPredIdx)].ID(),
					}
				}
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		curBlk.Set(spec)
		curBlk.SetTermLoc(ob.TermLoc())
		curBlk.SetTermInlSite(ob.TermInlSite())
	}

	remapVal := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue {
			return ssa.NoValue
		}
		if nv, ok := valMap[id]; ok {
			return nv.ID()
		}
		if ov := fn.Value(id); ov.Valid() && !reachable[ov.BlockID()] {
			return ssa.NoValue
		}
		panic(fmt.Sprintf("escape: trimNoEscape missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}
