package gcshadow

import (
	"math/bits"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// slotProvenance maps each LIR SSA value ID to the set of tracked entry-block
// OpStackAlloc slots from which its pointer or aggregate value derives
// (propagating transitively through BaseOf, OpFieldPtr, OpGEP, OpBitCast,
// OpSelectN, OpInsertValue, OpPhi, OpSelect, and OpPtrToInt).
type slotProvenance struct {
	slots    []ssa.ValueID
	valSlots [][]uint64
}

func buildSlotProvenance(
	preFn *lir.Func,
	rpo []ssa.BlockID,
	in *Input,
	slots []ssa.ValueID,
) slotProvenance {
	if len(slots) == 0 {
		return slotProvenance{}
	}
	nVals := preFn.NumValues()
	words := (len(slots) + 63) / 64
	valSlots := make([][]uint64, nVals)
	ensure := func(id ssa.ValueID) []uint64 {
		b := valSlots[id]
		if b == nil {
			b = make([]uint64, words)
			valSlots[id] = b
		}
		return b
	}
	for i, sid := range slots {
		if int(sid) < nVals {
			bitsSet(ensure(sid), i)
		}
	}
	for changed := true; changed; {
		changed = false
		for _, bid := range rpo {
			b := preFn.Block(bid)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if base, ok := in.RootInput.BaseOf[vid]; ok && int(base) < nVals && valSlots[base] != nil {
					if bitsOR(ensure(vid), valSlots[base]) {
						changed = true
					}
				}
				switch preFn.ValOp(vid) {
				case lir.OpFieldPtr, lir.OpGEP, lir.OpBitCast, lir.OpSelectN, lir.OpPtrToInt:
					if preFn.NumValueArgs(vid) > 0 {
						a := preFn.ValueArg(vid, 0)
						if int(a) < nVals && valSlots[a] != nil {
							if bitsOR(ensure(vid), valSlots[a]) {
								changed = true
							}
						}
					}
				case lir.OpInsertValue, lir.OpPhi:
					for ai := range preFn.NumValueArgs(vid) {
						a := preFn.ValueArg(vid, ai)
						if int(a) < nVals && valSlots[a] != nil {
							if bitsOR(ensure(vid), valSlots[a]) {
								changed = true
							}
						}
					}
				case lir.OpSelect:
					for ai := 1; ai < preFn.NumValueArgs(vid); ai++ {
						a := preFn.ValueArg(vid, ai)
						if int(a) < nVals && valSlots[a] != nil {
							if bitsOR(ensure(vid), valSlots[a]) {
								changed = true
							}
						}
					}
				}
			}
		}
	}
	return slotProvenance{slots: slots, valSlots: valSlots}
}

func (p slotProvenance) forEachSlot(v ssa.ValueID, fn func(slot ssa.ValueID)) {
	if int(v) < 0 || int(v) >= len(p.valSlots) {
		return
	}
	mask := p.valSlots[v]
	if mask == nil {
		return
	}
	for w, word := range mask {
		for m := word; m != 0; m &= m - 1 {
			bit := m & -m
			idx := (w << 6) + bits.TrailingZeros64(bit)
			fn(p.slots[idx])
		}
	}
}

