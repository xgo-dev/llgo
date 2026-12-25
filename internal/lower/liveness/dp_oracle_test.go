// Classic iterative bitvector fixpoint reference oracle and bit-exact
// comparator shared by liveness formal equivalence tests.
package liveness_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/internal/bitvec"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type classicResult struct {
	rootIDs []ssa.ValueID
	liveIn  []bitvec.BitVec
	liveOut []bitvec.BitVec
	plan    *liveness.Plan
}

type oracleMutant struct {
	singlePassOnly   bool // Misses back-edge propagation in loops
	dropInvokeUnwind bool // Misses BlockInvoke Succ(1) unwind edge
	skipUnreachable  bool // Misses dead unreachable blocks
}

// classicFixpointOracle is the ground-truth iterative bitvector backward
// dataflow solver kept verbatim as an independent reference oracle.
func classicFixpointOracle(f *lir.Func, in liveness.RootInput, mut oracleMutant) classicResult {
	nValues := f.NumValues()
	nBlocks := f.NumBlocks()

	resolvedBase := make(map[ssa.ValueID]ssa.ValueID, len(in.BaseOf))
	resolveBase := func(v ssa.ValueID) ssa.ValueID {
		if b, ok := resolvedBase[v]; ok {
			return b
		}
		cur := v
		for range len(in.BaseOf) + 1 {
			next, hasBase := in.BaseOf[cur]
			if !hasBase || next == cur {
				resolvedBase[v] = cur
				return cur
			}
			cur = next
		}
		panic("cycle in BaseOf")
	}

	baseSet := make(map[ssa.ValueID]bool)
	for v, isRoot := range in.GCRoots {
		if isRoot {
			baseSet[resolveBase(v)] = true
		}
	}
	for d := range in.BaseOf {
		b := resolveBase(d)
		if in.GCRoots[b] || in.GCRoots[d] {
			baseSet[b] = true
		}
	}
	rootIDs := make([]ssa.ValueID, 0, len(baseSet))
	for id := range baseSet {
		rootIDs = append(rootIDs, id)
	}
	slices.Sort(rootIDs)
	numRoots := int32(len(rootIDs))
	rootIndex := make(map[ssa.ValueID]int32, len(rootIDs))
	for i, id := range rootIDs {
		rootIndex[id] = int32(i)
	}
	valRootIdx := make([]int32, nValues)
	for i := range valRootIdx {
		valRootIdx[i] = -1
	}
	for r, id := range rootIDs {
		valRootIdx[id] = int32(r)
	}
	for d := range in.BaseOf {
		if r, ok := rootIndex[resolveBase(d)]; ok {
			valRootIdx[d] = r
		}
	}

	liveIn := make([]bitvec.BitVec, nBlocks)
	liveOut := make([]bitvec.BitVec, nBlocks)
	for bi := range nBlocks {
		liveIn[bi] = bitvec.New(numRoots)
		liveOut[bi] = bitvec.New(numRoots)
	}
	if nBlocks == 0 || numRoots == 0 {
		return classicResult{
			rootIDs: rootIDs,
			liveIn:  liveIn,
			liveOut: liveOut,
			plan: &liveness.Plan{
				ValueSlot: make(map[ssa.ValueID]int32),
				Maps:      make(map[ssa.ValueID]liveness.StackMap),
			},
		}
	}

	phiOut := make([]bitvec.BitVec, nBlocks)
	blockUse := make([]bitvec.BitVec, nBlocks)
	blockDef := make([]bitvec.BitVec, nBlocks)
	for bi := range nBlocks {
		phiOut[bi] = bitvec.New(numRoots)
		blockUse[bi] = bitvec.New(numRoots)
		blockDef[bi] = bitvec.New(numRoots)
	}

	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			pv := f.Value(b.ValueID(vi))
			if pv.Op != lir.OpPhi {
				break
			}
			for k := range b.NumPreds() {
				if r := valRootIdx[pv.ArgID(k)]; r >= 0 {
					phiOut[b.Pred(k)].Set(r)
				}
			}
		}
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				blockUse[bi].Set(r)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					blockUse[bi].Unset(r)
					blockDef[bi].Set(r)
				}
				continue
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				blockUse[bi].Unset(r)
				blockDef[bi].Set(r)
			}
			for ai := range v.NumArgs() {
				if r := valRootIdx[v.ArgID(ai)]; r >= 0 {
					blockUse[bi].Set(r)
				}
			}
			for _, ka := range in.KeepAlives[vid] {
				if r := valRootIdx[ka]; r >= 0 {
					blockUse[bi].Set(r)
				}
			}
		}
	}

	var reachable []bool
	if mut.skipUnreachable {
		reachable = make([]bool, nBlocks)
		q := []ssa.BlockID{0}
		reachable[0] = true
		for head := 0; head < len(q); head++ {
			b := f.Block(q[head])
			for si := range b.NumSuccs() {
				s := b.Succ(si)
				if !reachable[s] {
					reachable[s] = true
					q = append(q, s)
				}
			}
		}
	}

	outTmp := bitvec.New(numRoots)
	curTmp := bitvec.New(numRoots)
	for changed := true; changed; {
		changed = false
		for bi := nBlocks - 1; bi >= 0; bi-- {
			if mut.skipUnreachable && !reachable[bi] {
				continue
			}
			b := f.Block(ssa.BlockID(bi))
			outTmp.Copy(phiOut[bi])
			for si := range b.NumSuccs() {
				if mut.dropInvokeUnwind && b.Kind() == lir.BlockInvoke && si == 1 {
					continue
				}
				outTmp.Or(outTmp, liveIn[b.Succ(si)])
			}
			curTmp.AndNot(outTmp, blockDef[bi])
			curTmp.Or(curTmp, blockUse[bi])
			if !slices.Equal(outTmp.B, liveOut[bi].B) {
				liveOut[bi].Copy(outTmp)
				changed = true
			}
			if !slices.Equal(curTmp.B, liveIn[bi].B) {
				liveIn[bi].Copy(curTmp)
				changed = true
			}
		}
		if mut.singlePassOnly {
			break
		}
	}

	spLive := make(map[ssa.ValueID]bitvec.BitVec, len(in.Safepoints))
	spOrder := make([]ssa.ValueID, 0, len(in.Safepoints))
	needsSlot := make([]bool, numRoots)
	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		curTmp.Copy(liveOut[bi])
		for ci := range b.NumControls() {
			if r := valRootIdx[b.Control(ci)]; r >= 0 {
				curTmp.Set(r)
			}
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					curTmp.Unset(r)
				}
				continue
			}
			if in.Safepoints[vid] {
				atSP := bitvec.New(numRoots)
				atSP.Copy(curTmp)
				if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
					atSP.Unset(r)
				}
				for _, ka := range in.KeepAlives[vid] {
					if r := valRootIdx[ka]; r >= 0 {
						atSP.Set(r)
					}
				}
				spLive[vid] = atSP
				spOrder = append(spOrder, vid)
				for r := atSP.Next(0); r >= 0; r = atSP.Next(r + 1) {
					needsSlot[r] = true
				}
			}
			if r := valRootIdx[vid]; r >= 0 && rootIDs[r] == vid {
				curTmp.Unset(r)
			}
			for ai := range v.NumArgs() {
				if r := valRootIdx[v.ArgID(ai)]; r >= 0 {
					curTmp.Set(r)
				}
			}
			for _, ka := range in.KeepAlives[vid] {
				if r := valRootIdx[ka]; r >= 0 {
					curTmp.Set(r)
				}
			}
		}
	}

	coLive := make([]bitvec.BitVec, len(spOrder))
	for i, sp := range spOrder {
		coLive[i] = spLive[sp]
	}
	rootSlot, numSlots, _ := ssa.ColorCoLive(len(needsSlot), needsSlot, coLive, 0)
	plan := &liveness.Plan{
		ShadowSlots: numSlots,
		ValueSlot:   make(map[ssa.ValueID]int32, numSlots),
		Maps:        make(map[ssa.ValueID]liveness.StackMap, len(spOrder)),
	}
	for r, id := range rootIDs {
		if s := rootSlot[r]; s >= 0 {
			plan.ValueSlot[id] = s
		}
	}
	for _, sp := range spOrder {
		live := spLive[sp]
		sm := liveness.StackMap{LivePtrs: bitvec.New(numSlots)}
		for r := live.Next(0); r >= 0; r = live.Next(r + 1) {
			s := rootSlot[r]
			sm.LivePtrs.Set(s)
			sm.Bindings = append(sm.Bindings, liveness.SlotBinding{Slot: s, Value: rootIDs[r]})
		}
		slices.SortFunc(sm.Bindings, func(a, b liveness.SlotBinding) int {
			return int(a.Slot - b.Slot)
		})
		plan.Maps[sp] = sm
	}
	return classicResult{rootIDs: rootIDs, liveIn: liveIn, liveOut: liveOut, plan: plan}
}

