package lower_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLowerShadowStackUnwindCleanupWithoutDefer(t *testing.T) {
	pkg := goir.NewPackage("example.com/shunwind", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("slow.MayPanic", voidSig)
	symMayPanic := pkg.AddSymbol("slow.MayPanic")

	sig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/shunwind.NoDeferWithRoot", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	p := fb.Param(0)
	_, m1 := b0.AddCall(m0, symMayPanic, nil)
	v, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
	b0.Set(goir.Ret(v[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/shunwind.NoDeferWithRoot")
	if err := verifyLIRShadowFrameBalance(fn, map[string]bool{"slow.MayPanic": true}); err != nil {
		t.Fatalf("shadow frame balance failed: %v", err)
	}
	foundCleanupLP := false
	foundResume := false
	foundInvoke := false
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke {
			foundInvoke = true
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			if v.Op == lir.OpLandingPad && v.HasFlag(lir.FlagCleanup) {
				foundCleanupLP = true
			}
			if v.Op == lir.OpResume {
				foundResume = true
			}
		}
	}
	if foundInvoke || foundCleanupLP || foundResume {
		t.Fatalf("non-deferring function must elide BlockInvoke/cleanup OpLandingPad/OpResume, got invoke=%v cleanup=%v resume=%v",
			foundInvoke, foundCleanupLP, foundResume)
	}
	if got := countCallSym(fn, "runtime.gcPush1"); got != 1 {
		t.Fatalf("expected 1 runtime.gcPush1, got %d", got)
	}
	if got := countCallSym(fn, "runtime.gcPop"); got != 1 {
		t.Fatalf("expected 1 runtime.gcPop (normal return only), got %d", got)
	}
}

func TestLowerWriteBarriersAndIfaceAssertSafepoint(t *testing.T) {
	pkg := goir.NewPackage("example.com/wbtest", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	ptrSliceT := pkg.AddSliceType(ptrI64)
	smallPairT := pkg.AddStructType("example.com/wbtest.SmallPair", []goir.FieldDesc{
		{Name: "A", TypeID: ptrI64},
		{Name: "B", TypeID: ptrI64},
	})
	ptrSmallPair := pkg.AddPointerType(smallPairT)
	bigWithPtrT := pkg.AddArrayType(ptrI64, 10) // 80B > 64B, HasPointers=true
	ptrBigWithPtr := pkg.AddPointerType(bigWithPtrT)
	voidMethodSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	ifaceT := pkg.AddInterfaceType("example.com/wbtest.Runner", []goir.MethodDesc{
		{Name: "Run", SigID: voidMethodSig},
	})
	fnT := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	symTarget := pkg.AddSymbol("example.com/wbtest.target")

	// 1. OpMakeClosure + OpSliceAppend (element + ellipsis) + OpStore (small & large pointer aggregates).
	sig := pkg.AddFuncType(
		[]goir.TypeID{ptrI64, ptrSliceT, ptrSliceT, ptrSmallPair, smallPairT, ptrBigWithPtr, bigWithPtrT},
		[]goir.TypeID{ptrSliceT},
		directive.CallConvGo, false,
	)
	fb := pkg.NewFuncBuilder("example.com/wbtest.Barriers", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	p, sl, other, dstSmall, valSmall, dstBig, valBig := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3), fb.Param(4), fb.Param(5), fb.Param(6)

	// Closure capturing a pointer on heap.
	_, m1 := b0.AddMemOp(goir.OpMakeClosure, m0, 0, symTarget, 0, []goir.TypeID{fnT}, p)
	// Element-wise slice append of a pointer.
	ap1, m2 := b0.AddMemOp(goir.OpSliceAppend, m1.ID(), 0, 0, 0, []goir.TypeID{ptrSliceT}, sl, p)
	// Ellipsis slice append of pointer slice (AuxInt=1).
	ap2, m3 := b0.AddMemOp(goir.OpSliceAppend, m2.ID(), 1, 0, 0, []goir.TypeID{ptrSliceT}, ap1[0].ID(), other)
	// Small pointer-bearing aggregate store (must emit BOTH pre and post gcWriteBarrierRange).
	_, m4 := b0.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, dstSmall, valSmall)
	// Large pointer-bearing aggregate store (must emit BOTH pre and post gcWriteBarrierRange).
	_, _ = b0.AddMemOp(goir.OpStore, m4.ID(), 0, 0, 0, nil, dstBig, valBig)
	b0.Set(goir.Ret(ap2[0].ID()))
	pkg.AddFunc(fb)

	// 2. Interface-to-interface type assertion: assertI2ITab must NOT be FlagNoUnwind and MUST root ifc.
	sigI := pkg.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{ifaceT}, directive.CallConvGo, false)
	fbI := pkg.NewFuncBuilder("example.com/wbtest.IfaceAssert", sigI)
	ib0 := fbI.NewBlock()
	im0 := fbI.InitMem()
	asserted, _ := ib0.AddMemOp(goir.OpTypeAssert, im0, 0, 0, ifaceT, []goir.TypeID{ifaceT}, fbI.Param(0))
	ib0.Set(goir.Ret(asserted[0].ID()))
	pkg.AddFunc(fbI)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	barFn := cgu.Func("example.com/wbtest.Barriers")
	// 1 write barrier for closure capture + 1 write barrier for element-wise slice append.
	if got := countCallSym(barFn, "runtime.gcWriteBarrier"); got != 2 {
		t.Fatalf("expected 2 runtime.gcWriteBarrier (closure + slice append elem), got %d", got)
	}
	// 2 for ellipsis append (pre+post) + 2 for small struct store (pre+post) + 2 for large array store (pre+post) = 6.
	if got := countCallSym(barFn, "runtime.gcWriteBarrierRange"); got != 6 {
		t.Fatalf("expected 6 runtime.gcWriteBarrierRange (pre+post on ellipsis append, small & large agg stores), got %d", got)
	}
	if err := verifyLIRShadowFrameBalance(barFn, map[string]bool{"runtime.growslice": true}); err != nil {
		t.Fatalf("Barriers shadow frame balance failed: %v", err)
	}
	// Verify ellipsis append rooted `other` (param 2, ptr slice) into a shadow frame slot before growslice.
	foundOtherRootStore := false
	for bi := range barFn.NumBlocks() {
		b := barFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := barFn.Value(b.ValueID(vi))
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				val := barFn.Value(v.ArgID(1))
				if val.Op == lir.OpSelectN && val.AuxInt == 0 && val.NumArgs() == 1 {
					base := barFn.Value(val.ArgID(0))
					if base.Op == lir.OpParam && base.AuxInt == 2 {
						foundOtherRootStore = true
					}
				}
			}
		}
	}
	if !foundOtherRootStore {
		t.Fatal("ellipsis append did not root other slice data pointer into GC shadow frame across growslice")
	}

	// Verify assertI2ITab is unwinding (NOT FlagNoUnwind) and shadow-frame balanced.
	ifFn := cgu.Func("example.com/wbtest.IfaceAssert")
	foundAssert := false
	for bi := range ifFn.NumBlocks() {
		b := ifFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := ifFn.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && v.AuxSym == "runtime.assertI2ITab" {
				foundAssert = true
				if v.HasFlag(lir.FlagNoUnwind) {
					t.Fatal("runtime.assertI2ITab allocates on heap and must NOT carry FlagNoUnwind")
				}
			}
		}
	}
	if !foundAssert {
		t.Fatal("missing runtime.assertI2ITab call")
	}
	if err := verifyLIRShadowFrameBalance(ifFn, map[string]bool{"runtime.assertI2ITab": true}); err != nil {
		t.Fatalf("IfaceAssert shadow frame balance failed: %v", err)
	}
}

