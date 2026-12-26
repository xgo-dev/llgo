package escape

import (
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func computeDomFrontiers(fn goir.Func, dt *ssa.DomTree, rpo []ssa.BlockID, reachable []bool) [][]ssa.BlockID {
	df := make([][]ssa.BlockID, fn.NumBlocks())
	seen := make([]int32, fn.NumBlocks())
	var gen int32
	for _, b := range rpo {
		blk := fn.Block(b)
		if blk.NumPreds() < 2 {
			continue
		}
		idomB := dt.IDom(b)
		gen++
		for pi := range blk.NumPreds() {
			runner := blk.Pred(pi)
			if !reachable[runner] {
				continue
			}
			for runner != ssa.NoBlock && runner != idomB {
				if seen[runner] != gen {
					seen[runner] = gen
					df[runner] = append(df[runner], b)
				}
				runner = dt.IDom(runner)
			}
		}
	}
	return df
}

func computeSSALiveBlocks(
	fn goir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	inRegionEntry []int,
	siteBlkIdx map[ssa.BlockID]int,
	sites []allocMatSite,
	ptrID ssa.ValueID,
	elemT goir.Type,
) []bool {
	nBlocks := fn.NumBlocks()
	hasKillBeforeUse := make([]bool, nBlocks)
	liveIn := make([]bool, nBlocks)
	var work []ssa.BlockID

	markLive := func(b ssa.BlockID) {
		if !liveIn[b] {
			liveIn[b] = true
			work = append(work, b)
		}
	}

	for _, bid := range rpo {
		if inRegionEntry[bid] > 0 {
			continue
		}
		b := fn.Block(bid)
		stopPos := b.NumValues()
		needAtStop := false
		if rIdx := siteBlkIdx[bid]; rIdx > 0 {
			s := sites[rIdx-1]
			stopPos = s.pos
			needAtStop = !s.isWrite
		}
		seenWrite := false
		for vi := range stopPos {
			v := b.Value(vi)
			if isWholeLoadFrom(v, ptrID, elemT) {
				if !seenWrite {
					markLive(bid)
				}
			} else if isWholeStoreTo(v, ptrID, elemT) {
				seenWrite = true
			}
		}
		if needAtStop && !seenWrite {
			markLive(bid)
		}
		if seenWrite || (siteBlkIdx[bid] > 0 && sites[siteBlkIdx[bid]-1].isWrite) {
			hasKillBeforeUse[bid] = true
		}
	}

	for head := 0; head < len(work); head++ {
		cur := work[head]
		blk := fn.Block(cur)
		for pi := range blk.NumPreds() {
			p := blk.Pred(pi)
			if !reachable[p] || inRegionEntry[p] > 0 || hasKillBeforeUse[p] {
				continue
			}
			markLive(p)
		}
	}
	return liveIn
}

func computeOrigBlockInMem(fn goir.Func, rpo []ssa.BlockID, reachable []bool) []ssa.ValueID {
	nBlocks := fn.NumBlocks()
	memPhi := make([]ssa.ValueID, nBlocks)
	lastMem := make([]ssa.ValueID, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPhi && v.IsMemory() {
				memPhi[bid] = v.ID()
				lastMem[bid] = v.ID()
			} else if v.IsMemory() {
				lastMem[bid] = v.ID()
			}
		}
	}
	inMem := make([]ssa.ValueID, nBlocks)
	outMem := make([]ssa.ValueID, nBlocks)
	outMem[0] = lastMem[0]
	for _, bid := range rpo[1:] {
		if memPhi[bid] != ssa.NoValue {
			inMem[bid] = memPhi[bid]
			outMem[bid] = lastMem[bid]
		}
	}
	for changed := true; changed; {
		changed = false
		for _, bid := range rpo[1:] {
			if memPhi[bid] != ssa.NoValue {
				continue
			}
			blk := fn.Block(bid)
			var m ssa.ValueID
			for pi := range blk.NumPreds() {
				p := blk.Pred(pi)
				if reachable[p] && outMem[p] != ssa.NoValue {
					m = outMem[p]
					break
				}
			}
			if m != inMem[bid] {
				inMem[bid] = m
				changed = true
			}
			nextOut := m
			if lastMem[bid] != ssa.NoValue {
				nextOut = lastMem[bid]
			}
			if nextOut != outMem[bid] {
				outMem[bid] = nextOut
				changed = true
			}
		}
	}
	return inMem
}

