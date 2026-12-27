package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type allocMatSite struct {
	blk     ssa.BlockID
	pos     int
	vid     ssa.ValueID // write Store/MemZero ID (isWrite), first Addr ID (!isWrite && !atEnd), or ssa.NoValue (atEnd)
	isWrite bool
	atEnd   bool
}

type allocSplitPlan struct {
	allocID       ssa.ValueID
	allocBlk      ssa.BlockID
	allocPos      int
	ptrID         ssa.ValueID
	memOutID      ssa.ValueID
	elemTID       goir.TypeID
	ptrTID        goir.TypeID
	sites         []allocMatSite
	matByVal      map[ssa.ValueID]int // vid -> 1-based region index
	matAtEnd      map[ssa.BlockID]int // blk -> 1-based region index (Mode-2 at end of preheader block)
	inRegionEntry []int               // per block: 0=SSA, >0=1-based region index
	inRegionExit  []int               // per block: 0=SSA, >0=1-based region index
	exitBlocks    map[ssa.BlockID]int // Subcase-5b exit source block -> 1-based region index
	phiBlocks     map[ssa.BlockID]bool
	needInitZero  bool
}

// planColdEntryAllocSplits identifies escaping OpAlloc / OpHeapAlloc slots
// (for example, because a cold branch takes &x or captures x in a cold closure,
// or because an earlier suspending call precedes the address-taking use, or
// because a non-address-taken slot crossed a suspend point) whose unaliased
// prefix can be soundly promoted to SSA values while materializing local slots
// only at cold / post-suspend dominating sites of equal or outer loop depth.
func planColdEntryAllocSplits(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	blockLoops [][]*ssa.Loop,
	allocSites []ssa.ValueID,
	escapes []bool,
	facts *ipa.ProgramFacts,
	opts Options,
) []allocSplitPlan {
	if hasBeforeFork(fn) {
		return nil
	}

	// Use full CFG reachability (dt.RPO) so every live edge target exists in rebuild.
	rpo := dt.RPO()
	if len(rpo) == 0 {
		return nil
	}
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
	}

	// Exclude explicit named-result slots when any defer could call recover()
	// (or when no OpDeferPush is present, preserving synthetic ResultSlot tests).
	excluded := make(map[ssa.ValueID]bool, fn.NumResultSlots()*2)
	hasDefer, deferMayRecover := funcDeferMayRecover(pkg, fn, rpo)
	if !hasDefer || deferMayRecover {
		for ri := range fn.NumResultSlots() {
			sid := fn.ResultSlot(ri)
			if sid == ssa.NoValue {
				continue
			}
			excluded[sid] = true
			if sv := fn.Value(sid); sv.Op() == goir.OpSelectN && sv.NumArgs() == 1 {
				excluded[sv.ArgID(0)] = true
			}
		}
	}

	type cand struct {
		allocID  ssa.ValueID
		allocBlk ssa.BlockID
		ptrID    ssa.ValueID
		memOutID ssa.ValueID
		elemTID  goir.TypeID
		ptrTID   goir.TypeID
	}
	var cands []cand
	for _, allocID := range allocSites {
		if !escapes[allocID] || excluded[allocID] {
			continue
		}
		v := fn.Value(allocID)
		if (v.Op() != goir.OpAlloc && v.Op() != goir.OpHeapAlloc) || !v.Type().IsTuple() {
			continue
		}
		allocBlk := v.BlockID()
		if !reachable[allocBlk] {
			continue
		}
		elemT := allocElemType(pkg, v)
		if !elemT.Valid() || elemT.Size() <= 0 || elemT.Size() > MaxStackObjBytes {
			continue
		}
		blk := fn.Block(allocBlk)
		var ptrID, memOutID ssa.ValueID
		var ptrTID goir.TypeID
		for vi := range blk.NumValues() {
			sv := blk.Value(vi)
			if sv.Op() == goir.OpSelectN && sv.NumArgs() == 1 && sv.ArgID(0) == allocID {
				if sv.IsMemory() {
					memOutID = sv.ID()
				} else if sv.AuxInt() == 0 {
					ptrID = sv.ID()
					ptrTID = sv.TypeID()
				}
			}
		}
		if ptrID == ssa.NoValue || memOutID == ssa.NoValue || excluded[ptrID] {
			continue
		}
		cands = append(cands, cand{
			allocID:  allocID,
			allocBlk: allocBlk,
			ptrID:    ptrID,
			memOutID: memOutID,
			elemTID:  elemT.ID(),
			ptrTID:   ptrTID,
		})
	}
	if len(cands) == 0 {
		return nil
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
	df := computeDomFrontiers(fn, dt, rpo, reachable)

	var plans []allocSplitPlan
	usedPtrs := make(map[ssa.ValueID]bool, len(cands))
	for _, c := range cands {
		plan, ok := buildSingleAllocSplitPlan(
			pkg, fn, dt, rpo, reachable, blockLoops, users, usedInCtrl, valPos, origInMem, df,
			c.allocID, c.allocBlk, valPos[c.allocID], c.ptrID, c.memOutID, c.elemTID, c.ptrTID, facts, opts,
		)
		if !ok {
			continue
		}
		if hasCrossPlanConflict(pkg, fn, reachable, plans, &plan, usedPtrs, c.ptrID, users) {
			continue
		}
		usedPtrs[c.ptrID] = true
		plans = append(plans, plan)
	}
	return plans
}