func TestLowerDeferPreservesNamedReturnOnRecoverAndProtectsPanickingDefer(t *testing.T) {
	pkg := goir.NewPackage("example.com/defp0", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64T)
	deferSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/defp0.deferFirst", deferSig)
	pkg.NewFunc("example.com/defp0.deferSecondMayPanic", deferSig)
	symD1 := pkg.AddSymbol("example.com/defp0.deferFirst")
	symD2 := pkg.AddSymbol("example.com/defp0.deferSecondMayPanic")

	sig := pkg.AddFuncType([]goir.TypeID{i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/defp0.NamedReturnWithTwoDefers", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	// Entry-block named return slot (OpAlloc).
	retSlot := b0.AddOp(goir.OpAlloc, ptrI64, ssa.NoValue, 0, 0, i64T)
	_, m1 := b0.AddMemOp(goir.OpStore, m0, 0, 0, 0, nil, retSlot.ID(), fb.Param(0))
	_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symD1, 0, nil, retSlot.ID())
	_, m3 := b0.AddMemOp(goir.OpDeferPush, m2.ID(), 0, symD2, 0, nil, retSlot.ID())
	_, m4 := b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	retVal, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64T}, retSlot.ID())
	b0.Set(goir.Ret(retVal[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	fn := cgu.Func("example.com/defp0.NamedReturnWithTwoDefers")
	if err := verifyLIRShadowFrameBalance(fn, nil); err != nil {
		t.Fatalf("defer shadow balance failed: %v", err)
	}

	// 1. Every deferred call (both normal OpDeferRun and unwind drain) MUST be invoked via BlockInvoke.
	deferInvokeCount := 0
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke && b.NumControls() == 1 {
			c := fn.Value(b.Control(0))
			if c.AuxSym == "example.com/defp0.deferFirst" || c.AuxSym == "example.com/defp0.deferSecondMayPanic" {
				deferInvokeCount++
			}
		}
	}
	if deferInvokeCount != 4 {
		t.Fatalf("expected 4 BlockInvoke calls for 2 defers across normal + unwind drains, got %d", deferInvokeCount)
	}

	// 2. Recover return path (BlockRet reached after __llgo_eh_end_catch) MUST return OpLoad from named return slot, NOT OpConstZero!
	foundRecoverRet := false
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockIf || b.NumControls() != 1 {
			continue
		}
		cond := fn.Value(b.Control(0))
		if cond.Op == lir.OpCall && cond.AuxSym == "__llgo_eh_end_catch" {
			recBlk := fn.Block(b.Succ(0))
			if recBlk.Kind() != lir.BlockRet || recBlk.NumControls() != 1 {
				t.Fatalf("expected recover block to BlockRet 1 value, got %v (%d)", recBlk.Kind(), recBlk.NumControls())
			}
			rv := fn.Value(recBlk.Control(0))
			if rv.Op != lir.OpLoad {
				t.Fatalf("recover path clobbered named return value: expected OpLoad from slot, got %v", rv.Op)
			}
			foundRecoverRet = true
		}
	}
	if !foundRecoverRet {
		t.Fatal("missing __llgo_eh_end_catch recover return block")
	}
}

