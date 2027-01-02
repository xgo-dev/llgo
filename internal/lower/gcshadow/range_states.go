package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// initRegionRangePlans colors disjoint StackRanges into physical
// ShadowFrame.Ranges slots, computes push-time initial states and
// immutable-RTTI flags, and runs forward per-block entry state dataflow so
// back-to-back safepoints emit zero redundant ShadowFrame.Ranges stores.
func initRegionRangePlans(
	preFn *lir.Func,
	dt *ssa.DomTree,
	rpo []ssa.BlockID,
	reachable []bool,
	in *Input,
	sp *shadowPlan,
	rplan *rangeLivenessPlan,
) ([][]physRangeState, [][]rangeSyncOp) {
	if rplan == nil || sp.maxRangeCount == 0 {
		return nil, nil
	}
	nBlocks := preFn.NumBlocks()
	inState := make([][]physRangeState, nBlocks)
	outState := make([][]physRangeState, nBlocks)
	sp.maxRangeCount = 0
	for i := range sp.regions {
		r := &sp.regions[i]
		colorRegionRanges(preFn, dt, rpo, in, sp, r, rplan)
		if n := len(r.physRanges); n > sp.maxRangeCount {
			sp.maxRangeCount = n
		}
	}

	const maxRangeStateEntries = 8_000_000
	var totalRangeEntries int64
	for i := range sp.regions {
		r := &sp.regions[i]
		nr := len(r.physRanges)
		if nr == 0 {
			continue
		}
		for _, bid := range rpo {
			if sp.regionOf[bid] == r.id {
				totalRangeEntries += int64(nr)
			}
		}
	}
	if totalRangeEntries == 0 || totalRangeEntries > maxRangeStateEntries {
		return nil, nil
	}
	inSlab := make([]physRangeState, totalRangeEntries)
	outSlab := make([]physRangeState, totalRangeEntries)
	off := 0
	for i := range sp.regions {
		r := &sp.regions[i]
		nr := len(r.physRanges)
		if nr == 0 {
			continue
		}
		for _, bid := range rpo {
			if sp.regionOf[bid] == r.id {
				inState[bid] = inSlab[off : off+nr : off+nr]
				outState[bid] = outSlab[off : off+nr : off+nr]
				off += nr
			}
		}
	}

	var rangeSyncs [][]rangeSyncOp
	cur := make([]physRangeState, sp.maxRangeCount)
	for round := range 2 {
		for _, bid := range rpo {
			if len(inState[bid]) > 0 {
				clear(inState[bid])
				clear(outState[bid])
			}
		}
		queue := make([]ssa.BlockID, 0, len(rpo))
		inQueue := make([]bool, nBlocks)
		enqueue := func(b ssa.BlockID) {
			if !inQueue[b] {
				inQueue[b] = true
				queue = append(queue, b)
			}
		}
		for i := range sp.regions {
			r := &sp.regions[i]
			if len(r.physRanges) == 0 {
				continue
			}
			for pi := range r.physRanges {
				inState[r.pushBlock][pi] = r.physRanges[pi].init
			}
			enqueue(r.pushBlock)
		}
		if in.HasDefer && in.DeferDrainBlk != 0 && int(in.DeferDrainBlk) < nBlocks && len(inState[in.DeferDrainBlk]) > 0 {
			for ri := range inState[in.DeferDrainBlk] {
				inState[in.DeferDrainBlk][ri] = physRangeState{state: rangeUnknown, member: -1}
			}
			enqueue(in.DeferDrainBlk)
		}

		for head := 0; head < len(queue); head++ {
			bid := queue[head]
			inQueue[bid] = false
			rid := sp.regionOf[bid]
			if rid == 0 {
				continue
			}
			r := &sp.regions[rid-1]
			nr := len(r.physRanges)
			if nr == 0 {
				continue
			}
			copy(cur[:nr], inState[bid])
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
				for ri := range nr {
					pr := &r.physRanges[ri]
					want := wantPhysRangeAt(rplan, vid, pr)
					eff, _ := resolveColdTrapRangeTransition(cur[ri], want, coldTrap, pr.rttiConst, pr.constRTTI)
					cur[ri] = eff
				}
			}
			if rangeSyncs != nil && int(bid) < len(rangeSyncs) {
				for _, op := range rangeSyncs[bid] {
					if op.ri < nr {
						cur[op.ri] = op.want
					}
				}
			}
			copy(outState[bid], cur[:nr])
			for si := range ob.NumSuccs() {
				succ := ob.Succ(si)
				if sp.regionOf[succ] != rid {
					continue
				}
				dst := inState[succ]
				changed := false
				for ri := range nr {
					m := meetPhysRangeState(dst[ri], cur[ri])
					if m != dst[ri] {
						dst[ri] = m
						changed = true
					}
				}
				if changed {
					enqueue(succ)
				}
			}
		}
		if round == 1 {
			break
		}
		var added int
		rangeSyncs, added = planColdEdgeRangeSyncs(preFn, rpo, reachable, in, sp, inState, outState, rangeSyncs)
		if added == 0 {
			break
		}
	}
	return inState, rangeSyncs
}
