package gcshadow

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func resolveZeroSlot(v ssa.ValueID, slotSet map[ssa.ValueID]bool, baseOf map[ssa.ValueID]ssa.ValueID) ssa.ValueID {
	cur := v
	for range len(baseOf) + 1 {
		if slotSet[cur] {
			return cur
		}
		next, ok := baseOf[cur]
		if !ok || next == cur {
			return ssa.NoValue
		}
		cur = next
	}
	return ssa.NoValue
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
	slotSet := make(map[ssa.ValueID]bool, len(zeroRangeSlots))
	for _, s := range zeroRangeSlots {
		slotSet[s] = true
	}
	slotOwner := make(map[ssa.ValueID]int, len(slotSet))
	slotBlks := make(map[ssa.ValueID][]ssa.BlockID, len(slotSet))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID) {
		slot := resolveZeroSlot(v, slotSet, in.RootInput.BaseOf)
		if slot == ssa.NoValue {
			return
		}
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
	slotSet := make(map[ssa.ValueID]bool, len(zeroRangeSlots))
	for _, s := range zeroRangeSlots {
		slotSet[s] = true
	}

	// Track which region(s) reference each stack slot:
	//   0 = unseen, >0 = seen only in region ID, -1 = seen outside regions or in multiple regions.
	slotOwner := make(map[ssa.ValueID]int, len(slotSet))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID) {
		slot := resolveZeroSlot(v, slotSet, in.RootInput.BaseOf)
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
