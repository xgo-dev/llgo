package liveness

import (
	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// BlockLivenessSnapshot exposes the exact block-level LiveIn and LiveOut sets
// computed by the SCC-DP solver (both Engine A <=64 roots and Engine B >64 roots)
// for bit-for-bit equivalence verification against the classic fixpoint oracle.
type BlockLivenessSnapshot struct {
	RootIDs []ssa.ValueID
	LiveIn  []bitvec.BitVec
	LiveOut []bitvec.BitVec
}

// ComputeBlockLivenessForTest runs the production SCC-DP solver on f and returns
// exact per-block LiveIn and LiveOut bitvectors indexed by canonical root order.
func ComputeBlockLivenessForTest(f *lir.Func, in RootInput) (*BlockLivenessSnapshot, error) {
	nBlocks := f.NumBlocks()
	nValues := f.NumValues()
	valFlags := make([]uint8, nValues)
	valRootIdx := make([]int32, nValues)
	blkSPCnt := make([]int32, nBlocks)
	var rootIDs []ssa.ValueID
	if _, err := validateAndIndexRoots(f, in, valFlags, valRootIdx, blkSPCnt, nil, &rootIDs); err != nil {
		return nil, err
	}
	snap := &BlockLivenessSnapshot{
		RootIDs: rootIDs,
		LiveIn:  make([]bitvec.BitVec, nBlocks),
		LiveOut: make([]bitvec.BitVec, nBlocks),
	}
	numRoots := int32(len(rootIDs))
	if nBlocks == 0 || numRoots == 0 {
		for bi := range nBlocks {
			snap.LiveIn[bi] = bitvec.New(numRoots)
			snap.LiveOut[bi] = bitvec.New(numRoots)
		}
		return snap, nil
	}

	if numRoots <= 64 {
		st := make([]blockBits64, nBlocks)
		solveLiveness64(f, in, rootIDs, valRootIdx, valFlags, st)
		for bi := range nBlocks {
			snap.LiveIn[bi] = u64ToBitVec(st[bi].liveIn, numRoots)
			snap.LiveOut[bi] = u64ToBitVec(st[bi].liveOut, numRoots)
		}
		return snap, nil
	}

	ml := solveLivenessMulti(f, in, rootIDs, valRootIdx, valFlags)
	outBuf := make([]uint64, ml.words64)
	for bi := range nBlocks {
		if off := ml.liveInOff[bi]; off >= 0 {
			snap.LiveIn[bi] = words64ToBitVec(ml.liveInArena[off:int(off)+ml.words64], numRoots)
		} else {
			snap.LiveIn[bi] = bitvec.New(numRoots)
		}
		if ml.computeLiveOut(f, bi, outBuf) {
			snap.LiveOut[bi] = words64ToBitVec(outBuf, numRoots)
		} else {
			snap.LiveOut[bi] = bitvec.New(numRoots)
		}
	}
	return snap, nil
}

func u64ToBitVec(mask uint64, n int32) bitvec.BitVec {
	bv := bitvec.New(n)
	if len(bv.B) > 0 {
		bv.B[0] = uint32(mask)
	}
	if len(bv.B) > 1 {
		bv.B[1] = uint32(mask >> 32)
	}
	return bv
}

func words64ToBitVec(words []uint64, n int32) bitvec.BitVec {
	bv := bitvec.New(n)
	for i, w := range words {
		lo := 2 * i
		if lo < len(bv.B) {
			bv.B[lo] = uint32(w)
		}
		if lo+1 < len(bv.B) {
			bv.B[lo+1] = uint32(w >> 32)
		}
	}
	return bv
}
