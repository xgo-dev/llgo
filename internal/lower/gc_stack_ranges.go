package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// stackRootRange describes one pointer-bearing entry-block OpStackAlloc range
// that Stage 6.4 registers in ShadowFrame.Ranges ({Base, RTTI}) whenever the
// slot may hold live Go pointers across a safepoint.
type stackRootRange struct {
	slot    ssa.ValueID
	offset  int64
	rttiSym string
}

func (fl *funcLowerer) registerStackRange(slot ssa.ValueID, offset int64, goT goir.Type) {
	if slot == ssa.NoValue || !goT.Valid() || !goT.HasPointers() {
		return
	}
	sym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), goT)
	if sym == "" || !fl.pl.seenGlobals[sym] {
		return
	}
	fl.registerRawStackRange(slot, offset, sym)
}

func (fl *funcLowerer) registerRawStackRange(slot ssa.ValueID, offset int64, rttiSym string) {
	if slot == ssa.NoValue || rttiSym == "" || !fl.pl.seenGlobals[rttiSym] {
		return
	}
	fl.meta.stackRanges = append(fl.meta.stackRanges, stackRootRange{
		slot:    slot,
		offset:  offset,
		rttiSym: rttiSym,
	})
}

// filterActiveStackRanges returns the subset of meta.stackRanges whose owning
// entry-block OpStackAlloc slot may hold live pointers at any reachable
// safepoint in preFn, plus the deduplicated list of unique slots requiring
// entry-block zero initialization.
func filterActiveStackRanges(
	preFn *lir.Func,
	meta *funcLowerMeta,
	reachable []bool,
) (active []stackRootRange, zeroSlots []ssa.ValueID) {
	if len(meta.stackRanges) == 0 || len(meta.rootInput.Safepoints) == 0 {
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
			if meta.rootInput.Safepoints[b.ValueID(vi)] {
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

	slotSet := make(map[ssa.ValueID]bool, len(meta.stackRanges))
	for _, sr := range meta.stackRanges {
		slotSet[sr.slot] = true
	}

	// Resolve any derived pointer (via BaseOf) back to its owning stack slot.
	resolveSlot := func(v ssa.ValueID) ssa.ValueID {
		cur := v
		for range len(meta.rootInput.BaseOf) + 1 {
			if slotSet[cur] {
				return cur
			}
			next, ok := meta.rootInput.BaseOf[cur]
			if !ok || next == cur {
				return ssa.NoValue
			}
			cur = next
		}
		return ssa.NoValue
	}

	type slotUse struct {
		seen     bool
		multiBlk bool
		blk      ssa.BlockID
		firstPos int
		lastPos  int
	}
	uses := make(map[ssa.ValueID]*slotUse, len(slotSet))
	recordUse := func(v ssa.ValueID, bid ssa.BlockID, pos int) {
		slot := resolveSlot(v)
		if slot == ssa.NoValue {
			return
		}
		u := uses[slot]
		if u == nil {
			uses[slot] = &slotUse{seen: true, blk: bid, firstPos: pos, lastPos: pos}
			return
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
	}

	for bi := range nBlocks {
		if !reachable[bi] {
			continue
		}
		bid := ssa.BlockID(bi)
		b := preFn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			for ai := range v.NumArgs() {
				recordUse(v.ArgID(ai), bid, vi)
			}
		}
		termPos := b.NumValues()
		for ci := range b.NumControls() {
			recordUse(b.Control(ci), bid, termPos)
		}
	}

	seenZero := make(map[ssa.ValueID]bool, len(slotSet))
	for _, sr := range meta.stackRanges {
		u := uses[sr.slot]
		if u == nil || !u.seen {
			continue
		}
		if !u.multiBlk {
			bi := int(u.blk)
			if !blkHasSP[bi] {
				continue
			}
			// Entry-like predecessorless block cannot form a loop: if all uses
			// lie strictly before the first safepoint or strictly after the
			// last safepoint, the slot is never live across any safepoint.
			if preFn.Block(u.blk).NumPreds() == 0 &&
				(u.lastPos < blkFirstSP[bi] || u.firstPos > blkLastSP[bi]) {
				continue
			}
		}
		active = append(active, sr)
		if !seenZero[sr.slot] {
			seenZero[sr.slot] = true
			zeroSlots = append(zeroSlots, sr.slot)
		}
	}
	return active, zeroSlots
}
