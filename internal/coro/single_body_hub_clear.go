package coro

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type saveBufEdgeKey struct {
	targetNID int
	slot      int
}

// saveBufDeadPlan records exact synchronous death-point zeroing for clearable
// pointer slots in saveBuf.ptrBuf. Because ptrBuf is registered as a single
// strong ShadowFrame range while any field remains live, stale pointer fields
// must be cleared once they die whenever a GC safepoint is reachable before
// return or slot re-definition; clearing at exact live->dead transitions keeps
// code size O(V) with zero loop-body overhead.
type saveBufDeadPlan struct {
	killBeforePos       map[ssa.BlockID]map[int][]int // origB -> inst pos -> frame slotIdxs
	killAfterKeepAlive  map[ssa.BlockID]map[int][]int // origB -> KeepAlive pos -> frame slotIdxs
	killAfterSite       map[int][]int                 // siteIdx -> frame slotIdxs killed right after site remat/sync
	killBeforeTerm      map[ssa.BlockID][]int         // origB -> frame slotIdxs cleared before terminator
	singlePredKills     map[ssa.BlockID][]int         // origB (1 unique reachable pred) -> cleared at seg0 entry
	killOnEdge          map[ssa.BlockID][][]int       // origB -> succIdx -> frame slotIdxs (critical edges only)
	hasEdgeKillFromBlk  map[ssa.BlockID]bool
	hasIncomingEdgeKill map[ssa.BlockID]bool
}

func (d *saveBufDeadPlan) beforePosKills(origB ssa.BlockID, pos int) []int {
	if d == nil || d.killBeforePos == nil {
		return nil
	}
	return d.killBeforePos[origB][pos]
}

func (d *saveBufDeadPlan) afterKeepAliveKills(origB ssa.BlockID, pos int) []int {
	if d == nil || d.killAfterKeepAlive == nil {
		return nil
	}
	return d.killAfterKeepAlive[origB][pos]
}

func (d *saveBufDeadPlan) afterSiteKills(siteIdx int) []int {
	if d == nil || d.killAfterSite == nil {
		return nil
	}
	return d.killAfterSite[siteIdx]
}

func (d *saveBufDeadPlan) beforeTermKills(origB ssa.BlockID) []int {
	if d == nil || d.killBeforeTerm == nil {
		return nil
	}
	return d.killBeforeTerm[origB]
}

func (d *saveBufDeadPlan) entryKills(origB ssa.BlockID) []int {
	if d == nil || d.singlePredKills == nil {
		return nil
	}
	return d.singlePredKills[origB]
}

func (d *saveBufDeadPlan) edgeKills(origB ssa.BlockID, succIdx int) []int {
	if d == nil || d.killOnEdge == nil {
		return nil
	}
	edges := d.killOnEdge[origB]
	if succIdx < 0 || succIdx >= len(edges) {
		return nil
	}
	return edges[succIdx]
}

func (d *saveBufDeadPlan) hasEdgeKillFrom(origB ssa.BlockID) bool {
	return d != nil && d.hasEdgeKillFromBlk[origB]
}

func (d *saveBufDeadPlan) hasIncomingEdgeKillAt(origB ssa.BlockID) bool {
	return d != nil && d.hasIncomingEdgeKill[origB]
}

// buildSitePosMap indexes suspend sites by (block, callPos) so both
// saveBuf interference coloring and dead-slot clearing treat site.LiveAcross
// (including bases kept live solely for post-resume rematerialization) as
// live across the suspend call.
func buildSitePosMap(p *funcPlan) map[ssa.BlockID]map[int]int {
	if p == nil || len(p.sites) == 0 {
		return nil
	}
	m := make(map[ssa.BlockID]map[int]int, len(p.sites))
	for si := range p.sites {
		s := &p.sites[si]
		if m[s.block] == nil {
			m[s.block] = make(map[int]int)
		}
		m[s.block][s.callPos] = si
	}
	return m
}

