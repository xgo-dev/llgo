// Package ssa provides a shared, read-only CFG, dominator-tree, loop-nesting,
// liveness, interference-graph, and core SSA verification library parameterized
// by lightweight structural views implemented by both goir.Func and lir.Func.
package ssa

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

func BuildDomTree(fn FuncView) *DomTree {
	panic("not implemented")
}

func (d *DomTree) RPO() []BlockID               { return d.rpo }
func (d *DomTree) IDom(b BlockID) BlockID       { return d.idom[b] }
func (d *DomTree) Children(b BlockID) []BlockID { return d.children[b] }

func (d *DomTree) Dominates(a, b BlockID) bool {
	panic("not implemented")
}

func (d *DomTree) Frontier(b BlockID) []BlockID {
	panic("not implemented")
}

// Loops computes the natural loop nesting forest using this dominator tree.
func (d *DomTree) Loops(fn FuncView) []*Loop {
	panic("not implemented")
}

// VerifySSA checks SSA dominance (covering both data operands via ValueArgs and
// memory-token edges via ValueMem), Phi predecessor arity/ordering, and CFG sanity.
func (d *DomTree) VerifySSA(fn FuncView) error {
	panic("not implemented")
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
