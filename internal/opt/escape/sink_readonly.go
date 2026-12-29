package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// isReadOnlyClosureCellField reports whether closure body callee only reads
// through capture-cell field fieldIdx (without mutating *cell, comparing its
// pointer identity, or passing it anywhere except read-only nested closures).
func isReadOnlyClosureCellField(pkg *goir.Package, callee goir.Func, fieldIdx, depth int) bool {
	if depth > 4 || !callee.Valid() || !callee.IsDefined() {
		return false
	}
	rpo := callee.DomTree().RPO()
	if len(rpo) == 0 {
		return false
	}
	useIdx := goir.BuildUseIndex(callee, rpo)
	var envIDs []ssa.ValueID
	for _, bid := range rpo {
		b := callee.Block(bid)
		for vi := range b.NumValues() {
			if b.Value(vi).Op() == goir.OpClosureEnv {
				envIDs = append(envIDs, b.ValueID(vi))
			}
		}
	}
	if len(envIDs) == 0 {
		return false
	}
	var isReadOnlyPtr func(pid ssa.ValueID, pDepth int) bool
	isReadOnlyPtr = func(pid ssa.ValueID, pDepth int) bool {
		if pDepth > 6 || useIdx.UsedInCtrl[pid] {
			return false
		}
		for _, uid := range useIdx.Users[pid] {
			uv := callee.Value(uid)
			switch uv.Op() {
			case goir.OpLoad:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid || uv.Type().IsTuple() {
					return false
				}
			case goir.OpNilCheck:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid {
					return false
				}
			case goir.OpFieldAddr:
				if uv.NumArgs() != 1 || uv.ArgID(0) != pid || !isReadOnlyPtr(uid, pDepth+1) {
					return false
				}
			case goir.OpMakeClosure:
				nested := pkg.Func(uv.SymName())
				if !nested.Valid() || !nested.IsDefined() || nested.Sym() == callee.Sym() {
					return false
				}
				for ai := range uv.NumArgs() {
					if uv.ArgID(ai) == pid && !isReadOnlyClosureCellField(pkg, nested, ai, depth+1) {
						return false
					}
				}
			default:
				return false
			}
		}
		return true
	}

	for _, eid := range envIDs {
		if useIdx.UsedInCtrl[eid] {
			return false
		}
		for _, uid := range useIdx.Users[eid] {
			uv := callee.Value(uid)
			if uv.Op() != goir.OpFieldAddr || uv.NumArgs() != 1 || uv.ArgID(0) != eid || useIdx.UsedInCtrl[uid] {
				return false
			}
			if int(uv.AuxInt()) != fieldIdx {
				continue
			}
			for _, luid := range useIdx.Users[uid] {
				lv := callee.Value(luid)
				if lv.Op() != goir.OpLoad || lv.NumArgs() != 1 || lv.ArgID(0) != uid || lv.Type().IsTuple() {
					return false
				}
				if !isReadOnlyPtr(luid, 0) {
					return false
				}
			}
		}
	}
	return true
}

