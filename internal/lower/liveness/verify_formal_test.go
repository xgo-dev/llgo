// Formal Verification (Group 3): Independent liveness.Plan checker, small-CFG
// backward dataflow oracle, call-boundary root-handoff contrast, full Analyze
// coverage across the 4,096 / 4,097 dense-coloring vs linear-fallback boundary,
// and explicit mutant rejection tests.
//
// Zero coloring or backward-liveness code is shared with internal/liveness.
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

// independentResolveBase resolves the canonical base root for v using only RootInput.
func independentResolveBase(in liveness.RootInput, v ssa.ValueID) ssa.ValueID {
	cur := v
	for steps := 0; steps <= len(in.BaseOf); steps++ {
		next, ok := in.BaseOf[cur]
		if !ok || next == cur {
			return cur
		}
		cur = next
	}
	panic(fmt.Sprintf("cycle in BaseOf at %s", v))
}

// independentOracle computes the exact expected set of live canonical base GC roots
// at every safepoint in f from scratch using plain Go maps (zero shared code with
// internal/liveness).
//
// Semantics encoded by this oracle match the NewGen RootInput ABI contract:
//   - A canonical base root is live at safepoint sp iff it is live AFTER sp
//     (used by a later instruction, block control, or successor OpPhi edge) OR
//     explicitly kept alive via KeepAlives[sp], excluding any root defined BY sp.
//   - A pointer passed ONLY as an argument to sp and dead afterward is NOT included
//     unless explicitly listed in KeepAlives[sp] (caller-vs-callee root handoff).
func independentOracle(f *lir.Func, in liveness.RootInput) map[ssa.ValueID]map[ssa.ValueID]bool {
	baseRoots := make(map[ssa.ValueID]bool)
	for v, ok := range in.GCRoots {
		if ok {
			baseRoots[independentResolveBase(in, v)] = true
		}
	}
	for d := range in.BaseOf {
		b := independentResolveBase(in, d)
		if in.GCRoots[b] || in.GCRoots[d] {
			baseRoots[b] = true
		}
	}

	markUse := func(dst map[ssa.ValueID]bool, v ssa.ValueID) {
		b := independentResolveBase(in, v)
		if baseRoots[b] {
			dst[b] = true
		}
	}

	nBlocks := f.NumBlocks()
	liveIn := make([]map[ssa.ValueID]bool, nBlocks)
	liveOut := make([]map[ssa.ValueID]bool, nBlocks)
	for i := range nBlocks {
		liveIn[i] = make(map[ssa.ValueID]bool)
		liveOut[i] = make(map[ssa.ValueID]bool)
	}

	// Fixed-point backward dataflow using plain maps.
	for changed := true; changed; {
		changed = false
		for bi := nBlocks - 1; bi >= 0; bi-- {
			b := f.Block(ssa.BlockID(bi))
			out := make(map[ssa.ValueID]bool)
			for si := range b.NumSuccs() {
				sid := b.Succ(si)
				sb := f.Block(sid)
				for r := range liveIn[sid] {
					out[r] = true
				}
				for vi := range sb.NumValues() {
					pid := sb.ValueID(vi)
					pv := f.Value(pid)
					if pv.Op != lir.OpPhi {
						break
					}
					for k := range sb.NumPreds() {
						if sb.Pred(k) == b.BlockID() {
							markUse(out, pv.ArgID(k))
						}
					}
				}
			}

			cur := maps.Clone(out)
			for ci := range b.NumControls() {
				markUse(cur, b.Control(ci))
			}
			for pos := b.NumValues() - 1; pos >= 0; pos-- {
				vid := b.ValueID(pos)
				v := f.Value(vid)
				if v.Op == lir.OpPhi {
					delete(cur, vid)
					continue
				}
				delete(cur, vid)
				for ai := range v.NumArgs() {
					markUse(cur, v.ArgID(ai))
				}
				for _, ka := range in.KeepAlives[vid] {
					markUse(cur, ka)
				}
			}

			if !maps.Equal(out, liveOut[bi]) {
				liveOut[bi] = out
				changed = true
			}
			if !maps.Equal(cur, liveIn[bi]) {
				liveIn[bi] = cur
				changed = true
			}
		}
	}

	expected := make(map[ssa.ValueID]map[ssa.ValueID]bool)
	for bi := range nBlocks {
		b := f.Block(ssa.BlockID(bi))
		cur := maps.Clone(liveOut[bi])
		for ci := range b.NumControls() {
			markUse(cur, b.Control(ci))
		}
		for pos := b.NumValues() - 1; pos >= 0; pos-- {
			vid := b.ValueID(pos)
			v := f.Value(vid)
			if v.Op == lir.OpPhi {
				delete(cur, vid)
				continue
			}
			if in.Safepoints[vid] {
				atSP := maps.Clone(cur)
				delete(atSP, vid)
				for _, ka := range in.KeepAlives[vid] {
					markUse(atSP, ka)
				}
				expected[vid] = atSP
			}
			delete(cur, vid)
			for ai := range v.NumArgs() {
				markUse(cur, v.ArgID(ai))
			}
			for _, ka := range in.KeepAlives[vid] {
				markUse(cur, ka)
			}
		}
	}
	return expected
}

