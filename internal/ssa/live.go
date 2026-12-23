package ssa

import "github.com/xgo-dev/llgo/internal/bitvec"

// Liveness holds exact block-level live-in / live-out value bitvectors.
//
// SSA Phi semantics:
//   - LiveIn(b) contains values live upon entering block b BEFORE b's Phi nodes
//     (so b's own Phi definitions are NOT in LiveIn(b), while values defined in
//     dominating blocks and used in b or passed through b ARE in LiveIn(b)).
//   - LiveOut(b) contains values live upon leaving block b (including each
//     successor s's Phi operand corresponding to the specific edge b -> s).
type Liveness struct {
	liveIn  []bitvec.BitVec
	liveOut []bitvec.BitVec
}

type domTreeProvider interface {
	DomTree() *DomTree
}

func domTreeFor(f FuncView) *DomTree {
	if p, ok := f.(domTreeProvider); ok {
		if dt := p.DomTree(); dt != nil {
			return dt
		}
	}
	return BuildDomTree(f)
}

// BuildLiveness computes exact backward SSA dataflow liveness over all tracked
// values in f (filtering by isTracked when non-nil).
func BuildLiveness(f FuncView, isTracked func(ValueID) bool) *Liveness {
	nBlocks := f.NumBlocks()
	nVals := f.NumValues()
	lv := &Liveness{
		liveIn:  make([]bitvec.BitVec, nBlocks),
		liveOut: make([]bitvec.BitVec, nBlocks),
	}
	if nBlocks == 0 || nVals == 0 {
		for i := range nBlocks {
			lv.liveIn[i] = bitvec.New(int32(nVals))
			lv.liveOut[i] = bitvec.New(int32(nVals))
		}
		return lv
	}

	tracked := func(v ValueID) bool {
		if v == NoValue || uint64(v) >= uint64(nVals) {
			return false
		}
		if isTracked != nil && !isTracked(v) {
			return false
		}
		return true
	}

	// Precompute per-block upward-exposed non-Phi uses (ueVar) and all defs
	// (including Phi defs), plus Phi lists per block for exact edge propagation.
	ueVar := make([]bitvec.BitVec, nBlocks)
	defs := make([]bitvec.BitVec, nBlocks)
	blockPhis := make([][]ValueID, nBlocks)
	for bi := range nBlocks {
		lv.liveIn[bi] = bitvec.New(int32(nVals))
		lv.liveOut[bi] = bitvec.New(int32(nVals))
		ueVar[bi] = bitvec.New(int32(nVals))
		defs[bi] = bitvec.New(int32(nVals))

		bv := f.BlockView(BlockID(bi))
		for vi := range bv.NumValues() {
			vid := bv.ValueID(vi)
			if f.IsPhi(vid) {
				blockPhis[bi] = append(blockPhis[bi], vid)
				if tracked(vid) {
					defs[bi].Set(int32(vid))
				}
				continue
			}
			for ai := range f.NumValueArgs(vid) {
				arg := f.ValueArg(vid, ai)
				if tracked(arg) && !defs[bi].Get(int32(arg)) {
					ueVar[bi].Set(int32(arg))
				}
			}
			if mem := f.ValueMem(vid); tracked(mem) && !defs[bi].Get(int32(mem)) {
				ueVar[bi].Set(int32(mem))
			}
			if tracked(vid) {
				defs[bi].Set(int32(vid))
			}
		}
		for ci := range bv.NumControls() {
			ctrl := bv.Control(ci)
			if tracked(ctrl) && !defs[bi].Get(int32(ctrl)) {
				ueVar[bi].Set(int32(ctrl))
			}
		}
		lv.liveIn[bi].Copy(ueVar[bi])
	}

	// Compute postorder (reverse RPO) for fast backward fixed-point convergence.
	dt := domTreeFor(f)
	rpo := dt.RPO()

	tmpOut := bitvec.New(int32(nVals))
	tmpIn := bitvec.New(int32(nVals))

	changed := true
	for changed {
		changed = false
		for idx := len(rpo) - 1; idx >= 0; idx-- {
			b := rpo[idx]
			bv := f.BlockView(b)

			tmpOut.Clear()
			for si := range bv.NumSuccs() {
				s := bv.Succ(si)
				if uint64(s) >= uint64(nBlocks) {
					continue
				}
				tmpOut.Or(tmpOut, lv.liveIn[s])
				// Add Phi operands specifically matching edges b -> s (handling
				// degenerate multi-edges where b appears multiple times in s.Preds).
				if len(blockPhis[s]) > 0 {
					sb := f.BlockView(s)
					for pi := range sb.NumPreds() {
						if sb.Pred(pi) != b {
							continue
						}
						for _, phiID := range blockPhis[s] {
							if pi < f.NumValueArgs(phiID) {
								arg := f.ValueArg(phiID, pi)
								if tracked(arg) {
									tmpOut.Set(int32(arg))
								}
							}
						}
					}
				}
			}

			// liveIn[b] = ueVar[b] | (liveOut[b] \ defs[b])
			tmpIn.AndNot(tmpOut, defs[b])
			tmpIn.Or(tmpIn, ueVar[b])

			if !bitVecEqual(lv.liveOut[b], tmpOut) {
				lv.liveOut[b].Copy(tmpOut)
				changed = true
			}
			if !bitVecEqual(lv.liveIn[b], tmpIn) {
				lv.liveIn[b].Copy(tmpIn)
				changed = true
			}
		}
	}

	return lv
}

