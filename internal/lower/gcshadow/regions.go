package gcshadow

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/rtcontract"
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
	id             int
	pushBlock      ssa.BlockID
	preheaderSrc   ssa.BlockID // != NoBlock when pushBlock has a back-edge and a single outside pred
	preheaderBlk   ssa.BlockID // Synthesized postFn preheader block for preheaderSrc -> pushBlock
	useSharedTLS   bool        // Reuse function-wide tlsVal (e.g. $resume Param(0) or dominating tlsBlock)
	tlsVal         ssa.ValueID
	ranges         []StackRange
	zeroSlots      []ssa.ValueID
	rangeInit      []rangeState
	rangeRTTIConst []bool
	rangeConstRTTI []rangeState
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
	return v != nil && v.Op == lir.OpCall && rtcontract.HasAttr(v.AuxSym, rtcontract.AttrPrePopTrap)
}

// isNoCallerFrameTrap reports whether safepoint sp in block bid of a !HasDefer
// function is a non-returning trap/panic call that does not require the caller
// to maintain an active GC shadow frame.
func isNoCallerFrameTrap(preFn *lir.Func, bid ssa.BlockID, sp ssa.ValueID, hasDefer bool) bool {
	if hasDefer {
		return false
	}
	ob := preFn.Block(bid)
	var v lir.Value
	preFn.FillValue(sp, &v)
	if v.Op != lir.OpCall {
		return false
	}
	if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 && ob.Control(0) == sp {
		return false
	}
	if v.AuxSym == "internal/runtime/maps.fatal" {
		return true
	}
	if ob.Kind() == lir.BlockUnreachable && ob.NumValues() > 0 && ob.ValueID(ob.NumValues()-1) == sp {
		return isPrePopTrapCall(&v)
	}
	return false
}

