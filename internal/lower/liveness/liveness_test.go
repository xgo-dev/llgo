package liveness_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestTwoPhysPtrParamsOneGCRootAcrossSafepoint directly verifies the Stage 6
// lower -> liveness boundary:
//   - Two OpParam <PhysPtr> values (pHeap and pRawC) both cross the same safepoint.
//   - Only pHeap is marked as a traceable GC root (with interior pointer pField
//     mapped via BaseOf -> pHeap); pRawC is an external C pointer.
//   - Plan allocates exactly 1 shadow slot, binds slot 0 -> pHeap at the safepoint,
//     and excludes pRawC.
func TestTwoPhysPtrParamsOneGCRootAcrossSafepoint(t *testing.T) {
	cgu := lir.NewCGU("demo.gc", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.TwoPtrs",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := f.AddBlock()
	pHeap := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
	pRawC := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
	pField := f.AddValue(b0, lir.OpFieldPtr, ptrT, 8, "", pHeap) // interior pointer into pHeap
	sp := f.AddValue(b0, lir.OpCall, voidT, 0, "runtime.Safepoint")
	v1 := f.AddValue(b0, lir.OpLoad, i64, 0, "", pField)
	v2 := f.AddValue(b0, lir.OpLoad, i64, 0, "", pRawC)
	sum := f.AddValue(b0, lir.OpIAdd, i64, 0, "", v1, v2)
	f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{sum}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed: %v", err)
	}

	in := liveness.RootInput{
		GCRoots:    map[ssa.ValueID]bool{pHeap: true},
		BaseOf:     map[ssa.ValueID]ssa.ValueID{pField: pHeap},
		Safepoints: map[ssa.ValueID]bool{sp: true},
	}
	plan, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if plan.ShadowSlots != 1 {
		t.Fatalf("ShadowSlots = %d, want 1", plan.ShadowSlots)
	}
	if slot, ok := plan.ValueSlot[pHeap]; !ok || slot != 0 {
		t.Fatalf("ValueSlot[pHeap] = (%d, %v), want (0, true)", slot, ok)
	}
	if _, leaked := plan.ValueSlot[pRawC]; leaked {
		t.Fatal("raw C PhysPtr pRawC must NOT be assigned a GC shadow slot")
	}
	sm, ok := plan.Maps[sp]
	if !ok {
		t.Fatalf("missing StackMap for safepoint %s", sp)
	}
	if !sm.LivePtrs.Get(0) || len(sm.Bindings) != 1 || sm.Bindings[0] != (liveness.SlotBinding{Slot: 0, Value: pHeap}) {
		t.Fatalf("unexpected StackMap at %s: live0=%v bindings=%+v", sp, sm.LivePtrs.Get(0), sm.Bindings)
	}

	// Non-shadow-root GC profile (bdwgc / nogc) allocates 0 shadow slots.
	noPlan, err := liveness.Analyze(f, in, gc.ProfileBDWGC.Caps())
	if err != nil || noPlan.ShadowSlots != 0 || len(noPlan.Maps) != 0 {
		t.Fatalf("BDWGC profile should skip shadow roots, got slots=%d maps=%d err=%v", noPlan.ShadowSlots, len(noPlan.Maps), err)
	}
}

