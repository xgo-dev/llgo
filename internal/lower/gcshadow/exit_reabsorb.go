package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func blockHasMustTail(preFn *lir.Func, ob *lir.Block) bool {
	for vi := range ob.NumValues() {
		if preFn.ValHasFlag(ob.ValueID(vi), lir.FlagMustTail) {
			return true
		}
	}
	return false
}

func isSafepointFreeTrailingCandidate(preFn *lir.Func, in *Input, bid ssa.BlockID) bool {
	ob := preFn.Block(bid)
	if ob.Kind() == lir.BlockInvoke {
		return false
	}
	var pv lir.Value
	for vi := range ob.NumValues() {
		vid := ob.ValueID(vi)
		op := preFn.ValOp(vid)
		if op == lir.OpLandingPad || op == lir.OpResume {
			return false
		}
		if in.RootInput.Safepoints[vid] && !isNoCallerFrameTrap(preFn, bid, vid, in.HasDefer) {
			return false
		}
		if (op == lir.OpCall || op == lir.OpCallIndirect) && !preFn.ValHasFlag(vid, lir.FlagNoUnwind) {
			if ob.Kind() == lir.BlockUnreachable && vi == ob.NumValues()-1 {
				preFn.FillValue(vid, &pv)
				if isPrePopTrapCall(&pv) {
					continue
				}
			}
			return false
		}
	}
	return true
}

func countRegionExitPops(preFn *lir.Func, rpo []ssa.BlockID, reg []bool) int {
	hasRet := false
	pops := 0
	var trampSuccs map[ssa.BlockID]bool
	var last lir.Value
	for _, bid := range rpo {
		if !reg[bid] {
			continue
		}
		ob := preFn.Block(bid)
		switch ob.Kind() {
		case lir.BlockRet:
			if blockHasMustTail(preFn, ob) {
				pops++
			} else {
				hasRet = true
			}
			continue
		case lir.BlockUnreachable:
			if ob.NumValues() > 0 {
				preFn.FillValue(ob.ValueID(ob.NumValues()-1), &last)
				if isPrePopTrapCall(&last) {
					pops++
				}
			}
			continue
		}
		if ob.NumSuccs() == 0 {
			continue
		}
		allOutside := true
		anyOutside := false
		for si := range ob.NumSuccs() {
			if reg[ob.Succ(si)] {
				allOutside = false
			} else {
				anyOutside = true
			}
		}
		if !anyOutside {
			continue
		}
		if allOutside && ob.Kind() != lir.BlockPlain {
			pops++
			continue
		}
		for si := range ob.NumSuccs() {
			s := ob.Succ(si)
			if reg[s] {
				continue
			}
			if trampSuccs == nil {
				trampSuccs = make(map[ssa.BlockID]bool, 8)
			}
			trampSuccs[s] = true
		}
	}
	if hasRet {
		pops++
	}
	return pops + len(trampSuccs)
}

// reabsorbSafepointFreeTrailingBlocks computes the greatest fixed point of
// safepoint-free, non-unwinding (except terminal PrePopTrap) trailing blocks in
// inRegion\tight whose predecessors and successors stay within tight U reabsorb.
// It unions reabsorb into tight strictly when doing so reduces the merged
// runtime.gcPop exit count, collapsing multi-return trailing tails into the
// shadow region without adding extra instructions or GC retention.
func reabsorbSafepointFreeTrailingBlocks(
	preFn *lir.Func,
	in *Input,
	rpo []ssa.BlockID,
	reachable []bool,
	inRegion []bool,
	tight []bool,
	pushBlock ssa.BlockID,
) {
	nBlocks := preFn.NumBlocks()
	var reabsorb []bool
	anyCand := false
	for _, bid := range rpo {
		if !inRegion[bid] || tight[bid] || bid == pushBlock {
			continue
		}
		if isSafepointFreeTrailingCandidate(preFn, in, bid) {
			if reabsorb == nil {
				reabsorb = make([]bool, nBlocks)
			}
			reabsorb[bid] = true
			anyCand = true
		}
	}
	if !anyCand {
		return
	}

	for changed := true; changed; {
		changed = false
		for _, bid := range rpo {
			if !reabsorb[bid] {
				continue
			}
			ob := preFn.Block(bid)
			ok := true
			for pi := range ob.NumPreds() {
				p := ob.Pred(pi)
				if reachable[p] && !tight[p] && !reabsorb[p] {
					ok = false
					break
				}
			}
			if ok {
				for si := range ob.NumSuccs() {
					s := ob.Succ(si)
					if !tight[s] && !reabsorb[s] {
						ok = false
						break
					}
				}
			}
			if !ok {
				reabsorb[bid] = false
				changed = true
			}
		}
	}

	anySurvived := false
	for _, bid := range rpo {
		if reabsorb[bid] {
			anySurvived = true
			break
		}
	}
	if !anySurvived {
		return
	}

	cand := make([]bool, nBlocks)
	for _, bid := range rpo {
		cand[bid] = tight[bid] || reabsorb[bid]
	}
	if countRegionExitPops(preFn, rpo, cand) < countRegionExitPops(preFn, rpo, tight) {
		copy(tight, cand)
	}
}

func stripDStackUnwindSafepoints(preFn *lir.Func, sps map[ssa.ValueID]bool) map[ssa.ValueID]bool {
	if len(sps) == 0 {
		return sps
	}
	var cleaned map[ssa.ValueID]bool
	for vid := range sps {
		if preFn.ValOp(vid) == lir.OpCall && preFn.ValAuxSym(vid) == "runtime.dstackUnwindIncluding" {
			if cleaned == nil {
				cleaned = make(map[ssa.ValueID]bool, len(sps))
				for k, v := range sps {
					cleaned[k] = v
				}
			}
			delete(cleaned, vid)
		}
	}
	if cleaned != nil {
		return cleaned
	}
	return sps
}
