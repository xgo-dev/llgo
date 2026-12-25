package gcshadow

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func domLCA(dt *ssa.DomTree, blocks []ssa.BlockID) ssa.BlockID {
	if len(blocks) == 0 {
		return 0
	}
	lca := blocks[0]
	for _, b := range blocks[1:] {
		for lca != b && !dt.Dominates(lca, b) {
			next := dt.IDom(lca)
			if next == ssa.NoBlock || next == lca {
				return 0
			}
			lca = next
		}
	}
	return lca
}

// shadowRegion describes one shrink-wrapped GC shadow-stack push/pop region.
// All regions in a shadowPlan are pairwise disjoint, and pushBlock dominates
// every block assigned to the region (regionOf[b] == id).
type shadowRegion struct {
	id           int
	pushBlock    ssa.BlockID
	preheaderSrc ssa.BlockID // != NoBlock when pushBlock has a back-edge and a single outside pred
	preheaderBlk ssa.BlockID // Synthesized postFn preheader block for preheaderSrc -> pushBlock
	useSharedTLS bool        // Reuse function-wide tlsVal (e.g. $resume Param(0) or dominating tlsBlock)
	tlsVal       ssa.ValueID
	cleanupBlk   ssa.BlockID
	ranges       []StackRange
	zeroSlots    []ssa.ValueID
}

type shadowPlan struct {
	regionOf      []int
	regions       []shadowRegion
	entryZero     []ssa.ValueID
	maxRangeCount int
}

// isPrePopTrapCall reports whether v is a non-returning trap or panic helper
// that a !HasDefer function can invoke after popping its own shadow frame
// (IsNoHeapArgTrapCall carries zero heap pointers; runtime.gopanic and
// internal/runtime/maps.fatal are normal Go functions that root their own
// arguments in their own shadow frames and never return to the caller).
func isPrePopTrapCall(v *lir.Value) bool {
	if v == nil || v.Op != lir.OpCall {
		return false
	}
	if IsNoHeapArgTrapCall(v) {
		return true
	}
	return v.AuxSym == "runtime.gopanic" || v.AuxSym == "internal/runtime/maps.fatal"
}

// isNoCallerFrameTrap reports whether safepoint sp in block bid of a !HasDefer
// function is a non-returning trap/panic call that does not require the caller
// to maintain an active GC shadow frame.
func isNoCallerFrameTrap(preFn *lir.Func, bid ssa.BlockID, sp ssa.ValueID, hasDefer bool) bool {
	if hasDefer {
		return false
	}
	ob := preFn.Block(bid)
	v := preFn.Value(sp)
	if v.Op != lir.OpCall {
		return false
	}
	if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 && ob.Control(0) == sp {
		return false
	}
	if v.AuxSym == "internal/runtime/maps.fatal" {
		return true
	}
	if ob.Kind() == lir.BlockUnreachable && ob.NumValues() > 0 && ob.Value(ob.NumValues()-1).ID == sp {
		return isPrePopTrapCall(v)
	}
	return false
}

func hasManualShadowPushPop(preFn *lir.Func, rpo []ssa.BlockID) bool {
	for _, b := range rpo {
		blk := preFn.Block(b)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcPop" || strings.HasPrefix(v.AuxSym, "runtime.gcPush")) {
				return true
			}
		}
	}
	return false
}

// computeShadowPlan partitions safepoint-bearing blocks into one or more
// pairwise-disjoint shrink-wrapped shadow-stack regions. When a !HasDefer
// function has a safepoint-free fast path from entry to BlockRet (for example,
// mapassign_fast64/faststr small-map inserts or makemap stack-map fast paths),
// cold safepoint subgraphs are split into disjoint regions so the hot spine
// performs zero TLS lookups, zero shadow-frame pushes/pops, and zero
// cold-range stack zeroing.
func computeShadowPlan(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	in *Input,
	plan *liveness.Plan,
	activeRanges []StackRange,
	zeroRangeSlots []ssa.ValueID,
) shadowPlan {
	nBlocks := preFn.NumBlocks()
	isSPBlk := make([]bool, nBlocks)
	var spBlocks []ssa.BlockID
	for _, bid := range rpo {
		ob := preFn.Block(bid)
		for vi := range ob.NumValues() {
			vid := ob.ValueID(vi)
			need := false
			if len(activeRanges) > 0 {
				need = in.RootInput.Safepoints[vid]
			} else if plan != nil {
				if sm, ok := plan.Maps[vid]; ok && len(sm.Bindings) > 0 {
					need = true
				}
			}
			if !need || isNoCallerFrameTrap(preFn, bid, vid, in.HasDefer) {
				continue
			}
			isSPBlk[bid] = true
			spBlocks = append(spBlocks, bid)
			break
		}
	}
	if len(spBlocks) == 0 {
		return shadowPlan{}
	}

	if !in.HasDefer && !hasManualShadowPushPop(preFn, rpo) {
		if sp, ok := tryMultiRegionPlan(preFn, dt, rpo, reachable, in, isSPBlk, spBlocks, activeRanges, zeroRangeSlots); ok {
			return sp
		}
	}
	return buildSingleRegionPlan(preFn, dt, rpo, reachable, in, spBlocks, activeRanges, zeroRangeSlots)
}