// rebuildWithSplitAllocs rewrites fn into a fresh CFG with every planned entry
// OpAlloc promoted to SSA values in its unaliased prefix and materialized only
// at its cold / post-suspend sites.
func rebuildWithSplitAllocs(pkg *goir.Package, fn goir.Func, plans []allocSplitPlan) {
	dt := fn.DomTree()
	rpo := dt.RPO()
	nBlocks := fn.NumBlocks()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}
	origInMem := computeOrigBlockInMem(fn, rpo, reachable)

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

	type planState struct {
		plan       *allocSplitPlan
		elemT      goir.Type
		curVal     ssa.ValueID
		inRegion   int
		regionPtr  []ssa.ValueID
		outVal     []ssa.ValueID
		emittedPhi []goir.Value
	}
	states := make([]planState, len(plans))
	allocByID := make(map[ssa.ValueID]*planState, len(plans))
	ptrByID := make(map[ssa.ValueID]*planState, len(plans))
	memOutByID := make(map[ssa.ValueID]*planState, len(plans))
	matByVal := make(map[ssa.ValueID]*planState)
	for i := range plans {
		p := &plans[i]
		states[i] = planState{
			plan:       p,
			elemT:      pkg.Type(p.elemTID),
			regionPtr:  make([]ssa.ValueID, len(p.sites)+1),
			outVal:     make([]ssa.ValueID, nBlocks),
			emittedPhi: make([]goir.Value, nBlocks),
		}
		st := &states[i]
		allocByID[p.allocID] = st
		ptrByID[p.ptrID] = st
		memOutByID[p.memOutID] = st
		for vid := range p.matByVal {
			matByVal[vid] = st
		}
	}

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

	resolvePhiArg := func(arg ssa.ValueID, predBlk ssa.BlockID) ssa.ValueID {
		if st, ok := ptrByID[arg]; ok {
			if rIdx := st.plan.inRegionExit[predBlk]; rIdx > 0 {
				return st.regionPtr[rIdx]
			}
		}
		return valMap[arg].ID()
	}

	wireTerminator := func(oldBid ssa.BlockID, curBlk goir.Block) {
		ob := fn.Block(oldBid)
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
			var incomings []goir.PhiIncoming
			for pi, newPhi := range emittedPhis[tgtOld] {
				oldPhi := oldPhis[tgtOld][pi]
				incomings = append(incomings, goir.PhiIncoming{
					Phi:   newPhi.ID(),
					Value: resolvePhiArg(oldPhi.ArgID(oldPredIdx), oldBid),
				})
			}
			for i := range states {
				st := &states[i]
				if newPhi := st.emittedPhi[tgtOld]; newPhi.Valid() {
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   newPhi.ID(),
						Value: st.outVal[oldBid],
					})
				}
			}
			if len(incomings) > 0 {
				spec = spec.WithEdgePhis(si, incomings...)
			}
		}
		curBlk.Set(spec)
		curBlk.SetTermLoc(ob.TermLoc())
		curBlk.SetTermInlSite(ob.TermInlSite())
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
				phiArgs[k] = resolvePhiArg(v.ArgID(wp.oldPredIdx), wp.oldPredBid)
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

		for i := range states {
			st := &states[i]
			st.inRegion = st.plan.inRegionEntry[oldBid]
			if st.inRegion > 0 {
				st.curVal = ssa.NoValue
				continue
			}
			if st.plan.phiBlocks[oldBid] {
				preds := wiredPreds[oldBid]
				phiArgs := make([]ssa.ValueID, len(preds))
				for k, wp := range preds {
					phiArgs[k] = st.outVal[wp.oldPredBid]
				}
				newPhi := curBlk.AddPhi(st.plan.elemTID, phiArgs...)
				st.emittedPhi[oldBid] = newPhi
				st.curVal = newPhi.ID()
			} else if oldBid == 0 {
				st.curVal = ssa.NoValue
			} else {
				st.curVal = st.outVal[dt.IDom(oldBid)]
			}
		}

		resolveArg := func(arg ssa.ValueID) ssa.ValueID {
			if st, ok := ptrByID[arg]; ok && st.inRegion > 0 {
				return st.regionPtr[st.inRegion]
			}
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

			if st, ok := allocByID[vid]; ok {
				if st.plan.needInitZero {
					zv := curBlk.AddOp(goir.OpConstZero, st.plan.elemTID, ssa.NoValue, 0, 0, 0)
					st.curVal = zv.ID()
				}
				continue
			}
			if _, ok := ptrByID[vid]; ok {
				continue
			}
			if _, ok := memOutByID[vid]; ok {
				origLiveMem = vid
				valMap[vid] = fb.Value(curLiveMem)
				continue
			}

			if st, ok := matByVal[vid]; ok {
				rIdx := st.plan.matByVal[vid]
				site := st.plan.sites[rIdx-1]
				if site.isWrite {
					memIn := resolveMem(v.MemoryArg())
					res, m1 := curBlk.AddMemOp(goir.OpAlloc, memIn, 0, 0, st.plan.elemTID, []goir.TypeID{st.plan.ptrTID})
					res[0].Arg(0).SetLoc(v.Loc())
					res[0].Arg(0).SetInlSite(v.InlSite())
					var m2 goir.Value
					if v.Op() == goir.OpStore {
						_, m2 = curBlk.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, res[0].ID(), resolveArg(v.ArgID(1)))
					} else {
						_, m2 = curBlk.AddMemOp(goir.OpMemZero, m1.ID(), 0, 0, 0, nil, res[0].ID())
					}
					m2.SetLoc(v.Loc())
					m2.SetInlSite(v.InlSite())
					st.regionPtr[rIdx] = res[0].ID()
					st.inRegion = rIdx
					valMap[vid] = m2
					origLiveMem = vid
					curLiveMem = m2.ID()
					continue
				}
				res, m1 := curBlk.AddMemOp(goir.OpAlloc, curLiveMem, 0, 0, st.plan.elemTID, []goir.TypeID{st.plan.ptrTID})
				res[0].Arg(0).SetLoc(v.Loc())
				res[0].Arg(0).SetInlSite(v.InlSite())
				_, m2 := curBlk.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, res[0].ID(), st.curVal)
				m2.SetLoc(v.Loc())
				m2.SetInlSite(v.InlSite())
				st.regionPtr[rIdx] = res[0].ID()
				st.inRegion = rIdx
				curLiveMem = m2.ID()
			}

			if v.NumArgs() >= 1 {
				if st, ok := ptrByID[v.ArgID(0)]; ok && st.inRegion == 0 {
					if isWholeStoreTo(v, st.plan.ptrID, st.elemT) {
						if v.Op() == goir.OpStore {
							st.curVal = resolveArg(v.ArgID(1))
						} else {
							zv := curBlk.AddOp(goir.OpConstZero, st.plan.elemTID, ssa.NoValue, 0, 0, 0)
							st.curVal = zv.ID()
						}
						memIn := resolveMem(v.MemoryArg())
						valMap[vid] = fb.Value(memIn)
						origLiveMem = vid
						curLiveMem = memIn
						continue
					}
					if isWholeLoadFrom(v, st.plan.ptrID, st.elemT) {
						valMap[vid] = fb.Value(st.curVal)
						continue
					}
				}
			}

			nv := emitClonedSplitValue(fb, curBlk, v, resolveArg, resolveMem)
			valMap[vid] = nv
			if v.IsMemory() {
				origLiveMem = vid
				curLiveMem = nv.ID()
			}
		}

		for i := range states {
			st := &states[i]
			if rIdx := st.plan.exitBlocks[oldBid]; rIdx > 0 {
				exitLd := curBlk.AddOp(goir.OpLoad, st.plan.elemTID, curLiveMem, 0, 0, 0, st.regionPtr[rIdx])
				st.outVal[oldBid] = exitLd.ID()
			} else if st.inRegion == 0 {
				st.outVal[oldBid] = st.curVal
			}
		}

		wireTerminator(oldBid, curBlk)
	}

	remapVal := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue {
			return ssa.NoValue
		}
		if nv, ok := valMap[id]; ok {
			return nv.ID()
		}
		if _, dropped := allocByID[id]; dropped {
			return ssa.NoValue
		}
		if _, dropped := ptrByID[id]; dropped {
			return ssa.NoValue
		}
		if ov := fn.Value(id); ov.Valid() && !reachable[ov.BlockID()] {
			return ssa.NoValue
		}
		panic(fmt.Sprintf("escape: missing remap for v%d in %s", id, fn.Sym()))
	}
	fn.RemapResultSlots(fb, remapVal)
	fn.RemapVars(fb, remapVal)
	pkg.ReplaceFunc(fb)
}

