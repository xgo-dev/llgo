package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func meetRangeState(a, b rangeState) rangeState {
	if a == rangeUninit {
		return b
	}
	if b == rangeUninit {
		return a
	}
	if a == b {
		return a
	}
	return rangeUnknown
}

// initRegionRangePlans computes each region's push-time initial range states,
// immutable-RTTI flags, and forward per-block entry range states so back-to-back
// safepoints emit zero redundant ShadowFrame.Ranges stores.
func initRegionRangePlans(
	preFn *lir.Func,
	rpo []ssa.BlockID,
	reachable []bool,
	in *Input,
	sp *shadowPlan,
	rplan *rangeLivenessPlan,
) ([][]rangeState, [][]rangeSyncOp) {
	if rplan == nil || sp.maxRangeCount == 0 {
		return nil, nil
	}
	nBlocks := preFn.NumBlocks()
	inState := make([][]rangeState, nBlocks)
	outState := make([][]rangeState, nBlocks)
	for i := range sp.regions {
		r := &sp.regions[i]
		nr := len(r.ranges)
		if nr == 0 {
			continue
		}
		r.rangeInit = make([]rangeState, nr)
		r.rangeRTTIConst = make([]bool, nr)
		r.rangeConstRTTI = make([]rangeState, nr)
		seenDead := make([]bool, nr)
		seenStrong := make([]bool, nr)
		seenDemand := make([]bool, nr)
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
				for ri, sr := range r.ranges {
					switch rplan.stateAt(vid, sr) {
					case rangeDead:
						seenDead[ri] = true
					case rangeStrong:
						seenStrong[ri] = true
					case rangeDemand:
						seenDemand[ri] = true
					}
				}
			}
		}
		for ri := range nr {
			switch {
			case !seenStrong[ri] && !seenDemand[ri]:
				r.rangeInit[ri] = rangeDead
				r.rangeRTTIConst[ri] = true
				r.rangeConstRTTI[ri] = rangeStrong
			case !seenDead[ri] && !seenDemand[ri]:
				r.rangeInit[ri] = rangeStrong
				r.rangeRTTIConst[ri] = true
				r.rangeConstRTTI[ri] = rangeStrong
			case !seenDead[ri] && !seenStrong[ri]:
				r.rangeInit[ri] = rangeDemand
				r.rangeRTTIConst[ri] = true
				r.rangeConstRTTI[ri] = rangeDemand
			case !seenDemand[ri]:
				r.rangeInit[ri] = rangeDead
				r.rangeRTTIConst[ri] = true
				r.rangeConstRTTI[ri] = rangeStrong
			case !seenStrong[ri]:
				r.rangeInit[ri] = rangeDead
				r.rangeRTTIConst[ri] = true
				r.rangeConstRTTI[ri] = rangeDemand
			default:
				r.rangeInit[ri] = rangeDead
				r.rangeRTTIConst[ri] = false
				r.rangeConstRTTI[ri] = rangeStrong
			}
		}
	}

	const maxRangeStateEntries = 8_000_000 // ~8 MiB max per function
	var totalRangeEntries int64
	for i := range sp.regions {
		r := &sp.regions[i]
		nr := len(r.ranges)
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
	inSlab := make([]rangeState, totalRangeEntries)
	outSlab := make([]rangeState, totalRangeEntries)
	off := 0
	for i := range sp.regions {
		r := &sp.regions[i]
		nr := len(r.ranges)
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
	cur := make([]rangeState, sp.maxRangeCount)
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
			if len(r.ranges) == 0 {
				continue
			}
			copy(inState[r.pushBlock], r.rangeInit)
			enqueue(r.pushBlock)
		}
		if in.HasDefer && in.DeferDrainBlk != 0 && int(in.DeferDrainBlk) < nBlocks && len(inState[in.DeferDrainBlk]) > 0 {
			for ri := range inState[in.DeferDrainBlk] {
				inState[in.DeferDrainBlk][ri] = rangeUnknown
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
			nr := len(r.ranges)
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
				for ri, sr := range r.ranges {
					cur[ri] = rplan.stateAt(vid, sr)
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
					m := meetRangeState(dst[ri], cur[ri])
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
