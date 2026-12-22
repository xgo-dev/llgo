// Package ssa provides a shared, read-only CFG, dominator-tree, loop-nesting,
// liveness, interference-graph, and core SSA verification library parameterized
// by lightweight structural views implemented by both goir.Func and lir.Func.
package ssa

import "fmt"

// ValueID uniquely identifies an SSA value within its parent function arena.
type ValueID uint32

// BlockID uniquely identifies a basic block within its parent function arena.
type BlockID uint32

const (
	NoValue ValueID = 0
	NoBlock BlockID = ^BlockID(0)
)

// BitSet is a compact dense bitset used for liveness and interference analyses.
type BitSet struct {
	words []uint64
}

func (b *BitSet) Has(idx uint32) bool {
	w := int(idx >> 6)
	if w >= len(b.words) {
		return false
	}
	return b.words[w]&(1<<(idx&63)) != 0
}

func (b *BitSet) Set(idx uint32) {
	w := int(idx >> 6)
	if w >= len(b.words) {
		grown := make([]uint64, w+1)
		copy(grown, b.words)
		b.words = grown
	}
	b.words[w] |= 1 << (idx & 63)
}

// FuncView exposes the minimal read-only CFG/SSA graph needed by shared analyses.
// All operand and CFG queries use indexed read-only accessors (never exposing raw
// mutable backing slices) so frozen canonical IR cannot be mutated through a view.
type FuncView interface {
	NumBlocks() int
	NumValues() int
	EntryBlock() BlockID
	BlockView(id BlockID) BlockView
	ValueBlock(v ValueID) BlockID
	NumValueArgs(v ValueID) int
	ValueArg(v ValueID, i int) ValueID
	ValueMem(v ValueID) ValueID // Incoming memory token (NoValue for pure ops or LIR)
	IsPhi(v ValueID) bool
}

// BlockView exposes read-only indexed access to predecessors, successors, values, and terminator args.
type BlockView interface {
	BlockID() BlockID
	NumPreds() int
	Pred(i int) BlockID
	NumSuccs() int
	Succ(i int) BlockID
	NumValues() int
	ValueID(i int) ValueID
	NumTermArgs() int
	TermArg(i int) ValueID
}

// DomTree holds Cooper-Harvey-Kennedy immediate dominators and dominance frontiers.
type DomTree struct {
	rpo      []BlockID
	rpoIndex []int32
	idom     []BlockID
	children [][]BlockID
	frontier [][]BlockID // Computed lazily on first Frontier() call
}

// BuildDomTree computes Cooper-Harvey-Kennedy immediate dominators over fn's
// reachable CFG rooted at fn.EntryBlock().
func BuildDomTree(fn FuncView) *DomTree {
	n := fn.NumBlocks()
	dt := &DomTree{
		rpoIndex: make([]int32, n),
		idom:     make([]BlockID, n),
		children: make([][]BlockID, n),
	}
	for i := range n {
		dt.rpoIndex[i] = -1
		dt.idom[i] = NoBlock
	}
	if n == 0 {
		return dt
	}
	entry := fn.EntryBlock()
	if uint64(entry) >= uint64(n) {
		panic("ssa: EntryBlock out of range")
	}

	// Iterative DFS to compute postorder without risking stack overflow on deep CFGs.
	type frame struct {
		blk     BlockID
		succIdx int
	}
	visited := make([]bool, n)
	postorder := make([]BlockID, 0, n)
	stack := []frame{{blk: entry, succIdx: 0}}
	visited[entry] = true
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		bv := fn.BlockView(top.blk)
		if top.succIdx < bv.NumSuccs() {
			succ := bv.Succ(top.succIdx)
			top.succIdx++
			if uint64(succ) < uint64(n) && !visited[succ] {
				visited[succ] = true
				stack = append(stack, frame{blk: succ, succIdx: 0})
			}
			continue
		}
		postorder = append(postorder, top.blk)
		stack = stack[:len(stack)-1]
	}

	// Reverse postorder.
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
			bv := fn.BlockView(b)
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

	// Populate dominator-tree children in RPO order.
	for _, b := range dt.rpo[1:] {
		parent := dt.idom[b]
		if parent != NoBlock && parent != b {
			dt.children[parent] = append(dt.children[parent], b)
		}
	}
	return dt
}

func (d *DomTree) RPO() []BlockID               { return d.rpo }
func (d *DomTree) IDom(b BlockID) BlockID       { return d.idom[b] }
func (d *DomTree) Children(b BlockID) []BlockID { return d.children[b] }

// Dominates reports whether reachable block a dominates reachable block b.
func (d *DomTree) Dominates(a, b BlockID) bool {
	if d == nil || uint64(a) >= uint64(len(d.rpoIndex)) || uint64(b) >= uint64(len(d.rpoIndex)) {
		return false
	}
	ra := d.rpoIndex[a]
	rb := d.rpoIndex[b]
	if ra < 0 || rb < 0 {
		return false
	}
	if a == b {
		return true
	}
	if ra > rb {
		return false
	}
	cur := b
	for cur != a {
		next := d.idom[cur]
		if next == NoBlock || next == cur {
			return false
		}
		if d.rpoIndex[next] < ra {
			return false
		}
		cur = next
	}
	return true
}

