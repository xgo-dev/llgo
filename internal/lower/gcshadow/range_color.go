package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// physRangeState tracks the active logical member and liveness mode held in a
// physical ShadowFrame.Ranges slot at a program point.
type physRangeState struct {
	state  rangeState
	member int16 // index into physRange.members when state is rangeStrong/rangeDemand; -1 otherwise
}

// physRange represents one physical {Base, RTTI} slot in ShadowFrame.Ranges,
// optionally shared by multiple pairwise-disjoint StackRanges.
type physRange struct {
	members   []StackRange
	init      physRangeState
	rttiConst bool
	constRTTI rangeState
}

func meetPhysRangeState(a, b physRangeState) physRangeState {
	if a.state == rangeUninit {
		return b
	}
	if b.state == rangeUninit {
		return a
	}
	if a == b {
		return a
	}
	return physRangeState{state: rangeUnknown, member: -1}
}

func wantPhysRangeAt(rplan *rangeLivenessPlan, sp ssa.ValueID, pr *physRange) physRangeState {
	for mi, sr := range pr.members {
		st := rplan.stateAt(sp, sr)
		if st != rangeDead {
			return physRangeState{state: st, member: int16(mi)}
		}
	}
	return physRangeState{state: rangeDead, member: -1}
}

// colorRegionRanges packs pairwise non-interfering StackRanges in region r
// into a minimal set of physical ShadowFrame.Ranges slots:
//  1. Ranges with identical constant (RTTISym, constRTTI) always share a slot
//     when never simultaneously live (0 extra RTTI stores, smaller prologue & frame).
//  2. Dead-at-entry ranges active at exactly 1 non-loop safepoint site share a
//     slot across distinct RTTISyms, dropping their prologue Base/RTTI setup.
func colorRegionRanges(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	in *Input,
	sp *shadowPlan,
	r *shadowRegion,
	rplan *rangeLivenessPlan,
) {
	nr := len(r.ranges)
	if nr == 0 {
		r.physRanges = nil
		return
	}

	seenDead := make([]bool, nr)
	seenStrong := make([]bool, nr)
	seenDemandNorm := make([]bool, nr)
	seenDemandCold := make([]bool, nr)
	activeCount := make([]int, nr)
	activeBlk := make([]ssa.BlockID, nr)
	for i := range activeBlk {
		activeBlk[i] = ssa.NoBlock
	}

	words := (nr + 63) / 64
	interf := make([][]uint64, nr)
	if nr > 1 {
		slab := make([]uint64, nr*words)
		for i := range nr {
			interf[i] = slab[i*words : (i+1)*words]
		}
	}
	activeIdx := make([]int, 0, nr)

	for _, bid := range rpo {
		if sp.regionOf[bid] != r.id {
			continue
		}
		ob := preFn.Block(bid)
		invokeCtrlID := ssa.NoValue
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invokeCtrlID = ob.Control(0)
		}
		for vi := range ob.NumValues() {
			vid := ob.ValueID(vi)
			if !in.RootInput.Safepoints[vid] {
				continue
			}
			if !in.HasDefer && ob.Kind() == lir.BlockUnreachable && vi == ob.NumValues()-1 && vid != invokeCtrlID {
				var pv lir.Value
				preFn.FillValue(vid, &pv)
				if isPrePopTrapCall(&pv) {
					continue
				}
			}
			coldTrap := isTerminalColdTrapSafepoint(preFn, ob, vi, vid)
			activeIdx = activeIdx[:0]
			for ri, sr := range r.ranges {
				st := rplan.stateAt(vid, sr)
				switch st {
				case rangeDead:
					seenDead[ri] = true
				case rangeStrong:
					seenStrong[ri] = true
					activeCount[ri]++
					activeBlk[ri] = bid
					activeIdx = append(activeIdx, ri)
				case rangeDemand:
					if coldTrap {
						seenDemandCold[ri] = true
					} else {
						seenDemandNorm[ri] = true
					}
					activeCount[ri]++
					activeBlk[ri] = bid
					activeIdx = append(activeIdx, ri)
				}
			}
			if nr > 1 && len(activeIdx) > 1 {
				for a := range activeIdx {
					ia := activeIdx[a]
					for b := a + 1; b < len(activeIdx); b++ {
						ib := activeIdx[b]
						bitsSet(interf[ia], ib)
						bitsSet(interf[ib], ia)
					}
				}
			}
		}
	}

	initSt := make([]rangeState, nr)
	rttiConst := make([]bool, nr)
	constRTTI := make([]rangeState, nr)
	for ri := range nr {
		hasStrong := seenStrong[ri]
		hasDemNorm := seenDemandNorm[ri]
		hasDemCold := seenDemandCold[ri]
		switch {
		case !hasStrong && !hasDemNorm && !hasDemCold:
			initSt[ri] = rangeDead
			rttiConst[ri] = true
			constRTTI[ri] = rangeStrong
		case !seenDead[ri] && !hasDemNorm:
			initSt[ri] = rangeStrong
			rttiConst[ri] = true
			constRTTI[ri] = rangeStrong
		case !seenDead[ri] && !hasStrong:
			initSt[ri] = rangeDemand
			rttiConst[ri] = true
			constRTTI[ri] = rangeDemand
		case !hasDemNorm:
			initSt[ri] = rangeDead
			rttiConst[ri] = true
			constRTTI[ri] = rangeStrong
		case !hasStrong:
			initSt[ri] = rangeDead
			rttiConst[ri] = true
			constRTTI[ri] = rangeDemand
		default:
			initSt[ri] = rangeDead
			rttiConst[ri] = false
			constRTTI[ri] = rangeStrong
		}
	}

	if nr <= 1 {
		r.physRanges = make([]physRange, nr)
		for ri, sr := range r.ranges {
			init := physRangeState{state: initSt[ri], member: -1}
			if init.state != rangeDead {
				init.member = 0
			}
			r.physRanges[ri] = physRange{
				members:   []StackRange{sr},
				init:      init,
				rttiConst: rttiConst[ri],
				constRTTI: constRTTI[ri],
			}
		}
		return
	}

	// Lazily identify natural loop blocks only if any range is a 1-site
	// cross-RTTI coloring candidate.
	var inLoop []bool
	hasSingleSite := false
	for ri := range nr {
		if initSt[ri] == rangeDead && activeCount[ri] == 1 {
			hasSingleSite = true
			break
		}
	}
	if hasSingleSite && dt != nil {
		inLoop = make([]bool, preFn.NumBlocks())
		for _, lp := range dt.Loops(preFn) {
			for _, b := range lp.Blocks {
				inLoop[b] = true
			}
		}
	}

	type colorBucket struct {
		memberIdxs  []int
		pr          physRange
		crossSingle bool // every member is init==rangeDead, activeCount==1, non-loop
	}
	var buckets []colorBucket

	canFit := func(b *colorBucket, ri int) bool {
		for _, mi := range b.memberIdxs {
			if bitsHas(interf[ri], mi) {
				return false
			}
		}
		return true
	}

	for ri, sr := range r.ranges {
		placed := false
		// Pass A: share with an existing constant-RTTI dead-init bucket having
		// the exact same (RTTISym, constRTTI).
		if initSt[ri] == rangeDead && rttiConst[ri] && activeCount[ri] > 0 {
			for bi := range buckets {
				b := &buckets[bi]
				if b.pr.init.state == rangeDead && b.pr.rttiConst &&
					b.pr.constRTTI == constRTTI[ri] &&
					b.pr.members[0].RTTISym == sr.RTTISym &&
					canFit(b, ri) {
					b.memberIdxs = append(b.memberIdxs, ri)
					b.pr.members = append(b.pr.members, sr)
					if activeCount[ri] != 1 || (inLoop != nil && activeBlk[ri] != ssa.NoBlock && inLoop[activeBlk[ri]]) {
						b.crossSingle = false
					}
					placed = true
					break
				}
			}
		}
		// Pass B: share across distinct RTTISyms when every member in the
		// bucket is dead-at-entry and active at a single non-loop safepoint.
		isSingleNonLoop := initSt[ri] == rangeDead && activeCount[ri] == 1 &&
			activeBlk[ri] != ssa.NoBlock && (inLoop == nil || !inLoop[activeBlk[ri]])
		if !placed && isSingleNonLoop {
			for bi := range buckets {
				b := &buckets[bi]
				if b.crossSingle && canFit(b, ri) {
					b.memberIdxs = append(b.memberIdxs, ri)
					b.pr.members = append(b.pr.members, sr)
					if !b.pr.rttiConst || !rttiConst[ri] ||
						b.pr.constRTTI != constRTTI[ri] ||
						b.pr.members[0].RTTISym != sr.RTTISym {
						b.pr.rttiConst = false
						b.pr.constRTTI = rangeStrong
					}
					placed = true
					break
				}
			}
		}
		if !placed {
			init := physRangeState{state: initSt[ri], member: -1}
			if init.state != rangeDead {
				init.member = 0
			}
			buckets = append(buckets, colorBucket{
				memberIdxs: []int{ri},
				pr: physRange{
					members:   []StackRange{sr},
					init:      init,
					rttiConst: rttiConst[ri],
					constRTTI: constRTTI[ri],
				},
				crossSingle: isSingleNonLoop,
			})
		}
	}

	r.physRanges = make([]physRange, len(buckets))
	for bi := range buckets {
		r.physRanges[bi] = buckets[bi].pr
	}
}

