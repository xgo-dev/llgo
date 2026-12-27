package escape

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func rebuildCalleeByVal(
	pkg *goir.Package,
	info *byValCalleeInfo,
	promoFields map[int]goir.TypeID,
	newEnvPtrTID goir.TypeID,
) {
	fn := info.fn
	rpo := fn.DomTree().RPO()
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}

	faNewType := make(map[ssa.ValueID]goir.TypeID)
	loadToFA := make(map[ssa.ValueID]ssa.ValueID)
	for fi, elemTID := range promoFields {
		ptrTID := pkg.AddPointerType(elemTID)
		for faID := range info.fieldAddr[fi] {
			faNewType[faID] = ptrTID
		}
		for ldID, faID := range info.ptrLoads[fi] {
			loadToFA[ldID] = faID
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
		}

		resolveArg := func(arg ssa.ValueID) ssa.ValueID {
			return valMap[arg].ID()
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			if faID, ok := loadToFA[vid]; ok {
				valMap[vid] = valMap[faID]
				continue
			}
			if v.Op() == goir.OpClosureEnv {
				nv := curBlk.AddOp(goir.OpClosureEnv, newEnvPtrTID, ssa.NoValue, v.AuxInt(), v.AuxSym(), v.AuxType())
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				valMap[vid] = nv
				continue
			}
			if newTID, ok := faNewType[vid]; ok {
				nv := curBlk.AddOp(goir.OpFieldAddr, newTID, ssa.NoValue, v.AuxInt(), v.AuxSym(), v.AuxType(), resolveArg(v.ArgID(0)))
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				valMap[vid] = nv
				continue
			}
			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveArg)
			valMap[vid] = nv
		}

		wireClonedBlockTerm(fn, ob, curBlk, oldToNew, valMap, findOldPredIdx, func(tgtOld ssa.BlockID, pi int) {
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: pi})
		}, emittedPhis, oldPhis)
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
		panic(fmt.Sprintf("escape: byval callee missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}

func rebuildCallerByVal(pkg *goir.Package, fn goir.Func, plans []byValCellPlan) {
	rpo := fn.DomTree().RPO()
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}
	origInMem := computeOrigBlockInMem(fn, rpo, reachable)

	dropVal := make(map[ssa.ValueID]bool, len(plans)*3)
	bypassMem := make(map[ssa.ValueID]bool, len(plans)*2)
	bypassInMem := make(map[ssa.ValueID]ssa.ValueID, len(plans)*2)
	zeroPlanAt := make(map[ssa.ValueID]*byValCellPlan, len(plans))
	loadPlan := make(map[ssa.ValueID]*byValCellPlan, len(plans)*2)
	cloArgPlan := make(map[ssa.ValueID]map[int]*byValCellPlan, len(plans))
	planVal := make(map[*byValCellPlan]goir.Value, len(plans))

	for i := range plans {
		p := &plans[i]
		dropVal[p.allocID] = true
		dropVal[p.ptrID] = true
		bypassMem[p.memID] = true
		bypassInMem[p.memID] = fn.Value(p.allocID).MemoryArg()
		if p.zeroInit {
			zeroPlanAt[p.allocID] = p
		} else {
			bypassMem[p.storeID] = true
			bypassInMem[p.storeID] = fn.Value(p.storeID).MemoryArg()
		}
		for _, lid := range p.loads {
			loadPlan[lid] = p
		}
		for _, cu := range p.cloUses {
			if cloArgPlan[cu.cloID] == nil {
				cloArgPlan[cu.cloID] = make(map[int]*byValCellPlan)
			}
			cloArgPlan[cu.cloID][cu.argIdx] = p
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

	resolvePlanVal := func(p *byValCellPlan) goir.Value {
		if p.zeroInit {
			return planVal[p]
		}
		return valMap[p.storeVal]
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

			if p, ok := zeroPlanAt[vid]; ok {
				planVal[p] = emitTypedZero(pkg, curBlk, p.elemTID)
				continue
			}
			if dropVal[vid] {
				continue
			}
			if bypassMem[vid] {
				memIn := curLiveMem
				if origIn := bypassInMem[vid]; origIn != ssa.NoValue {
					memIn = resolveMem(origIn)
				}
				valMap[vid] = fb.Value(memIn)
				origLiveMem = vid
				curLiveMem = memIn
				continue
			}
			if p, ok := loadPlan[vid]; ok {
				valMap[vid] = resolvePlanVal(p)
				continue
			}
			if argPlans, ok := cloArgPlan[vid]; ok {
				args := make([]ssa.ValueID, v.NumArgs())
				for ai := range v.NumArgs() {
					if p, rep := argPlans[ai]; rep {
						args[ai] = resolvePlanVal(p).ID()
					} else {
						args[ai] = resolveArg(v.ArgID(ai))
					}
				}
				memIn := resolveMem(v.MemoryArg())
				nv := curBlk.AddOp(goir.OpMakeClosure, v.TypeID(), memIn, v.AuxInt(), v.AuxSym(), v.AuxType(), args...)
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				valMap[vid] = nv
				continue
			}

			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveMem)
			valMap[vid] = nv
			if v.IsMemory() {
				origLiveMem = vid
				curLiveMem = nv.ID()
			}
		}

		wireClonedBlockTerm(fn, ob, curBlk, oldToNew, valMap, findOldPredIdx, func(tgtOld ssa.BlockID, pi int) {
			wiredPreds[tgtOld] = append(wiredPreds[tgtOld], wiredEdge{oldPredIdx: pi})
		}, emittedPhis, oldPhis)
	}

	remapVal := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue {
			return ssa.NoValue
		}
		if nv, ok := valMap[id]; ok {
			return nv.ID()
		}
		if dropVal[id] {
			return ssa.NoValue
		}
		if ov := fn.Value(id); ov.Valid() && !reachable[ov.BlockID()] {
			return ssa.NoValue
		}
		panic(fmt.Sprintf("escape: byval caller missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}

func wireClonedBlockTerm(
	fn goir.Func,
	ob goir.Block,
	curBlk goir.Block,
	oldToNew []goir.Block,
	valMap map[ssa.ValueID]goir.Value,
	findOldPredIdx func(oldSrc ssa.BlockID, oldSuccSlot int, oldTgt ssa.BlockID) int,
	recordPred func(tgtOld ssa.BlockID, oldPredIdx int),
	emittedPhis [][]goir.Value,
	oldPhis [][]goir.Value,
) {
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
	oldBid := ob.BlockID()
	for si := range nSuccs {
		tgtOld := ob.Succ(si)
		oldPredIdx := findOldPredIdx(oldBid, si, tgtOld)
		recordPred(tgtOld, oldPredIdx)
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
