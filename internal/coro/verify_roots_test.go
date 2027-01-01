package coro

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildCoroRootTestFunc(t *testing.T, sym string) (*goir.Package, goir.Func, *ipa.ProgramFacts, ssa.ValueID, ssa.ValueID) {
	t.Helper()
	pkg := goir.NewPackage("example.com/cororoot", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	pi64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, pi64, pi64, i64}, []goir.TypeID{i64}, 0, false)

	fb := pkg.NewFuncBuilder(sym, sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch, pA, pB, sc := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)

	// Site 1: pA, pB, and scalar sc are all live across recv1.
	r1, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	vA, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, pA)
	// Site 2: only pB, vA, r1, sc live across recv2 (pA is dead here).
	r2, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	vB, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, pB)
	s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r1[0].ID(), vA[0].ID())
	s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r2[0].ID(), vB[0].ID())
	s3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), s2.ID())
	out := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s3.ID(), sc)
	b0.Set(goir.Ret(out.ID()))
	fn := pkg.AddFunc(fb)

	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/cororoot",
		Funcs:   []goir.FuncSummary{{Sym: sym, IsRoot: true, LocalSuspend: true}},
	}}, ipa.PlanOptions{EntryID: "example.com/cororoot"})
	return pkg, fn, facts, pA, pB
}