func bitVecEqual(a, b bitvec.BitVec) bool {
	if a.N != b.N || len(a.B) != len(b.B) {
		return false
	}
	for i := range a.B {
		if a.B[i] != b.B[i] {
			return false
		}
	}
	return true
}

func (l *Liveness) LiveIn(b BlockID) bitvec.BitVec  { return l.liveIn[b] }
func (l *Liveness) LiveOut(b BlockID) bitvec.BitVec { return l.liveOut[b] }

func (l *Liveness) IsLiveIn(b BlockID, v ValueID) bool  { return l.liveIn[b].Get(int32(v)) }
func (l *Liveness) IsLiveOut(b BlockID, v ValueID) bool { return l.liveOut[b].Get(int32(v)) }

// Interference builds the symmetric value interference graph from this liveness result.
// Two tracked values interfere whenever one is live at the definition point of
// the other, or when they are defined simultaneously as Phi nodes in the same block.
func (l *Liveness) Interference(f FuncView, isTracked func(ValueID) bool) *InterferenceGraph {
	nVals := f.NumValues()
	adj := make([]bitvec.BitVec, nVals)
	for i := range nVals {
		adj[i] = bitvec.New(int32(nVals))
	}
	ig := &InterferenceGraph{adj: adj}
	if l == nil || f == nil || f.NumBlocks() == 0 || nVals == 0 {
		return ig
	}

	tracked := func(v ValueID) bool {
		if v == NoValue || uint64(v) >= uint64(nVals) {
			return false
		}
		if isTracked != nil && !isTracked(v) {
			return false
		}
		return true
	}

	addEdge := func(a, b ValueID) {
		if a == b {
			return
		}
		adj[a].Set(int32(b))
		adj[b].Set(int32(a))
	}

	dt := domTreeFor(f)
	cur := bitvec.New(int32(nVals))

	for _, bid := range dt.RPO() {
		bv := f.BlockView(bid)
		cur.Copy(l.liveOut[bid])

		// Block controls are live at block exit.
		for ci := range bv.NumControls() {
			ctrl := bv.Control(ci)
			if tracked(ctrl) {
				cur.Set(int32(ctrl))
			}
		}

		// Walk non-Phi instructions backward.
		var phis []ValueID
		for vi := bv.NumValues() - 1; vi >= 0; vi-- {
			vid := bv.ValueID(vi)
			if f.IsPhi(vid) {
				if tracked(vid) {
					phis = append(phis, vid)
				}
				continue
			}
			if tracked(vid) {
				for u := cur.Next(0); u >= 0; u = cur.Next(u + 1) {
					addEdge(vid, ValueID(u))
				}
				cur.Unset(int32(vid))
			}
			for ai := range f.NumValueArgs(vid) {
				arg := f.ValueArg(vid, ai)
				if tracked(arg) {
					cur.Set(int32(arg))
				}
			}
			if mem := f.ValueMem(vid); tracked(mem) {
				cur.Set(int32(mem))
			}
		}

		// All tracked Phi nodes in bid are defined simultaneously at block entry:
		// every Phi interferes with every live value in cur and with every sibling Phi.
		for i, p := range phis {
			for u := cur.Next(0); u >= 0; u = cur.Next(u + 1) {
				addEdge(p, ValueID(u))
			}
			for j := i + 1; j < len(phis); j++ {
				addEdge(p, phis[j])
			}
		}
	}

	return ig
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