func hasCrossPlanConflict(
	pkg *goir.Package,
	fn goir.Func,
	reachable []bool,
	existing []allocSplitPlan,
	cand *allocSplitPlan,
	usedPtrs map[ssa.ValueID]bool,
	candPtr ssa.ValueID,
	users [][]ssa.ValueID,
) bool {
	// Reject if any store writes one split pointer into another split pointer.
	for _, uid := range users[candPtr] {
		uv := fn.Value(uid)
		if uv.Op() == goir.OpStore && uv.NumArgs() == 2 &&
			((uv.ArgID(0) == candPtr && usedPtrs[uv.ArgID(1)]) ||
				(usedPtrs[uv.ArgID(0)] && uv.ArgID(1) == candPtr)) {
			return true
		}
	}
	if len(existing) == 0 {
		return false
	}
	// Multiple Mode-2 (!isWrite) plans may materialize sequentially before the
	// same instruction vid (e.g. a cold MakeClosure capturing two local vars);
	// Mode-1 (isWrite) sites must remain exclusive. Also reject if one plan
	// deletes an instruction that another plan uses as a materialization anchor.
	for vid, rIdx := range cand.matByVal {
		candWrite := cand.sites[rIdx-1].isWrite
		for i := range existing {
			if exRIdx, dup := existing[i].matByVal[vid]; dup {
				if candWrite || existing[i].sites[exRIdx-1].isWrite {
					return true
				}
			}
			if planDeletesVal(pkg, fn, &existing[i], vid) {
				return true
			}
		}
	}
	for i := range existing {
		for vid := range existing[i].matByVal {
			if planDeletesVal(pkg, fn, cand, vid) {
				return true
			}
		}
	}
	// Ensure every Mode-2 materialization in a non-terminal block retains at
	// least one surviving memory-producing op at or after site.pos (or every
	// reachable successor has a memory OpPhi receiving exitLiveMem).
	for i := range existing {
		for _, s := range existing[i].sites {
			if !s.isWrite && fn.Block(s.blk).NumSuccs() > 0 {
				if !blockHasSurvivingMemOpFrom(pkg, fn, reachable, s.blk, s.pos, existing, cand) {
					return true
				}
			}
		}
	}
	for _, s := range cand.sites {
		if !s.isWrite && fn.Block(s.blk).NumSuccs() > 0 {
			if !blockHasSurvivingMemOpFrom(pkg, fn, reachable, s.blk, s.pos, existing, cand) {
				return true
			}
		}
	}
	return false
}