// verifyPlanIndependently validates plan against expectedLive without making
// assumptions about WHICH specific slot index a valid coloring chose.
//
// Enforces all four SlotAlloc.lean ValidPlan invariants:
//  1. Every expected live root at sp has an in-range slot [0, ShadowSlots) and binding.
//  2. No unexpected/dead root appears in Bindings; every binding matches ValueSlot.
//  3. Distinct live roots at the same safepoint occupy distinct slots (no collision),
//     and Bindings are sorted strictly ascending by Slot.
//  4. LivePtrs bitmap has bit s set iff Bindings contains an entry for Slot s.
func verifyPlanIndependently(plan *liveness.Plan, expectedLive map[ssa.ValueID]map[ssa.ValueID]bool) error {
	if plan == nil {
		return fmt.Errorf("nil plan")
	}
	if plan.ShadowSlots < 0 {
		return fmt.Errorf("negative ShadowSlots %d", plan.ShadowSlots)
	}
	if len(plan.Maps) != len(expectedLive) {
		return fmt.Errorf("plan has %d safepoint maps, expected %d", len(plan.Maps), len(expectedLive))
	}

	for sp, wantRoots := range expectedLive {
		sm, ok := plan.Maps[sp]
		if !ok {
			return fmt.Errorf("safepoint %s missing from plan.Maps", sp)
		}

		// Check Bindings: valid slots, strictly ascending, unique slots & unique roots, matching ValueSlot.
		seenSlots := make(map[int32]ssa.ValueID, len(sm.Bindings))
		seenRoots := make(map[ssa.ValueID]int32, len(sm.Bindings))
		prevSlot := int32(-1)
		for _, b := range sm.Bindings {
			if b.Slot < 0 || b.Slot >= plan.ShadowSlots {
				return fmt.Errorf("safepoint %s: binding (%d, %s) out of range [0, %d)",
					sp, b.Slot, b.Value, plan.ShadowSlots)
			}
			if other, dup := seenSlots[b.Slot]; dup {
				return fmt.Errorf("safepoint %s: slot collision at slot %d between %s and %s",
					sp, b.Slot, other, b.Value)
			}
			if b.Slot <= prevSlot {
				return fmt.Errorf("safepoint %s: bindings not strictly sorted by slot (%d after %d)",
					sp, b.Slot, prevSlot)
			}
			prevSlot = b.Slot
			if _, dupR := seenRoots[b.Value]; dupR {
				return fmt.Errorf("safepoint %s: duplicate binding for root %s", sp, b.Value)
			}
			if !wantRoots[b.Value] {
				return fmt.Errorf("safepoint %s: unexpected root %s bound to slot %d", sp, b.Value, b.Slot)
			}
			vs, hasVS := plan.ValueSlot[b.Value]
			if !hasVS || vs != b.Slot {
				return fmt.Errorf("safepoint %s: binding (%d, %s) disagrees with ValueSlot[%s]=(%d,%v)",
					sp, b.Slot, b.Value, b.Value, vs, hasVS)
			}
			seenSlots[b.Slot] = b.Value
			seenRoots[b.Value] = b.Slot
		}

		// Completeness: every expected live root MUST be present and have distinct slot.
		for r := range wantRoots {
			s, ok := plan.ValueSlot[r]
			if !ok {
				return fmt.Errorf("safepoint %s: missing ValueSlot for live root %s", sp, r)
			}
			if s < 0 || s >= plan.ShadowSlots {
				return fmt.Errorf("safepoint %s: ValueSlot[%s]=%d out of range [0, %d)",
					sp, r, s, plan.ShadowSlots)
			}
			boundSlot, bound := seenRoots[r]
			if !bound || boundSlot != s {
				return fmt.Errorf("safepoint %s: missing binding for live root %s (expected slot %d)",
					sp, r, s)
			}
		}

		// Exact bitmap <-> bindings equivalence across all [0, ShadowSlots) and any extra bits.
		if sm.LivePtrs.N != plan.ShadowSlots {
			return fmt.Errorf("safepoint %s: LivePtrs.N=%d != ShadowSlots=%d",
				sp, sm.LivePtrs.N, plan.ShadowSlots)
		}
		for s := int32(0); s < plan.ShadowSlots; s++ {
			_, inBindings := seenSlots[s]
			inBitmap := sm.LivePtrs.Get(s)
			if inBindings != inBitmap {
				return fmt.Errorf("safepoint %s: bitmap-bindings mismatch at slot %d (bitmap=%v, bindings=%v)",
					sp, s, inBitmap, inBindings)
			}
		}
	}
	return nil
}

