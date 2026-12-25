package coro

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// postSuspendLiveness computes exact live-out sets at every suspend-site block
// by restricting backward SSA dataflow liveness strictly to the post-suspend
// region of interest (ROI):
//   - Only blocks in postSuspendBlocks participate in the fixed-point iteration
//     (because postSuspendBlocks is forward-closed under reachable CFG edges,
//     no pre-suspend block can ever influence liveIn/liveOut inside it).
//   - Only tracked values actually referenced in postSuspendBlocks (or after a
//     site in a site-containing block) enter the compact bitvector index.
//
// For every suspend site s, ForEachLiveOut(s.block) and IsLiveOut(s.block, v)
// are bit-identical to full-CFG ssa.BuildLiveness(fn, isTracked).
type postSuspendLiveness struct {
	valToIdx []int32
	idxToVal []ssa.ValueID
	liveOut  []bitvec.BitVec
}

func buildPostSuspendLiveness(
	fn goir.Func,
	rpo []ssa.BlockID,
	sites []siteInfo,
	sitesByBlock map[ssa.BlockID][]int,
	postSuspendBlocks map[ssa.BlockID]bool,
	isTracked func(ssa.ValueID) bool,
) *postSuspendLiveness {
	nBlocks := fn.NumBlocks()
	nVals := fn.NumValues()
	lv := &postSuspendLiveness{
		liveOut: make([]bitvec.BitVec, nBlocks),
	}
	if nBlocks == 0 || nVals <= 1 || len(postSuspendBlocks) == 0 {
		return lv
	}

	// 1. Collect post-suspend blocks in RPO order and site-only blocks outside postSuspendBlocks.
	postRPO := make([]ssa.BlockID, 0, len(postSuspendBlocks))
	var siteOnlyBlocks []ssa.BlockID
	for _, bid := range rpo {
		if postSuspendBlocks[bid] {
			postRPO = append(postRPO, bid)
		} else if len(sitesByBlock[bid]) > 0 {
			siteOnlyBlocks = append(siteOnlyBlocks, bid)
		}
	}
	if len(postRPO) == 0 {
		return lv
	}

	// 2. Discover compact ROI value set: only tracked values referenced in postRPO
	//    can ever appear in liveIn[b] (b in postRPO) or liveOut[s.block].
	valToIdx := make([]int32, nVals)
	for i := range valToIdx {
		valToIdx[i] = -1
	}
	idxToVal := make([]ssa.ValueID, 0, min(len(postRPO)*4, 64))
	internVal := func(vid ssa.ValueID) int32 {
		if vid == ssa.NoValue || uint64(vid) >= uint64(nVals) {
			return -1
		}
		if idx := valToIdx[vid]; idx >= 0 {
			return idx
		}
		if !isTracked(vid) {
			return -1
		}
		idx := int32(len(idxToVal))
		valToIdx[vid] = idx
		idxToVal = append(idxToVal, vid)
		return idx
	}

	for _, bid := range postRPO {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				for pi := range b.NumPreds() {
					p := b.Pred(pi)
					if (postSuspendBlocks[p] || len(sitesByBlock[p]) > 0) && pi < v.NumArgs() {
						internVal(v.ArgID(pi))
					}
				}
				continue
			}
			for ai := range v.NumArgs() {
				internVal(v.ArgID(ai))
			}
		}
		for ci := range b.NumControls() {
			internVal(b.Control(ci))
		}
	}

	numTracked := int32(len(idxToVal))
	if numTracked > 1 {
		slices.Sort(idxToVal)
		for i, vid := range idxToVal {
			valToIdx[vid] = int32(i)
		}
	}
	lv.valToIdx = valToIdx
	lv.idxToVal = idxToVal
	if numTracked == 0 {
		return lv
	}

	trackedIdx := func(vid ssa.ValueID) int32 {
		if vid == ssa.NoValue || uint64(vid) >= uint64(nVals) {
			return -1
		}
		return valToIdx[vid]
	}

	// 3. Precompute ueVar, defs, and liveIn/liveOut ONLY for blocks in postRPO,
	//    plus phiOut edges entering postRPO from postRPO or siteOnlyBlocks.
	liveIn := make([]bitvec.BitVec, nBlocks)
	ueVar := make([]bitvec.BitVec, nBlocks)
	defs := make([]bitvec.BitVec, nBlocks)
	phiOut := make([][]int32, nBlocks)

	for _, bid := range postRPO {
		liveIn[bid] = bitvec.New(numTracked)
		lv.liveOut[bid] = bitvec.New(numTracked)
		ueVar[bid] = bitvec.New(numTracked)
		defs[bid] = bitvec.New(numTracked)

		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpPhi {
				if idx := trackedIdx(vid); idx >= 0 {
					defs[bid].Set(idx)
				}
				for pi := range b.NumPreds() {
					p := b.Pred(pi)
					if (postSuspendBlocks[p] || len(sitesByBlock[p]) > 0) && pi < v.NumArgs() {
						if argIdx := trackedIdx(v.ArgID(pi)); argIdx >= 0 {
							phiOut[p] = append(phiOut[p], argIdx)
						}
					}
				}
				continue
			}
			for ai := range v.NumArgs() {
				if idx := trackedIdx(v.ArgID(ai)); idx >= 0 && !defs[bid].Get(idx) {
					ueVar[bid].Set(idx)
				}
			}
			if idx := trackedIdx(vid); idx >= 0 {
				defs[bid].Set(idx)
			}
		}
		for ci := range b.NumControls() {
			if idx := trackedIdx(b.Control(ci)); idx >= 0 && !defs[bid].Get(idx) {
				ueVar[bid].Set(idx)
			}
		}
		liveIn[bid].Copy(ueVar[bid])
	}

	// 4. Backward fixed-point strictly over postRPO (reverse RPO order).
	tmpOut := bitvec.New(numTracked)
	tmpIn := bitvec.New(numTracked)
	for changed := true; changed; {
		changed = false
		for i := len(postRPO) - 1; i >= 0; i-- {
			bid := postRPO[i]
			b := fn.Block(bid)
			tmpOut.Clear()
			for si := range b.NumSuccs() {
				s := b.Succ(si)
				if postSuspendBlocks[s] {
					tmpOut.Or(tmpOut, liveIn[s])
				}
			}
			for _, argIdx := range phiOut[bid] {
				tmpOut.Set(argIdx)
			}
			tmpIn.AndNot(tmpOut, defs[bid])
			tmpIn.Or(tmpIn, ueVar[bid])

			if !roiBitVecEqual(lv.liveOut[bid], tmpOut) {
				lv.liveOut[bid].Copy(tmpOut)
				changed = true
			}
			if !roiBitVecEqual(liveIn[bid], tmpIn) {
				liveIn[bid].Copy(tmpIn)
				changed = true
			}
		}
	}

	// 5. Compute exact liveOut for site-only blocks (all successors are in postRPO).
	for _, bid := range siteOnlyBlocks {
		out := bitvec.New(numTracked)
		b := fn.Block(bid)
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if postSuspendBlocks[s] {
				out.Or(out, liveIn[s])
			}
		}
		for _, argIdx := range phiOut[bid] {
			out.Set(argIdx)
		}
		lv.liveOut[bid] = out
	}
	return lv
}

func roiBitVecEqual(a, b bitvec.BitVec) bool {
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

func (l *postSuspendLiveness) IsLiveOut(b ssa.BlockID, v ssa.ValueID) bool {
	if l == nil || int(b) >= len(l.liveOut) || l.liveOut[b].N == 0 || uint64(v) >= uint64(len(l.valToIdx)) {
		return false
	}
	idx := l.valToIdx[v]
	return idx >= 0 && l.liveOut[b].Get(idx)
}

func (l *postSuspendLiveness) ForEachLiveOut(b ssa.BlockID, fn func(ssa.ValueID)) {
	if l == nil || int(b) >= len(l.liveOut) || l.liveOut[b].N == 0 {
		return
	}
	bv := l.liveOut[b]
	for i := bv.Next(0); i >= 0; i = bv.Next(i + 1) {
		fn(l.idxToVal[i])
	}
}
