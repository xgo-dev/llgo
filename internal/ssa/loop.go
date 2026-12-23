package ssa

import "slices"

// Loop describes one natural loop in the loop nesting forest
// (mirroring cmd/compile/internal/ssa/loopbce.go).
type Loop struct {
	Header    BlockID
	Preheader BlockID // NoBlock if multiple outside entries or non-dedicated pred
	Latches   []BlockID
	Exits     []BlockID // Blocks inside the loop with at least one successor outside
	Blocks    []BlockID
	Parent    *Loop
	Depth     int
}

func (l *Loop) Contains(b BlockID) bool {
	for _, id := range l.Blocks {
		if id == b {
			return true
		}
	}
	return false
}

func (l *Loop) IsLatch(b BlockID) bool {
	for _, id := range l.Latches {
		if id == b {
			return true
		}
	}
	return false
}

func (l *Loop) IsExit(b BlockID) bool {
	for _, id := range l.Exits {
		if id == b {
			return true
		}
	}
	return false
}

// Loops computes the natural loop nesting forest using this dominator tree.
// Each natural loop corresponds to a distinct loop header h reachable from
// f.EntryBlock() that dominates at least one predecessor (back-edge latch u -> h).
// Returned loops are ordered deterministically by header RPO index, with Parent
// pointers and 1-based nesting Depth populated.
func (d *DomTree) Loops(f FuncView) []*Loop {
	if d == nil || f == nil || len(d.rpo) == 0 {
		return nil
	}
	n := f.NumBlocks()

	// 1. Collect back-edges u -> h grouped by loop header h.
	latchesByHeader := make(map[BlockID][]BlockID)
	var headers []BlockID
	for _, u := range d.rpo {
		bv := f.BlockView(u)
		for si := range bv.NumSuccs() {
			h := bv.Succ(si)
			if uint64(h) >= uint64(n) || d.rpoIndex[h] < 0 {
				continue
			}
			if d.Dominates(h, u) {
				if _, seen := latchesByHeader[h]; !seen {
					headers = append(headers, h)
				}
				if !slices.Contains(latchesByHeader[h], u) {
					latchesByHeader[h] = append(latchesByHeader[h], u)
				}
			}
		}
	}
	if len(headers) == 0 {
		return nil
	}

	// Sort headers deterministically by RPO position.
	slices.SortFunc(headers, func(a, b BlockID) int {
		return int(d.rpoIndex[a]) - int(d.rpoIndex[b])
	})

	// 2. For each header, compute natural loop body via backward DFS from latches.
	loops := make([]*Loop, 0, len(headers))
	loopSets := make([]map[BlockID]bool, 0, len(headers))
	for _, h := range headers {
		latches := latchesByHeader[h]
		slices.Sort(latches)

		inLoop := make(map[BlockID]bool)
		inLoop[h] = true
		var stack []BlockID
		for _, latch := range latches {
			if !inLoop[latch] {
				inLoop[latch] = true
				stack = append(stack, latch)
			}
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			cb := f.BlockView(cur)
			for pi := range cb.NumPreds() {
				p := cb.Pred(pi)
				if uint64(p) >= uint64(n) || d.rpoIndex[p] < 0 {
					continue
				}
				if !inLoop[p] {
					inLoop[p] = true
					stack = append(stack, p)
				}
			}
		}

		blocks := make([]BlockID, 0, len(inLoop))
		for b := range inLoop {
			blocks = append(blocks, b)
		}
		slices.Sort(blocks)

		// Dedicated preheader: exactly one reachable predecessor outside the loop,
		// whose only successor is h.
		preheader := NoBlock
		outsideCount := 0
		hb := f.BlockView(h)
		for pi := range hb.NumPreds() {
			p := hb.Pred(pi)
			if uint64(p) >= uint64(n) || d.rpoIndex[p] < 0 || inLoop[p] {
				continue
			}
			outsideCount++
			preheader = p
		}
		if outsideCount != 1 || f.BlockView(preheader).NumSuccs() != 1 {
			preheader = NoBlock
		}

		// Exits: blocks inside the loop having at least one successor outside.
		var exits []BlockID
		for _, b := range blocks {
			bv := f.BlockView(b)
			for si := range bv.NumSuccs() {
				s := bv.Succ(si)
				if !inLoop[s] {
					exits = append(exits, b)
					break
				}
			}
		}

		loops = append(loops, &Loop{
			Header:    h,
			Preheader: preheader,
			Latches:   latches,
			Exits:     exits,
			Blocks:    blocks,
		})
		loopSets = append(loopSets, inLoop)
	}

	// 3. Build nesting tree: parent of L is the innermost strictly enclosing loop
	//    (O(1) header membership lookup via loopSets instead of scanning L.Blocks).
	for i, L := range loops {
		var best *Loop
		for j, cand := range loops {
			if i == j || !loopSets[j][L.Header] {
				continue
			}
			if best == nil || len(cand.Blocks) < len(best.Blocks) {
				best = cand
			}
		}
		L.Parent = best
	}
	for _, L := range loops {
		depth := 1
		for p := L.Parent; p != nil; p = p.Parent {
			depth++
		}
		L.Depth = depth
	}
	return loops
}