// TestFormalSmallCFGOracleAndCallBoundaryHandoff verifies:
//  1. Small CFG with diamond OpPhi incoming edges, multi-hop BaseOf interior pointers,
//     loop back-edge liveness, KeepAlives, and safepoint-defined results matches the
//     independent oracle and passes verifyPlanIndependently.
//  2. Exact Call-Boundary Root-Handoff contrast for the SAME pointer `pArg` passed
//     ONLY as an argument to `call(pArg)` and dead afterward:
//     - Go -> Go call (callee takes over rooting): caller omits pArg (0 slots).
//     - External / C / //go:uintptrescapes call (via KeepAlives[call]={pDerived} -> pArg):
//     caller MUST root base pArg (1 slot).
//     - The heap pointer returned BY `call` itself is NOT rooted at `call` (only at
//     subsequent safepoints if still live).
func TestFormalSmallCFGOracleAndCallBoundaryHandoff(t *testing.T) {
	t.Run("CallBoundaryRootHandoffContrast", func(t *testing.T) {
		cgu := lir.NewCGU("formal.handoff", 8)
		ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
		voidT := cgu.AddType(lir.PhysVoid, 0, 1)
		i64 := cgu.AddType(lir.PhysI64, 8, 8)

		f := cgu.AddFunc(lir.FuncSpec{
			Sym: "formal.Handoff",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: ptrT}},
				Results: []lir.TypeID{i64},
			},
		})
		b0 := f.AddBlock()
		pArg := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
		pInterior := f.AddValue(b0, lir.OpFieldPtr, ptrT, 16, "", pArg)
		// spCall passes pInterior as argument, defines a new Go heap pointer (retPtr),
		// and pArg/pInterior are never used after spCall.
		spCall := f.AddValue(b0, lir.OpCall, ptrT, 0, "callee.Step", pInterior)
		spAfter := f.AddValue(b0, lir.OpCall, voidT, 0, "runtime.GC")
		loaded := f.AddValue(b0, lir.OpLoad, i64, 0, "", spCall)
		f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{loaded}, nil)

		if err := cgu.Verify(); err != nil {
			t.Fatalf("CGU.Verify: %v", err)
		}

		// Case A: Go -> Go call (callee owns rooting its live pointer parameter).
		// pArg is dead after spCall -> NOT rooted at spCall; spCall's own result is NOT
		// rooted at spCall, and IS rooted at spAfter!
		inGoCall := liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{pArg: true, spCall: true},
			BaseOf:     map[ssa.ValueID]ssa.ValueID{pInterior: pArg},
			Safepoints: map[ssa.ValueID]bool{spCall: true, spAfter: true},
		}
		planGo, err := liveness.Analyze(f, inGoCall, gc.ProfilePrecise.Caps())
		if err != nil {
			t.Fatalf("Analyze(GoCall): %v", err)
		}
		wantGo := independentOracle(f, inGoCall)
		if err := verifyPlanIndependently(planGo, wantGo); err != nil {
			t.Fatalf("GoCall plan verification failed: %v", err)
		}
		if len(planGo.Maps[spCall].Bindings) != 0 {
			t.Fatalf("Go->Go call should omit dead-after-call pArg and its own return at spCall; got %+v",
				planGo.Maps[spCall].Bindings)
		}
		if len(planGo.Maps[spAfter].Bindings) != 1 || planGo.Maps[spAfter].Bindings[0].Value != spCall {
			t.Fatalf("spAfter must root spCall's returned Go ptr; got %+v", planGo.Maps[spAfter].Bindings)
		}

		// Case B: External C / //go:uintptrescapes call on the EXACT SAME IR,
		// where lower marks KeepAlives[spCall] = {pInterior} (resolving to base pArg).
		// Now pArg MUST be rooted at spCall, spCall's return is STILL excluded at spCall,
		// and spCall's return reuses slot 0 at spAfter!
		inExtCall := liveness.RootInput{
			GCRoots:    map[ssa.ValueID]bool{pArg: true, spCall: true},
			BaseOf:     map[ssa.ValueID]ssa.ValueID{pInterior: pArg},
			Safepoints: map[ssa.ValueID]bool{spCall: true, spAfter: true},
			KeepAlives: map[ssa.ValueID][]ssa.ValueID{spCall: {pInterior}},
		}
		planExt, err := liveness.Analyze(f, inExtCall, gc.ProfilePrecise.Caps())
		if err != nil {
			t.Fatalf("Analyze(ExtCall): %v", err)
		}
		wantExt := independentOracle(f, inExtCall)
		if err := verifyPlanIndependently(planExt, wantExt); err != nil {
			t.Fatalf("ExtCall plan verification failed: %v", err)
		}
		if len(planExt.Maps[spCall].Bindings) != 1 || planExt.Maps[spCall].Bindings[0].Value != pArg {
			t.Fatalf("external call must root canonical base pArg at spCall; got %+v",
				planExt.Maps[spCall].Bindings)
		}
		if planExt.ShadowSlots != 1 {
			t.Fatalf("non-overlapping pArg@spCall and spCall@spAfter should reuse 1 slot, got %d",
				planExt.ShadowSlots)
		}
	})

	t.Run("DiamondPhiAndLoopBackEdgeOracle", func(t *testing.T) {
		cgu2 := lir.NewCGU("formal.cfg2", 8)
		i1_2 := cgu2.AddType(lir.PhysI1, 1, 1)
		ptr2 := cgu2.AddType(lir.PhysPtr, 8, 8)
		void2 := cgu2.AddType(lir.PhysVoid, 0, 1)
		i64_2 := cgu2.AddType(lir.PhysI64, 8, 8)
		f2 := cgu2.AddFunc(lir.FuncSpec{
			Sym: "formal.DiamondJoinLoop",
			Sig: lir.FuncSig{
				Params:  []lir.ParamSpec{{TypeID: i1_2}, {TypeID: ptr2}, {TypeID: ptr2}, {TypeID: ptr2}},
				Results: []lir.TypeID{i64_2},
			},
		})
		e0 := f2.AddBlock()
		eL := f2.AddBlock()
		eR := f2.AddBlock()
		eJoin := f2.AddBlock()
		eBody := f2.AddBlock()
		eEnd := f2.AddBlock()

		cnd := f2.AddValue(e0, lir.OpParam, i1_2, 0, "")
		pa := f2.AddValue(e0, lir.OpParam, ptr2, 1, "")
		pb := f2.AddValue(e0, lir.OpParam, ptr2, 2, "")
		pc := f2.AddValue(e0, lir.OpParam, ptr2, 3, "")
		pa1 := f2.AddValue(e0, lir.OpFieldPtr, ptr2, 8, "", pa)
		pa2 := f2.AddValue(e0, lir.OpFieldPtr, ptr2, 16, "", pa1)
		f2.SetBlock(e0, lir.BlockIf, []ssa.ValueID{cnd}, []ssa.BlockID{eL, eR})

		spL := f2.AddValue(eL, lir.OpCall, void2, 0, "rt.SPL") // pa live via Phi edge; pb NOT live on left!
		f2.SetBlock(eL, lir.BlockPlain, nil, []ssa.BlockID{eJoin})

		spR := f2.AddValue(eR, lir.OpCall, void2, 0, "rt.SPR") // pb live via Phi edge; pa NOT live on right!
		f2.SetBlock(eR, lir.BlockPlain, nil, []ssa.BlockID{eJoin})

		phi := f2.AddValue(eJoin, lir.OpPhi, ptr2, 0, "", pa2, pb)
		f2.SetBlock(eJoin, lir.BlockPlain, nil, []ssa.BlockID{eBody})

		spBody := f2.AddValue(eBody, lir.OpCall, void2, 0, "rt.SPBody") // phi + pc both live across loop!
		vPhi := f2.AddValue(eBody, lir.OpLoad, i64_2, 0, "", phi)
		f2.SetBlock(eBody, lir.BlockIf, []ssa.ValueID{cnd}, []ssa.BlockID{eBody, eEnd})

		vC := f2.AddValue(eEnd, lir.OpLoad, i64_2, 0, "", pc)
		sum := f2.AddValue(eEnd, lir.OpIAdd, i64_2, 0, "", vPhi, vC)
		f2.SetBlock(eEnd, lir.BlockRet, []ssa.ValueID{sum}, nil)

		if err := cgu2.Verify(); err != nil {
			t.Fatalf("CGU2.Verify: %v", err)
		}

		in := liveness.RootInput{
			GCRoots: map[ssa.ValueID]bool{pa: true, pb: true, pc: true, phi: true},
			BaseOf: map[ssa.ValueID]ssa.ValueID{
				pa1: pa,
				pa2: pa1, // 2-hop BaseOf chain pa2 -> pa1 -> pa
			},
			Safepoints: map[ssa.ValueID]bool{spL: true, spR: true, spBody: true},
		}
		plan, err := liveness.Analyze(f2, in, gc.ProfilePrecise.Caps())
		if err != nil {
			t.Fatalf("Analyze(DiamondJoinLoop): %v", err)
		}
		want := independentOracle(f2, in)
		if err := verifyPlanIndependently(plan, want); err != nil {
			t.Fatalf("DiamondJoinLoop verification failed: %v", err)
		}
		// Spot-check Phi incoming-edge precision:
		// spL needs {pa, pc} (NOT pb); spR needs {pb, pc} (NOT pa); spBody needs {phi, pc}.
		if !want[spL][pa] || want[spL][pb] || !want[spL][pc] {
			t.Fatalf("unexpected spL expected roots: %v", want[spL])
		}
		if want[spR][pa] || !want[spR][pb] || !want[spR][pc] {
			t.Fatalf("unexpected spR expected roots: %v", want[spR])
		}
		if !want[spBody][phi] || !want[spBody][pc] {
			t.Fatalf("unexpected spBody expected roots: %v", want[spBody])
		}
	})
}

