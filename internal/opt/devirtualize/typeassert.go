package devirtualize

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type deadTypeAssertRewrite struct {
	targetTID goir.TypeID
	boolTID   goir.TypeID
}

type prunedCFGPlan struct {
	rpo         []ssa.BlockID
	liveBlocks  []bool
	constCond   map[uint32]bool
	select0Used map[uint32]bool
}

// buildPrunedCFGPlan propagates constant-false ok booleans from folded
// comma-ok OpTypeAssert sites through simple boolean ops, computes a fresh
// reverse postorder over the resulting pruned CFG, and records which folded
// assertions have a live consumer of their extracted zero value (SelectN[0]).
func buildPrunedCFGPlan(fn goir.Func, deadAsserts map[uint32]deadTypeAssertRewrite) prunedCFGPlan {
	nBlocks := fn.NumBlocks()
	if len(deadAsserts) == 0 || nBlocks == 0 {
		return prunedCFGPlan{rpo: fn.DomTree().RPO()}
	}

	constCond := make(map[uint32]bool, len(deadAsserts)*2)
	select0ToAssert := make(map[uint32]uint32, len(deadAsserts))

	for bi := range nBlocks {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpConstInt:
				if v.Type().Kind() == goir.TypeBool {
					constCond[uint32(v.ID())] = v.AuxInt() != 0
				}
			case goir.OpSelectN:
				if v.NumArgs() == 1 && !v.IsMemory() {
					srcKey := uint32(v.ArgID(0))
					if _, ok := deadAsserts[srcKey]; ok {
						switch v.AuxInt() {
						case 0:
							select0ToAssert[uint32(v.ID())] = srcKey
						case 1:
							constCond[uint32(v.ID())] = false
						}
					}
				}
			}
		}
	}

	// Propagate through OpNot until fixed point so `if _, ok := x.(T); !ok` folds too.
	for changed := true; changed; {
		changed = false
		for bi := range nBlocks {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op() != goir.OpNot || v.NumArgs() != 1 {
					continue
				}
				key := uint32(v.ID())
				if _, already := constCond[key]; already {
					continue
				}
				if argVal, ok := constCond[uint32(v.ArgID(0))]; ok {
					constCond[key] = !argVal
					changed = true
				}
			}
		}
	}

	foldedSuccSlot := func(b goir.Block) (int, bool) {
		if b.Kind() == goir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
			if truth, known := constCond[uint32(b.Control(0))]; known {
				if truth {
					return 0, true
				}
				return 1, true
			}
		}
		return -1, false
	}

	// Compute a fresh iterative DFS reverse postorder on the pruned CFG so every
	// surviving dominator precedes all blocks it dominates.
	visited := make([]bool, nBlocks)
	post := make([]ssa.BlockID, 0, nBlocks)
	type frame struct {
		bid  ssa.BlockID
		next int
	}
	stack := make([]frame, 0, min(nBlocks, 32))
	visited[0] = true
	stack = append(stack, frame{bid: 0})
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		b := fn.Block(top.bid)
		if slot, folded := foldedSuccSlot(b); folded {
			if top.next == 0 {
				top.next = 1
				succ := b.Succ(slot)
				if !visited[succ] {
					visited[succ] = true
					stack = append(stack, frame{bid: succ})
					continue
				}
			}
		} else if top.next < b.NumSuccs() {
			succ := b.Succ(top.next)
			top.next++
			if !visited[succ] {
				visited[succ] = true
				stack = append(stack, frame{bid: succ})
				continue
			}
			continue
		}
		post = append(post, top.bid)
		stack = stack[:len(stack)-1]
	}

	rpo := make([]ssa.BlockID, len(post))
	for i := range post {
		rpo[i] = post[len(post)-1-i]
	}

	// Determine which folded assertions have any surviving consumer of SelectN[0].
	select0Used := make(map[uint32]bool)
	markUse := func(id ssa.ValueID) {
		if assertKey, ok := select0ToAssert[uint32(id)]; ok {
			select0Used[assertKey] = true
		}
	}
	edgeLive := func(src ssa.BlockID, succSlot int) bool {
		if !visited[src] {
			return false
		}
		if slot, folded := foldedSuccSlot(fn.Block(src)); folded {
			return succSlot == slot
		}
		return true
	}
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpPhi {
				for pi := range v.NumArgs() {
					if pi < b.NumPreds() {
						pe := b.PredEdge(pi)
						if edgeLive(pe.Block(), pe.Index()) {
							markUse(v.ArgID(pi))
						}
					}
				}
				continue
			}
			for ai := range v.NumArgs() {
				markUse(v.ArgID(ai))
			}
		}
		if _, folded := foldedSuccSlot(b); !folded {
			for ci := range b.NumControls() {
				markUse(b.Control(ci))
			}
		}
	}

	return prunedCFGPlan{
		rpo:         rpo,
		liveBlocks:  visited,
		constCond:   constCond,
		select0Used: select0Used,
	}
}
