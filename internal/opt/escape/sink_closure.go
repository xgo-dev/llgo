package escape

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type closureSinkPlan struct {
	cloID      ssa.ValueID
	cloValID   ssa.ValueID
	cloMemID   ssa.ValueID
	srcBlk     ssa.BlockID
	deleteOnly bool
	targetBlk  ssa.BlockID
	targetPos  int
}

// sinkColdClosures removes dead OpMakeClosure instructions (for example after
// local closure inlining) and sinks escaping OpMakeClosure instructions into
// the lowest common dominating block of all their uses (such as the slow path
// of inlined sync.Once.Do(x.method)), respecting loop depth and BeforeFork.
func sinkColdClosures(pkg *goir.Package, fn goir.Func) bool {
	if !fn.HasFeature(goir.FeatHasAllocSite) || hasBeforeFork(fn) {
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

	loops := fn.Loops()
	blockLoops := make([][]*ssa.Loop, nBlocks)
	for _, L := range loops {
		for _, bid := range L.Blocks {
			blockLoops[bid] = append(blockLoops[bid], L)
		}
	}

	users := make([][]ssa.ValueID, nVals)
	usedInCtrl := make([]bool, nVals)
	valPos := make([]int, nVals)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			valPos[vid] = vi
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

	origInMem := computeOrigBlockInMem(fn, rpo, reachable)

	var cands []closureSinkPlan
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpMakeClosure || !v.Type().IsTuple() || goir.IsZeroAllocClosure(v) || usedInCtrl[vid] {
				continue
			}
			var cloValID, cloMemID ssa.ValueID
			for j := vi + 1; j < b.NumValues(); j++ {
				sv := b.Value(j)
				if sv.Op() != goir.OpSelectN || sv.NumArgs() != 1 || sv.ArgID(0) != vid {
					break
				}
				if sv.IsMemory() {
					cloMemID = sv.ID()
				} else if sv.AuxInt() == 0 {
					cloValID = sv.ID()
				}
			}
			if cloValID == ssa.NoValue || cloMemID == ssa.NoValue || usedInCtrl[cloValID] {
				continue
			}
			onlyProj := true
			for _, uid := range users[vid] {
				if uid != cloValID && uid != cloMemID {
					onlyProj = false
					break
				}
			}
			if !onlyProj {
				continue
			}

			cloUsers := users[cloValID]
			if len(cloUsers) == 0 {
				continue
			}

			targetBlk := fn.ValueBlock(cloUsers[0])
			for _, uid := range cloUsers[1:] {
				targetBlk = lcaDomBlock(dt, targetBlk, fn.ValueBlock(uid))
			}
			if targetBlk == ssa.NoBlock || targetBlk == bid || !dt.Dominates(bid, targetBlk) {
				continue
			}
			if !sameOrOuterLoops(blockLoops, bid, targetBlk) {
				continue
			}
			if targetBlk != 0 && origInMem[targetBlk] == ssa.NoValue {
				continue
			}

			tb := fn.Block(targetBlk)
			targetPos := -1
			phiUse := false
			for _, uid := range cloUsers {
				if fn.ValueBlock(uid) != targetBlk {
					continue
				}
				if fn.Value(uid).Op() == goir.OpPhi {
					phiUse = true
					break
				}
				if targetPos < 0 || valPos[uid] < targetPos {
					targetPos = valPos[uid]
				}
			}
			if phiUse {
				continue
			}
			if targetPos < 0 {
				targetPos = 0
				for targetPos < tb.NumValues() && tb.Value(targetPos).Op() == goir.OpPhi {
					targetPos++
				}
			}
			if !canInsertMemBefore(fn, targetBlk, targetPos) {
				continue
			}

			cands = append(cands, closureSinkPlan{
				cloID:     vid,
				cloValID:  cloValID,
				cloMemID:  cloMemID,
				srcBlk:    bid,
				targetBlk: targetBlk,
				targetPos: targetPos,
			})
		}
	}
	if len(cands) == 0 {
		return false
	}

	// Filter out dependent or conflicting closure moves:
	// 1. Do not move a closure if one of its capture args is another moved closure.
	// 2. For every moved closure in a non-terminal block, verify a non-moved memory
	//    op still survives at >= targetPos so the new memory token reaches successors.
	movedCloVal := make(map[ssa.ValueID]bool, len(cands))
	removedID := make(map[ssa.ValueID]bool, len(cands)*2)
	for _, c := range cands {
		movedCloVal[c.cloValID] = true
		removedID[c.cloID] = true
		removedID[c.cloMemID] = true
	}
	var plans []closureSinkPlan
	for _, c := range cands {
		dep := false
		cv := fn.Value(c.cloID)
		for ai := range cv.NumArgs() {
			if movedCloVal[cv.ArgID(ai)] {
				dep = true
				break
			}
		}
		if dep {
			delete(movedCloVal, c.cloValID)
			delete(removedID, c.cloID)
			delete(removedID, c.cloMemID)
			continue
		}
		if !c.deleteOnly && fn.Block(c.targetBlk).NumSuccs() > 0 {
			tb := fn.Block(c.targetBlk)
			hasSurviving := false
			for vi := c.targetPos; vi < tb.NumValues(); vi++ {
				tv := tb.Value(vi)
				if removedID[tv.ID()] {
					continue
				}
				if tv.IsMemory() || isTupleWithTrailingMem(tv.Type()) {
					hasSurviving = true
					break
				}
			}
			if !hasSurviving {
				delete(movedCloVal, c.cloValID)
				delete(removedID, c.cloID)
				delete(removedID, c.cloMemID)
				continue
			}
		}
		plans = append(plans, c)
	}
	if len(plans) == 0 {
		return false
	}

	rebuildWithSunkClosures(pkg, fn, rpo, reachable, origInMem, plans)
	return true
}

