// Package ssa provides shared, read-only CFG, dominator-tree, loop-nesting,
// liveness, interference-graph, scratch-cache, and SSA verification utilities
// parameterized by structural views implemented by both goir.Func and lir.Func
// (mirroring cmd/compile/internal/ssa).
package ssa

import "fmt"

// ValueID uniquely identifies an SSA value within its parent function arena.
type ValueID uint32

func (v ValueID) String() string { return fmt.Sprintf("v%d", v) }

// BlockID uniquely identifies a basic block within its parent function arena.
type BlockID uint32

func (b BlockID) String() string { return fmt.Sprintf("b%d", b) }

const (
	NoValue ValueID = 0
	NoBlock BlockID = ^BlockID(0)
)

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

// BlockView exposes read-only indexed access to predecessors, successors,
// values, and block control operands (matching cmd/compile/internal/ssa.Block).
type BlockView interface {
	BlockID() BlockID
	NumPreds() int
	Pred(i int) BlockID
	NumSuccs() int
	Succ(i int) BlockID
	NumValues() int
	ValueID(i int) ValueID
	NumControls() int
	Control(i int) ValueID
}

// SparseSet implements an O(1)-clear, O(1)-lookup dense/sparse integer set
// over IDs in [0, cap) (mirroring cmd/compile/internal/ssa.sparseSet).
type SparseSet struct {
	dense  []uint32
	sparse []int32
}

// NewSparseSet allocates a SparseSet supporting IDs in [0, n).
func NewSparseSet(n int) *SparseSet {
	return &SparseSet{
		dense:  make([]uint32, 0, min(n, 32)),
		sparse: make([]int32, n),
	}
}

func (s *SparseSet) Cap() int  { return len(s.sparse) }
func (s *SparseSet) Size() int { return len(s.dense) }
func (s *SparseSet) Clear()    { s.dense = s.dense[:0] }

func (s *SparseSet) Contains(x uint32) bool {
	if uint64(x) >= uint64(len(s.sparse)) {
		return false
	}
	idx := s.sparse[x]
	return idx < int32(len(s.dense)) && s.dense[idx] == x
}

func (s *SparseSet) Add(x uint32) {
	if uint64(x) >= uint64(len(s.sparse)) {
		panic("ssa: SparseSet.Add value out of range")
	}
	if s.Contains(x) {
		return
	}
	s.sparse[x] = int32(len(s.dense))
	s.dense = append(s.dense, x)
}

func (s *SparseSet) Remove(x uint32) {
	if !s.Contains(x) {
		return
	}
	idx := s.sparse[x]
	last := s.dense[len(s.dense)-1]
	s.dense[idx] = last
	s.sparse[last] = idx
	s.dense = s.dense[:len(s.dense)-1]
}

// Cache holds per-worker reusable scratch slices across functions to avoid
// repeated heap allocations during dominator, verification, and liveness passes
// (mirroring cmd/compile/internal/ssa.Cache). A Cache is owned by one worker
// goroutine at a time.
type Cache struct {
	boolScratch []bool
	blkScratch  []BlockID
}

// Reset prepares c for reuse on another function without releasing backing arrays.
func (c *Cache) Reset() {
	c.boolScratch = c.boolScratch[:0]
	c.blkScratch = c.blkScratch[:0]
}

// Oversized reports whether c retains scratch buffers exceeding limit elements.
func (c *Cache) Oversized(limit int) bool {
	return c == nil || cap(c.boolScratch) > limit || cap(c.blkScratch) > limit
}

func (c *Cache) allocBoolSlice(n int) []bool {
	if c == nil {
		return make([]bool, n)
	}
	if cap(c.boolScratch) < n {
		c.boolScratch = make([]bool, n)
	} else {
		c.boolScratch = c.boolScratch[:n]
		clear(c.boolScratch)
	}
	return c.boolScratch
}

func (c *Cache) allocBlockSlice(n int) []BlockID {
	if c == nil {
		return make([]BlockID, 0, n)
	}
	if cap(c.blkScratch) < n {
		c.blkScratch = make([]BlockID, 0, n)
	} else {
		c.blkScratch = c.blkScratch[:0]
	}
	return c.blkScratch
}
