package coro_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func assertLIRFuncHasUnwindDeferHandler(t *testing.T, cgu *lir.CGU, fnSym, unwindCallee string) {
	t.Helper()
	var fn *lir.Func
	for _, f := range cgu.Funcs {
		if f.Spec.Sym == fnSym {
			fn = f
			break
		}
	}
	if fn == nil {
		t.Fatalf("missing LIR function %s in CGU", fnSym)
	}
	var hasInvoke, hasLPad, hasEnterLpad, hasEndCatch, hasResume, hasUnwindCall bool
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		if b.Kind() == lir.BlockInvoke {
			hasInvoke = true
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpLandingPad:
				hasLPad = true
			case lir.OpResume:
				hasResume = true
			case lir.OpCall:
				switch v.AuxSym {
				case "__llgo_eh_enter_lpad":
					hasEnterLpad = true
				case "__llgo_eh_end_catch":
					hasEndCatch = true
				case unwindCallee:
					hasUnwindCall = true
				}
			}
		}
	}
	if !hasInvoke || !hasLPad || !hasEnterLpad || !hasEndCatch || !hasResume || !hasUnwindCall {
		t.Fatalf("LIR %s missing unwind defer machinery (invoke=%v lpad=%v enter=%v endCatch=%v resume=%v unwindCall(%s)=%v)",
			fnSym, hasInvoke, hasLPad, hasEnterLpad, hasEndCatch, hasResume, unwindCallee, hasUnwindCall)
	}
}

// TestLowerSuspendingDeferPanicUnwindEndToEnd verifies that desugaring defers
// in a suspending function preserves Stage 6 unwind/panic defer draining on BOTH
// pkg.F (initial call) and pkg.F$resume (resumed call), including:
//   - Normal return across suspend AND panic after resume (with recover-capable EH).
//   - Panic-only suspending functions with OpDeferPush and BlockExit (no OpDeferRun).
//   - Multi-defer nested-panic protection inside $deferUnwind.
//   - Full Stage 5 coro.Lower -> Stage 6 lower.Run -> cgu.Verify() validation.
func TestLowerSuspendingDeferPanicUnwindEndToEnd(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	anyT := pkg.AddInterfaceType("", nil)

	cleanSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.CleanA", cleanSig)
	pkg.NewFunc("demo.CleanB", cleanSig)
	symCleanA := pkg.AddSymbol("demo.CleanA")
	symCleanB := pkg.AddSymbol("demo.CleanB")

	mayPanicSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.MayPanic", mayPanicSig)
	symMayPanic := pkg.AddSymbol("demo.MayPanic")

	// 1. Mixed normal return + panic branch across suspend with two defers.
	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, ptrI64, anyT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.DeferSuspendOrPanic", fnSig)
	b0 := fb.NewBlock()
	bPanic := fb.NewBlock()
	bRet := fb.NewBlock()
	ch, doPanic, p, payload := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3)

	_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symCleanA, 0, nil, p)
	_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symCleanB, 0, nil, p)
	recvRes, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	b0.Set(goir.If(doPanic, bPanic.BlockID(), bRet.BlockID()))

	_, mCall := bPanic.AddCall(m3.ID(), symMayPanic, nil)
	_ = mCall
	bPanic.Set(goir.Exit(payload))

	_, _ = bRet.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	bRet.Set(goir.Ret(recvRes[0].ID()))
	pkg.AddFunc(fb)

	// 2. Panic-only suspending function (OpDeferPush + OpChanRecv + BlockExit, NO OpDeferRun).
	panicOnlySig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64, anyT}, nil, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("demo.DeferPanicOnly", panicOnlySig)
	pb0 := fb2.NewBlock()
	_, pm1 := pb0.AddMemOp(goir.OpDeferPush, fb2.InitMem(), 0, symCleanA, 0, nil, fb2.Param(1))
	_, _ = pb0.AddMemOp(goir.OpChanRecv, pm1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb2.Param(0))
	pb0.Set(goir.Exit(fb2.Param(2)))
	pkg.AddFunc(fb2)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.CleanA", LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.CleanB", LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.MayPanic", LocalSafepoint: true},
		goir.FuncSummary{
			Sym:          "demo.DeferSuspendOrPanic",
			LocalSuspend: true,
			DirectCalls:  []string{"demo.CleanA", "demo.CleanB", "demo.MayPanic"},
		},
		goir.FuncSummary{
			Sym:          "demo.DeferPanicOnly",
			LocalSuspend: true,
			DirectCalls:  []string{"demo.CleanA"},
		},
	)

	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("post-coro Verify failed: %v", err)
	}

	// Verify multi-defer $deferUnwind registers self OpDeferPush for nested-panic safety
	// and drains CleanB before CleanA (LIFO).
	fUnw := out.Func("demo.DeferSuspendOrPanic$deferUnwind")
	if !fUnw.Valid() || countOp(fUnw, goir.OpDeferPush) != 1 {
		t.Fatalf("expected $deferUnwind with nested-panic OpDeferPush:\n%s", fUnw.String())
	}
	unwDump := fUnw.String()
	posB := strings.Index(unwDump, "[demo.CleanB]")
	posA := strings.Index(unwDump, "[demo.CleanA]")
	if posB < 0 || posA < 0 || posB >= posA {
		t.Fatalf("expected CleanB before CleanA (LIFO) in $deferUnwind:\n%s", unwDump)
	}

	// Verify $resumeUnwind unlinks frame.Child before freeing and clears tls.suspFrame.
	fResUnw := out.Func("demo.DeferSuspendOrPanic$resumeUnwind")
	if !fResUnw.Valid() {
		t.Fatal("missing demo.DeferSuspendOrPanic$resumeUnwind")
	}
	verifyUnlinkBeforeFree(t, fResUnw)

	// Verify panic-only suspending function also gets $deferUnwind and $resumeUnwind.
	if !out.Func("demo.DeferPanicOnly$deferUnwind").Valid() || !out.Func("demo.DeferPanicOnly$resumeUnwind").Valid() {
		t.Fatal("panic-only suspending defer function missing $deferUnwind or $resumeUnwind")
	}

	// Run real Stage 6 lower.Run and verify BOTH F and F$resume (and nested $deferUnwind)
	// emit full BlockInvoke + OpLandingPad + unwind drain in verified LIR!
	cgu, err := lower.Run(out, facts, lower.Options{
		GCCaps: gc.GCModeCaps{NeedsShadowRoots: true, NeedsWriteBarrier: true},
	})
	if err != nil {
		t.Fatalf("Stage 6 lower.Run failed: %v", err)
	}
	assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.DeferSuspendOrPanic", "demo.DeferSuspendOrPanic$deferUnwind")
	assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.DeferSuspendOrPanic$resume", "demo.DeferSuspendOrPanic$resumeUnwind")
	assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.DeferSuspendOrPanic$deferUnwind", "demo.DeferSuspendOrPanic$deferUnwind")
	assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.DeferPanicOnly", "demo.DeferPanicOnly$deferUnwind")
	assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.DeferPanicOnly$resume", "demo.DeferPanicOnly$resumeUnwind")
}