// filterActiveStackRanges returns the subset of in.StackRanges whose owning
// entry-block OpStackAlloc slot may hold live pointers at any reachable
// safepoint in preFn, plus the deduplicated list of unique slots requiring
// entry-block zero initialization.
func filterActiveStackRanges(
	preFn *lir.Func,
	in *Input,
	rpo []ssa.BlockID,
	reachable []bool,
) (active []StackRange, zeroSlots []ssa.ValueID) {
	if len(in.StackRanges) == 0 || len(in.RootInput.Safepoints) == 0 {
		return nil, nil
	}

	nBlocks := preFn.NumBlocks()
	blkHasSP := make([]bool, nBlocks)
	blkFirstSP := make([]int, nBlocks)
	blkLastSP := make([]int, nBlocks)
	anyReachableSP := false
	for bi := range nBlocks {
		if !reachable[bi] {
			continue
		}
		b := preFn.Block(ssa.BlockID(bi))
		first, last := -1, -1
		for vi := range b.NumValues() {
			if in.RootInput.Safepoints[b.ValueID(vi)] {
				if first < 0 {
					first = vi
				}
				last = vi
			}
		}
		if first >= 0 {
			blkHasSP[bi] = true
			blkFirstSP[bi] = first
			blkLastSP[bi] = last
			anyReachableSP = true
		}
	}
	if !anyReachableSP {
		return nil, nil
	}

	// Backward reachability from blocks containing safepoints:
	// canReachSP[b] is true iff b (or some reachable successor path from b)
	// contains a safepoint; succCanReachSP[b] is true iff some >=1-edge
	// successor path from b reaches a safepoint.
	preds := make([][]ssa.BlockID, nBlocks)
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if reachable[succ] {
				preds[succ] = append(preds[succ], bid)
			}
		}
	}
	canReachSP := make([]bool, nBlocks)
	spQueue := make([]ssa.BlockID, 0, nBlocks)
	for _, bid := range rpo {
		if blkHasSP[bid] {
			canReachSP[bid] = true
			spQueue = append(spQueue, bid)
		}
	}
	for head := 0; head < len(spQueue); head++ {
		cur := spQueue[head]
		for _, p := range preds[cur] {
			if !canReachSP[p] {
				canReachSP[p] = true
				spQueue = append(spQueue, p)
			}
		}
	}
	succCanReachSP := make([]bool, nBlocks)
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if reachable[succ] && canReachSP[succ] {
				succCanReachSP[bid] = true
				break
			}
		}
	}

	slotSeen := make(map[ssa.ValueID]bool, len(in.StackRanges))
	slotList := make([]ssa.ValueID, 0, len(in.StackRanges))
	for _, sr := range in.StackRanges {
		if !slotSeen[sr.Slot] {
			slotSeen[sr.Slot] = true
			slotList = append(slotList, sr.Slot)
		}
	}
	prov := buildSlotProvenance(preFn, rpo, in, slotList)

	type slotUse struct {
		seen          bool
		multiBlk      bool
		addrEscaped   bool
		canReachAnySP bool
		blk           ssa.BlockID
		firstPos      int
		lastPos       int
	}
	uses := make(map[ssa.ValueID]*slotUse, len(slotList))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID, pos int, escaped bool) {
		reachesSP := succCanReachSP[bid] || (blkHasSP[bid] && blkLastSP[bid] >= pos)
		prov.forEachSlot(v, func(slot ssa.ValueID) {
			u := uses[slot]
			if u == nil {
				uses[slot] = &slotUse{
					seen:          true,
					addrEscaped:   escaped,
					canReachAnySP: reachesSP,
					blk:           bid,
					firstPos:      pos,
					lastPos:       pos,
				}
				return
			}
			if escaped {
				u.addrEscaped = true
			}
			if reachesSP {
				u.canReachAnySP = true
			}
			if u.blk != bid {
				u.multiBlk = true
				return
			}
			if pos < u.firstPos {
				u.firstPos = pos
			}
			if pos > u.lastPos {
				u.lastPos = pos
			}
		})
	}

	for _, bid := range rpo {
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			op := preFn.ValOp(vid)
			nArgs := preFn.NumValueArgs(vid)
			for ai := range nArgs {
				escaped := false
				switch op {
				case lir.OpStore, lir.OpAtomicStore, lir.OpAtomicRMW:
					escaped = ai == 1
				case lir.OpAtomicCmpXchg:
					escaped = ai == 1 || ai == 2
				case lir.OpCall, lir.OpCallIndirect:
					escaped = !(op == lir.OpCall && isNonEscapingRuntimeCall(preFn.ValAuxSym(vid)))
				}
				recordUse(preFn.ValueArg(vid, ai), bid, vi, escaped)
			}
			for _, ka := range in.RootInput.KeepAlives[vid] {
				recordUse(ka, bid, vi, true)
			}
		}
		termPos := b.NumValues()
		for ci := range b.NumControls() {
			recordUse(b.Control(ci), bid, termPos, false)
		}
	}

	seenZero := make(map[ssa.ValueID]bool, len(slotList))
	for _, sr := range in.StackRanges {
		u := uses[sr.Slot]
		if u == nil || !u.seen || !u.canReachAnySP {
			continue
		}
		if !u.multiBlk && !u.addrEscaped {
			bi := int(u.blk)
			if !blkHasSP[bi] {
				continue
			}
			if preFn.Block(u.blk).NumPreds() == 0 &&
				(u.lastPos < blkFirstSP[bi] || u.firstPos > blkLastSP[bi]) {
				continue
			}
		}
		active = append(active, sr)
		if !seenZero[sr.Slot] {
			seenZero[sr.Slot] = true
			zeroSlots = append(zeroSlots, sr.Slot)
		}
	}
	return active, zeroSlots
}

