package escape

import (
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
func sinkColdClosures(pkg *goir.Package, fn goir.Func, cache *ssa.Cache) bool {
	if !fn.HasFeature(goir.FeatHasAllocSite) || hasBeforeFork(fn) {
		return false
	}
	dt := fn.DomTreeWithCache(cache)
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return false
	}

	useIdx := goir.BuildUseIndex(fn, rpo)
	origInMem := goir.ComputeBlockInMem(fn, rpo)
	var (
		loopInfo      goir.LoopInfo
		loopInfoReady bool
	)

	var cands []closureSinkPlan
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpMakeClosure || !v.Type().IsTuple() || goir.IsZeroAllocClosure(v) || useIdx.UsedInCtrl[vid] {
				continue
			}
			cloValID, cloMemID := goir.FindAdjacentTupleProjs(b, vi, vid)
			if cloValID == ssa.NoValue || cloMemID == ssa.NoValue || useIdx.UsedInCtrl[cloValID] {
				continue
			}
			onlyProj := true
			for _, uid := range useIdx.Users[vid] {
				if uid != cloValID && uid != cloMemID {
					onlyProj = false
					break
				}
			}
			if !onlyProj {
				continue
			}

			cloUsers := useIdx.Users[cloValID]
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
			if !loopInfoReady {
				loopInfoReady = true
				loopInfo = fn.LoopInfoWithCache(cache)
			}
			if !loopInfo.SameOrOuterLoops(bid, targetBlk) {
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
				if targetPos < 0 || useIdx.ValPos[uid] < targetPos {
					targetPos = useIdx.ValPos[uid]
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
			if !canInsertMemBeforeOrSuccPhi(fn, targetBlk, targetPos, nil) {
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
				if tv.IsMemory() || goir.IsTupleWithTrailingMem(tv.Type()) {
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

	rebuildWithSunkClosures(pkg, fn, rpo, plans)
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
	plans []closureSinkPlan,
) {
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

	rw := goir.NewCFGRewriter(pkg, fn, rpo)
	rw.EnableLiveMem()

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)

		emitInserted := func(pos int) {
			for _, p := range inserts[insertKey{blk: oldBid, pos: pos}] {
				origClo := fn.Value(p.cloID)
				args := make([]ssa.ValueID, origClo.NumArgs())
				for ai := range origClo.NumArgs() {
					args[ai] = rw.Lookup(origClo.ArgID(ai))
				}
				resTID := fn.Value(p.cloValID).TypeID()
				res, mOut := curBlk.AddMemOp(goir.OpMakeClosure, rw.CurMem(), origClo.AuxInt(), origClo.AuxSym(), origClo.AuxType(), []goir.TypeID{resTID}, args...)
				cloOp := res[0].Arg(0)
				cloOp.SetFlags(origClo.Flags())
				cloOp.SetLoc(origClo.Loc())
				cloOp.SetInlSite(origClo.InlSite())
				res[0].SetLoc(origClo.Loc())
				res[0].SetInlSite(origClo.InlSite())
				rw.MapValue(p.cloValID, res[0].ID())
				rw.SetCurMem(mOut.ID())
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
				rw.BypassMem(vid, fn.Value(v.ArgID(0)).MemoryArg())
				continue
			}

			rw.CloneValue(curBlk.BlockID(), v)
		}
		emitInserted(ob.NumValues())

		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool { return dropClo[id] }, "escape: sinkClosure")
}