// collectReadOnlyFieldChain verifies that an OpFieldAddr rooted at rootFA on
// struct type elemT feeds exclusively into non-tuple OpLoad instructions (via
// nested OpFieldAddr chains up to depth 4) dominated by allocBlk.
func collectReadOnlyFieldChain(
	fn goir.Func,
	dt *ssa.DomTree,
	allocBlk ssa.BlockID,
	rootFA ssa.ValueID,
	elemT goir.Type,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
) ([]ssa.ValueID, []roFieldLoad, bool) {
	if usedInCtrl[rootFA] {
		return nil, nil, false
	}
	rootV := fn.Value(rootFA)
	idx := int(rootV.AuxInt())
	if idx < 0 || idx >= elemT.NumFields() {
		return nil, nil, false
	}
	var addrs []ssa.ValueID
	var loads []roFieldLoad
	const maxFieldDepth = 4
	var walk func(faID ssa.ValueID, curT goir.Type, path []int64, types []goir.TypeID, depth int) bool
	walk = func(faID ssa.ValueID, curT goir.Type, path []int64, types []goir.TypeID, depth int) bool {
		if depth > maxFieldDepth || usedInCtrl[faID] || !dt.Dominates(allocBlk, fn.ValueBlock(faID)) {
			return false
		}
		addrs = append(addrs, faID)
		for _, uid := range users[faID] {
			if !dt.Dominates(allocBlk, fn.ValueBlock(uid)) {
				return false
			}
			uv := fn.Value(uid)
			switch uv.Op() {
			case goir.OpLoad:
				if uv.NumArgs() != 1 || uv.ArgID(0) != faID || uv.Type().IsTuple() || !uv.Type().Identical(curT) || isLargeAggregateType(curT) {
					return false
				}
				loads = append(loads, roFieldLoad{
					loadID: uid,
					path:   append([]int64(nil), path...),
					types:  append([]goir.TypeID(nil), types...),
				})
			case goir.OpFieldAddr:
				if uv.NumArgs() != 1 || uv.ArgID(0) != faID || curT.Kind() != goir.TypeStruct {
					return false
				}
				fi := int(uv.AuxInt())
				if fi < 0 || fi >= curT.NumFields() {
					return false
				}
				ft := curT.FieldType(fi)
				if !walk(uid, ft, append(path, int64(fi)), append(types, ft.ID()), depth+1) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	ft := elemT.FieldType(idx)
	if !walk(rootFA, ft, []int64{int64(idx)}, []goir.TypeID{ft.ID()}, 1) {
		return nil, nil, false
	}
	return addrs, loads, true
}

// findHoistedMatSite walks up IDom from startBlk (stopping before allocBlk) to
// locate a valid Mode-1 write or Mode-2 block-end materialization anchor at
// equal or outer loop depth.
func findHoistedMatSite(
	fn goir.Func,
	dt *ssa.DomTree,
	allocBlk ssa.BlockID,
	startBlk ssa.BlockID,
	blockLoops [][]*ssa.Loop,
	writesByBlk map[ssa.BlockID][]ssa.ValueID,
	origInMem []ssa.ValueID,
	reachable []bool,
) (allocMatSite, bool) {
	for cur := startBlk; cur != allocBlk && cur != ssa.NoBlock && dt.Dominates(allocBlk, cur); cur = dt.IDom(cur) {
		if !sameOrOuterLoops(blockLoops, allocBlk, cur) {
			continue
		}
		if ws := writesByBlk[cur]; len(ws) > 0 {
			bestW := ssa.NoValue
			bestPos := -1
			b := fn.Block(cur)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				for _, w := range ws {
					if w == vid && vi > bestPos {
						bestPos = vi
						bestW = w
					}
				}
			}
			if bestW != ssa.NoValue {
				return allocMatSite{blk: cur, pos: bestPos, vid: bestW, isWrite: true}, true
			}
		}
		b := fn.Block(cur)
		firstPos := 0
		for firstPos < b.NumValues() && b.Value(firstPos).Op() == goir.OpPhi {
			firstPos++
		}
		if firstPos < b.NumValues() && (cur == 0 || origInMem[cur] != ssa.NoValue) &&
			canInsertMemBeforeOrSuccPhi(fn, cur, firstPos, reachable) {
			return allocMatSite{blk: cur, pos: firstPos, vid: b.ValueID(firstPos), isWrite: false}, true
		}
		endPos := b.NumValues()
		if (cur == 0 || origInMem[cur] != ssa.NoValue) &&
			canInsertMemBeforeOrSuccPhi(fn, cur, endPos, reachable) {
			return allocMatSite{blk: cur, pos: endPos, vid: ssa.NoValue, isWrite: false, atEnd: true}, true
		}
	}
	return allocMatSite{}, false
}
