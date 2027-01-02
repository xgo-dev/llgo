package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type zeroAllocLoad struct {
	loadID   ssa.ValueID
	dataID   ssa.ValueID // equals loadID when non-tuple
	memOutID ssa.ValueID // ssa.NoValue when non-tuple
}

type zeroAllocRewrite struct {
	opID  ssa.ValueID
	dstID ssa.ValueID
}

type zeroOnlyAllocPlan struct {
	allocID   ssa.ValueID
	ptrID     ssa.ValueID
	memOutID  ssa.ValueID
	zeros     []ssa.ValueID
	loads     []zeroAllocLoad
	toMemZero []zeroAllocRewrite
}

// eliminateZeroOnlyAllocs eliminates:
//  1. Large (>64 B) pointer-free OpStore(dst, OpConstZero) -> OpMemZero(dst)
//     and dead large OpConstZero values (preventing backend lowering from
//     materializing huge stack allocas or heap gcAllocNoScan zero buffers, e.g.
//     `e.longTable = [524288]prevEntry{}`), and
//  2. Read-only zero-initialized OpAlloc/OpHeapAlloc allocations of any size
//     whose address never escapes and is only read via OpMemCopy(dst, ptr) or
//     OpStore(dst, OpLoad(ptr)), rewriting pointer-free copies directly to
//     OpMemZero(dst).
func hasLargeConstZero(fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpConstZero && v.Type().Valid() && v.Type().Size() > 64 {
				return true
			}
		}
	}
	return false
}

func eliminateZeroOnlyAllocs(pkg *goir.Package, fn goir.Func) bool {
	if !fn.HasFeature(goir.FeatHasAllocSite) && !hasLargeConstZero(fn) {
		return false
	}
	dt := fn.DomTree()
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return false
	}

	excluded := goir.ResultSlotExclusions(fn)
	useIdx := goir.BuildUseIndex(fn, rpo)

	var plans []zeroOnlyAllocPlan
	var deadConstZeros []ssa.ValueID
	var constZeroStores []zeroAllocRewrite

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpConstZero && !useIdx.UsedInCtrl[vid] {
				zt := v.Type()
				if zt.Valid() && zt.Size() > 64 {
					allRewritable := true
					var zStores []zeroAllocRewrite
					for _, uid := range useIdx.Users[vid] {
						uv := fn.Value(uid)
						if uv.Op() == goir.OpStore && uv.NumArgs() >= 2 && uv.ArgID(1) == vid &&
							!zt.HasPointers() && uv.IsMemory() && !uv.Type().IsTuple() && !useIdx.UsedInCtrl[uid] &&
							canZeroTargetPtr(uv.Arg(0), zt.Size()) {
							zStores = append(zStores, zeroAllocRewrite{opID: uid, dstID: uv.ArgID(0)})
						} else {
							allRewritable = false
							break
						}
					}
					if allRewritable {
						deadConstZeros = append(deadConstZeros, vid)
						constZeroStores = append(constZeroStores, zStores...)
					} else if len(zStores) > 0 {
						constZeroStores = append(constZeroStores, zStores...)
					}
				}
				continue
			}
			if !fn.HasFeature(goir.FeatHasAllocSite) {
				continue
			}
			if (v.Op() != goir.OpAlloc && v.Op() != goir.OpHeapAlloc) || !v.Type().IsTuple() || excluded[vid] || useIdx.UsedInCtrl[vid] {
				continue
			}
			elemT := allocElemType(pkg, v)
			if !elemT.Valid() || elemT.Size() <= 0 {
				continue
			}
			ptrID, memOutID := goir.FindTupleProjs(b, vid)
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
			if plan, ok := analyzeZeroOnlyAlloc(fn, vid, ptrID, memOutID, elemT, useIdx.Users, useIdx.UsedInCtrl); ok {
				plans = append(plans, plan)
			}
		}
	}
	if len(plans) == 0 && len(deadConstZeros) == 0 && len(constZeroStores) == 0 {
		return false
	}

	rebuildWithoutZeroOnlyAllocs(pkg, fn, rpo, plans, deadConstZeros, constZeroStores)
	return true
}

func canZeroTargetPtr(dst goir.Value, wantSize int64) bool {
	dstT := dst.Type()
	if !dstT.Valid() || dstT.Kind() != goir.TypePointer {
		return false
	}
	elem := dstT.Elem()
	return elem.Valid() && elem.Size() == wantSize && !elem.HasPointers()
}