func lcaDomBlock(dt *ssa.DomTree, a, b ssa.BlockID) ssa.BlockID {
	for a != ssa.NoBlock && !dt.Dominates(a, b) {
		a = dt.IDom(a)
	}
	return a
}

func rebuildWithSunkClosures(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	origInMem []ssa.ValueID,
	plans []closureSinkPlan,
) {
	nBlocks := fn.NumBlocks()
	dropClo := make(map[ssa.ValueID]bool, len(plans)*2)
	bypassMem := make(map[ssa.ValueID]bool, len(plans))
	type insertKey struct {
		blk ssa.BlockID
		pos int
	}
	inserts := make(map[insertKey][]*closureSinkPlan)
	for i := range plans {
		p := &plans[i]
		dropClo[p.cloID] = true
		dropClo[p.cloValID] = true
		bypassMem[p.cloMemID] = true
		if !p.deleteOnly {
			k := insertKey{blk: p.targetBlk, pos: p.targetPos}
			inserts[k] = append(inserts[k], p)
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

		emitInserted := func(pos int) {
			list := inserts[insertKey{blk: oldBid, pos: pos}]
			for _, p := range list {
				origClo := fn.Value(p.cloID)
				args := make([]ssa.ValueID, origClo.NumArgs())
				for ai := range origClo.NumArgs() {
					args[ai] = resolveArg(origClo.ArgID(ai))
				}
				resTID := fn.Value(p.cloValID).TypeID()
				res, mOut := curBlk.AddMemOp(goir.OpMakeClosure, curLiveMem, origClo.AuxInt(), origClo.AuxSym(), origClo.AuxType(), []goir.TypeID{resTID}, args...)
				cloOp := res[0].Arg(0)
				cloOp.SetFlags(origClo.Flags())
				cloOp.SetLoc(origClo.Loc())
				cloOp.SetInlSite(origClo.InlSite())
				res[0].SetLoc(origClo.Loc())
				res[0].SetInlSite(origClo.InlSite())
				valMap[p.cloValID] = res[0]
				curLiveMem = mOut.ID()
			}
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			emitInserted(vi)
			vid := v.ID()

			if dropClo[vid] {
				continue
			}
			if bypassMem[vid] {
				origClo := fn.Value(v.ArgID(0))
				memIn := resolveMem(origClo.MemoryArg())
				valMap[vid] = fb.Value(memIn)
				origLiveMem = vid
				curLiveMem = memIn
				continue
			}

			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveMem)
			valMap[vid] = nv
			if v.IsMemory() {
				origLiveMem = vid
				curLiveMem = nv.ID()
			}
		}
		emitInserted(ob.NumValues())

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
		if dropClo[id] {
			return ssa.NoValue
		}
		if ov := fn.Value(id); ov.Valid() && !reachable[ov.BlockID()] {
			return ssa.NoValue
		}
		panic(fmt.Sprintf("escape: sinkClosure missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}
