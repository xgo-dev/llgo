package liveness_test

import (
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestAnalyzeLargePhiFanInLinearPerfAndExactness exercises a high fan-in merge
// block (P=500 predecessors, M=20 Phis) to verify the precomputed flat root
// index and predecessor Phi edge table avoid O(P^2 * M) regressions while
// preserving exact per-predecessor Phi edge liveness.
func TestAnalyzeLargePhiFanInLinearPerfAndExactness(t *testing.T) {
	const (
		numPreds = 500
		numPhis  = 20
	)

	cgu := lir.NewCGU("perf.phi", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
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
	predSafepoint := make([]ssa.ValueID, numPreds)
	phiArgs := make([][]ssa.ValueID, numPhis)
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
	// Keep all Phis live in bMerge via a sink call.
	mergePhis := make([]ssa.ValueID, numPhis)
	for m := range numPhis {
		mergePhis[m] = f.Block(bMerge).ValueID(m)
	}
	_ = f.AddValue(bMerge, lir.OpCall, voidT, 0, "runtime.useAll", mergePhis...)
	f.SetBlock(bMerge, lir.BlockRet, []ssa.ValueID{lastPhi}, nil)

	start := time.Now()
	plan, err := liveness.Analyze(f, liveness.RootInput{
		GCRoots:    gcRoots,
		Safepoints: safepoints,
	}, gc.ProfilePrecise.Caps())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("liveness.Analyze failed: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("liveness.Analyze on P=%d M=%d Phi fan-in took too long: %v", numPreds, numPhis, elapsed)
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