func isKeepAliveOp(pkg *goir.Package, v goir.Value) bool {
	if v.Op() == goir.OpKeepAlive {
		return true
	}
	if v.Op() == goir.OpCall && v.AuxSym() != 0 {
		sym := pkg.Symbol(v.AuxSym())
		return sym == "runtime.KeepAlive" || sym == "runtime.keepAlive"
	}
	return false
}

func goirMaySafepoint(pkg *goir.Package, fn goir.Func, ob goir.Block, pos int, v goir.Value) bool {
	switch v.Op() {
	case goir.OpPanic:
		return fn.HasFeature(goir.FeatHasDefer)
	case goir.OpCall:
		if isKeepAliveOp(pkg, v) {
			return false
		}
		if !fn.HasFeature(goir.FeatHasDefer) && ob.Kind() == goir.BlockUnreachable && pos == ob.NumValues()-1 {
			return false
		}
		return true
	case goir.OpHeapAlloc,
		goir.OpSliceMake, goir.OpSliceAppend, goir.OpStringConcat,
		goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete,
		goir.OpMapClear, goir.OpMapIterInit, goir.OpMapIterNext,
		goir.OpChanMake, goir.OpChanSend, goir.OpChanRecv, goir.OpChanClose, goir.OpChanSelect,
		goir.OpGoSpawn, goir.OpPreemptCheck,
		goir.OpMakeIface, goir.OpTypeAssert, goir.OpIfaceCall, goir.OpMakeClosure,
		goir.OpDeferPush, goir.OpDeferRun, goir.OpRecover,
		goir.OpCallIndirect, goir.OpForeignCall, goir.OpIntrinsic, goir.OpLLVMIntrinsic:
		return true
	case goir.OpConvert:
		// String <-> []byte / []rune conversions allocate on the heap.
		dstK := v.Type().Kind()
		if v.NumArgs() > 0 {
			srcK := v.Arg(0).Type().Kind()
			if (dstK == goir.TypeString && srcK == goir.TypeSlice) ||
				(dstK == goir.TypeSlice && srcK == goir.TypeString) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// buildSaveBufDeadPlan computes exact live->dead zeroing points for all
// clearable pointer slots in saveBuf.ptrBuf.
func buildSaveBufDeadPlan(pkg *goir.Package, fn goir.Func, p *funcPlan) *saveBufDeadPlan {
	if p == nil || !p.useSaveBuf || p.layout == nil || len(p.valToSlot) == 0 {
		return nil
	}
	fl := p.layout
	nSlots := len(fl.Slots)
	slotToClearIdx := make([]int, nSlots)
	for i := range slotToClearIdx {
		slotToClearIdx[i] = -1
	}
	var clearSlots []int // clearIdx -> frame slotIdx
	dsSlot, dstackSlot := -1, -1
	if p.deferStateVal != ssa.NoValue {
		if idx, ok := p.valToSlot[p.deferStateVal]; ok {
			dsSlot = idx
		}
	}
	if p.dstackAnchorVal != ssa.NoValue {
		if idx, ok := p.valToSlot[p.dstackAnchorVal]; ok {
			dstackSlot = idx
		}
	}
	for si, sl := range fl.Slots {
		if !sl.hasPtr || si == dsSlot || si == dstackSlot ||
			p.slotCast[si] == slotCastHeapBox || p.isPreservedPtrSlot(si) {
			continue
		}
		slotToClearIdx[si] = len(clearSlots)
		clearSlots = append(clearSlots, si)
	}
	nClear := len(clearSlots)
	if nClear == 0 {
		return nil
	}

	clearIdxOfVal := func(vid ssa.ValueID) int {
		if !p.isSaveBufVal(vid) {
			return -1
		}
		si, ok := p.valToSlot[vid]
		if !ok || si < 0 || si >= nSlots {
			return -1
		}
		return slotToClearIdx[si]
	}

	siteAtPos := buildSitePosMap(p)
	rpo := p.dt.RPO()
	nBlocks := fn.NumBlocks()
	slotLiveIn := make([]bitvec.BitVec, nBlocks)
	slotLiveOut := make([]bitvec.BitVec, nBlocks)
	useBlk := make([]bitvec.BitVec, nBlocks)
	defBlk := make([]bitvec.BitVec, nBlocks)
	phiDefBlk := make([]bitvec.BitVec, nBlocks)
	phiEdgeUses := make([][]int32, nBlocks)

	for _, bid := range rpo {
		slotLiveIn[bid] = bitvec.New(int32(nClear))
		slotLiveOut[bid] = bitvec.New(int32(nClear))
		u := bitvec.New(int32(nClear))
		d := bitvec.New(int32(nClear))
		pd := bitvec.New(int32(nClear))
		ob := fn.Block(bid)
		blkSites := siteAtPos[bid]
		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				if ci := clearIdxOfVal(vid); ci >= 0 {
					d.Set(int32(ci))
					pd.Set(int32(ci))
				}
				for pi := range ob.NumPreds() {
					if pi < v.NumArgs() {
						if ci := clearIdxOfVal(v.ArgID(pi)); ci >= 0 {
							pred := ob.Pred(pi)
							if int(pred) < nBlocks && p.reachable[pred] {
								phiEdgeUses[pred] = append(phiEdgeUses[pred], int32(ci))
							}
						}
					}
				}
				continue
			}
			for ai := range v.NumArgs() {
				if ci := clearIdxOfVal(v.ArgID(ai)); ci >= 0 && !d.Get(int32(ci)) {
					u.Set(int32(ci))
				}
			}
			if blkSites != nil {
				if si, isSite := blkSites[pos]; isSite {
					for _, lv := range fl.Sites[si].LiveAcross {
						if ci := clearIdxOfVal(lv); ci >= 0 && !d.Get(int32(ci)) {
							u.Set(int32(ci))
						}
					}
				}
			}
			if ci := clearIdxOfVal(vid); ci >= 0 {
				d.Set(int32(ci))
			}
		}
		for ci := range ob.NumControls() {
			if idx := clearIdxOfVal(ob.Control(ci)); idx >= 0 && !d.Get(int32(idx)) {
				u.Set(int32(idx))
			}
		}
		useBlk[bid] = u
		defBlk[bid] = d
		phiDefBlk[bid] = pd
	}

	tmpOut := bitvec.New(int32(nClear))
	tmpIn := bitvec.New(int32(nClear))
	for changed := true; changed; {
		changed = false
		for ri := len(rpo) - 1; ri >= 0; ri-- {
			bid := rpo[ri]
			ob := fn.Block(bid)
			tmpOut.Clear()
			for _, ci := range phiEdgeUses[bid] {
				tmpOut.Set(ci)
			}
			for si := range ob.NumSuccs() {
				succ := ob.Succ(si)
				if int(succ) < nBlocks && p.reachable[succ] {
					tmpOut.Or(tmpOut, slotLiveIn[succ])
				}
			}
			if !slices.Equal(slotLiveOut[bid].B, tmpOut.B) {
				slotLiveOut[bid].Copy(tmpOut)
				changed = true
			}
			tmpIn.AndNot(slotLiveOut[bid], defBlk[bid])
			tmpIn.Or(tmpIn, useBlk[bid])
			if !slices.Equal(slotLiveIn[bid].B, tmpIn.B) {
				slotLiveIn[bid].Copy(tmpIn)
				changed = true
			}
		}
	}

	// Backward fixed-point: needClearIn[bid][ci] is true iff clearable slot ci
	// is dead at entry of bid and can reach a GC safepoint (or loop backedge
	// poll) while staying dead (before return or re-definition of slot ci).
	needClearIn := make([]bitvec.BitVec, nBlocks)
	for _, bid := range rpo {
		needClearIn[bid] = bitvec.New(int32(nClear))
	}
	curLive := bitvec.New(int32(nClear))
	curNeed := bitvec.New(int32(nClear))
	seenArg := make([]int, nClear)
	seenStamp := 0

	runBlock := func(bid ssa.BlockID, record bool, plan *saveBufDeadPlan) {
		ob := fn.Block(bid)
		curLive.Copy(slotLiveOut[bid])
		curNeed.Clear()
		isTerminal := ob.Kind() == goir.BlockRet || ob.Kind() == goir.BlockExit || ob.Kind() == goir.BlockUnreachable
		if !isTerminal {
			for si := range ob.NumSuccs() {
				succ := ob.Succ(si)
				if int(succ) >= nBlocks || !p.reachable[succ] {
					continue
				}
				curNeed.Or(curNeed, needClearIn[succ])
				if p.dt.Dominates(succ, bid) {
					// Loop backedge carries a preemptPoll safepoint in lowering.
					for k := range nClear {
						if !slotLiveIn[succ].Get(int32(k)) && !phiDefBlk[succ].Get(int32(k)) {
							curNeed.Set(int32(k))
						}
					}
				}
			}
		}
		// Any slot live-out across terminator is handled at its own later death
		// or on live->dead outgoing edges, not inside this block before term.
		curNeed.AndNot(curNeed, curLive)

		// Terminator controls (including BlockRet return values and BlockExit
		// payloads!) are ALWAYS live uses before the terminator.
		seenStamp++
		for ci := range ob.NumControls() {
			k := clearIdxOfVal(ob.Control(ci))
			if k < 0 || seenArg[k] == seenStamp {
				continue
			}
			seenArg[k] = seenStamp
			if !curLive.Get(int32(k)) {
				curLive.Set(int32(k))
				if !isTerminal && curNeed.Get(int32(k)) {
					if record {
						if plan.killBeforeTerm == nil {
							plan.killBeforeTerm = make(map[ssa.BlockID][]int)
						}
						plan.killBeforeTerm[bid] = append(plan.killBeforeTerm[bid], clearSlots[k])
					}
					curNeed.Unset(int32(k))
				}
			}
		}

		blkSites := siteAtPos[bid]
		for pos := ob.NumValues() - 1; pos >= 0; pos-- {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				if k := clearIdxOfVal(vid); k >= 0 {
					curLive.Unset(int32(k))
					curNeed.Unset(int32(k))
				}
				continue
			}
			if k := clearIdxOfVal(vid); k >= 0 {
				curLive.Unset(int32(k))
				curNeed.Unset(int32(k))
			}
			// Values in site.LiveAcross (including bases kept live solely for
			// post-resume rematerialization in emitChildDone) are live ACROSS
			// the suspend call at pos and must never be cleared before pos.
			if blkSites != nil {
				if si, isSite := blkSites[pos]; isSite {
					seenStamp++
					for _, lv := range fl.Sites[si].LiveAcross {
						k := clearIdxOfVal(lv)
						if k < 0 || seenArg[k] == seenStamp {
							continue
						}
						seenArg[k] = seenStamp
						if !curLive.Get(int32(k)) {
							curLive.Set(int32(k))
							if curNeed.Get(int32(k)) {
								if record {
									if plan.killAfterSite == nil {
										plan.killAfterSite = make(map[int][]int)
									}
									plan.killAfterSite[si] = append(plan.killAfterSite[si], clearSlots[k])
								}
								curNeed.Unset(int32(k))
							}
						}
					}
				}
			}
			if goirMaySafepoint(pkg, fn, ob, pos, v) {
				for k := range nClear {
					if !curLive.Get(int32(k)) {
						curNeed.Set(int32(k))
					}
				}
			}
			isKA := isKeepAliveOp(pkg, v)
			seenStamp++
			for ai := range v.NumArgs() {
				k := clearIdxOfVal(v.ArgID(ai))
				if k < 0 || seenArg[k] == seenStamp {
					continue
				}
				seenArg[k] = seenStamp
				if !curLive.Get(int32(k)) {
					curLive.Set(int32(k))
					if curNeed.Get(int32(k)) {
						if record {
							if isKA {
								if plan.killAfterKeepAlive == nil {
									plan.killAfterKeepAlive = make(map[ssa.BlockID]map[int][]int)
								}
								if plan.killAfterKeepAlive[bid] == nil {
									plan.killAfterKeepAlive[bid] = make(map[int][]int)
								}
								plan.killAfterKeepAlive[bid][pos] = append(plan.killAfterKeepAlive[bid][pos], clearSlots[k])
							} else {
								if plan.killBeforePos == nil {
									plan.killBeforePos = make(map[ssa.BlockID]map[int][]int)
								}
								if plan.killBeforePos[bid] == nil {
									plan.killBeforePos[bid] = make(map[int][]int)
								}
								plan.killBeforePos[bid][pos] = append(plan.killBeforePos[bid][pos], clearSlots[k])
							}
						}
						curNeed.Unset(int32(k))
					}
				}
			}
		}
		curNeed.AndNot(curNeed, curLive)
	}

	for changed := true; changed; {
		changed = false
		for ri := len(rpo) - 1; ri >= 0; ri-- {
			bid := rpo[ri]
			runBlock(bid, false, nil)
			if !slices.Equal(needClearIn[bid].B, curNeed.B) {
				needClearIn[bid].Copy(curNeed)
				changed = true
			}
		}
	}

	plan := &saveBufDeadPlan{}
	for _, bid := range rpo {
		runBlock(bid, true, plan)
	}

	// Count distinct reachable predecessors per block so single-predecessor
	// edge kills fold directly into the target's seg0 prologue with 0 extra blocks.
	uniqueReachPreds := make([]int, nBlocks)
	for _, bid := range rpo {
		ob := fn.Block(bid)
		seenPred := make(map[ssa.BlockID]bool, ob.NumPreds())
		for pi := range ob.NumPreds() {
			pred := ob.Pred(pi)
			if int(pred) < nBlocks && p.reachable[pred] && !seenPred[pred] {
				seenPred[pred] = true
				uniqueReachPreds[bid]++
			}
		}
	}

	for _, bid := range rpo {
		ob := fn.Block(bid)
		if ob.Kind() == goir.BlockRet || ob.Kind() == goir.BlockExit || ob.Kind() == goir.BlockUnreachable {
			continue
		}
		for si := range ob.NumSuccs() {
			succ := ob.Succ(si)
			if int(succ) >= nBlocks || !p.reachable[succ] {
				continue
			}
			isBackedge := p.dt.Dominates(succ, bid)
			var kills []int
			for k := range nClear {
				if !slotLiveOut[bid].Get(int32(k)) {
					continue
				}
				if slotLiveIn[succ].Get(int32(k)) || phiDefBlk[succ].Get(int32(k)) {
					continue
				}
				if needClearIn[succ].Get(int32(k)) || isBackedge {
					kills = append(kills, clearSlots[k])
				}
			}
			if len(kills) == 0 {
				continue
			}
			if ob.Kind() == goir.BlockPlain {
				if plan.killBeforeTerm == nil {
					plan.killBeforeTerm = make(map[ssa.BlockID][]int)
				}
				plan.killBeforeTerm[bid] = append(plan.killBeforeTerm[bid], kills...)
				continue
			}
			if succ != 0 && uniqueReachPreds[succ] == 1 {
				if plan.singlePredKills == nil {
					plan.singlePredKills = make(map[ssa.BlockID][]int)
				}
				if len(plan.singlePredKills[succ]) == 0 {
					plan.singlePredKills[succ] = kills
				}
				continue
			}
			if plan.killOnEdge == nil {
				plan.killOnEdge = make(map[ssa.BlockID][][]int)
				plan.hasEdgeKillFromBlk = make(map[ssa.BlockID]bool)
				plan.hasIncomingEdgeKill = make(map[ssa.BlockID]bool)
			}
			if plan.killOnEdge[bid] == nil {
				plan.killOnEdge[bid] = make([][]int, ob.NumSuccs())
			}
			plan.killOnEdge[bid][si] = kills
			plan.hasEdgeKillFromBlk[bid] = true
			plan.hasIncomingEdgeKill[succ] = true
		}
	}

	if len(plan.killBeforePos) == 0 && len(plan.killAfterKeepAlive) == 0 &&
		len(plan.killAfterSite) == 0 && len(plan.killBeforeTerm) == 0 &&
		len(plan.singlePredKills) == 0 && len(plan.killOnEdge) == 0 {
		return nil
	}
	return plan
}

