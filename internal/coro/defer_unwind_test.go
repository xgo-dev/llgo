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
			a.ResumeSym() != b.ResumeSym() || a.IsSingleBody() != b.IsSingleBody() ||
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

// TestLowerDeferUnwindCoroutineSplitAndHeapPromote verifies that:
//  1. Multi-defer functions whose non-last defer may suspend coroutine-split
//     F$deferUnwind into dual-body F$deferUnwind + F$deferUnwind$resume +
//     F$deferUnwind$resumeUnwind, lazily heap-promote *stParam via
//     OpHeapAlloc + OpMemCopy on cold suspend, clear CursorOK, and lower
//     cleanly through Stage 6 LIR + sharding co-location.
//  2. Multi-defer functions where only the LAST defer may suspend do NOT emit
//     a redundant F$deferUnwind$resume.
//  3. Panic-only multi-defer functions (zero OpDeferRun, zero body suspend
//     sites) still desugar and split F$deferUnwind without splitting F itself.
//  4. 3+ suspending defers (sharedSuspCollector) and loop-resident suspending
//     defers both split F$deferUnwind and heap-promote *stParam on suspend.
func TestLowerDeferUnwindCoroutineSplitAndHeapPromote(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	anyT := pkg.AddInterfaceType("", nil)

	cleanSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.SuspA", cleanSig)
	pkg.NewFunc("demo.SuspB", cleanSig)
	pkg.NewFunc("demo.SuspC", cleanSig)
	pkg.NewFunc("demo.SyncD", cleanSig)
	symA := pkg.AddSymbol("demo.SuspA")
	symB := pkg.AddSymbol("demo.SuspB")
	symC := pkg.AddSymbol("demo.SuspC")
	symD := pkg.AddSymbol("demo.SyncD")

	// 1. Multi-defer where D1 (SuspB, runs first) may suspend, followed by D0 (SuspA).
	sig2 := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("demo.MultiSuspUnwind", sig2)
	b0 := fb1.NewBlock()
	_, m1 := b0.AddMemOp(goir.OpDeferPush, fb1.InitMem(), 0, symA, 0, nil, fb1.Param(1))
	_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symB, 0, nil, fb1.Param(1))
	r1, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, fb1.Param(0))
	_, _ = b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret(r1[0].ID()))
	pkg.AddFunc(fb1)

	// 2. Multi-defer where ONLY the last defer (SuspA) may suspend; D1 (SyncD) is non-suspending.
	fb2 := pkg.NewFuncBuilder("demo.OnlyLastSuspUnwind", sig2)
	b2 := fb2.NewBlock()
	_, m21 := b2.AddMemOp(goir.OpDeferPush, fb2.InitMem(), 0, symA, 0, nil, fb2.Param(1))
	_, m22 := b2.AddMemOp(goir.OpDeferPush, m21.ID(), 0, symD, 0, nil, fb2.Param(1))
	r2, m23 := b2.AddMemOp(goir.OpChanRecv, m22.ID(), 0, 0, 0, []goir.TypeID{i64}, fb2.Param(0))
	_, _ = b2.AddMemOp(goir.OpDeferRun, m23.ID(), 0, 0, 0, nil)
	b2.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fb2)

	// 3. Panic-only multi-defer function (NO OpDeferRun, NO body suspend ops).
	sigPanicOnly := pkg.AddFuncType([]goir.TypeID{ptrI64, anyT}, nil, directive.CallConvGo, false)
	fb3 := pkg.NewFuncBuilder("demo.PanicOnlyMultiSusp", sigPanicOnly)
	b3 := fb3.NewBlock()
	_, m31 := b3.AddMemOp(goir.OpDeferPush, fb3.InitMem(), 0, symA, 0, nil, fb3.Param(0))
	_, _ = b3.AddMemOp(goir.OpDeferPush, m31.ID(), 0, symB, 0, nil, fb3.Param(0))
	b3.Set(goir.Exit(fb3.Param(1)))
	pkg.AddFunc(fb3)

	// 4. Three suspending defers (exercises sharedSuspCollector on $deferUnwind).
	fb4 := pkg.NewFuncBuilder("demo.ThreeSuspUnwind", sig2)
	b4 := fb4.NewBlock()
	_, m41 := b4.AddMemOp(goir.OpDeferPush, fb4.InitMem(), 0, symA, 0, nil, fb4.Param(1))
	_, m42 := b4.AddMemOp(goir.OpDeferPush, m41.ID(), 0, symB, 0, nil, fb4.Param(1))
	_, m43 := b4.AddMemOp(goir.OpDeferPush, m42.ID(), 0, symC, 0, nil, fb4.Param(1))
	r4, m44 := b4.AddMemOp(goir.OpChanRecv, m43.ID(), 0, 0, 0, []goir.TypeID{i64}, fb4.Param(0))
	_, _ = b4.AddMemOp(goir.OpDeferRun, m44.ID(), 0, 0, 0, nil)
	b4.Set(goir.Ret(r4[0].ID()))
	pkg.AddFunc(fb4)

	// 5. Loop-resident suspending defer.
	sigLoop := pkg.AddFuncType([]goir.TypeID{i64, ptrI64}, nil, directive.CallConvGo, false)
	fb5 := pkg.NewFuncBuilder("demo.LoopSuspUnwind", sigLoop)
	lb0, lbH, lbB, lbE := fb5.NewBlock(), fb5.NewBlock(), fb5.NewBlock(), fb5.NewBlock()
	c0 := lb0.AddConstInt(i64, 0)
	c1 := lb0.AddConstInt(i64, 1)
	lb0.Set(goir.Plain(lbH.BlockID()))
	lmPhi := lbH.AddPhi(pkg.MemType(), fb5.InitMem())
	liPhi := lbH.AddPhi(i64, c0.ID())
	lcmp := lbH.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, liPhi.ID(), fb5.Param(0))
	lbH.Set(goir.If(lcmp.ID(), lbB.BlockID(), lbE.BlockID()))
	_, lmPush := lbB.AddMemOp(goir.OpDeferPush, lmPhi.ID(), 0, symB, 0, nil, fb5.Param(1))
	liNext := lbB.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, liPhi.ID(), c1.ID())
	lbB.Set(goir.Plain(lbH.BlockID(),
		goir.PhiIncoming{Phi: lmPhi.ID(), Value: lmPush.ID()},
		goir.PhiIncoming{Phi: liPhi.ID(), Value: liNext.ID()},
	))
	_, _ = lbE.AddMemOp(goir.OpDeferRun, lmPhi.ID(), 0, 0, 0, nil)
	lbE.Set(goir.Ret())
	pkg.AddFunc(fb5)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.SuspA", LocalSuspend: true, LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.SuspB", LocalSuspend: true, LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.SuspC", LocalSuspend: true, LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.SyncD", LocalSafepoint: true},
		goir.FuncSummary{Sym: "demo.MultiSuspUnwind", LocalSuspend: true, DirectCalls: []string{"demo.SuspA", "demo.SuspB"}},
		goir.FuncSummary{Sym: "demo.OnlyLastSuspUnwind", LocalSuspend: true, DirectCalls: []string{"demo.SuspA", "demo.SyncD"}},
		goir.FuncSummary{Sym: "demo.PanicOnlyMultiSusp", DirectCalls: []string{"demo.SuspA", "demo.SuspB"}},
		goir.FuncSummary{Sym: "demo.ThreeSuspUnwind", LocalSuspend: true, DirectCalls: []string{"demo.SuspA", "demo.SuspB", "demo.SuspC"}},
		goir.FuncSummary{Sym: "demo.LoopSuspUnwind", DirectCalls: []string{"demo.SuspB"}},
	)

	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("post-coro Verify failed: %v", err)
	}

	// Verify 1, 3, 4, 5 all coroutine-split their $deferUnwind (dual-body!) with
	// OpHeapAlloc + OpMemCopy lazy promotion of *stParam and $deferUnwind$resumeUnwind.
	for _, base := range []string{
		"demo.MultiSuspUnwind",
		"demo.PanicOnlyMultiSusp",
		"demo.ThreeSuspUnwind",
		"demo.LoopSuspUnwind",
	} {
		unwSym := base + coro.DeferUnwindSymSuffix
		unwFn := out.Func(unwSym)
		unwRes := out.Func(unwSym + coro.ResumeSymSuffix)
		unwResUnw := out.Func(unwSym + coro.ResumeUnwindSymSuffix)
		if !unwFn.Valid() || !unwRes.Valid() || !unwResUnw.Valid() {
			t.Fatalf("%s missing split unwind symbols: unw=%v res=%v resUnw=%v",
				base, unwFn.Valid(), unwRes.Valid(), unwResUnw.Valid())
		}
		if countCallsTo(unwRes, unwSym) != 0 {
			t.Fatalf("%s$resume must be dual-body (must not trampoline-call %s)", unwSym, unwSym)
		}
		if countOp(unwFn, goir.OpCoroSuspend) == 0 {
			t.Fatalf("%s missing OpCoroSuspend checks:\n%s", unwSym, unwFn.String())
		}
		if countOp(unwFn, goir.OpHeapAlloc) == 0 || countOp(unwFn, goir.OpMemCopy) == 0 {
			t.Fatalf("%s missing lazy OpHeapAlloc+OpMemCopy promotion of *stParam on cold suspend:\n%s",
				unwSym, unwFn.String())
		}
		if countCallsTo(unwResUnw, coro.SymRuntimeEHSupersedePanicDeferChild) != 1 {
			t.Fatalf("%s$resumeUnwind must call %s once:\n%s", unwSym, coro.SymRuntimeEHSupersedePanicDeferChild, unwResUnw.String())
		}
		if base == "demo.MultiSuspUnwind" && countOp(unwFn, goir.OpHeapAlloc) != 1 {
			t.Fatalf("%s should emit exactly 1 lazy OpHeapAlloc (skip dead final defer), got %d:\n%s",
				unwSym, countOp(unwFn, goir.OpHeapAlloc), unwFn.String())
		}
		verifyUnlinkBeforeFree(t, unwResUnw)
		if _, hasMeta := out.CoroFrameMeta(unwSym); !hasMeta {
			t.Fatalf("%s missing CoroFrameMeta", unwSym)
		}
	}

	// Verify PanicOnlyMultiSusp did NOT needlessly split itself (only its $deferUnwind).
	if out.Func("demo.PanicOnlyMultiSusp$resume").Valid() {
		t.Fatal("PanicOnlyMultiSusp should not emit $resume for F itself")
	}

	// Verify OnlyLastSuspUnwind did NOT needlessly split its $deferUnwind.
	if out.Func("demo.OnlyLastSuspUnwind$deferUnwind$resume").Valid() {
		t.Fatal("OnlyLastSuspUnwind$deferUnwind should not be split when only the last defer may suspend")
	}

	// Lower through Stage 6 LIR + Verify + check cold/noinline/visibility attrs and sharding!
	cgu, err := lower.Run(out, facts, lower.Options{
		GCCaps: gc.GCModeCaps{NeedsShadowRoots: true, NeedsWriteBarrier: true},
	})
	if err != nil {
		t.Fatalf("Stage 6 lower.Run failed: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("Stage 6 cgu.Verify failed: %v", err)
	}
	for _, base := range []string{"demo.MultiSuspUnwind", "demo.PanicOnlyMultiSusp", "demo.ThreeSuspUnwind", "demo.LoopSuspUnwind"} {
		unwResSym := base + "$deferUnwind$resume"
		lf := cgu.Func(unwResSym)
		if lf == nil {
			t.Fatalf("missing LIR func %s", unwResSym)
		}
		if lf.Spec.Linkage != lir.LinkInternal || lf.Spec.Vis != lir.VisHidden {
			t.Fatalf("%s linkage/vis = (%v,%v), want (Internal,Hidden)", unwResSym, lf.Spec.Linkage, lf.Spec.Vis)
		}
		if !lf.Spec.HasAttr(lir.AttrCold) || !lf.Spec.HasAttr(lir.AttrNoInline) {
			t.Fatalf("%s missing AttrCold|AttrNoInline: %#x", unwResSym, lf.Spec.Attr)
		}
		assertLIRFuncHasUnwindDeferHandler(t, cgu, unwResSym, base+"$deferUnwind$resumeUnwind")
	}
}

