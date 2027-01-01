package escape

import (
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

	excluded := goir.ResultSlotExclusions(fn)
	useIdx := goir.BuildUseIndex(fn, rpo)
	hasNoEscapeCall := false
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == "internal/abi.NoEscape" {
				hasNoEscapeCall = true
				break
			}
		}
		if hasNoEscapeCall {
			break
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
			if v.Op() != goir.OpAlloc || !v.Type().IsTuple() || excluded[vid] || useIdx.UsedInCtrl[vid] {
				continue
			}
			elemT := allocElemType(pkg, v)
			if !elemT.Valid() || elemT.Size() <= 0 || isLargeAggregateType(elemT) {
				continue
			}
			ptrID, _ := goir.FindAdjacentTupleProjs(b, vi, vid)
			if ptrID == ssa.NoValue || excluded[ptrID] || useIdx.UsedInCtrl[ptrID] {
				continue
			}
			if p, ok := planNoEscapeTrim(fn, dt, bid, ptrID, elemT, useIdx.Users, useIdx.UsedInCtrl, useIdx.ValPos); ok {
				plans = append(plans, p)
			}
		}
	}
	if len(plans) == 0 {
		return false
	}

	rebuildWithNoEscapeTrim(pkg, fn, rpo, plans)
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
						if !pv.IsMemory() && pv.Type().HasAnyPointer() && (len(users[pv.ID()]) > 0 || usedInCtrl[pv.ID()]) {
							return false
						}
						endPos = j
					}
				} else if !uv.IsMemory() && uv.Type().HasAnyPointer() && (len(users[uid]) > 0 || usedInCtrl[uid]) {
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
		if goir.IsTupleWithTrailingMem(v.Type()) {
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
	plans []noEscapeTrimPlan,
) {
	type posKey struct {
		blk ssa.BlockID
		pos int
	}
	emitAfter := make(map[posKey][]*noEscapeTrimPlan, len(plans))
	loadPlan := make(map[ssa.ValueID]*noEscapeTrimPlan, len(plans)*2)
	reloadedVal := make([]ssa.ValueID, len(plans))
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

	rw := goir.NewCFGRewriter(pkg, fn, rpo)
	rw.EnableLiveMem()

	for _, oldBid := range rw.RPO() {
		ob := fn.Block(oldBid)
		curBlk := rw.BeginBlock(oldBid)

		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op() == goir.OpPhi {
				continue
			}
			vid := v.ID()

			if p, ok := loadPlan[vid]; ok {
				rw.MapValue(vid, reloadedVal[planIndex[p]])
				continue
			}

			rw.CloneValue(curBlk.BlockID(), v)

			if list := emitAfter[posKey{blk: oldBid, pos: vi}]; len(list) > 0 {
				for _, p := range list {
					ld := curBlk.AddOp(goir.OpLoad, p.elemTID, rw.CurMem(), 0, 0, 0, rw.Lookup(p.ptrID))
					reloadedVal[planIndex[p]] = ld.ID()
				}
			}
		}

		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, nil, "escape: trimNoEscape")
}
