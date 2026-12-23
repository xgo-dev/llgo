package ssa

import "github.com/xgo-dev/llgo/internal/bitvec"

// Liveness holds exact block-level live-in / live-out value bitvectors.
type Liveness struct {
	liveIn  []bitvec.BitVec
	liveOut []bitvec.BitVec
}

func BuildLiveness(f FuncView, isTracked func(ValueID) bool) *Liveness {
	panic("not implemented")
}

func (l *Liveness) LiveIn(b BlockID) bitvec.BitVec  { return l.liveIn[b] }
func (l *Liveness) LiveOut(b BlockID) bitvec.BitVec { return l.liveOut[b] }

func (l *Liveness) IsLiveIn(b BlockID, v ValueID) bool  { return l.liveIn[b].Get(int32(v)) }
func (l *Liveness) IsLiveOut(b BlockID, v ValueID) bool { return l.liveOut[b].Get(int32(v)) }

// Interference builds the symmetric value interference graph from this liveness result.
func (l *Liveness) Interference(f FuncView, isTracked func(ValueID) bool) *InterferenceGraph {
	panic("not implemented")
}

// InterferenceGraph stores symmetric value interference edges (used by Stage 5
// coro frame slot coloring and Stage 6.4 GC shadow-stack slot reuse).
type InterferenceGraph struct {
	adj []bitvec.BitVec
}

func (ig *InterferenceGraph) Interferes(a, b ValueID) bool { return ig.adj[a].Get(int32(b)) }
func (ig *InterferenceGraph) Neighbors(v ValueID) bitvec.BitVec {
	return ig.adj[v]
}