// TestFormalFullAnalyzeAcross4096And4097Boundary exercises the FULL liveness.Analyze
// pipeline (not just assignSlots) at BOTH sides of the 4,096 canonical-root threshold:
//   - n = 4096: dense interference-graph coloring path (disjoint roots reuse slots)
//   - n = 4097: linear distinct-slot fallback path (disjoint roots get distinct slots)
//
// In both cases we include:
//   - One pair of simultaneously live roots at sp1 (must get distinct slots), AND
//   - One pair of disjoint-lifetime roots (rA live only at sp1, rB live only at sp2).
//
// Both outputs are verified against the independent oracle and verifyPlanIndependently.
func TestFormalFullAnalyzeAcross4096And4097Boundary(t *testing.T) {
	for _, nRoots := range []int{4096, 4097} {
		t.Run(fmt.Sprintf("CanonicalRoots_%d", nRoots), func(t *testing.T) {
			cgu2 := lir.NewCGU("formal.threshold2", 8)
			ptr2 := cgu2.AddType(lir.PhysPtr, 8, 8)
			void2 := cgu2.AddType(lir.PhysVoid, 0, 1)
			i64_2 := cgu2.AddType(lir.PhysI64, 8, 8)

			f2 := cgu2.AddFunc(lir.FuncSpec{
				Sym: "formal.BigRootSetExact",
				Sig: lir.FuncSig{Results: []lir.TypeID{i64_2}},
			})
			blk := f2.AddBlock()
			gcRoots2 := make(map[ssa.ValueID]bool, nRoots)
			var rSim1, rSim2, rDisjB ssa.ValueID
			for i := range nRoots - 1 {
				r := f2.AddValue(blk, lir.OpCall, ptr2, 0, "runtime.NewObj")
				gcRoots2[r] = true
				if i == 0 {
					rSim1 = r
				}
				if i == 1 {
					rSim2 = r
				}
			}
			sp1 := f2.AddValue(blk, lir.OpCall, void2, 0, "runtime.SP1")
			// Use rSim1 and rSim2 right after sp1 (both dead before sp2!).
			v1 := f2.AddValue(blk, lir.OpLoad, i64_2, 0, "", rSim1)
			v2 := f2.AddValue(blk, lir.OpLoad, i64_2, 0, "", rSim2)
			sum1 := f2.AddValue(blk, lir.OpIAdd, i64_2, 0, "", v1, v2)

			// Define the nRoots-th canonical root AFTER sp1 so its lifetime is
			// strictly disjoint from rSim1 and rSim2!
			rDisjB = f2.AddValue(blk, lir.OpCall, ptr2, 0, "runtime.NewObjAfter")
			gcRoots2[rDisjB] = true

			sp2 := f2.AddValue(blk, lir.OpCall, void2, 0, "runtime.SP2")
			v3 := f2.AddValue(blk, lir.OpLoad, i64_2, 0, "", rDisjB)
			total := f2.AddValue(blk, lir.OpIAdd, i64_2, 0, "", sum1, v3)
			f2.SetBlock(blk, lir.BlockRet, []ssa.ValueID{total}, nil)

			if err := cgu2.Verify(); err != nil {
				t.Fatalf("CGU.Verify: %v", err)
			}

			in := liveness.RootInput{
				GCRoots:    gcRoots2,
				Safepoints: map[ssa.ValueID]bool{sp1: true, sp2: true},
			}
			plan, err := liveness.Analyze(f2, in, gc.ProfilePrecise.Caps())
			if err != nil {
				t.Fatalf("Analyze(%d roots): %v", nRoots, err)
			}

			// Expected live sets directly from construction (also cross-checked with oracle):
			expected := independentOracle(f2, in)
			if err := verifyPlanIndependently(plan, expected); err != nil {
				t.Fatalf("verifyPlanIndependently(%d roots) failed: %v", nRoots, err)
			}

			// Verify both strategies' distinguishing behavior:
			if plan.ValueSlot[rSim1] == plan.ValueSlot[rSim2] {
				t.Fatalf("simultaneously live roots rSim1 and rSim2 collided at slot %d", plan.ValueSlot[rSim1])
			}
			if nRoots == 4096 {
				// Coloring path MUST reuse one of the 2 slots for disjoint rDisjB.
				if plan.ShadowSlots != 2 {
					t.Fatalf("n=4096 dense coloring expected ShadowSlots=2 (reuse), got %d", plan.ShadowSlots)
				}
			} else {
				// Linear fallback path assigns 3 distinct slots without building O(R^2) matrix.
				if plan.ShadowSlots != 3 {
					t.Fatalf("n=4097 linear fallback expected ShadowSlots=3, got %d", plan.ShadowSlots)
				}
			}
		})
	}
}

