package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type roFieldLoad struct {
	loadID ssa.ValueID
	path   []int64
	types  []goir.TypeID
}

type roStructAllocPlan struct {
	allocID    ssa.ValueID
	ptrID      ssa.ValueID
	memOutID   ssa.ValueID
	elemTID    goir.TypeID
	storeID    ssa.ValueID // ssa.NoValue when zero-init only
	storeVal   ssa.ValueID // ssa.NoValue when zero-init only
	zeros      []ssa.ValueID
	fieldAddrs []ssa.ValueID
	wholeLoads []ssa.ValueID
	fieldLoads []roFieldLoad
}

// eliminateReadOnlyStructAllocs eliminates single-dominating-store (or zero-init)
// read-only struct OpAllocs whose address never escapes and whose fields are
// only read through OpFieldAddr -> OpLoad or whole-object OpLoad. Emitting
// OpSelectN field extractions directly at the single OpStore removes both the
// local struct allocation (including >64B structs like reflect.Method and
// reflect.StructField across suspend points) and dead copies.
func eliminateReadOnlyStructAllocs(pkg *goir.Package, fn goir.Func) bool {
	if !fn.HasFeature(goir.FeatHasAllocSite) {
		return false
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return false
	}

	excluded := goir.ResultSlotExclusions(fn)
	useIdx := goir.BuildUseIndex(fn, rpo)

	var plans []roStructAllocPlan
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() != goir.OpAlloc || !v.Type().IsTuple() || excluded[vid] || useIdx.UsedInCtrl[vid] {
				continue
			}
			elemT := allocElemType(pkg, v)
			if !elemT.Valid() || elemT.Kind() != goir.TypeStruct || elemT.Size() <= 0 {
				continue
			}
			ptrID, memOutID := goir.FindAdjacentTupleProjs(b, vi, vid)
			if ptrID == ssa.NoValue || memOutID == ssa.NoValue || excluded[ptrID] || useIdx.UsedInCtrl[ptrID] {
				continue
			}
			onlyProj := true
			for _, uid := range useIdx.Users[vid] {
				if uid != ptrID && uid != memOutID {
					onlyProj = false
					break
				}
			}
			if !onlyProj {
				continue
			}

			plan, ok := analyzeReadOnlyStructAlloc(pkg, fn, dt, bid, vid, ptrID, memOutID, elemT, useIdx.Users, useIdx.UsedInCtrl, useIdx.ValPos)
			if ok {
				plans = append(plans, plan)
			}
		}
	}
	if len(plans) == 0 {
		return false
	}

	rebuildWithoutReadOnlyStructAllocs(pkg, fn, rpo, plans)
	return true
}

