package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type allocMatSite struct {
	blk     ssa.BlockID
	pos     int
	vid     ssa.ValueID // write Store/MemZero ID (isWrite) or first Addr ID (!isWrite)
	isWrite bool
}

type allocSplitPlan struct {
	allocID       ssa.ValueID
	ptrID         ssa.ValueID
	memOutID      ssa.ValueID
	elemTID       goir.TypeID
	ptrTID        goir.TypeID
	sites         []allocMatSite
	matByVal      map[ssa.ValueID]int // vid -> 1-based region index
	inRegionEntry []int               // per block: 0=SSA, >0=1-based region index
	inRegionExit  []int               // per block: 0=SSA, >0=1-based region index
	exitBlocks    map[ssa.BlockID]int // Subcase-5b exit source block -> 1-based region index
	phiBlocks     map[ssa.BlockID]bool
	needInitZero  bool
}

// planColdEntryAllocSplits identifies entry-block OpAlloc slots that were
// marked escaping (for example, because a cold branch takes &param.field or
// because an earlier suspending call precedes the address-taking use) whose
// unaliased prefix can be soundly promoted to SSA values while materializing
// local slots only at cold / post-suspend dominating sites.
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
	// Never sink entry-block allocations in functions that call
	// syscall.runtime_BeforeFork: stdlib forkAndExecInChild pre-declares
	// escaping locals (e.g. err1, pgrp) at function entry specifically so all
	// heap allocations complete strictly before runtime_BeforeFork acquires
	// fork/heap locks and clones the process.
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() == goir.OpCall && v.SymName() == "syscall.runtime_BeforeFork" {
				return nil
			}
		}
	}

	// Exclude explicit named-result slots (required by checkFunc to stay in b0).
	excluded := make(map[ssa.ValueID]bool, fn.NumResultSlots()*2)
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

	type cand struct {
		allocID  ssa.ValueID
		ptrID    ssa.ValueID
		memOutID ssa.ValueID
		elemTID  goir.TypeID
		ptrTID   goir.TypeID
	}
	var cands []cand
	b0 := fn.Block(0)
	for _, allocID := range allocSites {
		if !escapes[allocID] || excluded[allocID] {
			continue
		}
		v := fn.Value(allocID)
		if v.Op() != goir.OpAlloc || v.BlockID() != 0 || !v.Type().IsTuple() {
			continue
		}
		elemT := allocElemType(pkg, v)
		if !elemT.Valid() || elemT.Size() <= 0 || elemT.Size() > MaxStackObjBytes {
			continue
		}
		var ptrID, memOutID ssa.ValueID
		var ptrTID goir.TypeID
		for vi := range b0.NumValues() {
			sv := b0.Value(vi)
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
			ptrID:    ptrID,
			memOutID: memOutID,
			elemTID:  elemT.ID(),
			ptrTID:   ptrTID,
		})
	}
	if len(cands) == 0 {
		return nil
	}

	// Use full CFG reachability (dt.RPO) so every live edge target exists in rebuild.
	rpo := dt.RPO()
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	reachable := make([]bool, nBlocks)
	for _, bid := range rpo {
		reachable[bid] = true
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

	df := computeDomFrontiers(fn, dt, rpo, reachable)

	var plans []allocSplitPlan
	usedPtrs := make(map[ssa.ValueID]bool, len(cands))
	for _, c := range cands {
		plan, ok := buildSingleAllocSplitPlan(
			pkg, fn, dt, rpo, reachable, blockLoops, users, usedInCtrl, valPos, df,
			c.allocID, c.ptrID, c.memOutID, c.elemTID, c.ptrTID, facts, opts,
		)
		if !ok {
			continue
		}
		// Keep simultaneously split allocs independent: disallow a plan's
		// direct writes from storing another already-selected split pointer,
		// and ensure no plan deletes the sole surviving memory op of another
		// plan's Mode-2 (!isWrite) materialization block.
		if hasCrossPlanConflict(fn, plans, &plan, usedPtrs, c.ptrID, users[c.ptrID]) {
			continue
		}
		usedPtrs[c.ptrID] = true
		plans = append(plans, plan)
	}
	return plans
}