// collectExclusiveHeaderSlotBlocks returns, for each maximal non-spine header,
// all use blocks of zeroRangeSlots that are referenced exclusively inside that
// header's dominance subtree. Including them in the region's initial domLCA
// keeps cold stack-range zeroing off the hot spine.
func collectExclusiveHeaderSlotBlocks(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	in *Input,
	headers []ssa.BlockID,
	zeroRangeSlots []ssa.ValueID,
) [][]ssa.BlockID {
	if len(zeroRangeSlots) == 0 || len(headers) == 0 {
		return nil
	}
	hdrOf := make([]int, preFn.NumBlocks())
	for idx, H := range headers {
		for _, b := range rpo {
			if dt.Dominates(H, b) {
				hdrOf[b] = idx + 1
			}
		}
	}
	prov := buildSlotProvenance(preFn, rpo, in, zeroRangeSlots)
	slotOwner := make(map[ssa.ValueID]int, len(zeroRangeSlots))
	slotBlks := make(map[ssa.ValueID][]ssa.BlockID, len(zeroRangeSlots))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID) {
		prov.forEachSlot(v, func(slot ssa.ValueID) {
			h := hdrOf[bid]
			prev := slotOwner[slot]
			if prev == -1 {
				return
			}
			if h == 0 || (prev != 0 && prev != h) {
				slotOwner[slot] = -1
				return
			}
			slotOwner[slot] = h
			slotBlks[slot] = append(slotBlks[slot], bid)
		})
	}
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			for ai := range preFn.NumValueArgs(vid) {
				recordUse(preFn.ValueArg(vid, ai), bid)
			}
		}
		for ci := range b.NumControls() {
			recordUse(b.Control(ci), bid)
		}
	}
	res := make([][]ssa.BlockID, len(headers))
	for _, slot := range zeroRangeSlots {
		if owner := slotOwner[slot]; owner > 0 {
			res[owner-1] = append(res[owner-1], slotBlks[slot]...)
		}
	}
	return res
}

// partitionRegionRangesAndZeros sinks entry-block stack-range zeroing and
// ShadowFrame.Ranges registration into a single cold region whenever a slot is
// exclusively referenced inside that region and the region cannot be re-entered
// after exiting (guaranteeing the slot is dead outside that region).
func partitionRegionRangesAndZeros(
	preFn *lir.Func,
	in *Input,
	rpo []ssa.BlockID,
	reachable []bool,
	sp *shadowPlan,
	activeRanges []StackRange,
	zeroRangeSlots []ssa.ValueID,
) {
	prov := buildSlotProvenance(preFn, rpo, in, zeroRangeSlots)

	// Track which region(s) reference each stack slot:
	//   0 = unseen, >0 = seen only in region ID, -1 = seen outside regions or in multiple regions.
	slotOwner := make(map[ssa.ValueID]int, len(zeroRangeSlots))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID) {
		prov.forEachSlot(v, func(slot ssa.ValueID) {
			r := sp.regionOf[bid]
			prev := slotOwner[slot]
			if prev == -1 {
				return
			}
			if r == 0 {
				slotOwner[slot] = -1
			} else if prev == 0 {
				slotOwner[slot] = r
			} else if prev != r {
				slotOwner[slot] = -1
			}
		})
	}
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			for ai := range preFn.NumValueArgs(vid) {
				recordUse(preFn.ValueArg(vid, ai), bid)
			}
		}
		for ci := range b.NumControls() {
			recordUse(b.Control(ci), bid)
		}
	}

	// Determine whether each region can be re-entered after exiting.
	nBlocks := preFn.NumBlocks()
	canReenter := make([]bool, len(sp.regions)+1)
	vis := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, len(rpo))
	for i := range sp.regions {
		r := &sp.regions[i]
		clear(vis)
		queue = queue[:0]
		for _, bid := range rpo {
			if sp.regionOf[bid] != r.id {
				continue
			}
			b := preFn.Block(bid)
			for si := range b.NumSuccs() {
				succ := b.Succ(si)
				if reachable[succ] && sp.regionOf[succ] != r.id && !vis[succ] {
					vis[succ] = true
					queue = append(queue, succ)
				}
			}
		}
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			if cur == r.pushBlock {
				canReenter[r.id] = true
				break
			}
			b := preFn.Block(cur)
			for si := range b.NumSuccs() {
				succ := b.Succ(si)
				if reachable[succ] && !vis[succ] {
					vis[succ] = true
					queue = append(queue, succ)
				}
			}
		}
	}

	sp.entryZero = sp.entryZero[:0]
	exclusiveRegion := make(map[ssa.ValueID]int, len(zeroRangeSlots))
	for _, slot := range zeroRangeSlots {
		owner := slotOwner[slot]
		if owner > 0 && !canReenter[owner] {
			exclusiveRegion[slot] = owner
			sp.regions[owner-1].zeroSlots = append(sp.regions[owner-1].zeroSlots, slot)
		} else {
			sp.entryZero = append(sp.entryZero, slot)
		}
	}
	for i := range sp.regions {
		sp.regions[i].ranges = nil
	}
	for _, sr := range activeRanges {
		if owner := exclusiveRegion[sr.Slot]; owner > 0 {
			sp.regions[owner-1].ranges = append(sp.regions[owner-1].ranges, sr)
		} else {
			for i := range sp.regions {
				sp.regions[i].ranges = append(sp.regions[i].ranges, sr)
			}
		}
	}
	sp.maxRangeCount = 0
	for i := range sp.regions {
		if n := len(sp.regions[i].ranges); n > sp.maxRangeCount {
			sp.maxRangeCount = n
		}
	}
}