func TestFormalCoroShadowFrameGCRootVerifierAndBugInjection(t *testing.T) {
	t.Parallel()

	t.Run("PositiveDualBodySingleBodyAndDStack", func(t *testing.T) {
		t.Parallel()
		pkg, _, facts, _, _ := buildCoroRootTestFunc(t, "example.com/cororoot.Dual")
		layouts := make(map[string]*FrameLayout)
		out, err := Lower(pkg, facts, Options{Mode: ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("dual-body coro.Lower failed: %v", err)
		}
		if err := VerifyLoweredCoroRoots(out, "example.com/cororoot.Dual", layouts["example.com/cororoot.Dual"]); err != nil {
			t.Fatalf("dual-body VerifyLoweredCoroRoots failed: %v", err)
		}

		// Single-body lowering (-Oz) must also pass every root invariant.
		sbLayouts := make(map[string]*FrameLayout)
		sbOut, err := Lower(pkg, facts, Options{Mode: ModeStackless, OptimizeSize: true, Layouts: sbLayouts})
		if err != nil {
			t.Fatalf("single-body coro.Lower failed: %v", err)
		}
		flSB := sbLayouts["example.com/cororoot.Dual"]
		if flSB == nil || !flSB.IsSingleBody() {
			t.Fatalf("expected single-body lowering under OptimizeSize, got %v", flSB)
		}
		if err := VerifyLoweredCoroRoots(sbOut, "example.com/cororoot.Dual", flSB); err != nil {
			t.Fatalf("single-body VerifyLoweredCoroRoots failed: %v", err)
		}

		// Cross-suspend dstack allocation must also pass dstack + anchor root verification.
		dp := goir.NewPackage("example.com/corodstack", 8, 8)
		i64 := dp.AddBasicType(goir.TypeInt64)
		pi64 := dp.AddPointerType(i64)
		ppi64 := dp.AddPointerType(pi64)
		uptr := dp.AddBasicType(goir.TypeUnsafePtr)
		sig := dp.AddFuncType([]goir.TypeID{uptr, pi64}, []goir.TypeID{i64}, 0, false)
		fb := dp.NewFuncBuilder("example.com/corodstack.WithDStack", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		box, m1 := b0.AddMemOp(goir.OpHeapAlloc, m0, 0, 0, pi64, []goir.TypeID{ppi64})
		box[0].Arg(0).AddFlags(goir.FlagCrossSuspend)
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, box[0].ID(), fb.Param(1))
		_, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		ptrLoaded, m4 := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{pi64}, box[0].ID())
		v2, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, ptrLoaded[0].ID())
		b0.Set(goir.Ret(v2[0].ID()))
		dp.AddFunc(fb)

		dFacts := ipa.Analyze([]*goir.RawSummary{{
			PkgPath: "example.com/corodstack",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/corodstack.WithDStack", IsRoot: true, LocalSuspend: true}},
		}}, ipa.PlanOptions{EntryID: "example.com/corodstack"})
		dLayouts := make(map[string]*FrameLayout)
		dOut, err := Lower(dp, dFacts, Options{Mode: ModeStackless, Layouts: dLayouts})
		if err != nil {
			t.Fatalf("dstack coro.Lower failed: %v", err)
		}
		dfl := dLayouts["example.com/corodstack.WithDStack"]
		if dfl == nil || !dfl.hasDStackAnchor {
			t.Fatalf("expected dstack anchor on FrameLayout, got %+v", dfl)
		}
		if err := VerifyLoweredCoroRoots(dOut, "example.com/corodstack.WithDStack", dfl); err != nil {
			t.Fatalf("dstack VerifyLoweredCoroRoots failed: %v", err)
		}
	})

	t.Run("BugInject_DroppedLivePointer", func(t *testing.T) {
		t.Parallel()
		pkg, fn, facts, pA, _ := buildCoroRootTestFunc(t, "example.com/cororoot.DropPtr")
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		// Inject bug: drop live pointer pA from site 0 LiveAcross.
		var pruned []ssa.ValueID
		for _, v := range plan.layout.Sites[0].LiveAcross {
			if v != pA {
				pruned = append(pruned, v)
			}
		}
		plan.layout.Sites[0].LiveAcross = pruned
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "dropped") {
			t.Fatalf("expected dropped live pointer error, got: %v", err)
		}
	})

	t.Run("BugInject_PointerAliasedIntoScalarSlot", func(t *testing.T) {
		t.Parallel()
		pkg, fn, facts, pA, _ := buildCoroRootTestFunc(t, "example.com/cororoot.AliasScalar")
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		// Inject bug: flip pA's slot to hasPtr=false (conflicting scalar slot).
		slotIdx := plan.valToSlot[pA]
		plan.layout.Slots[slotIdx].hasPtr = false
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "aliased with value") {
			t.Fatalf("expected scalar-slot alias error, got: %v", err)
		}
	})

	t.Run("BugInject_PtrBitmapBitCleared", func(t *testing.T) {
		t.Parallel()
		pkg, fn, facts, pA, _ := buildCoroRootTestFunc(t, "example.com/cororoot.ClearBit")
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		slotIdx := plan.valToSlot[pA]
		word := int(plan.layout.Slots[slotIdx].Offset / plan.layout.ABI.WordSize)
		plan.layout.PtrBitmap[word/8] &^= 1 << uint(word%8)
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "missing from PtrData") {
			t.Fatalf("expected missing PtrBitmap bit error, got: %v", err)
		}
	})

	t.Run("BugInject_LivePtrInDeadPtrSlot", func(t *testing.T) {
		t.Parallel()
		pkg, fn, facts, pA, _ := buildCoroRootTestFunc(t, "example.com/cororoot.DeadLive")
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		slotIdx := plan.valToSlot[pA]
		plan.layout.Sites[0].DeadPtrSlot = append(plan.layout.Sites[0].DeadPtrSlot, int32(slotIdx))
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "zeroes live pointer") {
			t.Fatalf("expected DeadPtrSlot live collision error, got: %v", err)
		}
	})

	t.Run("BugInject_CoLivePointersCollideOnSameSlot", func(t *testing.T) {
		t.Parallel()
		pkg, fn, facts, pA, pB := buildCoroRootTestFunc(t, "example.com/cororoot.Collide")
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		slotA := plan.valToSlot[pA]
		slotB := plan.valToSlot[pB]
		plan.valToSlot[pB] = slotA
		plan.layout.Slots[slotA].Values = append(plan.layout.Slots[slotA].Values, pB)
		plan.layout.Slots[slotB].Values = nil
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "collide on slot") {
			t.Fatalf("expected co-live slot collision error, got: %v", err)
		}
	})

	t.Run("BugInject_IncompatibleCompositePointerSlotLayouts", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/corocomp", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		stA := pkg.AddStructType("example.com/corocomp.A", []goir.FieldDesc{
			{Name: "p", TypeID: pi64},
			{Name: "n", TypeID: i64},
		})
		stB := pkg.AddStructType("example.com/corocomp.B", []goir.FieldDesc{
			{Name: "n", TypeID: i64},
			{Name: "p", TypeID: pi64},
		})
		sig := pkg.AddFuncType([]goir.TypeID{uptr, stA, stB}, []goir.TypeID{i64}, 0, false)
		fb := pkg.NewFuncBuilder("example.com/corocomp.Mix", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch, a, b := fb.Param(0), fb.Param(1), fb.Param(2)
		_, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		aPtr := b0.AddOp(goir.OpSelectN, pi64, ssa.NoValue, 0, 0, 0, a)
		va, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, aPtr.ID())
		_, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		bPtr := b0.AddOp(goir.OpSelectN, pi64, ssa.NoValue, 1, 0, 0, b)
		vb, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, bPtr.ID())
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, va[0].ID(), vb[0].ID())
		b0.Set(goir.Ret(sum.ID()))
		fn := pkg.AddFunc(fb)

		facts := ipa.Analyze([]*goir.RawSummary{{
			PkgPath: "example.com/corocomp",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/corocomp.Mix", IsRoot: true, LocalSuspend: true}},
		}}, ipa.PlanOptions{EntryID: "example.com/corocomp"})
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		// Inject bug: alias stB (ptr @ word 1) into stA's slot (ptr @ word 0).
		slotA := plan.valToSlot[a]
		slotB := plan.valToSlot[b]
		plan.valToSlot[b] = slotA
		plan.layout.Slots[slotA].Values = append(plan.layout.Slots[slotA].Values, b)
		plan.layout.Slots[slotB].Values = nil
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "incompatible pointer layouts") {
			t.Fatalf("expected incompatible composite pointer layout error, got: %v", err)
		}
	})

	t.Run("BugInject_MissingDStackPopOnReturn", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/corodspop", 8, 8)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		u64 := pkg.AddBasicType(goir.TypeUint64)
		uptrInt := pkg.AddBasicType(goir.TypeUintptr)
		sig := pkg.AddFuncType(nil, nil, 0, false)

		fb := pkg.NewFuncBuilder("example.com/corodspop.MissingPop", sig)
		b0 := fb.NewBlock()
		symPush := pkg.AddSymbol(SymRuntimeDStackPush)
		sz := b0.AddConstInt(uptrInt, 16)
		bm := b0.AddConstInt(u64, 1)
		_, _ = b0.AddCall(fb.InitMem(), symPush, []goir.TypeID{uptr}, sz.ID(), bm.ID())
		b0.Set(goir.Ret())
		fn := pkg.AddFunc(fb)

		if err := VerifyDStackFunc(pkg, fn, nil); err == nil || !strings.Contains(err.Error(), "missing dstackPop") {
			t.Fatalf("expected missing dstackPop error, got: %v", err)
		}
	})

	t.Run("BugInject_RematUnrootedBaseAndMetaDrift", func(t *testing.T) {
		t.Parallel()
		pkg := goir.NewPackage("example.com/cororemat", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		pi64 := pkg.AddPointerType(i64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		stT := pkg.AddStructType("example.com/cororemat.Pair", []goir.FieldDesc{
			{Name: "a", TypeID: i64},
			{Name: "b", TypeID: i64},
		})
		pStT := pkg.AddPointerType(stT)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, pStT}, []goir.TypeID{i64}, 0, false)
		fb := pkg.NewFuncBuilder("example.com/cororemat.RematField", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch, base := fb.Param(0), fb.Param(1)
		fa := b0.AddOp(goir.OpFieldAddr, pi64, ssa.NoValue, 1, 0, 0, base)
		_, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		v, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fa.ID())
		b0.Set(goir.Ret(v[0].ID()))
		fn := pkg.AddFunc(fb)

		facts := ipa.Analyze([]*goir.RawSummary{{
			PkgPath: "example.com/cororemat",
			Funcs:   []goir.FuncSummary{{Sym: "example.com/cororemat.RematField", IsRoot: true, LocalSuspend: true}},
		}}, ipa.PlanOptions{EntryID: "example.com/cororemat"})
		plan, err := analyzeFunc(pkg, fn, facts, Options{Mode: ModeStackless}, nil)
		if err != nil || plan == nil {
			t.Fatalf("analyzeFunc: %v", err)
		}
		// Inject bug: mark fa rematerializable while dropping its base GC pointer from LiveAcross!
		plan.sites[0].rematValues = []ssa.ValueID{fa.ID()}
		plan.layout.Sites[0].LiveAcross = nil
		if err := verifyPlanGCRoots(pkg, fn, plan); err == nil || !strings.Contains(err.Error(), "unrooted input") {
			t.Fatalf("expected remat unrooted base error, got: %v", err)
		}

		// Lower cleanly, then inject CoroFrameMeta PtrData drift.
		layouts := make(map[string]*FrameLayout)
		out, err := Lower(pkg, facts, Options{Mode: ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("coro.Lower: %v", err)
		}
		fl := layouts["example.com/cororemat.RematField"]
		flBad := *fl
		flBad.PtrData = fl.ABI.WordSize // truncated!
		if err := VerifyLoweredCoroRoots(out, "example.com/cororemat.RematField", &flBad); err == nil || !strings.Contains(err.Error(), "drifted") {
			t.Fatalf("expected CoroFrameMeta drift error, got: %v", err)
		}
	})
}