func hasCrossPlanConflict(
	fn goir.Func,
	existing []allocSplitPlan,
	cand *allocSplitPlan,
	usedPtrs map[ssa.ValueID]bool,
	candPtr ssa.ValueID,
	candUsers []ssa.ValueID,
) bool {
	for _, uid := range candUsers {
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
	for vid := range cand.matByVal {
		for i := range existing {
			if _, dup := existing[i].matByVal[vid]; dup {
				return true
			}
		}
	}
	mode2Blks := make(map[ssa.BlockID]bool)
	for i := range existing {
		for _, s := range existing[i].sites {
			if !s.isWrite && fn.Block(s.blk).NumSuccs() > 0 {
				mode2Blks[s.blk] = true
			}
		}
	}
	for _, s := range cand.sites {
		if !s.isWrite && fn.Block(s.blk).NumSuccs() > 0 {
			mode2Blks[s.blk] = true
		}
	}
	for bid := range mode2Blks {
		if cand.inRegionEntry[bid] == 0 {
			for i := range existing {
				if existing[i].inRegionEntry[bid] == 0 {
					return true
				}
			}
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
	df [][]ssa.BlockID,
	allocID, ptrID, memOutID ssa.ValueID,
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
		usesByBlk[uv.BlockID()] = true
		switch {
		case isWholeStoreTo(uv, ptrID, elemT):
			writes = append(writes, uid)
			writesByBlk[uv.BlockID()] = append(writesByBlk[uv.BlockID()], uid)
		case isWholeLoadFrom(uv, ptrID, elemT):
			// Pure whole-object load.
		default:
			addrUses = append(addrUses, uid)
		}
	}
	if len(addrUses) == 0 {
		return allocSplitPlan{}, false
	}

	var rawSites []allocMatSite
	for _, au := range addrUses {
		auBlk := fn.ValueBlock(au)
		auPos := valPos[au]
		found := false
		for cur := auBlk; cur != 0 && cur != ssa.NoBlock; cur = dt.IDom(cur) {
			if len(blockLoops[cur]) > 0 {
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
		}
		if !found {
			if fn.Value(au).Op() == goir.OpPhi || auBlk == 0 || len(blockLoops[auBlk]) > 0 || !canInsertMemBefore(fn, auBlk, auPos) {
				return allocSplitPlan{}, false
			}
			rawSites = append(rawSites, allocMatSite{blk: auBlk, pos: auPos, vid: au, isWrite: false})
		}
	}

	sites := pruneDominatedSites(dt, rawSites)
	if len(sites) == 0 {
		return allocSplitPlan{}, false
	}

	inRegionEntry := make([]int, nBlocks)
	inRegionExit := make([]int, nBlocks)
	matByVal := make(map[ssa.ValueID]int, len(sites))
	siteBlkIdx := make(map[ssa.BlockID]int, len(sites))
	for i, s := range sites {
		rIdx := i + 1
		if s.blk == 0 || len(blockLoops[s.blk]) > 0 {
			return allocSplitPlan{}, false
		}
		matByVal[s.vid] = rIdx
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
			// Every predecessor supplying ptrID into an OpPhi must come from the
			// same materialized region as the Phi itself.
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

	exitBlocks := make(map[ssa.BlockID]int)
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
			if !postSeen[t] {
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
				if succ := blk.Succ(si); reachable[succ] && !postSeen[succ] {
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

	needInitZero := true
	b0Blk := fn.Block(0)
	for vi := range b0Blk.NumValues() {
		v := b0Blk.Value(vi)
		if isWholeStoreTo(v, ptrID, elemT) {
			needInitZero = false
			break
		}
		if isWholeLoadFrom(v, ptrID, elemT) {
			break
		}
	}

	liveInSSA := computeSSALiveBlocks(fn, rpo, reachable, inRegionEntry, siteBlkIdx, sites, ptrID, elemT)
	defBlocks := make([]ssa.BlockID, 0, len(writes)+len(exitBlocks)+1)
	defSeen := make([]bool, nBlocks)
	addDef := func(b ssa.BlockID) {
		if !defSeen[b] {
			defSeen[b] = true
			defBlocks = append(defBlocks, b)
		}
	}
	addDef(0)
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
			if inRegionEntry[y] > 0 || !liveInSSA[y] || phiBlocks[y] {
				continue
			}
			phiBlocks[y] = true
			if !defSeen[y] {
				defSeen[y] = true
				work = append(work, y)
			}
		}
	}

	return allocSplitPlan{
		allocID:       allocID,
		ptrID:         ptrID,
		memOutID:      memOutID,
		elemTID:       elemTID,
		ptrTID:        ptrTID,
		sites:         sites,
		matByVal:      matByVal,
		inRegionEntry: inRegionEntry,
		inRegionExit:  inRegionExit,
		exitBlocks:    exitBlocks,
		phiBlocks:     phiBlocks,
		needInitZero:  needInitZero,
	}, true
}

func isWholeStoreTo(v goir.Value, ptrID ssa.ValueID, elemT goir.Type) bool {
	if v.Op() == goir.OpStore && v.NumArgs() == 2 && v.ArgID(0) == ptrID && v.ArgID(1) != ptrID {
		return v.Arg(1).Type().Identical(elemT)
	}
	return v.Op() == goir.OpMemZero && v.NumArgs() == 1 && v.ArgID(0) == ptrID
}

func isWholeLoadFrom(v goir.Value, ptrID ssa.ValueID, elemT goir.Type) bool {
	return v.Op() == goir.OpLoad && v.NumArgs() == 1 && v.ArgID(0) == ptrID && v.Type().Identical(elemT)
}

func canInsertMemBefore(fn goir.Func, bid ssa.BlockID, pos int) bool {
	b := fn.Block(bid)
	pendingTuple := false
	for vi := range pos {
		v := b.Value(vi)
		if isTupleWithTrailingMem(v.Type()) {
			pendingTuple = true
		} else if v.Op() == goir.OpSelectN && v.IsMemory() {
			pendingTuple = false
		}
	}
	if pendingTuple {
		return false
	}
	if b.NumSuccs() == 0 {
		return true
	}
	for vi := pos; vi < b.NumValues(); vi++ {
		v := b.Value(vi)
		if v.IsMemory() || isTupleWithTrailingMem(v.Type()) {
			return true
		}
	}
	return false
}

func isTupleWithTrailingMem(t goir.Type) bool {
	return t.IsTuple() && t.NumTupleElems() >= 2 && t.TupleElem(t.NumTupleElems()-1).IsMemory()
}

func pruneDominatedSites(dt *ssa.DomTree, raw []allocMatSite) []allocMatSite {
	var out []allocMatSite
	for i, a := range raw {
		dominated := false
		for j, b := range raw {
			if i == j {
				continue
			}
			if a.blk == b.blk {
				if b.pos < a.pos || (b.pos == a.pos && j < i) {
					dominated = true
					break
				}
			} else if dt.Dominates(b.blk, a.blk) {
				dominated = true
				break
			}
		}
		if !dominated {
			out = append(out, a)
		}
	}
	return out
}

// regionCanExitToSSA verifies the Escape.lean no-escape certificate for
// Subcase 5b: no address derived from ptrID inside region rIdx is ever stored
// into any memory cell, passed to an escaping/return-aliasing call or sink, or
// used outside region rIdx. Therefore zero aliases of the slot exist on exit.
func regionCanExitToSSA(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	opts Options,
	ptrID ssa.ValueID,
	rIdx int,
	rootBlk ssa.BlockID,
	rootPos int,
	inRegionEntry []int,
	valPos []int,
	users [][]ssa.ValueID,
	usedInCtrl []bool,
) bool {
	inRegion := func(vid ssa.ValueID) bool {
		b := fn.ValueBlock(vid)
		if inRegionEntry[b] == rIdx {
			return true
		}
		return b == rootBlk && valPos[vid] >= rootPos
	}

	elemT := fn.Value(ptrID).Type().Elem()
	inT := make(map[ssa.ValueID]bool)
	var queue []ssa.ValueID
	push := func(id ssa.ValueID) bool {
		if !inRegion(id) {
			return false
		}
		if !inT[id] {
			inT[id] = true
			queue = append(queue, id)
		}
		return true
	}

	for _, uid := range users[ptrID] {
		if !inRegion(uid) {
			continue
		}
		uv := fn.Value(uid)
		if isWholeLoadFrom(uv, ptrID, elemT) || isWholeStoreTo(uv, ptrID, elemT) {
			continue
		}
		if !validateTaintedUse(pkg, fn, facts, opts, uv, ptrID, inT, push) {
			return false
		}
	}

	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		if usedInCtrl[cur] {
			return false
		}
		for _, uid := range users[cur] {
			if !inRegion(uid) {
				return false
			}
			uv := fn.Value(uid)
			if !validateTaintedUse(pkg, fn, facts, opts, uv, cur, inT, push) {
				return false
			}
		}
	}

	// Final invariant check matching Escape.lean: no OpStore inside rIdx may
	// store any tainted address as its value operand (arg[1]).
	for tid := range inT {
		for _, uid := range users[tid] {
			uv := fn.Value(uid)
			if uv.Op() == goir.OpStore && uv.NumArgs() >= 2 && uv.ArgID(1) == tid {
				return false
			}
		}
	}
	for _, uid := range users[ptrID] {
		if !inRegion(uid) {
			continue
		}
		uv := fn.Value(uid)
		if uv.Op() == goir.OpStore && uv.NumArgs() >= 2 && inT[uv.ArgID(1)] {
			return false
		}
	}
	return true
}

func validateTaintedUse(
	pkg *goir.Package,
	fn goir.Func,
	facts *ipa.ProgramFacts,
	opts Options,
	uv goir.Value,
	taintedArg ssa.ValueID,
	inT map[ssa.ValueID]bool,
	push func(ssa.ValueID) bool,
) bool {
	switch uv.Op() {
	case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd, goir.OpPhi, goir.OpSelectN:
		return push(uv.ID())
	case goir.OpConvert:
		dstT := resultDataType(uv)
		if dstT.Valid() && dstT.Kind() == goir.TypeUintptr {
			return false
		}
		return push(uv.ID())
	case goir.OpLoad, goir.OpNilCheck, goir.OpBoundsCheck, goir.OpSliceBoundsCheck,
		goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
		goir.OpKeepAlive:
		return true
	case goir.OpStore:
		return uv.NumArgs() >= 2 && uv.ArgID(0) == taintedArg && uv.ArgID(1) != taintedArg && !inT[uv.ArgID(1)]
	case goir.OpMemZero:
		return uv.NumArgs() >= 1 && uv.ArgID(0) == taintedArg
	case goir.OpCall:
		calleeSym := uv.SymName()
		if calleeSym == "internal/abi.NoEscape" {
			return false
		}
		callee := pkg.Func(calleeSym)
		if callee.Valid() && callee.HasUintptrEscapes() {
			return false
		}
		if isNoEscapeCall(callee, uv) {
			return true
		}
		es := lookupFuncFacts(pkg, facts, opts.SpecFacts, calleeSym).Escape()
		for ai := range uv.NumArgs() {
			if uv.ArgID(ai) == taintedArg && (es.ParamEscapes(ai) || es.ParamAliasesReturn(ai)) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
