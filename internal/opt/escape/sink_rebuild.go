package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func computeSSALiveBlocks(
	fn goir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	allocBlk ssa.BlockID,
	allocPos int,
	inRegionEntry []int,
	siteBlkIdx map[ssa.BlockID]int,
	sites []allocMatSite,
	ptrID ssa.ValueID,
	elemT goir.Type,
	fieldLoads map[ssa.ValueID]roFieldLoad,
) []bool {
	nBlocks := fn.NumBlocks()
	hasKillBeforeUse := make([]bool, nBlocks)
	liveIn := make([]bool, nBlocks)
	var work []ssa.BlockID

	markLive := func(b ssa.BlockID) {
		if b == allocBlk {
			return
		}
		if !liveIn[b] {
			liveIn[b] = true
			work = append(work, b)
		}
	}

	hasKillBeforeUse[allocBlk] = true
	for _, bid := range rpo {
		if inRegionEntry[bid] > 0 {
			continue
		}
		b := fn.Block(bid)
		startPos := 0
		if bid == allocBlk {
			startPos = allocPos + 1
		}
		stopPos := b.NumValues()
		needAtStop := false
		if rIdx := siteBlkIdx[bid]; rIdx > 0 {
			s := sites[rIdx-1]
			stopPos = s.pos
			needAtStop = !s.isWrite
		}
		seenWrite := bid == allocBlk
		for vi := startPos; vi < stopPos; vi++ {
			v := b.Value(vi)
			if isWholeLoadFrom(v, ptrID, elemT) {
				if !seenWrite {
					markLive(bid)
				}
			} else if _, isFL := fieldLoads[v.ID()]; isFL {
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

// rebuildWithSplitAllocs rewrites fn into a fresh CFG with every planned entry
// OpAlloc promoted to SSA values in its unaliased prefix and materialized only
// at its cold / post-suspend sites.
func rebuildWithSplitAllocs(pkg *goir.Package, fn goir.Func, plans []allocSplitPlan) {
	dt := fn.DomTree()
	rpo := dt.RPO()
	nBlocks := fn.NumBlocks()

	rw := goir.NewCFGRewriter(pkg, fn, rpo)
	rw.EnableLiveMem()
	exitLiveMem := make([]ssa.ValueID, nBlocks)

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
	fieldAddrByID := make(map[ssa.ValueID]*planState)
	fieldLoadByID := make(map[ssa.ValueID]*planState)
	matByVal := make(map[ssa.ValueID][]*planState)
	matAtEnd := make(map[ssa.BlockID][]*planState)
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
		for fa := range p.fieldAddrs {
			fieldAddrByID[fa] = st
		}
		for fl := range p.fieldLoads {
			fieldLoadByID[fl] = st
		}
		for vid := range p.matByVal {
			matByVal[vid] = append(matByVal[vid], st)
		}
		for bid := range p.matAtEnd {
			matAtEnd[bid] = append(matAtEnd[bid], st)
		}
	}

	resolvePhiArg := func(oldPhi goir.Value, arg ssa.ValueID, predBlk ssa.BlockID) ssa.ValueID {
		if oldPhi.IsMemory() {
			if em := exitLiveMem[predBlk]; em != ssa.NoValue {
				return em
			}
		}
		if st, ok := ptrByID[arg]; ok {
			if rIdx := st.plan.inRegionExit[predBlk]; rIdx > 0 {
				return st.regionPtr[rIdx]
			}
		}
		return rw.Lookup(arg)
	}
	resolveArg := func(arg ssa.ValueID) ssa.ValueID {
		if st, ok := ptrByID[arg]; ok && st.inRegion > 0 {
			return st.regionPtr[st.inRegion]
		}
		return rw.Lookup(arg)
	}
	phiOpts := goir.PhiEmitOpts{ResolveArg: resolvePhiArg}

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BlockHandle(oldBid)

		rw.SeedBlockMem(oldBid)
		_, _, _ = rw.EmitPhisWith(oldBid, phiOpts)

		preds := rw.WiredPreds(oldBid)
		for i := range states {
			st := &states[i]
			st.inRegion = st.plan.inRegionEntry[oldBid]
			if st.inRegion > 0 {
				st.curVal = ssa.NoValue
				continue
			}
			if st.plan.phiBlocks[oldBid] {
				phiArgs := make([]ssa.ValueID, len(preds))
				for k, wp := range preds {
					phiArgs[k] = st.outVal[wp.SrcOldBlk]
				}
				newPhi := curBlk.AddPhi(st.plan.elemTID, phiArgs...)
				st.emittedPhi[oldBid] = newPhi
				st.curVal = newPhi.ID()
			} else if oldBid == 0 || oldBid == st.plan.allocBlk || !dt.Dominates(st.plan.allocBlk, oldBid) {
				st.curVal = ssa.NoValue
			} else {
				st.curVal = st.outVal[dt.IDom(oldBid)]
			}
		}

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()

			if st, ok := allocByID[vid]; ok {
				if st.plan.needInitZero {
					st.curVal = emitTypedZero(pkg, curBlk, st.plan.elemTID).ID()
				}
				continue
			}
			if _, ok := ptrByID[vid]; ok {
				continue
			}
			if _, ok := memOutByID[vid]; ok {
				rw.BypassMem(vid, ssa.NoValue)
				continue
			}
			if st, ok := fieldAddrByID[vid]; ok && st.inRegion == 0 {
				continue
			}
			if st, ok := fieldLoadByID[vid]; ok && st.inRegion == 0 {
				fl := st.plan.fieldLoads[vid]
				cur := st.curVal
				for step, fIdx := range fl.path {
					nv := curBlk.AddOp(goir.OpSelectN, fl.types[step], ssa.NoValue, fIdx, 0, 0, cur)
					nv.SetLoc(v.Loc())
					nv.SetInlSite(v.InlSite())
					cur = nv.ID()
				}
				rw.MapValue(vid, cur)
				continue
			}

			if mats := matByVal[vid]; len(mats) > 0 {
				if len(mats) == 1 && mats[0].plan.sites[mats[0].plan.matByVal[vid]-1].isWrite {
					st := mats[0]
					rIdx := st.plan.matByVal[vid]
					res, m1 := curBlk.AddMemOp(goir.OpAlloc, rw.ResolveMem(v.MemoryArg()), 0, 0, st.plan.elemTID, []goir.TypeID{st.plan.ptrTID})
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
					rw.MapMem(vid, m2.ID())
					continue
				}
				for _, st := range mats {
					rIdx := st.plan.matByVal[vid]
					res, m1 := curBlk.AddMemOp(goir.OpAlloc, rw.CurMem(), 0, 0, st.plan.elemTID, []goir.TypeID{st.plan.ptrTID})
					res[0].Arg(0).SetLoc(v.Loc())
					res[0].Arg(0).SetInlSite(v.InlSite())
					_, m2 := curBlk.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, res[0].ID(), st.curVal)
					m2.SetLoc(v.Loc())
					m2.SetInlSite(v.InlSite())
					st.regionPtr[rIdx] = res[0].ID()
					st.inRegion = rIdx
					rw.SetCurMem(m2.ID())
				}
			}

			if v.NumArgs() >= 1 {
				if st, ok := ptrByID[v.ArgID(0)]; ok && st.inRegion == 0 {
					if isWholeStoreTo(v, st.plan.ptrID, st.elemT) {
						if v.Op() == goir.OpStore {
							st.curVal = resolveArg(v.ArgID(1))
						} else {
							st.curVal = emitTypedZero(pkg, curBlk, st.plan.elemTID).ID()
						}
						rw.BypassMem(vid, v.MemoryArg())
						continue
					}
					if isWholeLoadFrom(v, st.plan.ptrID, st.elemT) {
						rw.MapValue(vid, st.curVal)
						continue
					}
				}
			}

			rw.CloneValueWith(curBlk.BlockID(), v, resolveArg, nil)
		}

		if mats := matAtEnd[oldBid]; len(mats) > 0 {
			for _, st := range mats {
				rIdx := st.plan.matAtEnd[oldBid]
				res, m1 := curBlk.AddMemOp(goir.OpAlloc, rw.CurMem(), 0, 0, st.plan.elemTID, []goir.TypeID{st.plan.ptrTID})
				res[0].Arg(0).SetLoc(ob.TermLoc())
				res[0].Arg(0).SetInlSite(ob.TermInlSite())
				_, m2 := curBlk.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, res[0].ID(), st.curVal)
				m2.SetLoc(ob.TermLoc())
				m2.SetInlSite(ob.TermInlSite())
				st.regionPtr[rIdx] = res[0].ID()
				st.inRegion = rIdx
				rw.SetCurMem(m2.ID())
			}
		}

		for i := range states {
			st := &states[i]
			if rIdx := st.plan.exitBlocks[oldBid]; rIdx > 0 {
				exitLd := curBlk.AddOp(goir.OpLoad, st.plan.elemTID, rw.CurMem(), 0, 0, 0, st.regionPtr[rIdx])
				st.outVal[oldBid] = exitLd.ID()
			} else if st.inRegion == 0 {
				st.outVal[oldBid] = st.curVal
			}
		}

		exitLiveMem[oldBid] = rw.CurMem()
		rw.WireTerminatorWith(oldBid, curBlk.BlockID(), goir.TermWireOpts{
			ResolvePhiArg: resolvePhiArg,
			ExtraEdgePhis: func(tgtOld ssa.BlockID, dst []goir.PhiIncoming) []goir.PhiIncoming {
				for i := range states {
					st := &states[i]
					if newPhi := st.emittedPhi[tgtOld]; newPhi.Valid() {
						dst = append(dst, goir.PhiIncoming{Phi: newPhi.ID(), Value: st.outVal[oldBid]})
					}
				}
				return dst
			},
		})
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool {
		_, dropA := allocByID[id]
		_, dropP := ptrByID[id]
		_, dropFA := fieldAddrByID[id]
		return dropA || dropP || dropFA
	}, "escape")
}