// TestKeepAliveAndNonOverlappingSlotReuse verifies:
//  1. Two Go heap PhysPtr params crossing safepoint sp1 where ONLY pKept has a
//     KeepAlive anchor past sp1 -> only pKept is rooted at sp1; dead pDead is omitted.
//  2. A second heap pointer pAfter allocated at sp1 and live only across sp2 reuses
//     slot 0 (non-overlapping lifetimes -> ShadowSlots == 1).
func TestKeepAliveAndNonOverlappingSlotReuse(t *testing.T) {
	cgu := lir.NewCGU("demo.keepalive", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.KeepAliveReuse",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := f.AddBlock()
	pKept := f.AddValue(b0, lir.OpParam, ptrT, 0, "")
	pDead := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
	sp1 := f.AddValue(b0, lir.OpCall, ptrT, 0, "runtime.Alloc") // defines pAfter (also a safepoint)
	sp2 := f.AddValue(b0, lir.OpCall, voidT, 0, "runtime.Safepoint2")
	res := f.AddValue(b0, lir.OpLoad, i64, 0, "", sp1) // uses pAfter after sp2
	f.SetBlock(b0, lir.BlockRet, []ssa.ValueID{res}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed: %v", err)
	}

	in := liveness.RootInput{
		GCRoots: map[ssa.ValueID]bool{
			pKept: true,
			pDead: true,
			sp1:   true, // newly allocated Go pointer returned by sp1
		},
		Safepoints: map[ssa.ValueID]bool{
			sp1: true,
			sp2: true,
		},
		KeepAlives: map[ssa.ValueID][]ssa.ValueID{
			// Anchor KeepAlive(pKept) directly at sp1 (e.g. //go:uintptrescapes C call).
			// pKept is dead after sp1, so sp1's return value (sp1) can reuse slot 0 at sp2!
			sp1: {pKept},
		},
	}

	plan, err := liveness.Analyze(f, in, gc.ProfilePrecise.Caps())
	if err != nil {
		t.Fatalf("Analyze failed: %v", err)
	}
	if plan.ShadowSlots != 1 {
		t.Fatalf("non-overlapping roots should reuse slot 0 (ShadowSlots=1), got %d", plan.ShadowSlots)
	}
	if _, deadHasSlot := plan.ValueSlot[pDead]; deadHasSlot {
		t.Fatal("dead GC root pDead should not consume a shadow slot")
	}
	sm1 := plan.Maps[sp1]
	if len(sm1.Bindings) != 1 || sm1.Bindings[0] != (liveness.SlotBinding{Slot: 0, Value: pKept}) {
		t.Fatalf("sp1 bindings = %+v, want [{Slot:0 Value:%s}]", sm1.Bindings, pKept)
	}
	sm2 := plan.Maps[sp2]
	if len(sm2.Bindings) != 1 || sm2.Bindings[0] != (liveness.SlotBinding{Slot: 0, Value: sp1}) {
		t.Fatalf("sp2 bindings = %+v, want [{Slot:0 Value:%s}]", sm2.Bindings, sp1)
	}
}

// TestKeepAliveAndSafepointRejectPhiAnchor verifies that anchoring KeepAlives
// or Safepoints on an OpPhi returns an explicit error instead of silently
// dropping the GC root and returning an incomplete Plan.
func TestKeepAliveAndSafepointRejectPhiAnchor(t *testing.T) {
	cgu := lir.NewCGU("demo.phi_anchor", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1 := cgu.AddType(lir.PhysI1, 1, 1)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)

	f := cgu.AddFunc(lir.FuncSpec{
		Sym: "demo.PhiAnchor",
		Sig: lir.FuncSig{
			Params:  []lir.ParamSpec{{TypeID: i1}, {TypeID: ptrT}},
			Results: []lir.TypeID{i64},
		},
	})
	b0 := f.AddBlock()
	bL := f.AddBlock()
	bR := f.AddBlock()
	bJoin := f.AddBlock()

	cond := f.AddValue(b0, lir.OpParam, i1, 0, "")
	p := f.AddValue(b0, lir.OpParam, ptrT, 1, "")
	sp := f.AddValue(b0, lir.OpCall, voidT, 0, "runtime.Safepoint")
	f.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bL, bR})
	c1 := f.AddValue(bL, lir.OpConstInt, i64, 1, "")
	f.SetBlock(bL, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	c2 := f.AddValue(bR, lir.OpConstInt, i64, 2, "")
	f.SetBlock(bR, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	phi := f.AddValue(bJoin, lir.OpPhi, i64, 0, "", c1, c2)
	f.SetBlock(bJoin, lir.BlockRet, []ssa.ValueID{phi}, nil)

	if err := cgu.Verify(); err != nil {
		t.Fatalf("CGU.Verify failed: %v", err)
	}

	_, err := liveness.Analyze(f, liveness.RootInput{
		GCRoots:    map[ssa.ValueID]bool{p: true},
		Safepoints: map[ssa.ValueID]bool{sp: true},
		KeepAlives: map[ssa.ValueID][]ssa.ValueID{phi: {p}},
	}, gc.ProfilePrecise.Caps())
	if err == nil {
		t.Fatal("liveness.Analyze must reject KeepAlives anchored on OpPhi instead of silently ignoring it")
	}

	_, err = liveness.Analyze(f, liveness.RootInput{
		GCRoots:    map[ssa.ValueID]bool{p: true},
		Safepoints: map[ssa.ValueID]bool{phi: true},
	}, gc.ProfilePrecise.Caps())
	if err == nil {
		t.Fatal("liveness.Analyze must reject Safepoints anchored on OpPhi")
	}
}