// TestFormalPlanCheckerRejectsMutants verifies Criterion #2: the independent
// Plan checker MUST catch and report all three classes of invalid Plans:
//  1. Missing live root
//  2. Same-safepoint slot collision
//  3. LivePtrs bitmap vs Bindings mismatch
func TestFormalPlanCheckerRejectsMutants(t *testing.T) {
	cgu := lir.NewCGU("formal.mutants", 8)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "formal.TwoLive",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := f.AddBlock()
	p1 := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
	p2 := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
	sp := f.AddValue(b0, lir.OpCall, voidT, 0, "runtime.SP")
	v1 := f.AddValue(b0, lir.OpLoad, i64, 0, "", p1)
	v2 := f.AddValue(b0, lir.OpLoad, i64, 0, "", p2)
	sum := f.AddValue(b0, lir.OpIAdd, i64, 0, "", v1, v2)
	f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sum}, nil)

	in := liveness.RootInput{
		GCRoots:    map[ssa.ValueID]bool{p1: true, p2: true},
		Safepoints: map[ssa.ValueID]bool{sp: true},
	}
	goodPlan, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	expected := independentOracle(f, in)
	if err := verifyPlanIndependently(goodPlan, expected); err != nil {
		t.Fatalf("baseline goodPlan rejected: %v", err)
	}

	clonePlan := func(src *liveness.Plan) *liveness.Plan {
		dst := &liveness.Plan{
			ShadowSlots: src.ShadowSlots,
			ValueSlot:   maps.Clone(src.ValueSlot),
			Maps:        make(map[ssa.ValueID]liveness.StackMap, len(src.Maps)),
		}
		for k, sm := range src.Maps {
			bv := bitvec.New(sm.LivePtrs.N)
			bv.Copy(sm.LivePtrs)
			dst.Maps[k] = liveness.StackMap{
				LivePtrs: bv,
				Bindings: slices.Clone(sm.Bindings),
			}
		}
		return dst
	}

	t.Run("Mutant_MissingRoot", func(t *testing.T) {
		m := clonePlan(goodPlan)
		sm := m.Maps[sp]
		sm.Bindings = sm.Bindings[:1]
		sm.LivePtrs.Unset(1)
		m.Maps[sp] = sm
		if err := verifyPlanIndependently(m, expected); err == nil {
			t.Fatal("checker failed to reject mutant with missing live root")
		}
	})

	t.Run("Mutant_SameSafepointSlotCollision", func(t *testing.T) {
		m := clonePlan(goodPlan)
		m.ValueSlot[p1] = 0
		m.ValueSlot[p2] = 0
		sm := m.Maps[sp]
		sm.Bindings = []liveness.SlotBinding{{Slot: 0, Value: p1}, {Slot: 0, Value: p2}}
		sm.LivePtrs.Unset(1)
		m.Maps[sp] = sm
		if err := verifyPlanIndependently(m, expected); err == nil {
			t.Fatal("checker failed to reject mutant with same-safepoint slot collision")
		}
	})

	t.Run("Mutant_BitmapBindingsMismatch", func(t *testing.T) {
		m := clonePlan(goodPlan)
		sm := m.Maps[sp]
		sm.LivePtrs.Unset(0) // Bindings still claim slot 0 is live, bitmap says 0!
		m.Maps[sp] = sm
		if err := verifyPlanIndependently(m, expected); err == nil {
			t.Fatal("checker failed to reject mutant with bitmap-vs-bindings mismatch")
		}
	})
}