func analyzeZeroOnlyAlloc(
	fn goir.Func,
	allocID, ptrID, memOutID ssa.ValueID,
	elemT goir.Type,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
) (zeroOnlyAllocPlan, bool) {
	elemSize := elemT.Size()
	hasPtrs := elemT.HasPointers()
	var zeros []ssa.ValueID
	var loads []zeroAllocLoad
	var toMemZero []zeroAllocRewrite

	for _, uid := range users[ptrID] {
		uv := fn.Value(uid)
		switch {
		case uv.Op() == goir.OpMemZero && uv.NumArgs() == 1 && uv.ArgID(0) == ptrID:
			if !uv.IsMemory() || uv.Type().IsTuple() || usedInCtrl[uid] {
				return zeroOnlyAllocPlan{}, false
			}
			zeros = append(zeros, uid)

		case uv.Op() == goir.OpMemCopy && uv.NumArgs() >= 2 && uv.ArgID(1) == ptrID && uv.ArgID(0) != ptrID:
			if hasPtrs || !uv.IsMemory() || uv.Type().IsTuple() || usedInCtrl[uid] {
				return zeroOnlyAllocPlan{}, false
			}
			if uv.NumArgs() >= 3 {
				szV := uv.Arg(2)
				if szV.Op() != goir.OpConstInt || szV.AuxInt() != elemSize {
					return zeroOnlyAllocPlan{}, false
				}
			} else if uv.AuxInt() != 0 && uv.AuxInt() != elemSize {
				return zeroOnlyAllocPlan{}, false
			}
			if !canZeroTargetPtr(uv.Arg(0), elemSize) {
				return zeroOnlyAllocPlan{}, false
			}
			toMemZero = append(toMemZero, zeroAllocRewrite{opID: uid, dstID: uv.ArgID(0)})

		case isWholeLoadFrom(uv, ptrID, elemT):
			if usedInCtrl[uid] {
				return zeroOnlyAllocPlan{}, false
			}
			dataID := uid
			memID := ssa.NoValue
			if uv.Type().IsTuple() {
				lb := fn.Block(uv.BlockID())
				dID, mID := goir.FindTupleProjs(lb, uid)
				if dID == ssa.NoValue || mID == ssa.NoValue || usedInCtrl[dID] {
					return zeroOnlyAllocPlan{}, false
				}
				for _, luid := range users[uid] {
					if luid != dID && luid != mID {
						return zeroOnlyAllocPlan{}, false
					}
				}
				dataID = dID
				memID = mID
			}
			for _, suid := range users[dataID] {
				sv := fn.Value(suid)
				if sv.Op() != goir.OpStore || sv.NumArgs() < 2 || sv.ArgID(1) != dataID || sv.ArgID(0) == ptrID {
					return zeroOnlyAllocPlan{}, false
				}
				if hasPtrs || !sv.IsMemory() || sv.Type().IsTuple() || usedInCtrl[suid] {
					return zeroOnlyAllocPlan{}, false
				}
				if !canZeroTargetPtr(sv.Arg(0), elemSize) {
					return zeroOnlyAllocPlan{}, false
				}
				toMemZero = append(toMemZero, zeroAllocRewrite{opID: suid, dstID: sv.ArgID(0)})
			}
			loads = append(loads, zeroAllocLoad{loadID: uid, dataID: dataID, memOutID: memID})

		default:
			return zeroOnlyAllocPlan{}, false
		}
	}

	if len(toMemZero) == 0 && len(zeros) == 0 && len(loads) == 0 {
		return zeroOnlyAllocPlan{}, false
	}

	return zeroOnlyAllocPlan{
		allocID:   allocID,
		ptrID:     ptrID,
		memOutID:  memOutID,
		zeros:     zeros,
		loads:     loads,
		toMemZero: toMemZero,
	}, true
}

func rebuildWithoutZeroOnlyAllocs(
	pkg *goir.Package,
	fn goir.Func,
	rpo []ssa.BlockID,
	plans []zeroOnlyAllocPlan,
	deadConstZeros []ssa.ValueID,
	constZeroStores []zeroAllocRewrite,
) {
	dropVal := make(map[ssa.ValueID]bool, len(plans)*4+len(deadConstZeros))
	bypassMem := make(map[ssa.ValueID]bool, len(plans)*3)
	rewriteToZero := make(map[ssa.ValueID]ssa.ValueID, len(plans)*2+len(constZeroStores))

	for _, zid := range deadConstZeros {
		dropVal[zid] = true
	}
	for _, rwOp := range constZeroStores {
		rewriteToZero[rwOp.opID] = rwOp.dstID
	}

	for i := range plans {
		p := &plans[i]
		dropVal[p.allocID] = true
		dropVal[p.ptrID] = true
		bypassMem[p.memOutID] = true
		for _, z := range p.zeros {
			bypassMem[z] = true
		}
		for _, ld := range p.loads {
			dropVal[ld.loadID] = true
			dropVal[ld.dataID] = true
			if ld.memOutID != ssa.NoValue {
				bypassMem[ld.memOutID] = true
			}
		}
		for _, rwOp := range p.toMemZero {
			rewriteToZero[rwOp.opID] = rwOp.dstID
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
			if dropVal[vid] {
				continue
			}
			if bypassMem[vid] {
				origIn := ssa.NoValue
				if !v.IsPure() {
					origIn = v.MemoryArg()
				}
				rw.BypassMem(vid, origIn)
				continue
			}
			if dstID, ok := rewriteToZero[vid]; ok {
				_, newMem := curBlk.AddMemOp(goir.OpMemZero, rw.ResolveMem(v.MemoryArg()), 0, 0, 0, nil, rw.Lookup(dstID))
				newMem.SetLoc(v.Loc())
				newMem.SetInlSite(v.InlSite())
				rw.MapMem(vid, newMem.ID())
				continue
			}

			rw.CloneValue(curBlk.BlockID(), v)
		}

		rw.WireTerminator(oldBid, curBlk.BlockID())
	}

	rw.Finish(pkg, func(id ssa.ValueID) bool { return dropVal[id] }, "escape: zero_alloc_elim")
}