func compareBlockAndPlan(label string, snap *liveness.BlockLivenessSnapshot, got *liveness.Plan, want classicResult) error {
	if !slices.Equal(snap.RootIDs, want.rootIDs) {
		return fmt.Errorf("%s: rootIDs mismatch: got %v, want %v", label, snap.RootIDs, want.rootIDs)
	}
	for bi := range want.liveIn {
		if !slices.Equal(snap.LiveIn[bi].B, want.liveIn[bi].B) {
			return fmt.Errorf("%s: block b%d LiveIn mismatch: got %x, want %x", label, bi, snap.LiveIn[bi].B, want.liveIn[bi].B)
		}
		if !slices.Equal(snap.LiveOut[bi].B, want.liveOut[bi].B) {
			return fmt.Errorf("%s: block b%d LiveOut mismatch: got %x, want %x", label, bi, snap.LiveOut[bi].B, want.liveOut[bi].B)
		}
	}
	if got.ShadowSlots != want.plan.ShadowSlots {
		return fmt.Errorf("%s: ShadowSlots mismatch: got %d, want %d", label, got.ShadowSlots, want.plan.ShadowSlots)
	}
	if !maps.Equal(got.ValueSlot, want.plan.ValueSlot) {
		return fmt.Errorf("%s: ValueSlot mismatch: got %v, want %v", label, got.ValueSlot, want.plan.ValueSlot)
	}
	if len(got.Maps) != len(want.plan.Maps) {
		return fmt.Errorf("%s: Maps count mismatch: got %d, want %d", label, len(got.Maps), len(want.plan.Maps))
	}
	for sp, wsm := range want.plan.Maps {
		gsm, ok := got.Maps[sp]
		if !ok {
			return fmt.Errorf("%s: missing StackMap for safepoint %s", label, sp)
		}
		if gsm.LivePtrs.N != wsm.LivePtrs.N || !slices.Equal(gsm.LivePtrs.B, wsm.LivePtrs.B) {
			return fmt.Errorf("%s: safepoint %s LivePtrs mismatch: got (%d,%x), want (%d,%x)",
				label, sp, gsm.LivePtrs.N, gsm.LivePtrs.B, wsm.LivePtrs.N, wsm.LivePtrs.B)
		}
		if !slices.Equal(gsm.Bindings, wsm.Bindings) {
			return fmt.Errorf("%s: safepoint %s Bindings mismatch:\n  got:  %+v\n  want: %+v",
				label, sp, gsm.Bindings, wsm.Bindings)
		}
	}
	return nil
}

func assertBitExactEquivalence(t *testing.T, label string, f *lir.Func, in liveness.RootInput) {
	t.Helper()
	snap, err := liveness.ComputeBlockLivenessForTest(f, in)
	if err != nil {
		t.Fatalf("%s: ComputeBlockLivenessForTest failed: %v", label, err)
	}
	got, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
	if err != nil {
		t.Fatalf("%s: Analyze failed: %v", label, err)
	}
	want := classicFixpointOracle(f, in, oracleMutant{})
	if err := compareBlockAndPlan(label, snap, got, want); err != nil {
		t.Fatal(err)
	}
}