func buildSingleRegionPlan(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	in *Input,
	spBlocks []ssa.BlockID,
	activeRanges []StackRange,
	zeroRangeSlots []ssa.ValueID,
) shadowPlan {
	nBlocks := preFn.NumBlocks()
	inRegion := make([]bool, nBlocks)
	pushBlock := domLCA(dt, spBlocks)
	for {
		if pushBlock == 0 {
			copy(inRegion, reachable)
			break
		}
		clear(inRegion)
		for _, b := range rpo {
			if dt.Dominates(pushBlock, b) {
				inRegion[b] = true
			}
		}
		valid := true
		pb := preFn.Block(pushBlock)
		for pi := range pb.NumPreds() {
			if inRegion[pb.Pred(pi)] {
				valid = false
				break
			}
		}
		if valid {
			for _, b := range rpo {
				if !inRegion[b] {
					continue
				}
				blk := preFn.Block(b)
				if blk.Kind() == lir.BlockInvoke && !inRegion[blk.Succ(1)] {
					valid = false
					break
				}
			}
		}
		if valid {
			break
		}
		next := dt.IDom(pushBlock)
		if next == ssa.NoBlock || next == pushBlock {
			pushBlock = 0
		} else {
			pushBlock = next
		}
	}
	shrinkShadowRegionExit(preFn, in, rpo, inRegion, pushBlock, spBlocks)
	regionOf := make([]int, nBlocks)
	for _, b := range rpo {
		if inRegion[b] {
			regionOf[b] = 1
		}
	}
	if !in.HasDefer {
		attachEnclosedPrePopTraps(preFn, rpo, reachable, regionOf)
	}
	sp := shadowPlan{
		regionOf: regionOf,
		regions: []shadowRegion{{
			id:           1,
			pushBlock:    pushBlock,
			preheaderSrc: ssa.NoBlock,
			ranges:       activeRanges,
		}},
		entryZero:     zeroRangeSlots,
		maxRangeCount: len(activeRanges),
	}
	if !in.HasDefer && pushBlock != 0 && len(zeroRangeSlots) > 0 {
		partitionRegionRangesAndZeros(preFn, in, rpo, reachable, &sp, activeRanges, zeroRangeSlots)
	}
	return sp
}