// PrecomputedRangeAnalysis caches dominator-tree and StackRange analysis
// results from ComputeAlwaysStrongRanges so a subsequent gcshadow.Apply on the
// same pre-shadow function avoids redundant DomTree construction,
// filterActiveStackRanges, and analyzeStackRangeLiveness passes.
type PrecomputedRangeAnalysis struct {
	fn              *lir.Func
	dt              *ssa.DomTree
	rpo             []ssa.BlockID
	reachable       []bool
	rangesValid     bool
	origStackRanges int
	origSafepoints  int
	activeRanges    []StackRange
	zeroRangeSlots  []ssa.ValueID
	rplan           *rangeLivenessPlan
}

// InvalidateRanges discards cached StackRange lists and liveness after
// entry-block StackRange packing rewrites slots/ranges, while preserving the
// CFG dominator tree (packing never alters blocks or edges).
func (p *PrecomputedRangeAnalysis) InvalidateRanges() {
	if p == nil {
		return
	}
	p.rangesValid = false
	p.activeRanges = nil
	p.zeroRangeSlots = nil
	p.rplan = nil
}

func (p *PrecomputedRangeAnalysis) domTree(preFn *lir.Func, cache *ssa.Cache) (*ssa.DomTree, []ssa.BlockID, []bool) {
	if p != nil && p.fn == preFn && p.dt != nil {
		return p.dt, p.rpo, p.reachable
	}
	if cache != nil {
		cache.Reset()
	}
	dt := ssa.BuildDomTreeWithCache(preFn, cache)
	rpo := dt.RPO()
	reachable := make([]bool, preFn.NumBlocks())
	for _, b := range rpo {
		reachable[b] = true
	}
	return dt, rpo, reachable
}