func planDeletesVal(pkg *goir.Package, fn goir.Func, p *allocSplitPlan, vid ssa.ValueID) bool {
	if vid == p.allocID || vid == p.ptrID || vid == p.memOutID {
		return true
	}
	if rIdx := p.matByVal[vid]; rIdx > 0 && p.sites[rIdx-1].isWrite {
		return false
	}
	v := fn.Value(vid)
	blk := v.BlockID()
	if p.inRegionEntry[blk] > 0 {
		return false
	}
	for _, s := range p.sites {
		if s.blk == blk && fn.Value(vid).BlockID() == blk {
			// Instructions strictly after a materialization site in s.blk are inside the region.
			b := fn.Block(blk)
			for vi := s.pos; vi < b.NumValues(); vi++ {
				if b.ValueID(vi) == vid {
					return false
				}
			}
		}
	}
	elemT := pkg.Type(p.elemTID)
	return isWholeStoreTo(v, p.ptrID, elemT) || isWholeLoadFrom(v, p.ptrID, elemT)
}

func blockHasSurvivingMemOpFrom(
	pkg *goir.Package,
	fn goir.Func,
	reachable []bool,
	bid ssa.BlockID,
	startPos int,
	existing []allocSplitPlan,
	cand *allocSplitPlan,
) bool {
	if allSuccsHaveMemPhi(fn, bid, reachable) {
		return true
	}
	b := fn.Block(bid)
	for vi := startPos; vi < b.NumValues(); vi++ {
		v := b.Value(vi)
		if !v.IsMemory() && !isTupleWithTrailingMem(v.Type()) {
			continue
		}
		vid := v.ID()
		deleted := planDeletesVal(pkg, fn, cand, vid)
		for i := range existing {
			if deleted {
				break
			}
			if planDeletesVal(pkg, fn, &existing[i], vid) {
				deleted = true
			}
		}
		if !deleted {
			return true
		}
	}
	return false
}

