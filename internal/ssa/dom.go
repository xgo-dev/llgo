package ssa

import (
	"slices"
	"sync"
	"sync/atomic"
)

type frontierTable struct {
	df [][]BlockID
}

// DomTree holds Cooper-Harvey-Kennedy immediate dominators and dominance frontiers
// (mirroring cmd/compile/internal/ssa/dom.go). All accessor slices (RPO, Children,
// Frontier) are clipped read-only views; Frontier computation is guarded by
// sync.Once with a lock-free atomic fast path so a DomTree cached on an immutable
// Func may be shared safely across goroutines.
type DomTree struct {
	rpo          []BlockID
	rpoIndex     []int32
	idom         []BlockID
	children     [][]BlockID
	tin          []int32
	tout         []int32
	frontierOnce sync.Once
	frontier     atomic.Pointer[frontierTable] // Populated lazily by ComputeFrontiers
	loopOnce     sync.Once
	loopTbl      atomic.Pointer[loopTable] // Populated lazily by ComputeLoops / LoopInfo / Loops
}

// BuildDomTree computes Cooper-Harvey-Kennedy immediate dominators over f's
// reachable CFG rooted at f.EntryBlock().
func BuildDomTree(f FuncView) *DomTree {
	return BuildDomTreeWithCache(f, nil)
}

// BuildDomTreeWithCache computes immediate dominators reusing scratch buffers
// from cache when non-nil.
func BuildDomTreeWithCache(f FuncView, cache *Cache) *DomTree {
	n := f.NumBlocks()
	dt := &DomTree{
		rpoIndex: make([]int32, n),
		idom:     make([]BlockID, n),
		children: make([][]BlockID, n),
		tin:      make([]int32, n),
		tout:     make([]int32, n),
	}
	for i := range n {
		dt.rpoIndex[i] = -1
		dt.idom[i] = NoBlock
	}
	if n == 0 {
		return dt
	}
	entry := f.EntryBlock()
	if uint64(entry) >= uint64(n) {
		panic("ssa: EntryBlock out of range")
	}
	if n == 1 {
		dt.rpo = []BlockID{entry}
		dt.rpoIndex[entry] = 0
		dt.idom[entry] = entry
		dt.tin[entry] = 1
		dt.tout[entry] = 1
		return dt
	}

	// Iterative DFS postorder (matching cmd/compile/internal/ssa.postorderWithNumbering).
	type blockAndIndex struct {
		b     BlockID
		index int
	}
	seen := cache.allocBoolSlice(n)
	postorder := cache.allocBlockSlice(n)
	stack := make([]blockAndIndex, 0, 32)
	stack = append(stack, blockAndIndex{b: entry})
	seen[entry] = true
	for len(stack) > 0 {
		tos := len(stack) - 1
		b := stack[tos].b
		bv := f.BlockView(b)
		if i := stack[tos].index; i < bv.NumSuccs() {
			stack[tos].index++
			succ := bv.Succ(i)
			if uint64(succ) < uint64(n) && !seen[succ] {
				seen[succ] = true
				stack = append(stack, blockAndIndex{b: succ})
			}
			continue
		}
		postorder = append(postorder, b)
		stack = stack[:tos]
	}

	dt.rpo = make([]BlockID, len(postorder))
	for i, b := range postorder {
		pos := len(postorder) - 1 - i
		dt.rpo[pos] = b
		dt.rpoIndex[b] = int32(pos)
	}

	// Cooper-Harvey-Kennedy iterative immediate dominators.
	dt.idom[entry] = entry
	intersect := func(b1, b2 BlockID) BlockID {
		for b1 != b2 {
			for dt.rpoIndex[b1] > dt.rpoIndex[b2] {
				b1 = dt.idom[b1]
			}
			for dt.rpoIndex[b2] > dt.rpoIndex[b1] {
				b2 = dt.idom[b2]
			}
		}
		return b1
	}

	changed := true
	for changed {
		changed = false
		for _, b := range dt.rpo[1:] {
			bv := f.BlockView(b)
			newIDom := NoBlock
			for i := range bv.NumPreds() {
				p := bv.Pred(i)
				if uint64(p) >= uint64(n) || dt.idom[p] == NoBlock {
					continue
				}
				if newIDom == NoBlock {
					newIDom = p
				} else {
					newIDom = intersect(p, newIDom)
				}
			}
			if newIDom != NoBlock && dt.idom[b] != newIDom {
				dt.idom[b] = newIDom
				changed = true
			}
		}
	}

	for _, b := range dt.rpo[1:] {
		parent := dt.idom[b]
		if parent != NoBlock && parent != b {
			dt.children[parent] = append(dt.children[parent], b)
		}
	}
	dt.rpo = slices.Clip(dt.rpo)
	for i := range dt.children {
		dt.children[i] = slices.Clip(dt.children[i])
	}

	// Compute Euler tour timestamps (tin/tout) over the dominator tree so
	// Dominates(a, b) executes in O(1) without walking idom chains.
	type domFrame struct {
		b     BlockID
		child int
	}
	domStack := make([]domFrame, 0, 32)
	var timer int32
	timer++
	dt.tin[entry] = timer
	domStack = append(domStack, domFrame{b: entry})
	for len(domStack) > 0 {
		tos := len(domStack) - 1
		b := domStack[tos].b
		ch := dt.children[b]
		if idx := domStack[tos].child; idx < len(ch) {
			domStack[tos].child++
			c := ch[idx]
			timer++
			dt.tin[c] = timer
			domStack = append(domStack, domFrame{b: c})
			continue
		}
		dt.tout[b] = timer
		domStack = domStack[:tos]
	}
	return dt
}