func (sb *saveBufState) emitZeroSlot(fb *goir.FuncBuilder, blk ssa.BlockID, curMem ssa.ValueID, slotIdx int) ssa.ValueID {
	slotTID := sb.slotTIDs[slotIdx]
	slotT := sb.work.Type(slotTID)
	slotPtr := sb.bufFieldPtr(fb, blk, slotIdx)
	wordSize := sb.plan.layout.ABI.WordSize
	if slotT.Size() <= wordSize {
		zeroVal := emitTypedZero(sb.work, fb, blk, slotTID)
		_, nextMem := fb.Block(blk).AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, slotPtr, zeroVal)
		return nextMem.ID()
	}
	// Clear only the pointer-bearing prefix (e.g. 8 bytes for []T / string)
	// so dead slices and strings collapse to a single zero store.
	sz := slotT.Size()
	ptrEnd := sz - trailingNonPtrBytes(slotT, sz, wordSize, false, false)
	if ptrEnd <= 0 || ptrEnd > sz {
		ptrEnd = sz
	}
	_, nextMem := fb.Block(blk).AddMemOp(goir.OpMemZero, curMem, ptrEnd, 0, 0, nil, slotPtr)
	return nextMem.ID()
}

func (sb *saveBufState) emitZeroSlots(fb *goir.FuncBuilder, blk ssa.BlockID, curMem ssa.ValueID, slots []int) ssa.ValueID {
	m := curMem
	for _, slotIdx := range slots {
		m = sb.emitZeroSlot(fb, blk, m, slotIdx)
	}
	return m
}