// Frontier returns the dominance frontier of block b (computed lazily).
func (d *DomTree) Frontier(b BlockID) []BlockID {
	if d == nil || uint64(b) >= uint64(len(d.frontier)) {
		return nil
	}
	return d.frontier[b]
}

// ComputeFrontiers populates dominance frontiers for all reachable blocks in fn.
func (d *DomTree) ComputeFrontiers(fn FuncView) {
	n := fn.NumBlocks()
	df := make([][]BlockID, n)
	hasEdge := make([]map[BlockID]bool, n)
	for _, b := range d.rpo {
		bv := fn.BlockView(b)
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
	d.frontier = df
}

// Loops computes the natural loop nesting forest using this dominator tree.
func (d *DomTree) Loops(fn FuncView) []*Loop {
	panic("not implemented")
}

// VerifySSA checks CFG edge symmetry (Succs vs Preds multisets), value placement,
// Phi placement/arity/per-predecessor availability, data-operand dominance,
// memory-token dominance (ValueMem), and terminator operand dominance.
func (d *DomTree) VerifySSA(fn FuncView) error {
	nBlocks := fn.NumBlocks()
	if nBlocks == 0 {
		return nil
	}
	entry := fn.EntryBlock()
	if uint64(entry) >= uint64(nBlocks) {
		return fmt.Errorf("ssa: entry block %d out of range [0, %d)", entry, nBlocks)
	}
	if d == nil || len(d.rpoIndex) != nBlocks {
		return fmt.Errorf("ssa: DomTree block count mismatch (%d vs %d)", len(d.rpoIndex), nBlocks)
	}
	if np := fn.BlockView(entry).NumPreds(); np != 0 {
		return fmt.Errorf("ssa: entry block b%d must have 0 predecessors, got %d", entry, np)
	}

	// 1. Verify BlockID consistency and exact edge multiset symmetry between Succ and Pred.
	type edgePair struct{ from, to BlockID }
	succCount := make(map[edgePair]int)
	predCount := make(map[edgePair]int)
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := fn.BlockView(b)
		if bv.BlockID() != b {
			return fmt.Errorf("ssa: block %d reports BlockID %d", b, bv.BlockID())
		}
		for i := range bv.NumSuccs() {
			s := bv.Succ(i)
			if uint64(s) >= uint64(nBlocks) {
				return fmt.Errorf("ssa: block %d successor %d out of range [0, %d)", b, s, nBlocks)
			}
			succCount[edgePair{b, s}]++
		}
		for i := range bv.NumPreds() {
			p := bv.Pred(i)
			if uint64(p) >= uint64(nBlocks) {
				return fmt.Errorf("ssa: block %d predecessor %d out of range [0, %d)", b, p, nBlocks)
			}
			predCount[edgePair{p, b}]++
		}
	}
	for e, cnt := range succCount {
		if predCount[e] != cnt {
			return fmt.Errorf("ssa: CFG edge mismatch %d -> %d (succ count=%d, pred count=%d)", e.from, e.to, cnt, predCount[e])
		}
	}
	for e, cnt := range predCount {
		if succCount[e] != cnt {
			return fmt.Errorf("ssa: CFG edge mismatch %d -> %d (succ count=%d, pred count=%d)", e.from, e.to, succCount[e], cnt)
		}
	}

	// 2. Verify value placement, uniqueness, and Phi prefix ordering across all blocks.
	nValues := fn.NumValues()
	defBlk := make([]BlockID, nValues)
	defPos := make([]int, nValues)
	for i := range nValues {
		defBlk[i] = NoBlock
		defPos[i] = -1
	}
	for bi := range nBlocks {
		b := BlockID(bi)
		bv := fn.BlockView(b)
		seenNonPhi := false
		for pos := range bv.NumValues() {
			v := bv.ValueID(pos)
			if v == NoValue || uint64(v) >= uint64(nValues) {
				return fmt.Errorf("ssa: block %d instruction %d has invalid ValueID %d", b, pos, v)
			}
			if defBlk[v] != NoBlock {
				return fmt.Errorf("ssa: ValueID %d defined in multiple locations (b%d and b%d)", v, defBlk[v], b)
			}
			if gotB := fn.ValueBlock(v); gotB != b {
				return fmt.Errorf("ssa: ValueID %d in block %d reports ValueBlock %d", v, b, gotB)
			}
			if fn.IsPhi(v) {
				if seenNonPhi {
					return fmt.Errorf("ssa: Phi ValueID %d in block %d appears after non-Phi instruction", v, b)
				}
			} else {
				seenNonPhi = true
			}
			defBlk[v] = b
			defPos[v] = pos
		}
	}

	checkDefAvailable := func(defVal ValueID, useBlk BlockID, usePos int, context string) error {
		if defVal == NoValue || uint64(defVal) >= uint64(nValues) {
			return fmt.Errorf("ssa: %s references invalid ValueID %d", context, defVal)
		}
		db := defBlk[defVal]
		if db == NoBlock {
			return fmt.Errorf("ssa: %s references unplaced ValueID %d", context, defVal)
		}
		if db == useBlk {
			if defPos[defVal] >= usePos {
				return fmt.Errorf("ssa: %s uses v%d before its definition in b%d", context, defVal, useBlk)
			}
			return nil
		}
		if !d.Dominates(db, useBlk) {
			return fmt.Errorf("ssa: %s uses v%d defined in b%d which does not dominate b%d", context, defVal, db, useBlk)
		}
		return nil
	}

	// 3. Verify SSA dominance (data operands, memory tokens, Phi predecessor edges, and terminators)
	//    across every reachable block.
	for _, b := range d.rpo {
		bv := fn.BlockView(b)
		for pos := range bv.NumValues() {
			v := bv.ValueID(pos)
			if fn.IsPhi(v) {
				if bv.NumPreds() == 0 {
					return fmt.Errorf("ssa: Phi v%d in block b%d with 0 predecessors", v, b)
				}
				if fn.NumValueArgs(v) != bv.NumPreds() {
					return fmt.Errorf("ssa: Phi v%d in b%d has %d args, want %d (NumPreds)", v, b, fn.NumValueArgs(v), bv.NumPreds())
				}
				if mem := fn.ValueMem(v); mem != NoValue {
					return fmt.Errorf("ssa: Phi v%d in b%d must not carry separate ValueMem v%d", v, b, mem)
				}
				for k := range bv.NumPreds() {
					pred := bv.Pred(k)
					arg := fn.ValueArg(v, k)
					if arg == NoValue || uint64(arg) >= uint64(nValues) {
						return fmt.Errorf("ssa: Phi v%d in b%d pred[%d]=b%d has invalid arg ValueID %d", v, b, k, pred, arg)
					}
					db := defBlk[arg]
					if db == NoBlock {
						return fmt.Errorf("ssa: Phi v%d in b%d pred[%d]=b%d references unplaced v%d", v, b, k, pred, arg)
					}
					// If predecessor is reachable, incoming value must dominate that predecessor.
					if d.rpoIndex[pred] >= 0 && !d.Dominates(db, pred) {
						return fmt.Errorf("ssa: Phi v%d in b%d pred[%d]=b%d uses v%d from b%d which does not dominate b%d",
							v, b, k, pred, arg, db, pred)
					}
				}
				continue
			}

			for k := range fn.NumValueArgs(v) {
				if err := checkDefAvailable(fn.ValueArg(v, k), b, pos, fmt.Sprintf("v%d arg[%d] in b%d", v, k, b)); err != nil {
					return err
				}
			}
			if mem := fn.ValueMem(v); mem != NoValue {
				if err := checkDefAvailable(mem, b, pos, fmt.Sprintf("v%d mem in b%d", v, b)); err != nil {
					return err
				}
			}
		}

		termPos := bv.NumValues()
		for k := range bv.NumTermArgs() {
			if err := checkDefAvailable(bv.TermArg(k), b, termPos, fmt.Sprintf("b%d termArg[%d]", b, k)); err != nil {
				return err
			}
		}
	}

	return nil
}