func (p *PrecomputedRangeAnalysis) matchesRanges(preFn *lir.Func, in *Input) bool {
	return p != nil && p.fn == preFn && p.rangesValid &&
		len(in.StackRanges) == p.origStackRanges &&
		len(in.RootInput.Safepoints) == p.origSafepoints
}

func (p *PrecomputedRangeAnalysis) filterRanges(preFn *lir.Func, in *Input, rpo []ssa.BlockID, reachable []bool) ([]StackRange, []ssa.ValueID) {
	if p.matchesRanges(preFn, in) {
		return p.activeRanges, p.zeroRangeSlots
	}
	return filterActiveStackRanges(preFn, in, rpo, reachable)
}

func (p *PrecomputedRangeAnalysis) liveness(cgu *lir.CGU, preFn *lir.Func, rpo []ssa.BlockID, reachable []bool, in *Input, activeRanges []StackRange) *rangeLivenessPlan {
	if p.matchesRanges(preFn, in) && p.rplan != nil {
		return p.rplan
	}
	return analyzeStackRangeLiveness(cgu, preFn, rpo, reachable, in, activeRanges)
}

// ComputeAlwaysStrongRanges runs StackRange liveness on preFn and returns the
// set of single-range slots (appearing once in in.StackRanges) whose active
// StackRange is strictly rangeStrong at every reachable non-prepop safepoint,
// along with whether prologue entry zeroing is skipped and a reusable
// PrecomputedRangeAnalysis bundle for the subsequent gcshadow.Apply pass.
func ComputeAlwaysStrongRanges(
	cgu *lir.CGU,
	preFn *lir.Func,
	in Input,
	cache *ssa.Cache,
) (alwaysStrong map[ssa.ValueID]bool, skipZero map[ssa.ValueID]bool, precomp *PrecomputedRangeAnalysis) {
	if preFn == nil || preFn.NumBlocks() == 0 || len(in.StackRanges) < 2 || len(in.RootInput.Safepoints) == 0 {
		return nil, nil, nil
	}
	if cache != nil {
		cache.Reset()
	}
	dt := ssa.BuildDomTreeWithCache(preFn, cache)
	rpo := dt.RPO()
	reachable := make([]bool, preFn.NumBlocks())
	for _, b := range rpo {
		reachable[b] = true
	}
	activeRanges, zeroRangeSlots := filterActiveStackRanges(preFn, &in, rpo, reachable)
	precomp = &PrecomputedRangeAnalysis{
		fn:              preFn,
		dt:              dt,
		rpo:             rpo,
		reachable:       reachable,
		rangesValid:     true,
		origStackRanges: len(in.StackRanges),
		origSafepoints:  len(in.RootInput.Safepoints),
		activeRanges:    activeRanges,
		zeroRangeSlots:  zeroRangeSlots,
	}
	if len(activeRanges) < 2 {
		return nil, nil, precomp
	}
	rplan := analyzeStackRangeLiveness(cgu, preFn, rpo, reachable, &in, activeRanges)
	if rplan == nil {
		return nil, nil, precomp
	}
	// When a reachable DeferDrainBlk exists, markNoUnwindCalls runs between
	// packStackRanges and gcshadow.Apply and can tighten FlagNoUnwind edges into
	// DeferDrainBlk; only cache rplan when no defer-drain edges are present.
	hasDeferDrain := in.HasDefer && in.DeferDrainBlk != 0 && int(in.DeferDrainBlk) < preFn.NumBlocks() && reachable[in.DeferDrainBlk]
	if !hasDeferDrain {
		precomp.rplan = rplan
	}

	nr := len(activeRanges)
	seenStrong := make([]bool, nr)
	seenNonStrong := make([]bool, nr)
	for _, bid := range rpo {
		ob := preFn.Block(bid)
		invokeCtrlID := ssa.NoValue
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invokeCtrlID = ob.Control(0)
		}
		for vi := range ob.NumValues() {
			vid := ob.ValueID(vi)
			if !in.RootInput.Safepoints[vid] {
				continue
			}
			if !in.HasDefer && ob.Kind() == lir.BlockUnreachable && vi == ob.NumValues()-1 && vid != invokeCtrlID {
				var pv lir.Value
				preFn.FillValue(vid, &pv)
				if isPrePopTrapCall(&pv) {
					continue
				}
			}
			for ri, sr := range activeRanges {
				if rplan.stateAt(vid, sr) == rangeStrong {
					seenStrong[ri] = true
				} else {
					seenNonStrong[ri] = true
				}
			}
		}
	}
	slotCount := make(map[ssa.ValueID]int, len(in.StackRanges))
	for _, sr := range in.StackRanges {
		slotCount[sr.Slot]++
	}
	for ri, sr := range activeRanges {
		if slotCount[sr.Slot] == 1 && seenStrong[ri] && !seenNonStrong[ri] {
			if alwaysStrong == nil {
				alwaysStrong = make(map[ssa.ValueID]bool)
			}
			alwaysStrong[sr.Slot] = true
		}
	}
	return alwaysStrong, rplan.skipEntryZero, precomp
}