// TestLowerLoopResidentDeferDynamicList verifies that loop-resident OpDeferPush
// (`for i := 0; i < n; i++ { defer f(i); ... }`) is detected via cycle reachability
// and lowered to a heap-allocated dynamic LIFO linked list rather than a single
// static bitmask/slot (so N loop iterations execute all N deferred calls in LIFO
// order on both normal return and unwind, including when the deferred call suspends).
func TestLowerLoopResidentDeferDynamicList(t *testing.T) {
	t.Run("LoopDeferWithChannelSuspend", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

		logSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("demo.LogIter", logSig)
		symLog := pkg.AddSymbol("demo.LogIter")

		// func LoopDefer(ch unsafe.Pointer, n int64) int64 {
		//     for i := int64(0); i < n; i++ {
		//         defer LogIter(i)
		//         <-ch
		//     }
		//     return n
		// }
		fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.LoopDefer", fnSig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		ch, n := fb.Param(0), fb.Param(1)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bHdr.BlockID()))

		mPhi := bHdr.AddPhi(pkg.MemType(), fb.InitMem())
		iPhi := bHdr.AddPhi(i64, c0.ID())
		cmp := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cmp.ID(), bBody.BlockID(), bExit.BlockID()))

		_, mPush := bBody.AddMemOp(goir.OpDeferPush, mPhi.ID(), 0, symLog, 0, nil, iPhi.ID())
		_, mRecv := bBody.AddMemOp(goir.OpChanRecv, mPush.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mRecv.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		))

		_, _ = bExit.AddMemOp(goir.OpDeferRun, mPhi.ID(), 0, 0, 0, nil)
		bExit.Set(goir.Ret(n))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.LogIter", LocalSafepoint: true},
			goir.FuncSummary{Sym: "demo.LoopDefer", LocalSuspend: true, DirectCalls: []string{"demo.LogIter"}},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("coro.Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fInit := out.Func("demo.LoopDefer")
		fRes := out.Func("demo.LoopDefer$resume")
		fUnw := out.Func("demo.LoopDefer$deferUnwind")

		// Dynamic linked list allocates a fresh $deferNode$0 per loop iteration
		// and drains via a loop (BlockSwitch on node.kind) in F, F$resume, and $deferUnwind.
		for _, f := range []goir.Func{fInit, fRes} {
			dump := f.String()
			if !strings.Contains(dump, "demo.LoopDefer$deferNode$0") {
				t.Fatalf("%s missing per-iteration $deferNode$0 dynamic list allocation:\n%s", f.Sym(), dump)
			}
			if !strings.Contains(dump, "demo.LoopDefer$deferNodeHdr") {
				t.Fatalf("%s missing $deferNodeHdr dynamic LIFO drain loop:\n%s", f.Sym(), dump)
			}
			if countCallsTo(f, "demo.LogIter") != 1 {
				t.Fatalf("%s expected 1 LogIter call inside drain loop, got %d:\n%s",
					f.Sym(), countCallsTo(f, "demo.LogIter"), dump)
			}
		}
		if !strings.Contains(fUnw.String(), "demo.LoopDefer$deferNodeHdr") || countOp(fUnw, goir.OpDeferPush) != 1 {
			t.Fatalf("LoopDefer$deferUnwind missing dynamic list drain or nested-panic guard:\n%s", fUnw.String())
		}
		assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
		assertNoTrivialPhis(t, fRes)

		// Lower all the way through Stage 6 to confirm dynamic-list structs,
		// drain loop, and unwind landingpads verify cleanly in LIR.
		cgu, err := lower.Run(out, facts, lower.Options{
			GCCaps: gc.GCModeCaps{NeedsShadowRoots: true, NeedsWriteBarrier: true},
		})
		if err != nil {
			t.Fatalf("Stage 6 lower.Run failed for LoopDefer: %v", err)
		}
		assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.LoopDefer", "demo.LoopDefer$deferUnwind")
		assertLIRFuncHasUnwindDeferHandler(t, cgu, "demo.LoopDefer$resume", "demo.LoopDefer$resumeUnwind")
	})

	t.Run("LoopDeferWithSuspendingDeferredCall", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		boolT := pkg.AddBasicType(goir.TypeBool)
		i64 := pkg.AddBasicType(goir.TypeInt64)

		suspSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("demo.SuspCleanup", suspSig)
		symSusp := pkg.AddSymbol("demo.SuspCleanup")

		fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.LoopSuspDefer", fnSig)
		b0, bHdr, bBody, bExit := fb.NewBlock(), fb.NewBlock(), fb.NewBlock(), fb.NewBlock()
		n := fb.Param(0)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bHdr.BlockID()))

		mPhi := bHdr.AddPhi(pkg.MemType(), fb.InitMem())
		iPhi := bHdr.AddPhi(i64, c0.ID())
		cmp := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cmp.ID(), bBody.BlockID(), bExit.BlockID()))

		_, mPush := bBody.AddMemOp(goir.OpDeferPush, mPhi.ID(), 0, symSusp, 0, nil, iPhi.ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mPush.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		))

		_, _ = bExit.AddMemOp(goir.OpDeferRun, mPhi.ID(), 0, 0, 0, nil)
		bExit.Set(goir.Ret(n))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.SuspCleanup", LocalSuspend: true},
			goir.FuncSummary{Sym: "demo.LoopSuspDefer", DirectCalls: []string{"demo.SuspCleanup"}},
		)
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("coro.Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		fl := layouts["demo.LoopSuspDefer"]
		if fl == nil || len(fl.Sites) != 1 || !fl.HasLoopSuspend() {
			t.Fatalf("expected 1 loop-suspending site inside dynamic drain loop, got %+v", fl)
		}
		fRes := out.Func("demo.LoopSuspDefer$resume")
		if countCallsTo(fRes, "demo.SuspCleanup") != 1 || countOp(fRes, goir.OpCoroSuspend) != 1 {
			t.Fatalf("expected $resume to re-enter drain loop and re-suspend on next deferred call:\n%s", fRes.String())
		}
		assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
		assertNoTrivialPhis(t, fRes)
	})
}

