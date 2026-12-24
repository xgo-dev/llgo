package ssa

import "github.com/xgo-dev/llgo/internal/bitvec"

// Liveness holds exact block-level live-in / live-out value sets stored over a
// compact tracked-value index [0, numTracked) so sparse queries over large
// generated functions avoid O(NumBlocks * NumValues) bitvector blowup.
//
// SSA Phi semantics:
//   - LiveIn(b) contains values live upon entering block b BEFORE b's Phi nodes
//     (so b's own Phi definitions are NOT in LiveIn(b), while values defined in
//     dominating blocks and used in b or passed through b ARE in LiveIn(b)).
//   - LiveOut(b) contains values live upon leaving block b (including each
//     successor s's Phi operand corresponding to the specific edge b -> s).
type Liveness struct {
	nVals    int
	valToIdx []int32         // len == nVals; -1 for untracked ValueIDs
	idxToVal []ValueID       // compact index [0, numTracked) -> original ValueID
	liveIn   []bitvec.BitVec // indexed by BlockID; bit width == len(idxToVal)
	liveOut  []bitvec.BitVec // indexed by BlockID; bit width == len(idxToVal)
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

// buildCompactIndex maps tracked ValueIDs in [1, nVals) onto dense indices
// [0, len(idxToVal)) in ascending ValueID order.
func buildCompactIndex(nVals int, isTracked func(ValueID) bool) (valToIdx []int32, idxToVal []ValueID) {
	valToIdx = make([]int32, nVals)
	for i := range valToIdx {
		valToIdx[i] = -1
	}
	if nVals <= 1 {
		return valToIdx, nil
	}
	if isTracked == nil {
		idxToVal = make([]ValueID, nVals-1)
		for v := 1; v < nVals; v++ {
			idx := int32(v - 1)
			valToIdx[v] = idx
			idxToVal[idx] = ValueID(v)
		}
		return valToIdx, idxToVal
	}
	idxToVal = make([]ValueID, 0, min(nVals-1, 64))
	for v := 1; v < nVals; v++ {
		vid := ValueID(v)
		if isTracked(vid) {
			valToIdx[v] = int32(len(idxToVal))
			idxToVal = append(idxToVal, vid)
		}
	}
	return valToIdx, idxToVal
}

// BuildLiveness computes exact backward SSA dataflow liveness over all tracked
// values in f (filtering by isTracked when non-nil).
func BuildLiveness(f FuncView, isTracked func(ValueID) bool) *Liveness {
	nBlocks := f.NumBlocks()
	nVals := f.NumValues()
	valToIdx, idxToVal := buildCompactIndex(nVals, isTracked)
	numTracked := int32(len(idxToVal))

	lv := &Liveness{
		nVals:    nVals,
		valToIdx: valToIdx,
		idxToVal: idxToVal,
		liveIn:   make([]bitvec.BitVec, nBlocks),
		liveOut:  make([]bitvec.BitVec, nBlocks),
	}
	if nBlocks == 0 || numTracked == 0 {
		for i := range nBlocks {
			lv.liveIn[i] = bitvec.New(numTracked)
			lv.liveOut[i] = bitvec.New(numTracked)
		}
		return lv
	}

	trackedIdx := func(v ValueID) int32 {
		if v == NoValue || uint64(v) >= uint64(nVals) {
			return -1
		}
		return valToIdx[v]
	}

	// Precompute per-block upward-exposed non-Phi uses (ueVar) and all defs
	// (including Phi defs), plus Phi lists per block for exact edge propagation.
	ueVar := make([]bitvec.BitVec, nBlocks)
	defs := make([]bitvec.BitVec, nBlocks)
	blockPhis := make([][]ValueID, nBlocks)
	for bi := range nBlocks {
		lv.liveIn[bi] = bitvec.New(numTracked)
		lv.liveOut[bi] = bitvec.New(numTracked)
		ueVar[bi] = bitvec.New(numTracked)
		defs[bi] = bitvec.New(numTracked)

		bv := f.BlockView(BlockID(bi))
		for vi := range bv.NumValues() {
			vid := bv.ValueID(vi)
			if f.IsPhi(vid) {
				blockPhis[bi] = append(blockPhis[bi], vid)
				if idx := trackedIdx(vid); idx >= 0 {
					defs[bi].Set(idx)
				}
				continue
			}
			for ai := range f.NumValueArgs(vid) {
				if idx := trackedIdx(f.ValueArg(vid, ai)); idx >= 0 && !defs[bi].Get(idx) {
					ueVar[bi].Set(idx)
				}
			}
			if idx := trackedIdx(f.ValueMem(vid)); idx >= 0 && !defs[bi].Get(idx) {
				ueVar[bi].Set(idx)
			}
			if idx := trackedIdx(vid); idx >= 0 {
				defs[bi].Set(idx)
			}
		}
		for ci := range bv.NumControls() {
			if idx := trackedIdx(bv.Control(ci)); idx >= 0 && !defs[bi].Get(idx) {
				ueVar[bi].Set(idx)
			}
		}
		lv.liveIn[bi].Copy(ueVar[bi])
	}

	// Precompute constant per-predecessor Phi-incoming contributions once before
	// the backward fixed-point loop to avoid O(P^2) pred-list rescans per iteration.
	phiOut := make([][]int32, nBlocks)
	for s := range nBlocks {
		if len(blockPhis[s]) == 0 {
			continue
		}
		sb := f.BlockView(BlockID(s))
		for pi := range sb.NumPreds() {
			p := sb.Pred(pi)
			if uint64(p) >= uint64(nBlocks) {
				continue
			}
			for _, phiID := range blockPhis[s] {
				if pi < f.NumValueArgs(phiID) {
					if argIdx := trackedIdx(f.ValueArg(phiID, pi)); argIdx >= 0 {
						phiOut[p] = append(phiOut[p], argIdx)
					}
				}
			}
		}
	}

	// Compute postorder (reverse RPO) for fast backward fixed-point convergence.
	dt := domTreeFor(f)
	rpo := dt.RPO()

	tmpOut := bitvec.New(numTracked)
	tmpIn := bitvec.New(numTracked)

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
			}
			for _, argIdx := range phiOut[b] {
				tmpOut.Set(argIdx)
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

func (l *Liveness) expandBitVec(compact bitvec.BitVec) bitvec.BitVec {
	out := bitvec.New(int32(l.nVals))
	for i := compact.Next(0); i >= 0; i = compact.Next(i + 1) {
		out.Set(int32(l.idxToVal[i]))
	}
	return out
}

// NumTracked returns the count of tracked ValueIDs in the compact index.
func (l *Liveness) NumTracked() int { return len(l.idxToVal) }

// LiveIn returns a ValueID-indexed bitvector of values live on entry to block b.
// Prefer IsLiveIn or ForEachLiveIn on hot paths to avoid expanding sparse sets.
func (l *Liveness) LiveIn(b BlockID) bitvec.BitVec { return l.expandBitVec(l.liveIn[b]) }

// LiveOut returns a ValueID-indexed bitvector of values live on exit from block b.
// Prefer IsLiveOut or ForEachLiveOut on hot paths to avoid expanding sparse sets.
func (l *Liveness) LiveOut(b BlockID) bitvec.BitVec { return l.expandBitVec(l.liveOut[b]) }

func (l *Liveness) IsLiveIn(b BlockID, v ValueID) bool {
	if uint64(v) >= uint64(len(l.valToIdx)) {
		return false
	}
	idx := l.valToIdx[v]
	return idx >= 0 && l.liveIn[b].Get(idx)
}

func (l *Liveness) IsLiveOut(b BlockID, v ValueID) bool {
	if uint64(v) >= uint64(len(l.valToIdx)) {
		return false
	}
	idx := l.valToIdx[v]
	return idx >= 0 && l.liveOut[b].Get(idx)
}

// ForEachLiveIn invokes fn for each ValueID live on entry to block b in
// deterministic ascending ValueID order without expanding a sparse bitvector.
func (l *Liveness) ForEachLiveIn(b BlockID, fn func(ValueID)) {
	bv := l.liveIn[b]
	for i := bv.Next(0); i >= 0; i = bv.Next(i + 1) {
		fn(l.idxToVal[i])
	}
}

// ForEachLiveOut invokes fn for each ValueID live on exit from block b in
// deterministic ascending ValueID order without expanding a sparse bitvector.
func (l *Liveness) ForEachLiveOut(b BlockID, fn func(ValueID)) {
	bv := l.liveOut[b]
	for i := bv.Next(0); i >= 0; i = bv.Next(i + 1) {
		fn(l.idxToVal[i])
	}
}

// Interference builds the symmetric value interference graph from this liveness
// result using compact tracked-value indexing so sparse tracked subsets (such as
// spilled coroutine values in a large function) allocate O(M^2) bits instead of
// O(NumValues^2). Two tracked values interfere whenever one is live at the
// definition point of the other, or when they are defined simultaneously as Phi
// nodes in the same block.
func (l *Liveness) Interference(f FuncView, isTracked func(ValueID) bool) *InterferenceGraph {
	if l == nil || f == nil || f.NumBlocks() == 0 || f.NumValues() == 0 {
		return &InterferenceGraph{}
	}
	nVals := f.NumValues()
	valToIdx, idxToVal := buildCompactIndex(nVals, isTracked)
	numTracked := int32(len(idxToVal))

	adj := make([]bitvec.BitVec, numTracked)
	for i := range adj {
		adj[i] = bitvec.New(numTracked)
	}
	ig := &InterferenceGraph{
		nVals:    nVals,
		valToIdx: valToIdx,
		idxToVal: idxToVal,
		adj:      adj,
	}
	if numTracked == 0 {
		return ig
	}

	trackedIdx := func(v ValueID) int32 {
		if v == NoValue || uint64(v) >= uint64(nVals) {
			return -1
		}
		return valToIdx[v]
	}

	addEdge := func(a, b int32) {
		if a == b {
			return
		}
		adj[a].Set(b)
		adj[b].Set(a)
	}

	dt := domTreeFor(f)
	cur := bitvec.New(numTracked)
	var phis []int32

	for _, bid := range dt.RPO() {
		bv := f.BlockView(bid)
		cur.Clear()
		l.ForEachLiveOut(bid, func(vid ValueID) {
			if idx := trackedIdx(vid); idx >= 0 {
				cur.Set(idx)
			}
		})

		// Block controls are live at block exit.
		for ci := range bv.NumControls() {
			if idx := trackedIdx(bv.Control(ci)); idx >= 0 {
				cur.Set(idx)
			}
		}

		// Walk non-Phi instructions backward.
		phis = phis[:0]
		for vi := bv.NumValues() - 1; vi >= 0; vi-- {
			vid := bv.ValueID(vi)
			if f.IsPhi(vid) {
				if idx := trackedIdx(vid); idx >= 0 {
					phis = append(phis, idx)
				}
				continue
			}
			if idx := trackedIdx(vid); idx >= 0 {
				for u := cur.Next(0); u >= 0; u = cur.Next(u + 1) {
					addEdge(idx, u)
				}
				cur.Unset(idx)
			}
			for ai := range f.NumValueArgs(vid) {
				if idx := trackedIdx(f.ValueArg(vid, ai)); idx >= 0 {
					cur.Set(idx)
				}
			}
			if idx := trackedIdx(f.ValueMem(vid)); idx >= 0 {
				cur.Set(idx)
			}
		}

		// All tracked Phi nodes in bid are defined simultaneously at block entry:
		// every Phi interferes with every live value in cur and with every sibling Phi.
		for i, p := range phis {
			for u := cur.Next(0); u >= 0; u = cur.Next(u + 1) {
				addEdge(p, u)
			}
			for j := i + 1; j < len(phis); j++ {
				addEdge(p, phis[j])
			}
		}
	}

	return ig
}

// InterferenceGraph stores symmetric value interference edges over a compact
// tracked-value index (used by Stage 5 coro frame slot coloring and Stage 6.4
// GC shadow-stack slot reuse).
type InterferenceGraph struct {
	nVals    int
	valToIdx []int32
	idxToVal []ValueID
	adj      []bitvec.BitVec
}

// NumTracked returns the number of tracked nodes represented in the compact graph.
func (ig *InterferenceGraph) NumTracked() int {
	if ig == nil {
		return 0
	}
	return len(ig.idxToVal)
}

func (ig *InterferenceGraph) Interferes(a, b ValueID) bool {
	if ig == nil || uint64(a) >= uint64(len(ig.valToIdx)) || uint64(b) >= uint64(len(ig.valToIdx)) {
		return false
	}
	ia, ib := ig.valToIdx[a], ig.valToIdx[b]
	if ia < 0 || ib < 0 {
		return false
	}
	return ig.adj[ia].Get(ib)
}

// Neighbors returns a ValueID-indexed bitvector of all tracked values that
// interfere with v.
func (ig *InterferenceGraph) Neighbors(v ValueID) bitvec.BitVec {
	if ig == nil {
		return bitvec.BitVec{}
	}
	out := bitvec.New(int32(ig.nVals))
	if uint64(v) >= uint64(len(ig.valToIdx)) {
		return out
	}
	iv := ig.valToIdx[v]
	if iv < 0 {
		return out
	}
	row := ig.adj[iv]
	for u := row.Next(0); u >= 0; u = row.Next(u + 1) {
		out.Set(int32(ig.idxToVal[u]))
	}
	return out
}