func TestLowerDeferRecoverNamedReturnIgnoresCapturedSameTypeLocal(t *testing.T) {
	src := `package defnamed

func NamedWithCapturedLocal() (n int) {
	m := 0
	defer func() {
		m++
		_ = recover()
	}()
	n = 77
	panic("boom")
}

func UnnamedWithCapturedLocal() int {
	m := 0
	defer func() {
		m++
		_ = recover()
	}()
	panic("boom")
}
`
	pkg := buildGoIRFromSource(t, "example.com/defnamed", src, nil, directive.ScopeUser)
	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// 1. NamedWithCapturedLocal: recover return MUST load from the slot storing 77 (n), NOT m.
	namedFn := cgu.Func("example.com/defnamed.NamedWithCapturedLocal")
	if namedFn == nil {
		t.Fatal("missing NamedWithCapturedLocal")
	}
	if err := verifyLIRShadowFrameBalance(namedFn, nil); err != nil {
		t.Fatalf("NamedWithCapturedLocal shadow balance failed: %v", err)
	}
	var slot77 ssa.ValueID
	for bi := range namedFn.NumBlocks() {
		b := namedFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := namedFn.Value(b.ValueID(vi))
			if v.Op == lir.OpStore && v.NumArgs() == 2 {
				val := namedFn.Value(v.ArgID(1))
				if val.Op == lir.OpConstInt && val.AuxInt == 77 {
					slot77 = v.ArgID(0)
				}
			}
		}
	}
	if slot77 == ssa.NoValue {
		t.Fatal("could not locate named result slot receiving store of 77")
	}
	foundNamedRec := false
	for bi := range namedFn.NumBlocks() {
		b := namedFn.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockIf || b.NumControls() != 1 {
			continue
		}
		cond := namedFn.Value(b.Control(0))
		if cond.Op == lir.OpCall && cond.AuxSym == "__llgo_eh_end_catch" {
			recBlk := namedFn.Block(b.Succ(0))
			if recBlk.Kind() != lir.BlockRet || recBlk.NumControls() != 1 {
				t.Fatalf("expected recover BlockRet(1), got %v (%d)", recBlk.Kind(), recBlk.NumControls())
			}
			rv := namedFn.Value(recBlk.Control(0))
			if rv.Op != lir.OpLoad || rv.NumArgs() < 1 || rv.ArgID(0) != slot77 {
				t.Fatalf("recover path returned %v (ptr=%s), want OpLoad from named result slot %s (not captured local m)",
					rv.Op, rv.ArgID(0), slot77)
			}
			foundNamedRec = true
		}
	}
	if !foundNamedRec {
		t.Fatal("missing __llgo_eh_end_catch recover block in NamedWithCapturedLocal")
	}

	// 2. UnnamedWithCapturedLocal: recover return MUST return 0 (OpConstZero), NOT captured local m.
	unnamedFn := cgu.Func("example.com/defnamed.UnnamedWithCapturedLocal")
	if unnamedFn == nil {
		t.Fatal("missing UnnamedWithCapturedLocal")
	}
	foundUnnamedRec := false
	for bi := range unnamedFn.NumBlocks() {
		b := unnamedFn.Block(ssa.BlockID(bi))
		if b.Kind() != lir.BlockIf || b.NumControls() != 1 {
			continue
		}
		cond := unnamedFn.Value(b.Control(0))
		if cond.Op == lir.OpCall && cond.AuxSym == "__llgo_eh_end_catch" {
			recBlk := unnamedFn.Block(b.Succ(0))
			if recBlk.Kind() != lir.BlockRet || recBlk.NumControls() != 1 {
				t.Fatalf("expected recover BlockRet(1), got %v (%d)", recBlk.Kind(), recBlk.NumControls())
			}
			rv := unnamedFn.Value(recBlk.Control(0))
			if rv.Op != lir.OpConstZero {
				t.Fatalf("unnamed result recover path must return OpConstZero (not captured local m), got %v", rv.Op)
			}
			foundUnnamedRec = true
		}
	}
	if !foundUnnamedRec {
		t.Fatal("missing __llgo_eh_end_catch recover block in UnnamedWithCapturedLocal")
	}
}