// TestSelfRecursiveLoopDeferAndTailRecoverDepth verifies:
//  1. A self-recursive user function with a loop-resident `defer Self(0)` and
//     no OpDeferRun (panic-only) is NOT mistaken for an already-desugared
//     $deferUnwind and properly splits Self$deferUnwind + $deferUnwind$resume.
//  2. Tail-passthrough is disabled when the tail callee may transitively call
//     recover() (preserving direct-defer recover depth), while non-recovering
//     tail callees still elide $resume.
func TestSelfRecursiveLoopDeferAndTailRecoverDepth(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	anyT := pkg.AddInterfaceType("", nil)

	// 1. Self-recursive panic-only loop defer:
	//    func SelfLoop(ch unsafe.Pointer, n int64, p any) {
	//        if n == 0 { <-ch; panic(p) }
	//        for i := 0; i < n; i++ { defer SelfLoop(ch, 0, p) }
	//        panic(p)
	//    }
	selfSig := pkg.AddFuncType([]goir.TypeID{uptr, i64, anyT}, nil, directive.CallConvGo, false)
	symSelf := pkg.AddSymbol("demo.SelfLoop")
	fbSelf := pkg.NewFuncBuilder("demo.SelfLoop", selfSig)
	sb0, sbLeaf, sbHead, sbBody, sbExit := fbSelf.NewBlock(), fbSelf.NewBlock(), fbSelf.NewBlock(), fbSelf.NewBlock(), fbSelf.NewBlock()
	c0 := sb0.AddConstInt(i64, 0)
	c1 := sb0.AddConstInt(i64, 1)
	isZero := sb0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, fbSelf.Param(1), c0.ID())
	sb0.Set(goir.If(isZero.ID(), sbLeaf.BlockID(), sbHead.BlockID()))
	_, _ = sbLeaf.AddMemOp(goir.OpChanRecv, fbSelf.InitMem(), 0, 0, 0, []goir.TypeID{i64}, fbSelf.Param(0))
	sbLeaf.Set(goir.Exit(fbSelf.Param(2)))
	smPhi := sbHead.AddPhi(pkg.MemType(), fbSelf.InitMem())
	siPhi := sbHead.AddPhi(i64, c0.ID())
	scmp := sbHead.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, siPhi.ID(), fbSelf.Param(1))
	sbHead.Set(goir.If(scmp.ID(), sbBody.BlockID(), sbExit.BlockID()))
	_, smPush := sbBody.AddMemOp(goir.OpDeferPush, smPhi.ID(), 0, symSelf, 0, nil, fbSelf.Param(0), c0.ID(), fbSelf.Param(2))
	siNext := sbBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, siPhi.ID(), c1.ID())
	sbBody.Set(goir.Plain(sbHead.BlockID(),
		goir.PhiIncoming{Phi: smPhi.ID(), Value: smPush.ID()},
		goir.PhiIncoming{Phi: siPhi.ID(), Value: siNext.ID()},
	))
	sbExit.Set(goir.Exit(fbSelf.Param(2)))
	pkg.AddFunc(fbSelf)

	// 2. Tail callee with recover() vs without recover().
	voidSig := pkg.AddFuncType([]goir.TypeID{uptr}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.ParkedRecover", voidSig)
	pkg.NewFunc("demo.ParkedNoRecover", voidSig)
	symParkRec := pkg.AddSymbol("demo.ParkedRecover")
	symParkNoRec := pkg.AddSymbol("demo.ParkedNoRecover")

	fbTailRec := pkg.NewFuncBuilder("demo.TailMayRecover", voidSig)
	tb1 := fbTailRec.NewBlock()
	_, _ = tb1.AddCall(fbTailRec.InitMem(), symParkRec, nil, fbTailRec.Param(0))
	tb1.Set(goir.Ret())
	pkg.AddFunc(fbTailRec)

	fbTailNoRec := pkg.NewFuncBuilder("demo.TailNoRecover", voidSig)
	tb2 := fbTailNoRec.NewBlock()
	_, _ = tb2.AddCall(fbTailNoRec.InitMem(), symParkNoRec, nil, fbTailNoRec.Param(0))
	tb2.Set(goir.Ret())
	pkg.AddFunc(fbTailNoRec)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.SelfLoop", LocalSuspend: true, DirectCalls: []string{"demo.SelfLoop"}},
		goir.FuncSummary{Sym: "demo.ParkedRecover", LocalSuspend: true, LocalRecover: true},
		goir.FuncSummary{Sym: "demo.ParkedNoRecover", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.TailMayRecover", DirectCalls: []string{"demo.ParkedRecover"}},
		goir.FuncSummary{Sym: "demo.TailNoRecover", DirectCalls: []string{"demo.ParkedNoRecover"}},
	)

	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("coro.Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("post-coro Verify failed: %v", err)
	}
	if !out.Func("demo.SelfLoop$deferUnwind").Valid() || !out.Func("demo.SelfLoop$deferUnwind$resume").Valid() {
		t.Fatal("SelfLoop must desugar loop-resident self-defer and emit SelfLoop$deferUnwind$resume")
	}
	if !out.Func("demo.TailMayRecover$resume").Valid() {
		t.Fatal("TailMayRecover calling LocalRecover callee must NOT be tail-elided (must emit $resume)")
	}
	if out.Func("demo.TailNoRecover$resume").Valid() {
		t.Fatal("TailNoRecover calling non-recovering callee should remain tail-elided (zero $resume)")
	}
}