// TestAnalyzeFrameMutableVsFrozenAndFrameAnalyzer verifies that:
//  1. AnalyzeFrame returns the exact same FrameLayout on a mutable package as
//     on a frozen package and as Lower/LowerInto, without mutating or freezing
//     the mutable input package.
//  2. NewFrameAnalyzer reuses one derived scratch package across multiple
//     defer-bearing suspending functions in the same package.
func TestAnalyzeFrameMutableVsFrozenAndFrameAnalyzer(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	cleanSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.Done", cleanSig)
	symDone := pkg.AddSymbol("demo.Done")

	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	addDeferSuspFunc := func(name string) {
		fb := pkg.NewFuncBuilder(name, fnSig)
		b0 := fb.NewBlock()
		_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symDone, 0, nil, fb.Param(1))
		r, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), fb.Param(2))
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)
	}
	addDeferSuspFunc("demo.F1")
	addDeferSuspFunc("demo.F2")

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.Done"},
		goir.FuncSummary{Sym: "demo.F1", LocalSuspend: true, DirectCalls: []string{"demo.Done"}},
		goir.FuncSummary{Sym: "demo.F2", LocalSuspend: true, DirectCalls: []string{"demo.Done"}},
	)
	opts := coro.Options{Mode: coro.ModeStackless}

	origNumFuncs := pkg.NumFuncs()
	origNumTypes := pkg.NumTypes()

	// 1. AnalyzeFrame on MUTABLE pkg must NOT freeze or mutate pkg!
	mutF1, err := coro.AnalyzeFrame(pkg, pkg.Func("demo.F1"), facts, opts)
	if err != nil || mutF1 == nil {
		t.Fatalf("AnalyzeFrame(mutable, F1) failed: fl=%v err=%v", mutF1, err)
	}
	if pkg.IsFrozen() {
		t.Fatal("AnalyzeFrame unexpectedly froze mutable input package")
	}
	if pkg.NumFuncs() != origNumFuncs || pkg.NumTypes() != origNumTypes {
		t.Fatalf("AnalyzeFrame mutated input package: funcs %d->%d, types %d->%d",
			origNumFuncs, pkg.NumFuncs(), origNumTypes, pkg.NumTypes())
	}

	// 2. Package-level FrameAnalyzer on mutable pkg across multiple functions.
	faMut := coro.NewFrameAnalyzer(pkg, facts, opts)
	faMutF1, err := faMut.Analyze(pkg.Func("demo.F1"))
	if err != nil || faMutF1 == nil {
		t.Fatalf("FrameAnalyzer(mutable).Analyze(F1) failed: %v", err)
	}
	faMutF2, err := faMut.Analyze(pkg.Func("demo.F2"))
	if err != nil || faMutF2 == nil {
		t.Fatalf("FrameAnalyzer(mutable).Analyze(F2) failed: %v", err)
	}
	if pkg.IsFrozen() || pkg.NumFuncs() != origNumFuncs {
		t.Fatal("FrameAnalyzer mutated or froze source package")
	}

	// 3. Freeze pkg, run AnalyzeFrame + Lower, and assert exact layout identity!
	pkg.Freeze()
	frzF1, err := coro.AnalyzeFrame(pkg, pkg.Func("demo.F1"), facts, opts)
	if err != nil || frzF1 == nil {
		t.Fatalf("AnalyzeFrame(frozen, F1) failed: %v", err)
	}
	layouts := make(map[string]*coro.FrameLayout)
	if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	assertLayoutsEqual := func(label string, a, b *coro.FrameLayout) {
		t.Helper()
		if a.Size != b.Size || a.Align != b.Align || a.PtrData != b.PtrData ||
			!slices.Equal(a.PtrBitmap, b.PtrBitmap) ||
			len(a.Slots) != len(b.Slots) || len(a.Sites) != len(b.Sites) ||
			len(a.PtrSlots()) != len(b.PtrSlots()) {
			t.Fatalf("%s layout mismatch:\n  got=%+v\n  want=%+v", label, a, b)
		}
	}
	assertLayoutsEqual("mutable vs frozen (F1)", mutF1, frzF1)
	assertLayoutsEqual("mutable vs Lower (F1)", mutF1, layouts["demo.F1"])
	assertLayoutsEqual("FrameAnalyzer vs Lower (F1)", faMutF1, layouts["demo.F1"])
	assertLayoutsEqual("FrameAnalyzer vs Lower (F2)", faMutF2, layouts["demo.F2"])
}