func TestLowerShadowStackWithDeferRoutesNonSafepointUnwindToDeferDrain(t *testing.T) {
	pkg := goir.NewPackage("example.com/shdefer", 8, 8)
	i64T := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64T)
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/shdefer.onDefer", voidSig)
	pkg.NewFunc("slow.Alloc", voidSig)
	symDefer := pkg.AddSymbol("example.com/shdefer.onDefer")
	symAlloc := pkg.AddSymbol("slow.Alloc")

	// Case 1: Entry-block shadow region (pushBlock == b0, deferDrainBlk inside region).
	// Has defer + live GC root across slow.Alloc + non-safepoint runtime.checkBounds.
	sig1 := pkg.AddFuncType([]goir.TypeID{ptrI64, i64T, i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("example.com/shdefer.EntryShadowWithDefer", sig1)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	p, idx, lim := fb1.Param(0), fb1.Param(1), fb1.Param(2)
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symDefer, 0, nil)
	_, m2 := b0.AddMemOp(goir.OpBoundsCheck, m1.ID(), 0, 0, 0, nil, idx, lim)
	_, m3 := b0.AddCall(m2.ID(), symAlloc, nil)
	loaded, m4 := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64T}, p)
	_, _ = b0.AddMemOp(goir.OpDeferRun, m4.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret(loaded[0].ID()))
	pkg.AddFunc(fb1)

	// Case 2: Cold-branch shrink-wrapped shadow region (pushBlock == bCold,
	// deferDrainBlk is OUTSIDE inRegion because bHot also runs OpDeferRun).
	sig2 := pkg.AddFuncType([]goir.TypeID{boolT, ptrI64, i64T, i64T}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("example.com/shdefer.ColdShadowWithDefer", sig2)
	cb0 := fb2.NewBlock()
	cHot := fb2.NewBlock()
	cCold := fb2.NewBlock()
	cm0 := fb2.InitMem()
	cond, cp, cidx, clim := fb2.Param(0), fb2.Param(1), fb2.Param(2), fb2.Param(3)
	_, cm1 := cb0.AddMemOp(goir.OpDeferPush, cm0, 0, symDefer, 0, nil)
	cb0.Set(goir.If(cond, cCold.BlockID(), cHot.BlockID()))

	// Hot path: no safepoints or shadow roots, runs defer and returns 0.
	_, _ = cHot.AddMemOp(goir.OpDeferRun, cm1.ID(), 0, 0, 0, nil)
	cZero := cHot.AddConstInt(i64T, 0)
	cHot.Set(goir.Ret(cZero.ID()))

	// Cold path: pushes shadow frame, runs non-safepoint OpBoundsCheck + safepoint slow.Alloc.
	_, cm2 := cCold.AddMemOp(goir.OpBoundsCheck, cm1.ID(), 0, 0, 0, nil, cidx, clim)
	_, cm3 := cCold.AddCall(cm2.ID(), symAlloc, nil)
	cLoaded, cm4 := cCold.AddMemOp(goir.OpLoad, cm3.ID(), 0, 0, 0, []goir.TypeID{i64T}, cp)
	_, _ = cCold.AddMemOp(goir.OpDeferRun, cm4.ID(), 0, 0, 0, nil)
	cCold.Set(goir.Ret(cLoaded[0].ID()))
	pkg.AddFunc(fb2)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	for _, sym := range []string{
		"example.com/shdefer.EntryShadowWithDefer",
		"example.com/shdefer.ColdShadowWithDefer",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if err := verifyLIRShadowFrameBalance(fn, map[string]bool{"slow.Alloc": true}); err != nil {
			t.Fatalf("%s shadow balance failed: %v", sym, err)
		}
		// Must NOT emit any FlagCleanup landingpad skipping defers.
		foundBoundsInvoke := false
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op == lir.OpLandingPad && v.HasFlag(lir.FlagCleanup) {
					t.Fatalf("%s emitted FlagCleanup landingpad that skips defers", sym)
				}
			}
			if b.Kind() == lir.BlockInvoke && b.NumControls() == 1 && fn.Value(b.Control(0)).AuxSym == "runtime.checkBounds" {
				foundBoundsInvoke = true
				lpad := fn.Block(b.Succ(1))
				if lpad.Kind() != lir.BlockPlain || lpad.NumSuccs() != 1 {
					t.Fatalf("%s checkBounds unwind landingpad must route via BlockPlain to defer drain, got %v", sym, lpad.Kind())
				}
				hasEnter := false
				for vi := range lpad.NumValues() {
					v := fn.Value(lpad.ValueID(vi))
					if v.Op == lir.OpCall && v.AuxSym == "__llgo_eh_enter_lpad" {
						hasEnter = true
					}
				}
				if !hasEnter {
					t.Fatalf("%s checkBounds unwind landingpad missing __llgo_eh_enter_lpad", sym)
				}
			}
		}
		if !foundBoundsInvoke {
			t.Fatalf("%s missing BlockInvoke wrapper on runtime.checkBounds", sym)
		}
	}
}