func emitClonedSplitValue(
	fb *goir.FuncBuilder,
	blk goir.Block,
	v goir.Value,
	resolveArg func(ssa.ValueID) ssa.ValueID,
	resolveMem func(ssa.ValueID) ssa.ValueID,
) goir.Value {
	switch v.Op() {
	case goir.OpInitMem:
		return fb.Value(fb.InitMem())
	case goir.OpParam:
		return fb.Value(fb.Param(int(v.AuxInt())))
	case goir.OpConstInt:
		nv := blk.AddConstInt(v.TypeID(), v.AuxInt())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpConstNil:
		nv := blk.AddConstNil(v.TypeID())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpConstString:
		nv := blk.AddConstString(v.TypeID(), v.SymName())
		nv.SetFlags(v.Flags())
		return nv
	case goir.OpUndef:
		nv := blk.AddUndef(v.TypeID())
		nv.SetFlags(v.Flags())
		return nv
	}
	memID := ssa.NoValue
	if !v.IsPure() {
		memID = resolveMem(v.MemoryArg())
	}
	args := make([]ssa.ValueID, v.NumArgs())
	for ai := range v.NumArgs() {
		args[ai] = resolveArg(v.ArgID(ai))
	}
	auxSym := goir.SymID(0)
	if v.Op().UsesAuxSym() {
		auxSym = v.AuxSym()
	}
	auxType := goir.TypeID(0)
	if v.Op().UsesAuxType() {
		auxType = v.AuxType()
	}
	nv := blk.AddOp(v.Op(), v.TypeID(), memID, v.AuxInt(), auxSym, auxType, args...)
	nv.SetFlags(v.Flags())
	nv.SetLoc(v.Loc())
	nv.SetInlSite(v.InlSite())
	return nv
}