func (d *DomTree) RPO() []BlockID               { return d.rpo }
func (d *DomTree) IDom(b BlockID) BlockID       { return d.idom[b] }
func (d *DomTree) Children(b BlockID) []BlockID { return d.children[b] }

// Dominates reports whether reachable block a dominates reachable block b in O(1).
func (d *DomTree) Dominates(a, b BlockID) bool {
	if d == nil || uint64(a) >= uint64(len(d.rpoIndex)) || uint64(b) >= uint64(len(d.rpoIndex)) {
		return false
	}
	if d.rpoIndex[a] < 0 || d.rpoIndex[b] < 0 {
		return false
	}
	return d.tin[a] <= d.tin[b] && d.tout[b] <= d.tout[a]
}

// Frontier returns the dominance frontier of block b (populated by ComputeFrontiers).
func (d *DomTree) Frontier(b BlockID) []BlockID {
	if d == nil {
		return nil
	}
	ft := d.frontier.Load()
	if ft == nil || uint64(b) >= uint64(len(ft.df)) {
		return nil
	}
	return ft.df[b]
}

// ComputeFrontiers populates dominance frontiers for all reachable blocks in f.
// Panics if f does not match this DomTree's block count. Safe for concurrent
// calls on a shared DomTree; computed strictly once via sync.Once with a
// lock-free atomic fast path on subsequent calls.
func (d *DomTree) ComputeFrontiers(f FuncView) {
	if d == nil {
		return
	}
	if f == nil || f.NumBlocks() != len(d.rpoIndex) {
		panic("ssa: ComputeFrontiers FuncView block count mismatches DomTree")
	}
	if d.frontier.Load() != nil {
		return
	}
	d.frontierOnce.Do(func() {
		n := f.NumBlocks()
		df := make([][]BlockID, n)
		hasEdge := make([]map[BlockID]bool, n)
		for _, b := range d.rpo {
			bv := f.BlockView(b)
			if bv.NumPreds() < 2 {
				continue
			}
			for i := range bv.NumPreds() {
				p := bv.Pred(i)
				if uint64(p) >= uint64(n) || d.rpoIndex[p] < 0 {
					continue
				}
				runner := p
				for runner != NoBlock && runner != d.idom[b] {
					if hasEdge[runner] == nil {
						hasEdge[runner] = make(map[BlockID]bool)
					}
					if !hasEdge[runner][b] {
						hasEdge[runner][b] = true
						df[runner] = append(df[runner], b)
					}
					if runner == d.idom[runner] {
						break
					}
					runner = d.idom[runner]
				}
			}
		}
		for i := range df {
			df[i] = slices.Clip(df[i])
		}
		d.frontier.Store(&frontierTable{df: df})
	})
}