func buildSingleAllocSplitPlan(
	pkg *goir.Package,
	fn goir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	blockLoops [][]*ssa.Loop,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
	valPos []int,
	origInMem []ssa.ValueID,
	df [][]ssa.BlockID,
	allocID ssa.ValueID,
	allocBlk ssa.BlockID,
	allocPos int,
	ptrID, memOutID ssa.ValueID,
	elemTID, ptrTID goir.TypeID,
	facts *ipa.ProgramFacts,
	opts Options,
) (allocSplitPlan, bool) {
	if usedInCtrl[allocID] || usedInCtrl[ptrID] {
		return allocSplitPlan{}, false
	}
	for _, uid := range users[allocID] {
		if uid != ptrID && uid != memOutID {
			return allocSplitPlan{}, false
		}
	}

	elemT := pkg.Type(elemTID)
	nBlocks := fn.NumBlocks()
	var writes, addrUses []ssa.ValueID
	writesByBlk := make(map[ssa.BlockID][]ssa.ValueID)
	usesByBlk := make([]bool, nBlocks)

	for _, uid := range users[ptrID] {
		uv := fn.Value(uid)
		ub := uv.BlockID()
		if !dt.Dominates(allocBlk, ub) {
			return allocSplitPlan{}, false
		}
		usesByBlk[ub] = true
		switch {
		case isWholeStoreTo(uv, ptrID, elemT):
			writes = append(writes, uid)
			writesByBlk[ub] = append(writesByBlk[ub], uid)
		case isWholeLoadFrom(uv, ptrID, elemT):
			// Pure whole-object load.
		case uv.Op() == goir.OpLoad:
			// Tuple or mismatched-type OpLoad is neither a pure SSA load nor an address escape.
			return allocSplitPlan{}, false
		default:
			addrUses = append(addrUses, uid)
		}
	}

	var sites []allocMatSite
	inRegionEntry := make([]int, nBlocks)
	inRegionExit := make([]int, nBlocks)
	matByVal := make(map[ssa.ValueID]int)
	matAtEnd := make(map[ssa.BlockID]int)
	siteBlkIdx := make(map[ssa.BlockID]int)
	exitBlocks := make(map[ssa.BlockID]int)

	if len(addrUses) == 0 {
		// Pure non-address-taken slot promoted completely to SSA values.
		if isLargeAggregateType(elemT) {
			return allocSplitPlan{}, false
		}
	} else {
		var rawSites []allocMatSite
		for _, au := range addrUses {
			auBlk := fn.ValueBlock(au)
			auPos := valPos[au]
			found := false
			// Walk from auBlk up IDom stopping at allocBlk; prefer materializing
			// inside the lowest cold dominating block at equal/outer loop depth
			// (trying same-block Mode-1 write first, then Mode-2 right at au or
			// at the end of a dominating loop preheader). Never hoist a cold
			// Mode-2 site into a hotter dominating Mode-1 block!
			for cur := auBlk; cur != allocBlk && cur != ssa.NoBlock && dt.Dominates(allocBlk, cur); cur = dt.IDom(cur) {
				if !sameOrOuterLoops(blockLoops, allocBlk, cur) {
					continue
				}
				bestW := ssa.NoValue
				bestPos := -1
				for _, w := range writesByBlk[cur] {
					wp := valPos[w]
					if cur == auBlk && wp >= auPos {
						continue
					}
					if wp > bestPos {
						bestPos = wp
						bestW = w
					}
				}
				if bestW != ssa.NoValue {
					rawSites = append(rawSites, allocMatSite{blk: cur, pos: bestPos, vid: bestW, isWrite: true})
					found = true
					break
				}
				if cur == auBlk {
					if fn.Value(au).Op() != goir.OpPhi &&
						(cur == 0 || origInMem[cur] != ssa.NoValue) &&
						canInsertMemBeforeOrSuccPhi(fn, cur, auPos, reachable) {
						rawSites = append(rawSites, allocMatSite{blk: cur, pos: auPos, vid: au, isWrite: false})
						found = true
						break
					}
				} else {
					endPos := fn.Block(cur).NumValues()
					if (cur == 0 || origInMem[cur] != ssa.NoValue) &&
						canInsertMemBeforeOrSuccPhi(fn, cur, endPos, reachable) {
						rawSites = append(rawSites, allocMatSite{blk: cur, pos: endPos, vid: ssa.NoValue, isWrite: false, atEnd: true})
						found = true
						break
					}
				}
			}
			if !found {
				return allocSplitPlan{}, false
			}
		}

		sites = pruneDominatedSites(dt, rawSites)
		if len(sites) == 0 {
			return allocSplitPlan{}, false
		}

		for i, s := range sites {
			rIdx := i + 1
			if s.blk == allocBlk || !dt.Dominates(allocBlk, s.blk) || !sameOrOuterLoops(blockLoops, allocBlk, s.blk) {
				return allocSplitPlan{}, false
			}
			if s.atEnd {
				matAtEnd[s.blk] = rIdx
			} else {
				matByVal[s.vid] = rIdx
			}
			siteBlkIdx[s.blk] = rIdx
			inRegionExit[s.blk] = rIdx
			for _, bid := range rpo {
				if bid != s.blk && dt.Dominates(s.blk, bid) {
					inRegionEntry[bid] = rIdx
					inRegionExit[bid] = rIdx
				}
			}
		}

		for _, au := range addrUses {
			b := fn.ValueBlock(au)
			auv := fn.Value(au)
			if auv.Op() == goir.OpPhi {
				rIdx := inRegionEntry[b]
				if rIdx == 0 {
					return allocSplitPlan{}, false
				}
				blk := fn.Block(b)
				for pi := range auv.NumArgs() {
					if auv.ArgID(pi) == ptrID && inRegionExit[blk.Pred(pi)] != rIdx {
						return allocSplitPlan{}, false
					}
				}
				continue
			}
			if inRegionEntry[b] > 0 {
				continue
			}
			rIdx := siteBlkIdx[b]
			if rIdx == 0 || valPos[au] < sites[rIdx-1].pos {
				return allocSplitPlan{}, false
			}
		}

		for i, s := range sites {
			rIdx := i + 1
			var exitSrcs, exitTgts []ssa.BlockID
			seenSrc := make(map[ssa.BlockID]bool)
			for _, bid := range rpo {
				if inRegionExit[bid] != rIdx {
					continue
				}
				blk := fn.Block(bid)
				for si := range blk.NumSuccs() {
					succ := blk.Succ(si)
					if !reachable[succ] || inRegionEntry[succ] == rIdx {
						continue
					}
					if !seenSrc[bid] {
						seenSrc[bid] = true
						exitSrcs = append(exitSrcs, bid)
					}
					exitTgts = append(exitTgts, succ)
				}
			}
			if len(exitTgts) == 0 {
				continue
			}

			postSeen := make([]bool, nBlocks)
			q := make([]ssa.BlockID, 0, len(exitTgts))
			for _, t := range exitTgts {
				if t != allocBlk && dt.Dominates(allocBlk, t) && !postSeen[t] {
					postSeen[t] = true
					q = append(q, t)
				}
			}
			anyPostUse := false
			for head := 0; head < len(q); head++ {
				cur := q[head]
				if usesByBlk[cur] {
					anyPostUse = true
					break
				}
				blk := fn.Block(cur)
				for si := range blk.NumSuccs() {
					succ := blk.Succ(si)
					if reachable[succ] && succ != allocBlk && dt.Dominates(allocBlk, succ) && !postSeen[succ] {
						postSeen[succ] = true
						q = append(q, succ)
					}
				}
			}
			if !anyPostUse {
				continue
			}

			if !regionCanExitToSSA(pkg, fn, facts, opts, ptrID, rIdx, s.blk, s.pos, inRegionEntry, valPos, users, usedInCtrl) {
				return allocSplitPlan{}, false
			}
			for _, u := range exitSrcs {
				exitBlocks[u] = rIdx
			}
		}
		if !splitPlanProfitable(pkg, fn, dt, rpo, reachable, allocID, allocBlk, ptrID, elemT, sites, siteBlkIdx, inRegionEntry, usesByBlk, users, facts, opts) {
			return allocSplitPlan{}, false
		}
	}

	needInitZero := true
	aBlk := fn.Block(allocBlk)
	for vi := allocPos + 1; vi < aBlk.NumValues(); vi++ {
		v := aBlk.Value(vi)
		if isWholeStoreTo(v, ptrID, elemT) {
			needInitZero = false
			break
		}
		if isWholeLoadFrom(v, ptrID, elemT) {
			break
		}
	}

	liveInSSA := computeSSALiveBlocks(fn, rpo, reachable, allocBlk, allocPos, inRegionEntry, siteBlkIdx, sites, ptrID, elemT)
	defBlocks := make([]ssa.BlockID, 0, len(writes)+len(exitBlocks)+1)
	defSeen := make([]bool, nBlocks)
	addDef := func(b ssa.BlockID) {
		if !defSeen[b] {
			defSeen[b] = true
			defBlocks = append(defBlocks, b)
		}
	}
	addDef(allocBlk)
	for _, w := range writes {
		wb := fn.ValueBlock(w)
		if inRegionEntry[wb] > 0 {
			continue
		}
		if rIdx := siteBlkIdx[wb]; rIdx > 0 && valPos[w] >= sites[rIdx-1].pos {
			continue
		}
		addDef(wb)
	}
	for u := range exitBlocks {
		addDef(u)
	}

	phiBlocks := make(map[ssa.BlockID]bool)
	work := append([]ssa.BlockID(nil), defBlocks...)
	for head := 0; head < len(work); head++ {
		d := work[head]
		for _, y := range df[d] {
			if y == allocBlk || !dt.Dominates(allocBlk, y) || inRegionEntry[y] > 0 || !liveInSSA[y] || phiBlocks[y] {
				continue
			}
			phiBlocks[y] = true
			if !defSeen[y] {
				defSeen[y] = true
				work = append(work, y)
			}
		}
	}
	if len(phiBlocks) > 0 && isLargeAggregateType(elemT) {
		return allocSplitPlan{}, false
	}

	return allocSplitPlan{
		allocID:       allocID,
		allocBlk:      allocBlk,
		allocPos:      allocPos,
		ptrID:         ptrID,
		memOutID:      memOutID,
		elemTID:       elemTID,
		ptrTID:        ptrTID,
		sites:         sites,
		matByVal:      matByVal,
		matAtEnd:      matAtEnd,
		inRegionEntry: inRegionEntry,
		inRegionExit:  inRegionExit,
		exitBlocks:    exitBlocks,
		phiBlocks:     phiBlocks,
		needInitZero:  needInitZero,
	}, true
}
