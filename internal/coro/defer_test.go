package coro_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func assertAllResumeIndirectCallsHaveDirectFlag(t *testing.T, fRes goir.Func, wantAtLeast int) {
	t.Helper()
	n := 0
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			v := fRes.Value(b.ValueID(pos))
			if v.Op() != goir.OpCallIndirect {
				continue
			}
			// Child resume dispatch always passes 4 args: (childResumeFn, tls, child, retSlotArg).
			if v.NumArgs() == 4 && v.Type().IsTuple() && v.Type().TupleElem(0).Kind() == goir.TypeInt32 {
				n++
				if !v.HasFlag(goir.FlagDirectCall) {
					t.Fatalf("%s b%d child $resume OpCallIndirect %s missing FlagDirectCall:\n%s",
						fRes.Sym(), bi, v.LongString(), fRes.String())
				}
			}
		}
	}
	if n < wantAtLeast {
		t.Fatalf("%s child $resume OpCallIndirect count = %d, want >= %d:\n%s",
			fRes.Sym(), n, wantAtLeast, fRes.String())
	}
}

// TestLowerPreSuspendDeferExecutesInResume verifies that a defer registered
// BEFORE a suspend point is spilled into the coroutine frame (including exact
// GC PtrBitmap tracking for pointer defer arguments) and executes inside
// pkg.F$resume before returning.
func TestLowerPreSuspendDeferExecutesInResume(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	cleanupSig := pkg.AddFuncType([]goir.TypeID{ptrI64, i64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.Cleanup", cleanupSig)
	symCleanup := pkg.AddSymbol("demo.Cleanup")

	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.PreSuspendDefer", fnSig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch, ptr, tag := fb.Param(0), fb.Param(1), fb.Param(2)

	// defer Cleanup(ptr, tag) BEFORE OpChanRecv suspend site!
	_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symCleanup, 0, nil, ptr, tag)
	recvRes, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
	b0.Set(goir.Ret(recvRes[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.Cleanup"},
		goir.FuncSummary{Sym: "demo.PreSuspendDefer", LocalSuspend: true, DirectCalls: []string{"demo.Cleanup"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	fInit := out.Func("demo.PreSuspendDefer")
	fRes := out.Func("demo.PreSuspendDefer$resume")
	fUnwind := out.Func("demo.PreSuspendDefer$deferUnwind")
	fResUnwind := out.Func("demo.PreSuspendDefer$resumeUnwind")
	if !fRes.Valid() || !fUnwind.Valid() || !fResUnwind.Valid() {
		t.Fatalf("missing synthesized coro defer funcs: resume=%v deferUnwind=%v resumeUnwind=%v",
			fRes.Valid(), fUnwind.Valid(), fResUnwind.Valid())
	}
	// Normal-return OpDeferRun is desugared inline in both F and F$resume, while
	// each retains a single b0 OpDeferPush registering its unwind helper so
	// Stage 6 emits unwind landingpads for panics.
	if countOp(fInit, goir.OpDeferRun) != 0 || countOp(fInit, goir.OpDeferPush) != 1 {
		t.Fatalf("PreSuspendDefer should have 0 OpDeferRun and 1 unwind OpDeferPush:\n%s", fInit.String())
	}
	if countOp(fRes, goir.OpDeferRun) != 0 || countOp(fRes, goir.OpDeferPush) != 1 {
		t.Fatalf("PreSuspendDefer$resume should have 0 OpDeferRun and 1 unwind OpDeferPush:\n%s", fRes.String())
	}
	if !strings.Contains(fInit.String(), "[demo.PreSuspendDefer$deferUnwind]") {
		t.Fatalf("PreSuspendDefer missing $deferUnwind registration:\n%s", fInit.String())
	}
	if !strings.Contains(fRes.String(), "[demo.PreSuspendDefer$resumeUnwind]") {
		t.Fatalf("PreSuspendDefer$resume missing $resumeUnwind registration:\n%s", fRes.String())
	}
	// Fast path (F), resume path (F$resume), and unwind helper MUST invoke demo.Cleanup!
	if countCallsTo(fInit, "demo.Cleanup") != 1 {
		t.Fatalf("expected 1 Cleanup call in PreSuspendDefer fast path, got %d:\n%s",
			countCallsTo(fInit, "demo.Cleanup"), fInit.String())
	}
	if countCallsTo(fRes, "demo.Cleanup") != 1 {
		t.Fatalf("expected 1 Cleanup call in PreSuspendDefer$resume, got %d:\n%s",
			countCallsTo(fRes, "demo.Cleanup"), fRes.String())
	}
	if countCallsTo(fUnwind, "demo.Cleanup") != 1 {
		t.Fatalf("expected 1 Cleanup call in PreSuspendDefer$deferUnwind, got %d:\n%s",
			countCallsTo(fUnwind, "demo.Cleanup"), fUnwind.String())
	}
	assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
	assertNoTrivialPhis(t, fRes)
	verifyUnlinkBeforeFree(t, fRes)
	verifyUnlinkBeforeFree(t, fResUnwind)
	verifyConditionalRetOutStore(t, fRes)

	// Small $deferState ({mask0 uint64, a0_0 *int64, a0_1 int64}) MUST be embedded
	// inline inside FrameLayout (0 OpHeapAlloc on suspend) with exact GC PtrBitmap
	// bit set ONLY at the pointer field word (offset + 8), NOT the mask word!
	if got := countOp(fInit, goir.OpHeapAlloc); got != 0 {
		t.Fatalf("expected 0 OpHeapAlloc in PreSuspendDefer with inline $deferState, got %d:\n%s", got, fInit.String())
	}
	fl := layouts["demo.PreSuspendDefer"]
	if fl == nil || len(fl.PtrSlots()) != 1 {
		t.Fatalf("expected 1 GC pointer slot for inline pre-suspend defer state, got %+v", fl)
	}
	if fl.PtrSlots()[0].Type.Kind() != goir.TypeStruct {
		t.Fatalf("expected inline struct $deferState slot, got %s", fl.PtrSlots()[0].Type)
	}
	maskWord := int(fl.PtrSlots()[0].Offset / fl.ABI.WordSize)
	ptrWord := maskWord + 1
	if fl.HasPtrAtWord(maskWord) {
		t.Fatalf("mask0 uint64 word %d must NOT be marked as GC pointer in PtrBitmap", maskWord)
	}
	if !fl.HasPtrAtWord(ptrWord) {
		t.Fatalf("expected PtrBitmap bit set for inline defer arg ptr word %d (offset %d)", ptrWord, fl.PtrSlots()[0].Offset+fl.ABI.WordSize)
	}
}

// TestLowerConditionalDeferBeforeSuspend verifies `if cond { defer f(ptr) }`
// before a suspend point spills both the defer active bitmask and the pointer
// argument (zeroed/nil on the false path for GC safety), and conditionally
// executes f(ptr) in pkg.F$resume based on the spilled bitmask.
func TestLowerConditionalDeferBeforeSuspend(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	closeSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.Close", closeSig)
	symClose := pkg.AddSymbol("demo.Close")

	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, ptrI64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.CondDefer", fnSig)
	b0 := fb.NewBlock()
	bThen := fb.NewBlock()
	bJoin := fb.NewBlock()
	m0 := fb.InitMem()
	ch, cond, ptr := fb.Param(0), fb.Param(1), fb.Param(2)

	b0.Set(goir.If(cond, bThen.BlockID(), bJoin.BlockID()))

	_, mThen := bThen.AddMemOp(goir.OpDeferPush, m0, 0, symClose, 0, nil, ptr)
	bThen.Set(goir.Plain(bJoin.BlockID()))

	mJoin := bJoin.AddPhi(pkg.MemType(), m0, mThen.ID())
	recvRes, mAfter := bJoin.AddMemOp(goir.OpChanRecv, mJoin.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	_, _ = bJoin.AddMemOp(goir.OpDeferRun, mAfter.ID(), 0, 0, 0, nil)
	bJoin.Set(goir.Ret(recvRes[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.Close"},
		goir.FuncSummary{Sym: "demo.CondDefer", LocalSuspend: true, DirectCalls: []string{"demo.Close"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	if err := out.Verify(); err != nil {
		t.Fatalf("Verify failed: %v", err)
	}

	fRes := out.Func("demo.CondDefer$resume")
	if countCallsTo(fRes, "demo.Close") != 1 {
		t.Fatalf("expected 1 conditional Close call in CondDefer$resume, got %d:\n%s",
			countCallsTo(fRes, "demo.Close"), fRes.String())
	}
	// Verify F$resume tests the spilled defer bitmask with OpAnd + OpCmpNE before calling Close.
	if countOp(fRes, goir.OpAnd) < 2 { // bit test + bit clear
		t.Fatalf("expected bitmask test & clear OpAnd in CondDefer$resume:\n%s", fRes.String())
	}
	assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
	assertNoTrivialPhis(t, fRes)

	if got := countOp(out.Func("demo.CondDefer"), goir.OpHeapAlloc); got != 0 {
		t.Fatalf("expected 0 OpHeapAlloc in CondDefer with inline $deferState, got %d:\n%s", got, out.Func("demo.CondDefer").String())
	}
	fl := layouts["demo.CondDefer"]
	if fl == nil || len(fl.PtrSlots()) != 1 || len(fl.Slots) != 1 {
		t.Fatalf("expected single inline CondDefer$deferState GC ptr slot in CondDefer layout, got %+v", fl)
	}
	// AnalyzeFrame on frozen pkg must match Lower's layout!
	roFL, err := coro.AnalyzeFrame(pkg, pkg.Func("demo.CondDefer"), facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil || roFL == nil || roFL.Size != fl.Size || len(roFL.Sites) != len(fl.Sites) || len(roFL.PtrSlots()) != len(fl.PtrSlots()) {
		t.Fatalf("AnalyzeFrame mismatch on CondDefer: err=%v ro=%+v lower=%+v", err, roFL, fl)
	}
}

// TestLowerTwoDefersInnerSuspendsOuterStillRunsLIFO verifies strict LIFO defer
// draining when an inner defer suspends:
//   - Case A: outer(a) is non-suspending, inner(b) suspends -> F$resume runs
//     outer(a) after inner(b) finishes before returning.
//   - Case B: BOTH outer(a) and inner(b) suspend -> 2 suspend sites, resuming
//     from inner(b) drives outer(a) and re-suspends cleanly into state 2.
//   - Case C: pre-suspend defer outer(a) + suspend + post-suspend defer inner(b)
//     -> F$resume executes inner(b) FIRST and outer(a) SECOND (strict LIFO).
func TestLowerTwoDefersInnerSuspendsOuterStillRunsLIFO(t *testing.T) {
	t.Run("InnerSuspends_OuterNonSuspending", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		argSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("demo.Outer", argSig)
		pkg.NewFunc("demo.InnerSusp", argSig)
		symOuter := pkg.AddSymbol("demo.Outer")
		symInner := pkg.AddSymbol("demo.InnerSusp")

		fnSig := pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.TwoDefers", fnSig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		a, b := fb.Param(0), fb.Param(1)

		// Push outer first (bit 0), inner second (bit 1).
		_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symOuter, 0, nil, a)
		_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symInner, 0, nil, b)
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, a, b)
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.Outer"},
			goir.FuncSummary{Sym: "demo.InnerSusp", LocalSuspend: true},
			goir.FuncSummary{Sym: "demo.TwoDefers", DirectCalls: []string{"demo.Outer", "demo.InnerSusp"}},
		)
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fl := layouts["demo.TwoDefers"]
		if fl == nil || len(fl.Sites) != 1 {
			t.Fatalf("expected 1 suspend site (InnerSusp), got %+v", fl)
		}

		// In demo.TwoDefers: InnerSusp must execute BEFORE Outer (strict LIFO),
		// and suspending at InnerSusp must return undef BEFORE reaching Outer.
		fInit := out.Func("demo.TwoDefers")
		initDump := fInit.String()
		innerPos := strings.Index(initDump, "[demo.InnerSusp]")
		outerPos := strings.Index(initDump, "[demo.Outer]")
		if innerPos < 0 || outerPos < 0 || innerPos >= outerPos {
			t.Fatalf("expected InnerSusp before Outer in LIFO order in TwoDefers:\n%s", initDump)
		}

		// In demo.TwoDefers$resume: resuming after InnerSusp finishes MUST call Outer
		// before storing *retOut and returning CoroDone!
		fRes := out.Func("demo.TwoDefers$resume")
		if countCallsTo(fRes, "demo.Outer") != 1 {
			t.Fatalf("expected Outer defer to run in TwoDefers$resume after InnerSusp completes, got %d:\n%s",
				countCallsTo(fRes, "demo.Outer"), fRes.String())
		}
		if countCallsTo(fRes, "demo.InnerSusp") != 0 {
			t.Fatalf("InnerSusp already ran before suspend and must NOT re-run in $resume:\n%s", fRes.String())
		}
		assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
		assertNoTrivialPhis(t, fRes)
		verifyUnlinkBeforeFree(t, fRes)
		verifyConditionalRetOutStore(t, fRes)
	})

	t.Run("BothInnerAndOuterSuspend", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		argSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("demo.OuterSusp", argSig)
		pkg.NewFunc("demo.InnerSusp", argSig)
		symOuter := pkg.AddSymbol("demo.OuterSusp")
		symInner := pkg.AddSymbol("demo.InnerSusp")

		fnSig := pkg.AddFuncType([]goir.TypeID{i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.BothSuspDefers", fnSig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		a, b := fb.Param(0), fb.Param(1)
		_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symOuter, 0, nil, a)
		_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, symInner, 0, nil, b)
		_, _ = b0.AddMemOp(goir.OpDeferRun, m2.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(a))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.OuterSusp", LocalSuspend: true},
			goir.FuncSummary{Sym: "demo.InnerSusp", LocalSuspend: true},
			goir.FuncSummary{Sym: "demo.BothSuspDefers", DirectCalls: []string{"demo.OuterSusp", "demo.InnerSusp"}},
		)
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		fl := layouts["demo.BothSuspDefers"]
		if fl == nil || len(fl.Sites) != 2 {
			t.Fatalf("expected 2 suspend sites (InnerSusp + OuterSusp), got %+v", fl)
		}
		fRes := out.Func("demo.BothSuspDefers$resume")
		if countCallsTo(fRes, "demo.OuterSusp") != 1 {
			t.Fatalf("expected OuterSusp called inside $resume after InnerSusp resumes:\n%s", fRes.String())
		}
		if countOp(fRes, goir.OpCoroSuspend) != 1 {
			t.Fatalf("expected 1 re-suspend site in $resume (for OuterSusp), got %d:\n%s",
				countOp(fRes, goir.OpCoroSuspend), fRes.String())
		}
		assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
		assertNoTrivialPhis(t, fRes)
	})

	t.Run("PreAndPostSuspendDefersStrictLIFO", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		argSig := pkg.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
		pkg.NewFunc("demo.First", argSig)
		pkg.NewFunc("demo.Second", argSig)
		symFirst := pkg.AddSymbol("demo.First")
		symSecond := pkg.AddSymbol("demo.Second")

		fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.PreAndPostDefer", fnSig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch, x := fb.Param(0), fb.Param(1)

		_, m1 := b0.AddMemOp(goir.OpDeferPush, m0, 0, symFirst, 0, nil, x)
		recvRes, m2 := b0.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		_, m3 := b0.AddMemOp(goir.OpDeferPush, m2.ID(), 0, symSecond, 0, nil, recvRes[0].ID())
		_, _ = b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
		b0.Set(goir.Ret(recvRes[0].ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo",
			goir.FuncSummary{Sym: "demo.First"},
			goir.FuncSummary{Sym: "demo.Second"},
			goir.FuncSummary{Sym: "demo.PreAndPostDefer", LocalSuspend: true, DirectCalls: []string{"demo.First", "demo.Second"}},
		)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}
		fRes := out.Func("demo.PreAndPostDefer$resume")
		resDump := fRes.String()
		posSecond := strings.Index(resDump, "[demo.Second]")
		posFirst := strings.Index(resDump, "[demo.First]")
		if posSecond < 0 || posFirst < 0 || posSecond >= posFirst {
			t.Fatalf("expected Second before First (LIFO) in PreAndPostDefer$resume:\n%s", resDump)
		}
		assertAllResumeIndirectCallsHaveDirectFlag(t, fRes, 1)
		assertNoTrivialPhis(t, fRes)
	})
}

// TestCoroFrameMetaAttachedToPackage verifies Stage 5 attaches self-contained
// CoroFrameMeta directly onto the lowered goir.Package matching FrameLayout
// byte-for-byte while remaining backward-compatible with coro.Options.Layouts.
func TestCoroFrameMetaAttachedToPackage(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("demo.MetaCheck", sig)
	b0 := fb.NewBlock()
	ch, p, n := fb.Param(0), fb.Param(1), fb.Param(2)
	r, m1 := b0.AddMemOp(goir.OpChanRecv, fb.InitMem(), 0, 0, 0, []goir.TypeID{i64}, ch)
	v, _ := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p)
	s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), v[0].ID())
	s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), n)
	b0.Set(goir.Ret(s2.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.MetaCheck", LocalSuspend: true})
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	fl := layouts["demo.MetaCheck"]
	meta, ok := out.CoroFrameMeta("demo.MetaCheck")
	if !ok {
		t.Fatal("expected CoroFrameMeta attached onto lowered Package")
	}
	if meta.OrigSym != "demo.MetaCheck" ||
		meta.ResumeSym != fl.ResumeSym() ||
		meta.FrameTypeID != fl.FrameTypeID() ||
		meta.HeaderBytes != fl.HeaderBytes ||
		meta.Size != fl.Size ||
		meta.Align != fl.Align ||
		meta.PtrData != fl.PtrData ||
		!slices.Equal(meta.PtrBitmap, fl.PtrBitmap) ||
		meta.UseCFrame != fl.UsesCFrame() ||
		meta.ResumeCold != fl.ResumeCold() ||
		meta.ResumeMinSize != fl.ResumeMinSize() ||
		meta.HasLoopSuspend != fl.HasLoopSuspend() ||
		meta.PostSuspendHasLoop != fl.PostSuspendHasLoop() ||
		meta.PostSuspendInsts != fl.PostSuspendInsts() ||
		meta.NumSites != len(fl.Sites) {
		t.Fatalf("CoroFrameMeta mismatch:\n  meta=%+v\n  fl=%+v", meta, fl)
	}
	if out.NumCoroFrames() != 1 || !slices.Equal(out.CoroFrameSyms(), []string{"demo.MetaCheck"}) {
		t.Fatalf("unexpected CoroFrameSyms: %v", out.CoroFrameSyms())
	}

	// Mutating returned PtrBitmap slice must not corrupt frozen package metadata.
	meta.PtrBitmap[0] ^= 0xff
	meta2, _ := out.CoroFrameMeta("demo.MetaCheck")
	if !slices.Equal(meta2.PtrBitmap, fl.PtrBitmap) {
		t.Fatal("CoroFrameMeta did not return defensive copy of PtrBitmap")
	}

	// Derived package inherits CoroFrameMeta cleanly.
	derived := out.Derive()
	meta3, ok := derived.CoroFrameMeta("demo.MetaCheck")
	if !ok || !slices.Equal(meta3.PtrBitmap, fl.PtrBitmap) {
		t.Fatal("derived Package lost CoroFrameMeta")
	}
}

func TestDeferRunLocPropagation(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	fIdx := pkg.InternSrcFile("demo.go")
	runLoc := goir.SrcLoc{FileIdx: fIdx, Line: 77, Col: 1}

	retFnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.CleanupRet", retFnSig)
	symCleanup := pkg.AddSymbol("demo.CleanupRet")

	fnSig := pkg.AddFuncType([]goir.TypeID{uptr, i64, retFnSig}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.DeferLoc", fnSig)
	b0 := fb.NewBlock()
	_, m1 := b0.AddMemOp(goir.OpDeferPush, fb.InitMem(), 0, symCleanup, 0, nil, fb.Param(1))
	_, m2 := b0.AddMemOp(goir.OpDeferPush, m1.ID(), 0, 0, 0, nil, fb.Param(2), fb.Param(1))
	recvRes, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, fb.Param(0))
	_, m4 := b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil)
	m4.SetLoc(runLoc)
	m4.SetInlSite(1)
	b0.Set(goir.Ret(recvRes[0].ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.CleanupRet"},
		goir.FuncSummary{Sym: "demo.DeferLoc", LocalSuspend: true, DirectCalls: []string{"demo.CleanupRet"}},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	fRes := out.Func("demo.DeferLoc$resume")
	var sawDirect, sawIndirect bool
	for bi := range fRes.NumBlocks() {
		b := fRes.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			v := fRes.Value(b.ValueID(pos))
			if v.Loc() != runLoc || v.InlSite() != 1 {
				continue
			}
			if v.Op() == goir.OpCall {
				sawDirect = true
			} else if v.Op() == goir.OpCallIndirect {
				sawIndirect = true
			}
		}
	}
	if !sawDirect || !sawIndirect {
		t.Fatalf("expected OpDeferRun loc propagated to direct=%v indirect=%v calls", sawDirect, sawIndirect)
	}
}