func tryMultiRegionPlan(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	in *Input,
	isSPBlk []bool,
	spBlocks []ssa.BlockID,
	activeRanges []StackRange,
	zeroRangeSlots []ssa.ValueID,
) (shadowPlan, bool) {
	nBlocks := preFn.NumBlocks()
	if isSPBlk[0] {
		return shadowPlan{}, false
	}

	// Forward reachability from entry 0 avoiding safepoint blocks.
	fwdFree := make([]bool, nBlocks)
	fwdFree[0] = true
	q := make([]ssa.BlockID, 0, len(rpo))
	q = append(q, 0)
	for head := 0; head < len(q); head++ {
		b := preFn.Block(q[head])
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if reachable[s] && !isSPBlk[s] && !fwdFree[s] {
				fwdFree[s] = true
				q = append(q, s)
			}
		}
	}

	// Backward reachability from BlockRet avoiding safepoint blocks.
	bwdFree := make([]bool, nBlocks)
	q = q[:0]
	for _, bid := range rpo {
		if !isSPBlk[bid] && preFn.Block(bid).Kind() == lir.BlockRet {
			bwdFree[bid] = true
			q = append(q, bid)
		}
	}
	for head := 0; head < len(q); head++ {
		b := preFn.Block(q[head])
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if reachable[p] && !isSPBlk[p] && !bwdFree[p] {
				bwdFree[p] = true
				q = append(q, p)
			}
		}
	}

	if !bwdFree[0] {
		return shadowPlan{}, false
	}
	spine := make([]bool, nBlocks)
	for _, bid := range rpo {
		spine[bid] = fwdFree[bid] && bwdFree[bid]
	}

	// For each safepoint block, climb idom until its immediate dominator is on the
	// hot spine. Because spine blocks cannot be dominated by non-spine blocks, the
	// resulting subtrees dom(h_i) are mathematically guaranteed pairwise disjoint.
	isHeader := make([]bool, nBlocks)
	for _, sb := range spBlocks {
		h := sb
		for {
			idom := dt.IDom(h)
			if idom == ssa.NoBlock || idom == h || spine[idom] {
				break
			}
			h = idom
		}
		isHeader[h] = true
	}

	var headers []ssa.BlockID
	for _, bid := range rpo {
		if isHeader[bid] {
			headers = append(headers, bid)
		}
	}
	if len(headers) == 0 {
		return shadowPlan{}, false
	}

	regionOf := make([]int, nBlocks)
	regions := make([]shadowRegion, 0, len(headers))
	candRegion := make([]bool, nBlocks)

	for idx, h := range headers {
		id := idx + 1
		clear(candRegion)
		var hdrSPs []ssa.BlockID
		for _, b := range rpo {
			if dt.Dominates(h, b) {
				candRegion[b] = true
				if isSPBlk[b] {
					hdrSPs = append(hdrSPs, b)
				}
			}
		}
		shrinkShadowRegionExit(preFn, in, rpo, candRegion, h, hdrSPs)

		// Verify no BlockInvoke unwind edge crosses the region boundary.
		for _, b := range rpo {
			blk := preFn.Block(b)
			if blk.Kind() != lir.BlockInvoke || blk.NumSuccs() < 2 {
				continue
			}
			unw := blk.Succ(1)
			if candRegion[b] && !candRegion[unw] {
				return shadowPlan{}, false
			}
			if !candRegion[b] && unw == h {
				return shadowPlan{}, false
			}
		}

		// Verify every member block (other than h) has all reachable preds inside candRegion
		// and check back-edges into h.
		hasBackEdge := false
		var outsidePreds []ssa.BlockID
		hb := preFn.Block(h)
		for pi := range hb.NumPreds() {
			p := hb.Pred(pi)
			if !reachable[p] {
				continue
			}
			if candRegion[p] {
				hasBackEdge = true
			} else {
				outsidePreds = append(outsidePreds, p)
			}
		}
		preheaderSrc := ssa.NoBlock
		if hasBackEdge {
			if len(outsidePreds) != 1 {
				return shadowPlan{}, false
			}
			p := outsidePreds[0]
			pb := preFn.Block(p)
			edgeCount := 0
			for si := range pb.NumSuccs() {
				if pb.Succ(si) == h {
					edgeCount++
				}
			}
			if edgeCount != 1 {
				return shadowPlan{}, false
			}
			preheaderSrc = p
		}

		for _, b := range rpo {
			if !candRegion[b] {
				continue
			}
			if regionOf[b] != 0 {
				return shadowPlan{}, false
			}
			regionOf[b] = id
		}
		regions = append(regions, shadowRegion{
			id:           id,
			pushBlock:    h,
			preheaderSrc: preheaderSrc,
		})
	}

	// Ensure any preheaderSrc lies outside all regions so it never needs both an
	// exit-pop trampoline and an entry-push preheader on the same edge.
	for i := range regions {
		if src := regions[i].preheaderSrc; src != ssa.NoBlock && regionOf[src] != 0 {
			return shadowPlan{}, false
		}
	}

	attachEnclosedPrePopTraps(preFn, rpo, reachable, regionOf)

	sp := shadowPlan{
		regionOf:      regionOf,
		regions:       regions,
		entryZero:     zeroRangeSlots,
		maxRangeCount: len(activeRanges),
	}
	if len(activeRanges) > 0 {
		partitionRegionRangesAndZeros(preFn, in, rpo, reachable, &sp, activeRanges, zeroRangeSlots)
	}
	return sp, true
}

// attachEnclosedPrePopTraps absorbs pure BlockUnreachable IsNoHeapArgTrapCall
// blocks whose reachable predecessors all share the same region ID, so pre-pop
// trap lowering pops directly inside the trap block without extra trampolines.
func attachEnclosedPrePopTraps(preFn *lir.Func, rpo []ssa.BlockID, reachable []bool, regionOf []int) {
	for _, bid := range rpo {
		if regionOf[bid] != 0 {
			continue
		}
		ob := preFn.Block(bid)
		if ob.Kind() != lir.BlockUnreachable || ob.NumValues() == 0 {
			continue
		}
		last := ob.Value(ob.NumValues() - 1)
		if !IsNoHeapArgTrapCall(last) {
			continue
		}
		shared := 0
		ok := true
		for pi := range ob.NumPreds() {
			p := ob.Pred(pi)
			if !reachable[p] {
				continue
			}
			r := regionOf[p]
			if r == 0 || (shared != 0 && shared != r) {
				ok = false
				break
			}
			shared = r
		}
		if ok && shared > 0 {
			regionOf[bid] = shared
		}
	}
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
	slotSet := make(map[ssa.ValueID]bool, len(zeroRangeSlots))
	for _, s := range zeroRangeSlots {
		slotSet[s] = true
	}
	resolveSlot := func(v ssa.ValueID) ssa.ValueID {
		cur := v
		for range len(in.RootInput.BaseOf) + 1 {
			if slotSet[cur] {
				return cur
			}
			next, ok := in.RootInput.BaseOf[cur]
			if !ok || next == cur {
				return ssa.NoValue
			}
			cur = next
		}
		return ssa.NoValue
	}

	// Track which region(s) reference each stack slot:
	//   0 = unseen, >0 = seen only in region ID, -1 = seen outside regions or in multiple regions.
	slotOwner := make(map[ssa.ValueID]int, len(slotSet))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID) {
		slot := resolveSlot(v)
		if slot == ssa.NoValue {
			return
		}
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
	}
	for _, bid := range rpo {
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			for ai := range v.NumArgs() {
				recordUse(v.ArgID(ai), bid)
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
