package ssa_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/ssa"
)

type syntheticBlock struct {
	id       ssa.BlockID
	preds    []ssa.BlockID
	succs    []ssa.BlockID
	values   []ssa.ValueID
	controls []ssa.ValueID
}

func (b *syntheticBlock) BlockID() ssa.BlockID      { return b.id }
func (b *syntheticBlock) NumPreds() int             { return len(b.preds) }
func (b *syntheticBlock) Pred(i int) ssa.BlockID    { return b.preds[i] }
func (b *syntheticBlock) NumSuccs() int             { return len(b.succs) }
func (b *syntheticBlock) Succ(i int) ssa.BlockID    { return b.succs[i] }
func (b *syntheticBlock) NumValues() int            { return len(b.values) }
func (b *syntheticBlock) ValueID(i int) ssa.ValueID { return b.values[i] }
func (b *syntheticBlock) NumControls() int          { return len(b.controls) }
func (b *syntheticBlock) Control(i int) ssa.ValueID { return b.controls[i] }

type syntheticFunc struct {
	blocks []*syntheticBlock
	valBlk []ssa.BlockID
	args   [][]ssa.ValueID
	isPhi  []bool
}

func (f *syntheticFunc) NumBlocks() int                         { return len(f.blocks) }
func (f *syntheticFunc) NumValues() int                         { return len(f.valBlk) }
func (f *syntheticFunc) EntryBlock() ssa.BlockID                { return 0 }
func (f *syntheticFunc) BlockView(id ssa.BlockID) ssa.BlockView { return f.blocks[id] }
func (f *syntheticFunc) ValueBlock(v ssa.ValueID) ssa.BlockID   { return f.valBlk[v] }
func (f *syntheticFunc) NumValueArgs(v ssa.ValueID) int         { return len(f.args[v]) }
func (f *syntheticFunc) ValueArg(v ssa.ValueID, i int) ssa.ValueID {
	return f.args[v][i]
}
func (f *syntheticFunc) ValueMem(ssa.ValueID) ssa.ValueID { return ssa.NoValue }
func (f *syntheticFunc) IsPhi(v ssa.ValueID) bool         { return f.isPhi[v] }

func TestCompactLivenessAndInterferenceSparseHugeFunc(t *testing.T) {
	// Construct a large function with 4,096 values where only 4 values are tracked:
	//   b0: defines tracked t0 (v1), t1 (v2), 4000 untracked temporaries, branches to b1/b2.
	//   b1: defines tracked t2 (v4003), uses t0, jumps to b3.
	//   b2: defines tracked t3 (v4004), uses t1, jumps to b3.
	//   b3: Phi(t2, t3) as v4005 (tracked), uses t0 and v4005.
	const nUntracked = 4000
	f := &syntheticFunc{
		blocks: []*syntheticBlock{
			{id: 0, succs: []ssa.BlockID{1, 2}},
			{id: 1, preds: []ssa.BlockID{0}, succs: []ssa.BlockID{3}},
			{id: 2, preds: []ssa.BlockID{0}, succs: []ssa.BlockID{3}},
			{id: 3, preds: []ssa.BlockID{1, 2}},
		},
		valBlk: []ssa.BlockID{ssa.NoBlock}, // slot 0 = NoValue
		args:   [][]ssa.ValueID{nil},
		isPhi:  []bool{false},
	}
	addVal := func(b ssa.BlockID, phi bool, args ...ssa.ValueID) ssa.ValueID {
		id := ssa.ValueID(len(f.valBlk))
		f.valBlk = append(f.valBlk, b)
		f.args = append(f.args, args)
		f.isPhi = append(f.isPhi, phi)
		f.blocks[b].values = append(f.blocks[b].values, id)
		return id
	}

	t0 := addVal(0, false)
	t1 := addVal(0, false)
	prev := t0
	for range nUntracked {
		prev = addVal(0, false, prev)
	}
	f.blocks[0].controls = []ssa.ValueID{prev}

	t2 := addVal(1, false, t0)
	t3 := addVal(2, false, t1)
	tPhi := addVal(3, true, t2, t3)
	_ = addVal(3, false, t0, tPhi)

	trackedSet := map[ssa.ValueID]bool{
		t0:   true,
		t1:   true,
		t2:   true,
		t3:   true,
		tPhi: true,
	}
	isTracked := func(v ssa.ValueID) bool { return trackedSet[v] }

	lv := ssa.BuildLiveness(f, isTracked)
	if lv.NumTracked() != 5 {
		t.Fatalf("lv.NumTracked() = %d, want 5 (not %d)", lv.NumTracked(), f.NumValues())
	}

	// Verify exact live-in / live-out sets via both O(1) queries, ForEach, and expanded BitVec.
	if !lv.IsLiveOut(0, t0) || !lv.IsLiveOut(0, t1) || lv.IsLiveOut(0, t2) {
		t.Fatalf("unexpected b0 live-out: t0=%v t1=%v t2=%v",
			lv.IsLiveOut(0, t0), lv.IsLiveOut(0, t1), lv.IsLiveOut(0, t2))
	}
	if !lv.IsLiveOut(1, t0) || !lv.IsLiveOut(1, t2) || lv.IsLiveOut(1, t1) {
		t.Fatalf("unexpected b1 live-out: t0=%v t1=%v t2=%v",
			lv.IsLiveOut(1, t0), lv.IsLiveOut(1, t1), lv.IsLiveOut(1, t2))
	}
	if !lv.IsLiveOut(2, t0) || !lv.IsLiveOut(2, t3) || lv.IsLiveOut(2, t1) {
		t.Fatalf("unexpected b2 live-out: t0=%v t1=%v t3=%v",
			lv.IsLiveOut(2, t0), lv.IsLiveOut(2, t1), lv.IsLiveOut(2, t3))
	}

	var b0Out []ssa.ValueID
	lv.ForEachLiveOut(0, func(v ssa.ValueID) { b0Out = append(b0Out, v) })
	if !slices.Equal(b0Out, []ssa.ValueID{t0, t1}) {
		t.Fatalf("ForEachLiveOut(b0) = %v, want [%s %s]", b0Out, t0, t1)
	}
	expanded := lv.LiveOut(0)
	if !expanded.Get(int32(t0)) || !expanded.Get(int32(t1)) || expanded.Get(int32(t2)) {
		t.Fatalf("expanded LiveOut(b0) mismatch")
	}

	// Compact InterferenceGraph must track only the 5 values (not 4,006 x 4,006).
	ig := lv.Interference(f, isTracked)
	if ig.NumTracked() != 5 {
		t.Fatalf("ig.NumTracked() = %d, want 5", ig.NumTracked())
	}
	// t0 is live across t1, t2, t3, and tPhi -> interferes with all of them!
	for _, other := range []ssa.ValueID{t1, t2, t3, tPhi} {
		if !ig.Interferes(t0, other) || !ig.Interferes(other, t0) {
			t.Fatalf("expected t0 to interfere with %s", other)
		}
	}
	// t2 and t3 live in disjoint diamond branches -> MUST NOT interfere!
	if ig.Interferes(t2, t3) || ig.Interferes(t3, t2) {
		t.Fatalf("disjoint branch values t2 and t3 should not interfere")
	}
	// Neighbors bitvec remains ValueID-indexed and symmetric.
	nb := ig.Neighbors(t0)
	if !nb.Get(int32(t1)) || !nb.Get(int32(tPhi)) || nb.Get(int32(t0)) {
		t.Fatalf("unexpected Neighbors(t0) bitvector")
	}
}