func analyzeReadOnlyStructAlloc(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	allocBlk ssa.BlockID,
	allocID, ptrID, memOutID ssa.ValueID,
	elemT goir.Type,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
	valPos []int,
) (roStructAllocPlan, bool) {
	var stores, zeros, wholeLoads, fieldAddrs []ssa.ValueID
	var fieldLoads []roFieldLoad

	const maxFieldDepth = 4
	var walkFieldAddr func(faID ssa.ValueID, curT goir.Type, path []int64, types []goir.TypeID, depth int) bool
	walkFieldAddr = func(faID ssa.ValueID, curT goir.Type, path []int64, types []goir.TypeID, depth int) bool {
		if depth > maxFieldDepth || usedInCtrl[faID] {
			return false
		}
		fieldAddrs = append(fieldAddrs, faID)
		for _, uid := range users[faID] {
			uv := fn.Value(uid)
			switch uv.Op() {
			case goir.OpLoad:
				if uv.NumArgs() != 1 || uv.ArgID(0) != faID || uv.Type().IsTuple() || !uv.Type().Identical(curT) {
					return false
				}
				if isLargeAggregateType(curT) {
					return false
				}
				pCopy := append([]int64(nil), path...)
				tCopy := append([]goir.TypeID(nil), types...)
				fieldLoads = append(fieldLoads, roFieldLoad{loadID: uid, path: pCopy, types: tCopy})
			case goir.OpFieldAddr:
				if uv.NumArgs() != 1 || uv.ArgID(0) != faID || curT.Kind() != goir.TypeStruct {
					return false
				}
				idx := int(uv.AuxInt())
				if idx < 0 || idx >= curT.NumFields() {
					return false
				}
				ft := curT.FieldType(idx)
				if !walkFieldAddr(uid, ft, append(path, int64(idx)), append(types, ft.ID()), depth+1) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}

	for _, uid := range users[ptrID] {
		uv := fn.Value(uid)
		switch {
		case uv.Op() == goir.OpStore && isWholeStoreTo(uv, ptrID, elemT):
			stores = append(stores, uid)
		case uv.Op() == goir.OpMemZero && uv.NumArgs() == 1 && uv.ArgID(0) == ptrID:
			zeros = append(zeros, uid)
		case isWholeLoadFrom(uv, ptrID, elemT) && !uv.Type().IsTuple():
			wholeLoads = append(wholeLoads, uid)
		case uv.Op() == goir.OpFieldAddr && uv.NumArgs() == 1 && uv.ArgID(0) == ptrID:
			idx := int(uv.AuxInt())
			if idx < 0 || idx >= elemT.NumFields() {
				return roStructAllocPlan{}, false
			}
			ft := elemT.FieldType(idx)
			if !walkFieldAddr(uid, ft, []int64{int64(idx)}, []goir.TypeID{ft.ID()}, 1) {
				return roStructAllocPlan{}, false
			}
		default:
			return roStructAllocPlan{}, false
		}
	}

	// Only act when there is at least one field extraction or the struct alloc is dead.
	if len(fieldLoads) == 0 && len(wholeLoads) > 0 {
		return roStructAllocPlan{}, false
	}
	if len(stores) > 1 {
		return roStructAllocPlan{}, false
	}

	var storeID, storeVal ssa.ValueID
	if len(stores) == 1 {
		storeID = stores[0]
		sv := fn.Value(storeID)
		storeVal = sv.ArgID(1)
		stBlk := sv.BlockID()
		stPos := valPos[storeID]

		// Every OpMemZero must strictly precede the single dominating store in the same block.
		for _, zid := range zeros {
			zv := fn.Value(zid)
			if zv.BlockID() != stBlk || valPos[zid] >= stPos {
				return roStructAllocPlan{}, false
			}
		}

		// Every whole load and field load must be strictly dominated by storeID.
		domLoad := func(lid ssa.ValueID) bool {
			lb := fn.ValueBlock(lid)
			if lb == stBlk {
				return valPos[lid] > stPos
			}
			return dt.Dominates(stBlk, lb)
		}
		for _, lid := range wholeLoads {
			if !domLoad(lid) {
				return roStructAllocPlan{}, false
			}
		}
		for _, fl := range fieldLoads {
			if !domLoad(fl.loadID) {
				return roStructAllocPlan{}, false
			}
		}

		// Guard large-aggregate whole-load forwarding: storeVal must come from a
		// dedicated value source (call result, load, param, or const zero), never
		// an interior OpSelectN of a larger aggregate.
		if isLargeAggregateType(elemT) && len(wholeLoads) > 0 {
			stSrc := fn.Value(storeVal)
			switch stSrc.Op() {
			case goir.OpLoad, goir.OpParam, goir.OpConstZero:
			case goir.OpSelectN:
				if stSrc.NumArgs() != 1 || !stSrc.Arg(0).Type().IsTuple() {
					return roStructAllocPlan{}, false
				}
			default:
				return roStructAllocPlan{}, false
			}
		}
	} else {
		// Zero-initialized only: reject large-aggregate whole loads (which would
		// materialize a large OpConstZero temp).
		if len(wholeLoads) > 0 && isLargeAggregateType(elemT) {
			return roStructAllocPlan{}, false
		}
	}

	return roStructAllocPlan{
		allocID:    allocID,
		ptrID:      ptrID,
		memOutID:   memOutID,
		elemTID:    elemT.ID(),
		storeID:    storeID,
		storeVal:   storeVal,
		zeros:      zeros,
		fieldAddrs: fieldAddrs,
		wholeLoads: wholeLoads,
		fieldLoads: fieldLoads,
	}, true
}

func rebuildWithoutReadOnlyStructAllocs(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	plans []roStructAllocPlan,
) {
	dropVal := make(map[ssa.ValueID]bool, len(plans)*6)
	bypassMem := make(map[ssa.ValueID]bool, len(plans)*3)
	storePlan := make(map[ssa.ValueID]*roStructAllocPlan, len(plans))
	allocZeroPlan := make(map[ssa.ValueID]*roStructAllocPlan)
	loadToPlan := make(map[ssa.ValueID]*roStructAllocPlan, len(plans)*2)
	loadReplaced := make(map[ssa.ValueID]ssa.ValueID, len(plans)*4)

	for i := range plans {
		p := &plans[i]
		dropVal[p.allocID] = true
		dropVal[p.ptrID] = true
		bypassMem[p.memOutID] = true
		for _, z := range p.zeros {
			bypassMem[z] = true
		}
		for _, fa := range p.fieldAddrs {
			dropVal[fa] = true
		}
		for _, wl := range p.wholeLoads {
			loadToPlan[wl] = p
		}
		for _, fl := range p.fieldLoads {
			loadToPlan[fl.loadID] = p
		}
		if p.storeID != ssa.NoValue {
			bypassMem[p.storeID] = true
			storePlan[p.storeID] = p
		} else {
			allocZeroPlan[p.allocID] = p
		}
	}

	rw := goir.NewCFGRewriter(pkg, fn, rpo)
	rw.EnableLiveMem()

	emitExtracts := func(curBlk goir.Block, p *roStructAllocPlan, baseID ssa.ValueID, isZero bool) {
		type pathKey struct {
			parent ssa.ValueID
			idx    int64
		}
		cached := make(map[pathKey]ssa.ValueID, len(p.fieldLoads))
		for _, fl := range p.fieldLoads {
			if isZero {
				leafTID := fl.types[len(fl.types)-1]
				loadReplaced[fl.loadID] = emitTypedZero(pkg, curBlk, leafTID).ID()
				continue
			}
			cur := baseID
			for step, fIdx := range fl.path {
				k := pathKey{parent: cur, idx: fIdx}
				if hit, ok := cached[k]; ok {
					cur = hit
					continue
				}
				nv := curBlk.AddOp(goir.OpSelectN, fl.types[step], ssa.NoValue, fIdx, 0, 0, cur).ID()
				cached[k] = nv
				cur = nv
			}
			loadReplaced[fl.loadID] = cur
		}
		for _, wl := range p.wholeLoads {
			if isZero {
				loadReplaced[wl] = emitTypedZero(pkg, curBlk, p.elemTID).ID()
			} else {
				loadReplaced[wl] = baseID
			}
		}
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

			if p, ok := allocZeroPlan[vid]; ok {
				emitExtracts(curBlk, p, ssa.NoValue, true)
				continue
			}
			if dropVal[vid] {
				continue
			}
			if bypassMem[vid] {
				if p, ok := storePlan[vid]; ok {
					srcID := rw.Lookup(p.storeVal)
					isZero := fn.Value(p.storeVal).Op() == goir.OpConstZero
					emitExtracts(curBlk, p, srcID, isZero)
				}
				origIn := ssa.NoValue
				if !v.IsPure() {
					origIn = v.MemoryArg()
				}
				rw.BypassMem(vid, origIn)
				continue
			}
			if _, ok := loadToPlan[vid]; ok {
				rw.MapValue(vid, loadReplaced[vid])
				continue
			}

			rw.CloneValue(curBlk.BlockID(), v)
		}

		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool { return dropVal[id] }, "escape: scalarize")
}
