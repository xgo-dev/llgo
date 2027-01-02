package escape

import (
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

	rw := goir.NewCFGRewriter(pkg, fn, nil)
	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()
			if faID, ok := loadToFA[vid]; ok {
				rw.MapValue(vid, rw.Lookup(faID))
				continue
			}
			if v.Op() == goir.OpClosureEnv {
				nv := curBlk.AddOp(goir.OpClosureEnv, newEnvPtrTID, ssa.NoValue, v.AuxInt(), v.AuxSym(), v.AuxType())
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				rw.MapValue(vid, nv.ID())
				continue
			}
			if newTID, ok := faNewType[vid]; ok {
				nv := curBlk.AddOp(goir.OpFieldAddr, newTID, ssa.NoValue, v.AuxInt(), v.AuxSym(), v.AuxType(), rw.Lookup(v.ArgID(0)))
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				rw.MapValue(vid, nv.ID())
				continue
			}
			rw.CloneValue(curBlk.BlockID(), v)
		}

		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, nil, "escape: byval callee")
}

func rebuildCallerByVal(pkg *goir.Package, fn goir.Func, plans []byValCellPlan) {
	dropVal := make(map[ssa.ValueID]bool, len(plans)*3)
	bypassMem := make(map[ssa.ValueID]bool, len(plans)*2)
	bypassInMem := make(map[ssa.ValueID]ssa.ValueID, len(plans)*2)
	zeroPlanAt := make(map[ssa.ValueID]*byValCellPlan, len(plans))
	loadPlan := make(map[ssa.ValueID]*byValCellPlan, len(plans)*2)
	cloArgPlan := make(map[ssa.ValueID]map[int]*byValCellPlan, len(plans))
	planVal := make(map[*byValCellPlan]ssa.ValueID, len(plans))

	for i := range plans {
		p := &plans[i]
		dropVal[p.allocID] = true
		dropVal[p.ptrID] = true
		bypassMem[p.memID] = true
		bypassInMem[p.memID] = fn.Value(p.allocID).MemoryArg()
		for _, z := range p.zeros {
			bypassMem[z] = true
			bypassInMem[z] = fn.Value(z).MemoryArg()
		}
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

	rw := goir.NewCFGRewriter(pkg, fn, nil)
	rw.EnableLiveMem()

	resolvePlanVal := func(p *byValCellPlan) ssa.ValueID {
		if p.zeroInit {
			return planVal[p]
		}
		return rw.Lookup(p.storeVal)
	}

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()

			if p, ok := zeroPlanAt[vid]; ok {
				planVal[p] = emitTypedZero(pkg, curBlk, p.elemTID).ID()
				continue
			}
			if dropVal[vid] {
				continue
			}
			if bypassMem[vid] {
				rw.BypassMem(vid, bypassInMem[vid])
				continue
			}
			if p, ok := loadPlan[vid]; ok {
				rw.MapValue(vid, resolvePlanVal(p))
				continue
			}
			if argPlans, ok := cloArgPlan[vid]; ok {
				args := make([]ssa.ValueID, v.NumArgs())
				for ai := range v.NumArgs() {
					if p, rep := argPlans[ai]; rep {
						args[ai] = resolvePlanVal(p)
					} else {
						args[ai] = rw.Lookup(v.ArgID(ai))
					}
				}
				nv := curBlk.AddOp(goir.OpMakeClosure, v.TypeID(), rw.ResolveMem(v.MemoryArg()), v.AuxInt(), v.AuxSym(), v.AuxType(), args...)
				nv.SetFlags(v.Flags())
				nv.SetLoc(v.Loc())
				nv.SetInlSite(v.InlSite())
				rw.MapValue(vid, nv.ID())
				continue
			}

			rw.CloneValue(curBlk.BlockID(), v)
		}

		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool { return dropVal[id] }, "escape: byval caller")
}