func hasManualShadowPushPop(preFn *lir.Func, rpo []ssa.BlockID) bool {
	for _, b := range rpo {
		blk := preFn.Block(b)
		for vi := range blk.NumValues() {
			vid := blk.ValueID(vi)
			if preFn.ValOp(vid) == lir.OpCall {
				sym := preFn.ValAuxSym(vid)
				if sym == "runtime.gcPop" || strings.HasPrefix(sym, "runtime.gcPush") {
					return true
				}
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
			if !isSPBlk[bid] {
				isSPBlk[bid] = true
				spBlocks = append(spBlocks, bid)
			}
			for _, hb := range in.SafepointHoldBlocks[vid] {
				if int(hb) < nBlocks && reachable[hb] && !isSPBlk[hb] {
					isSPBlk[hb] = true
					spBlocks = append(spBlocks, hb)
				}
			}
		}
	}
	if len(spBlocks) == 0 {
		return shadowPlan{}
	}

	spBlocks = markAllIterSafepointLoopHeaders(preFn, dt, rpo, reachable, isSPBlk, spBlocks)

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

	// Forward reachability from entry 0 avoiding safepoint blocks and cold
	// FlagUnlikely taken branches (e.g., single-body coroutine resume dispatch).
	isUnlikelyEdge := func(p, succ ssa.BlockID) bool {
		pb := preFn.Block(p)
		return pb.Kind() == lir.BlockIf && pb.NumSuccs() == 2 &&
			pb.Succ(0) == succ && pb.Succ(1) != succ &&
			pb.NumControls() > 0 && preFn.ValHasFlag(pb.Control(0), lir.FlagUnlikely)
	}
	fwdFree := make([]bool, nBlocks)
	fwdFree[0] = true
	q := make([]ssa.BlockID, 0, len(rpo))
	q = append(q, 0)
	for head := 0; head < len(q); head++ {
		cur := q[head]
		b := preFn.Block(cur)
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if reachable[s] && !isSPBlk[s] && !fwdFree[s] && !isUnlikelyEdge(cur, s) {
				fwdFree[s] = true
				q = append(q, s)
			}
		}
	}

	// Backward reachability from BlockRet avoiding safepoint blocks and cold
	// FlagUnlikely taken branches.
	bwdFree := make([]bool, nBlocks)
	q = q[:0]
	for _, bid := range rpo {
		if !isSPBlk[bid] && preFn.Block(bid).Kind() == lir.BlockRet {
			bwdFree[bid] = true
			q = append(q, bid)
		}
	}
	for head := 0; head < len(q); head++ {
		cur := q[head]
		b := preFn.Block(cur)
		for pi := range b.NumPreds() {
			p := b.Pred(pi)
			if reachable[p] && !isSPBlk[p] && !bwdFree[p] && !isUnlikelyEdge(p, cur) {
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
	if len(headers) == 0 || len(headers) > 48 {
		return shadowPlan{}, false
	}

	regionOf := make([]int, nBlocks)
	regions := make([]shadowRegion, 0, len(headers))
	candRegion := make([]bool, nBlocks)
	exclSlotBlocks := collectExclusiveHeaderSlotBlocks(preFn, dt, rpo, in, headers, zeroRangeSlots)

	for idx, maxHdr := range headers {
		id := idx + 1
		var hdrSPs []ssa.BlockID
		for _, b := range rpo {
			if dt.Dominates(maxHdr, b) && isSPBlk[b] {
				hdrSPs = append(hdrSPs, b)
			}
		}
		seedBlocks := hdrSPs
		if len(exclSlotBlocks) > 0 && len(exclSlotBlocks[idx]) > 0 {
			seedBlocks = make([]ssa.BlockID, 0, len(hdrSPs)+len(exclSlotBlocks[idx]))
			seedBlocks = append(seedBlocks, hdrSPs...)
			seedBlocks = append(seedBlocks, exclSlotBlocks[idx]...)
		}
		// Tighten pushBlock to the deepest valid dominator inside dom(maxHdr)
		// (starting at domLCA of this header's safepoints and exclusive cold
		// stack-range uses), so leading nil/bounds checks before a cold
		// safepoint do not needlessly push/pop a shadow frame.
		h := domLCA(dt, seedBlocks)
		preheaderSrc := ssa.NoBlock
		for {
			clear(candRegion)
			for _, b := range rpo {
				if dt.Dominates(h, b) {
					candRegion[b] = true
				}
			}
			shrinkShadowRegionExit(preFn, in, rpo, candRegion, h, hdrSPs)

			valid := h == maxHdr || !reentersHeaderWithinDom(preFn, dt, rpo, reachable, maxHdr, h, candRegion)
			if valid {
				for _, b := range rpo {
					blk := preFn.Block(b)
					if blk.Kind() != lir.BlockInvoke || blk.NumSuccs() < 2 {
						continue
					}
					unw := blk.Succ(1)
					if (candRegion[b] && !candRegion[unw]) || (!candRegion[b] && unw == h) {
						valid = false
						break
					}
				}
			}
			preheaderSrc = ssa.NoBlock
			if valid {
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
				if hasBackEdge {
					// When h is strictly beneath maxHdr, climb to an enclosing
					// preheader inside dom(maxHdr) instead of synthesizing an
					// extra preheader block.
					if h != maxHdr || len(outsidePreds) != 1 {
						valid = false
					} else {
						p := outsidePreds[0]
						pb := preFn.Block(p)
						edgeCount := 0
						for si := range pb.NumSuccs() {
							if pb.Succ(si) == h {
								edgeCount++
							}
						}
						if edgeCount != 1 {
							valid = false
						} else {
							preheaderSrc = p
						}
					}
				}
			}
			if valid {
				break
			}
			if h == maxHdr {
				return shadowPlan{}, false
			}
			next := dt.IDom(h)
			if next == ssa.NoBlock || next == h || !dt.Dominates(maxHdr, next) {
				return shadowPlan{}, false
			}
			h = next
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

	// Reject multi-region when a direct cross-region edge (region A -> region B,
	// bypassing the safepoint-free spine) lies on a CFG cycle (e.g. an
	// irreducible coroutine $resume switch inside a multi-call loop). Splitting
	// consecutive safepoints in a cycle across sibling regions would pop and
	// immediately re-push the shadow frame on every loop iteration.
	if hasCyclicCrossRegionEdge(preFn, rpo, regionOf) {
		return shadowPlan{}, false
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
		var last lir.Value
		preFn.FillValue(ob.ValueID(ob.NumValues()-1), &last)
		if !IsNoHeapArgTrapCall(&last) {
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

// markAllIterSafepointLoopHeaders adds to isSPBlk/spBlocks any natural loop
// header L whose loop body contains a safepoint and has no safepoint-free
// cycle back to L. This prevents while-style loops (L -> body(SP) -> L,
// L -> exit) from leaving L on the hot spine and emitting gcPush/gcPop inside
// the loop body on every iteration, while preserving cold-branch shrink-wrapping
// on hot loops that do have a safepoint-free iteration path.
func markAllIterSafepointLoopHeaders(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	isSPBlk []bool,
	spBlocks []ssa.BlockID,
) []ssa.BlockID {
	nBlocks := preFn.NumBlocks()
	vis := make([]bool, nBlocks)
	inLoop := make([]bool, nBlocks)
	queue := make([]ssa.BlockID, 0, len(rpo))

	for changed := true; changed; {
		changed = false
		for _, L := range rpo {
			if isSPBlk[L] {
				continue
			}
			lb := preFn.Block(L)
			var backPreds []ssa.BlockID
			for pi := range lb.NumPreds() {
				p := lb.Pred(pi)
				if reachable[p] && dt.Dominates(L, p) {
					backPreds = append(backPreds, p)
				}
			}
			if len(backPreds) == 0 {
				continue
			}

			// Step 1: Collect L's natural loop body and check for any safepoint.
			clear(inLoop)
			queue = queue[:0]
			loopHasSP := false
			for _, bp := range backPreds {
				if bp == L || inLoop[bp] {
					continue
				}
				inLoop[bp] = true
				queue = append(queue, bp)
				if isSPBlk[bp] {
					loopHasSP = true
				}
			}
			for head := 0; head < len(queue); head++ {
				cb := preFn.Block(queue[head])
				for pi := range cb.NumPreds() {
					p := cb.Pred(pi)
					if !reachable[p] || p == L || inLoop[p] {
						continue
					}
					inLoop[p] = true
					queue = append(queue, p)
					if isSPBlk[p] {
						loopHasSP = true
					}
				}
			}
			if !loopHasSP {
				continue
			}

			// Step 2: Check whether L has any safepoint-free cycle back to L.
			clear(vis)
			queue = queue[:0]
			hasFreeCycle := false
			for si := range lb.NumSuccs() {
				s := lb.Succ(si)
				if s == L {
					hasFreeCycle = true
					break
				}
				if inLoop[s] && !isSPBlk[s] && !vis[s] {
					vis[s] = true
					queue = append(queue, s)
				}
			}
			for head := 0; head < len(queue) && !hasFreeCycle; head++ {
				cb := preFn.Block(queue[head])
				for si := range cb.NumSuccs() {
					s := cb.Succ(si)
					if s == L {
						hasFreeCycle = true
						break
					}
					if inLoop[s] && !isSPBlk[s] && !vis[s] {
						vis[s] = true
						queue = append(queue, s)
					}
				}
			}
			if !hasFreeCycle {
				isSPBlk[L] = true
				spBlocks = append(spBlocks, L)
				changed = true
			}
		}
	}
	return spBlocks
}

// reentersHeaderWithinDom reports whether any exit from candRegion can reach h
// again while staying inside dom(maxHdr), indicating h sits inside a nested
// cold loop beneath maxHdr.
func reentersHeaderWithinDom(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	maxHdr, h ssa.BlockID,
	candRegion []bool,
) bool {
	vis := make([]bool, preFn.NumBlocks())
	queue := make([]ssa.BlockID, 0, len(rpo))
	for _, bid := range rpo {
		if !candRegion[bid] {
			continue
		}
		b := preFn.Block(bid)
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !reachable[succ] || candRegion[succ] || !dt.Dominates(maxHdr, succ) {
				continue
			}
			if succ == h {
				return true
			}
			if !vis[succ] {
				vis[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		b := preFn.Block(queue[head])
		for si := range b.NumSuccs() {
			succ := b.Succ(si)
			if !reachable[succ] || !dt.Dominates(maxHdr, succ) {
				continue
			}
			if succ == h {
				return true
			}
			if !vis[succ] {
				vis[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	return false
}

// hasCyclicCrossRegionEdge reports whether any direct edge from region A to a
// distinct region B lies on a cycle in preFn (i.e. B can reach A's source block).
func hasCyclicCrossRegionEdge(preFn *lir.Func, rpo []ssa.BlockID, regionOf []int) bool {
	var visited []bool
	var queue []ssa.BlockID
	for _, b := range rpo {
		rb := regionOf[b]
		if rb == 0 {
			continue
		}
		blk := preFn.Block(b)
		for si := range blk.NumSuccs() {
			s := blk.Succ(si)
			rs := regionOf[s]
			if rs == 0 || rs == rb {
				continue
			}
			if visited == nil {
				visited = make([]bool, preFn.NumBlocks())
			} else {
				clear(visited)
			}
			visited[s] = true
			queue = append(queue[:0], s)
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				cblk := preFn.Block(cur)
				for csi := range cblk.NumSuccs() {
					nxt := cblk.Succ(csi)
					if nxt == b {
						return true
					}
					if !visited[nxt] {
						visited[nxt] = true
						queue = append(queue, nxt)
					}
				}
			}
		}
	}
	return false
}
