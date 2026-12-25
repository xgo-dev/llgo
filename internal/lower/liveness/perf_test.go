package liveness_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildLargePhiFanIn(numPreds, numPhis int) (
	f *lir.Func,
	in liveness.RootInput,
	predSafepoint []ssa.ValueID,
	phiArgs [][]ssa.ValueID,
) {
	cgu := lir.NewCGU("perf.phi", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f = cgu.AddFunc(lir.FuncSpec{
		Sym: "perf.phi.FanIn",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i64}},
			Results: []lir.TypeID{ptrT},
		},
	})

	bEntry := f.AddBlock()
	tag := f.AddValue(bEntry, lir.OpParam, i64, 0, "")

	predBlks := make([]ssa.BlockID, numPreds)
	predCases := make([]int64, numPreds)
	for p := range numPreds {
		predBlks[p] = f.AddBlock()
		predCases[p] = int64(p)
	}
	bMerge := f.AddBlock()

	// Switch from entry to all numPreds blocks (plus default -> predBlks[0]).
	switchSuccs := make([]ssa.BlockID, numPreds+1)
	copy(switchSuccs, predBlks)
	switchSuccs[numPreds] = predBlks[0]
	f.SetBlock(bEntry, lir.BlockSwitch, []ssa.ValueID{tag}, switchSuccs, predCases...)

	gcRoots := make(map[ssa.ValueID]bool, numPreds*numPhis+numPhis)
	safepoints := make(map[ssa.ValueID]bool, numPreds)
	predSafepoint = make([]ssa.ValueID, numPreds)
	phiArgs = make([][]ssa.ValueID, numPhis)
	for m := range numPhis {
		phiArgs[m] = make([]ssa.ValueID, numPreds)
	}

	for p := range numPreds {
		pb := predBlks[p]
		for m := range numPhis {
			r := f.AddValue(pb, lir.OpCall, ptrT, 0, "runtime.alloc")
			gcRoots[r] = true
			phiArgs[m][p] = r
		}
		sp := f.AddValue(pb, lir.OpCall, voidT, 0, "runtime.safepoint")
		safepoints[sp] = true
		predSafepoint[p] = sp
		f.SetBlock(pb, lir.BlockPlain, nil, []ssa.BlockID{bMerge})
	}

	var lastPhi ssa.ValueID
	for m := range numPhis {
		phi := f.AddValue(bMerge, lir.OpPhi, ptrT, 0, "", phiArgs[m]...)
		gcRoots[phi] = true
		lastPhi = phi
	}
	mergePhis := make([]ssa.ValueID, numPhis)
	for m := range numPhis {
		mergePhis[m] = f.Block(bMerge).ValueID(m)
	}
	_ = f.AddValue(bMerge, lir.OpCall, voidT, 0, "runtime.useAll", mergePhis...)
	f.SetBlock(bMerge, lir.BlockRet, []ssa.ValueID{lastPhi}, nil)

	in = liveness.RootInput{
		GCRoots:    gcRoots,
		Safepoints: safepoints,
	}
	return f, in, predSafepoint, phiArgs
}

// TestAnalyzeLargePhiFanInExactness exercises a high fan-in merge block to
// verify the precomputed flat root index and predecessor Phi edge table
// preserve exact per-predecessor Phi edge liveness without wall-clock flakiness.
func TestAnalyzeLargePhiFanInExactness(t *testing.T) {
	numPreds := 500
	const numPhis = 20
	if testing.Short() {
		numPreds = 128
	}

	f, in, predSafepoint, phiArgs := buildLargePhiFanIn(numPreds, numPhis)
	plan, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
	if err != nil {
		t.Fatalf("liveness.Analyze failed: %v", err)
	}

	// Each predecessor p's safepoint must keep ONLY its own M roots live (exact Phi edge liveness).
	for _, p := range []int{0, 1, numPreds / 2, numPreds - 1} {
		sp := predSafepoint[p]
		sm, ok := plan.Maps[sp]
		if !ok {
			t.Fatalf("pred %d safepoint missing StackMap", p)
		}
		if len(sm.Bindings) != numPhis {
			t.Fatalf("pred %d safepoint expected %d live roots, got %d", p, numPhis, len(sm.Bindings))
		}
		liveSet := make(map[ssa.ValueID]bool, len(sm.Bindings))
		for _, b := range sm.Bindings {
			liveSet[b.Value] = true
		}
		for m := range numPhis {
			want := phiArgs[m][p]
			if !liveSet[want] {
				t.Fatalf("pred %d safepoint missing its own Phi[%d] incoming root %s", p, m, want)
			}
		}
	}
}

// TestAnalyzeSparseBlocksLazyBitvecs verifies exact liveness propagation across
// a chain of root-free intermediate blocks where blockUse/blockDef stay lazily unallocated.
func TestAnalyzeSparseBlocksLazyBitvecs(t *testing.T) {
	cgu := lir.NewCGU("sparse.bv", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "sparse.bv.Chain",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}},
			Results: []lir.TypeID{ptrT},
		},
	})
	b0 := f.AddBlock()
	root := f.AddValue(b0, lir.OpParam, ptrT, 0, "p")
	sp := f.AddValue(b0, lir.OpCall, voidT, 0, "runtime.safepoint")

	// Chain 64 blocks that touch no GC root at all before returning root at the tail.
	prev := b0
	for range 64 {
		next := f.AddBlock()
		c1 := f.AddValue(next, lir.OpConstInt, i64, 1, "")
		_ = f.AddValue(next, lir.OpIAdd, i64, 0, "", c1, c1)
		f.SetBlock(prev, lir.BlockPlain, nil, []ssa.BlockID{next})
		prev = next
	}
	f.SetBlock(prev, lir.BlockRet, []ssa.ValueID{root}, nil)

	plan, err := liveness.Analyze(f, liveness.RootInput{
		GCRoots:    map[ssa.ValueID]bool{root: true},
		Safepoints: map[ssa.ValueID]bool{sp: true},
	}, gc.ProfilePrecise.Caps())
	if err != nil {
		t.Fatalf("liveness.Analyze failed: %v", err)
	}
	sm := plan.Maps[sp]
	if len(sm.Bindings) != 1 || sm.Bindings[0].Value != root {
		t.Fatalf("expected root live across 64 sparse blocks, got %+v", sm.Bindings)
	}
}

func BenchmarkAnalyzeLargePhiFanIn(b *testing.B) {
	f, in, _, _ := buildLargePhiFanIn(500, 20)
	caps := gc.ProfilePrecise.Caps()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := liveness.Analyze(f, in, caps); err != nil {
			b.Fatal(err)
		}
	}
}