func (sb *saveBufState) setEdgeMem(targetNID, slot int, memVal ssa.ValueID) {
	if sb.edgeMemOverride == nil {
		sb.edgeMemOverride = make(map[saveBufEdgeKey]ssa.ValueID)
	}
	sb.edgeMemOverride[saveBufEdgeKey{targetNID: targetNID, slot: slot}] = memVal
}

func (sb *saveBufState) edgeMem(targetNID, slot int) (ssa.ValueID, bool) {
	if sb == nil || sb.edgeMemOverride == nil {
		return ssa.NoValue, false
	}
	v, ok := sb.edgeMemOverride[saveBufEdgeKey{targetNID: targetNID, slot: slot}]
	return v, ok
}

// isSaveBufOrigPhi reports whether original OpPhi vid either produces a
// saveBuf-backed value or consumes at least one saveBuf-backed argument.
func isSaveBufOrigPhi(fn goir.Func, plan *funcPlan, vid ssa.ValueID) bool {
	if !isSpillTrackedValue(fn, vid, plan.uncondRemat) {
		return false
	}
	if plan.isSaveBufVal(vid) {
		return true
	}
	v := fn.Value(vid)
	for ai := range v.NumArgs() {
		if plan.isSaveBufVal(v.ArgID(ai)) {
			return true
		}
	}
	return false
}

// visitSaveBufSuccPhiArgs invokes fnArg for every incoming argument of a
// saveBuf-managed original OpPhi across all outgoing edges of node n.
func visitSaveBufSuccPhiArgs(fn goir.Func, plan *funcPlan, nodes []*resumeNode, n *resumeNode, fnArg func(ssa.ValueID) error) error {
	for _, edge := range n.succs {
		tn := nodes[edge.to]
		if tn.kind != rnSeg || tn.segIdx != 0 || edge.origPredIdx < 0 {
			continue
		}
		tb := fn.Block(tn.origB)
		for pos := range tb.NumValues() {
			pvid := tb.ValueID(pos)
			pv := fn.Value(pvid)
			if pv.Op() != goir.OpPhi {
				break
			}
			if edge.origPredIdx < pv.NumArgs() && isSaveBufOrigPhi(fn, plan, pvid) {
				if err := fnArg(pv.ArgID(edge.origPredIdx)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