// markAllIterSafepointLoopHeaders adds to isSPBlk/spBlocks any non-safepoint
// block inside a cyclic SCC (reducible or irreducible, including single-body
// coroutine loops) whose every cycle hits a safepoint, plus any natural loop
// header L in a mixed SCC that has no safepoint-free cycle back to L. This
// prevents all-iteration safepoint loops from emitting gcPush/gcPop inside
// the loop body, while preserving cold-branch shrink-wrapping on hot loops
// that have a safepoint-free iteration path (e.g. decoderState.consumeValue).
func markAllIterSafepointLoopHeaders(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	isSPBlk []bool,
	spBlocks []ssa.BlockID,
) []ssa.BlockID {
	nBlocks := preFn.NumBlocks()
	index := make([]int, nBlocks)
	lowlink := make([]int, nBlocks)
	onStack := make([]bool, nBlocks)
	stack := make([]ssa.BlockID, 0, len(rpo))

	runTarjan := func(nodes []ssa.BlockID, allowed func(ssa.BlockID) bool) [][]ssa.BlockID {
		for _, b := range nodes {
			index[b], lowlink[b], onStack[b] = 0, 0, false
		}
		stack = stack[:0]
		nextIdx := 1
		var comps [][]ssa.BlockID
		var dfs func(u ssa.BlockID)
		dfs = func(u ssa.BlockID) {
			index[u], lowlink[u] = nextIdx, nextIdx
			nextIdx++
			stack = append(stack, u)
			onStack[u] = true
			ub := preFn.Block(u)
			for si := range ub.NumSuccs() {
				v := ub.Succ(si)
				if !allowed(v) {
					continue
				}
				if index[v] == 0 {
					dfs(v)
					if lowlink[v] < lowlink[u] {
						lowlink[u] = lowlink[v]
					}
				} else if onStack[v] && index[v] < lowlink[u] {
					lowlink[u] = index[v]
				}
			}
			if lowlink[u] == index[u] {
				var comp []ssa.BlockID
				for {
					w := stack[len(stack)-1]
					stack = stack[:len(stack)-1]
					onStack[w] = false
					comp = append(comp, w)
					if w == u {
						break
					}
				}
				if len(comp) > 1 {
					comps = append(comps, comp)
				} else if bb := preFn.Block(comp[0]); hasSelfEdge(bb, comp[0]) {
					comps = append(comps, comp)
				}
			}
		}
		for _, b := range nodes {
			if index[b] == 0 {
				dfs(b)
			}
		}
		return comps
	}

	sccs := runTarjan(rpo, func(b ssa.BlockID) bool {
		return int(b) < nBlocks && reachable[b]
	})
	if len(sccs) == 0 {
		return spBlocks
	}
	inComp := make([]bool, nBlocks)
	onFreeCycle := make([]bool, nBlocks)
	var freeNodes []ssa.BlockID
	for _, comp := range sccs {
		hasSP := false
		for _, b := range comp {
			if isSPBlk[b] {
				hasSP = true
				break
			}
		}
		if !hasSP {
			continue
		}
		freeNodes = freeNodes[:0]
		for _, b := range comp {
			inComp[b] = true
			if !isSPBlk[b] {
				freeNodes = append(freeNodes, b)
			}
		}
		if len(freeNodes) > 0 {
			freeSCCs := runTarjan(freeNodes, func(b ssa.BlockID) bool {
				return inComp[b] && !isSPBlk[b]
			})
			hasAnyFreeCycle := len(freeSCCs) > 0
			for _, fc := range freeSCCs {
				for _, b := range fc {
					onFreeCycle[b] = true
				}
			}
			for _, b := range freeNodes {
				if onFreeCycle[b] {
					continue
				}
				mark := !hasAnyFreeCycle
				if !mark {
					bb := preFn.Block(b)
					for pi := range bb.NumPreds() {
						if p := bb.Pred(pi); reachable[p] && dt.Dominates(b, p) {
							mark = true
							break
						}
					}
				}
				if mark {
					isSPBlk[b] = true
					spBlocks = append(spBlocks, b)
				}
			}
			for _, fc := range freeSCCs {
				for _, b := range fc {
					onFreeCycle[b] = false
				}
			}
		}
		for _, b := range comp {
			inComp[b] = false
		}
	}
	return spBlocks
}

func hasSelfEdge(bb *lir.Block, b ssa.BlockID) bool {
	for si := range bb.NumSuccs() {
		if bb.Succ(si) == b {
			return true
		}
	}
	return false
}