// Loop describes one natural loop in the loop nesting forest.
type Loop struct {
	Header    BlockID
	Preheader BlockID // NoBlock if multiple outside entries
	Latches   []BlockID
	Exits     []BlockID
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

// Liveness holds exact block-level live-in / live-out value bitsets.
type Liveness struct {
	liveIn  []BitSet
	liveOut []BitSet
}

func BuildLiveness(fn FuncView, isTracked func(ValueID) bool) *Liveness {
	panic("not implemented")
}

func (l *Liveness) LiveIn(b BlockID) BitSet  { return l.liveIn[b] }
func (l *Liveness) LiveOut(b BlockID) BitSet { return l.liveOut[b] }

func (l *Liveness) IsLiveIn(b BlockID, v ValueID) bool  { return l.liveIn[b].Has(uint32(v)) }
func (l *Liveness) IsLiveOut(b BlockID, v ValueID) bool { return l.liveOut[b].Has(uint32(v)) }

// Interference builds the symmetric value interference graph from this liveness result.
func (l *Liveness) Interference(fn FuncView, isTracked func(ValueID) bool) *InterferenceGraph {
	panic("not implemented")
}

// InterferenceGraph stores symmetric value interference edges (used by Stage 5
// coro frame slot coloring and Stage 6.4 GC shadow-stack slot reuse).
type InterferenceGraph struct {
	adj []BitSet
}

func (ig *InterferenceGraph) Interferes(a, b ValueID) bool { return ig.adj[a].Has(uint32(b)) }
func (ig *InterferenceGraph) Neighbors(v ValueID) BitSet   { return ig.adj[v] }
