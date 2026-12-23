package coro_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLowerCrossSuspendAllocPromotion(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	// Recursive self-referential struct: type SelfNode struct { self *SelfNode; v int64 }
	selfNodeT := pkg.DeclareNamedType("demo.SelfNode")
	ptrSelfNode := pkg.AddPointerType(selfNodeT)
	pkg.CompleteStructType(selfNodeT, []goir.FieldDesc{
		{Name: "self", TypeID: ptrSelfNode},
		{Name: "v", TypeID: i64},
	})
	ptrPtrSelfNode := pkg.AddPointerType(ptrSelfNode)

	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Live cross-suspend OpAlloc + strictly post-suspend OpAlloc:
	//    preLoc survives across recv -> MUST promote to OpHeapAlloc!
	//    postLoc allocated AFTER recv -> MUST stay OpAlloc on native stack!
	fb1 := pkg.NewFuncBuilder("demo.PreAndPostAlloc", sig)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	ch := fb1.Param(0)
	x := fb1.Param(1)
	preAlloc, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, preAlloc[0].ID(), x)
	recvRes, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	postAlloc, m4 := b0.AddMemOp(goir.OpAlloc, m3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	_, m5 := b0.AddMemOp(goir.OpStore, m4.ID(), 0, 0, 0, nil, postAlloc[0].ID(), recvRes[0].ID())
	vPre, m6 := b0.AddMemOp(goir.OpLoad, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, preAlloc[0].ID())
	vPost, _ := b0.AddMemOp(goir.OpLoad, m6.ID(), 0, 0, 0, []goir.TypeID{i64}, postAlloc[0].ID())
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vPre[0].ID(), vPost[0].ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb1)

	// 2. Self-referential struct OpAlloc: s.self = &s before suspend -> MUST promote to OpHeapAlloc!
	fb2 := pkg.NewFuncBuilder("demo.SelfRefAlloc", sig)
	sb0 := fb2.NewBlock()
	sm0 := fb2.InitMem()
	sch := fb2.Param(0)
	sx := fb2.Param(1)
	nodeAlloc, sm1 := sb0.AddMemOp(goir.OpAlloc, sm0, 0, 0, selfNodeT, []goir.TypeID{ptrSelfNode})
	selfField := sb0.AddOp(goir.OpFieldAddr, ptrPtrSelfNode, ssa.NoValue, 0, 0, 0, nodeAlloc[0].ID())
	_, sm2 := sb0.AddMemOp(goir.OpStore, sm1.ID(), 0, 0, 0, nil, selfField.ID(), nodeAlloc[0].ID())
	vField := sb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, nodeAlloc[0].ID())
	_, sm3 := sb0.AddMemOp(goir.OpStore, sm2.ID(), 0, 0, 0, nil, vField.ID(), sx)
	_, sm4 := sb0.AddMemOp(goir.OpChanRecv, sm3.ID(), 0, 0, 0, []goir.TypeID{i64}, sch)
	selfPtr, sm5 := sb0.AddMemOp(goir.OpLoad, sm4.ID(), 0, 0, 0, []goir.TypeID{ptrSelfNode}, selfField.ID())
	vPtrAfter := sb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 1, 0, 0, selfPtr[0].ID())
	loadedV, _ := sb0.AddMemOp(goir.OpLoad, sm5.ID(), 0, 0, 0, []goir.TypeID{i64}, vPtrAfter.ID())
	sb0.Set(goir.Ret(loadedV[0].ID()))
	pkg.AddFunc(fb2)

	// 3. Loop-crossing OpAlloc inside a loop containing a suspend site -> promoted!
	fb3 := pkg.NewFuncBuilder("demo.LoopAlloc", sig)
	lb0 := fb3.NewBlock()
	lbHdr := fb3.NewBlock()
	lbBody := fb3.NewBlock()
	lbExit := fb3.NewBlock()
	lm0 := fb3.InitMem()
	lch := fb3.Param(0)
	ln := fb3.Param(1)
	lc0 := lb0.AddConstInt(i64, 0)
	lc1 := lb0.AddConstInt(i64, 1)
	lb0.Set(goir.Plain(lbHdr.BlockID()))

	lmPhi := lbHdr.AddPhi(pkg.MemType(), lm0)
	liPhi := lbHdr.AddPhi(i64, lc0.ID())
	lcond := lbHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, liPhi.ID(), ln)
	lbHdr.Set(goir.If(lcond.ID(), lbBody.BlockID(), lbExit.BlockID()))

	lLoc, lm1 := lbBody.AddMemOp(goir.OpAlloc, lmPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	_, lm2 := lbBody.AddMemOp(goir.OpStore, lm1.ID(), 0, 0, 0, nil, lLoc[0].ID(), liPhi.ID())
	_, lm3 := lbBody.AddMemOp(goir.OpChanRecv, lm2.ID(), 0, 0, 0, []goir.TypeID{i64}, lch)
	lVal, lm4 := lbBody.AddMemOp(goir.OpLoad, lm3.ID(), 0, 0, 0, []goir.TypeID{i64}, lLoc[0].ID())
	liNext := lbBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, lVal[0].ID(), lc1.ID())
	lbBody.Set(goir.Plain(lbHdr.BlockID(),
		goir.PhiIncoming{Phi: lmPhi.ID(), Value: lm4.ID()},
		goir.PhiIncoming{Phi: liPhi.ID(), Value: liNext.ID()},
	))
	lbExit.Set(goir.Ret(liPhi.ID()))
	pkg.AddFunc(fb3)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.PreAndPostAlloc", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.SelfRefAlloc", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.LoopAlloc", LocalSuspend: true},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	// PreAndPostAlloc: exactly 1 OpAlloc promoted to OpHeapAlloc (preLoc), 1 stays OpAlloc (postLoc)!
	if got := len(layouts["demo.PreAndPostAlloc"].PromotedAllocs()); got != 1 {
		t.Fatalf("PreAndPostAlloc promoted %d allocs, want 1", got)
	}
	f1 := out.Func("demo.PreAndPostAlloc")
	if countOp(f1, goir.OpHeapAlloc) != 1 || countOp(f1, goir.OpAlloc) != 1 {
		t.Fatalf("PreAndPostAlloc: OpHeapAlloc=%d OpAlloc=%d, want 1/1\n%s",
			countOp(f1, goir.OpHeapAlloc), countOp(f1, goir.OpAlloc), f1.String())
	}
	// Promoted preLoc pointer MUST sit in a GC pointer slot of the coroutine frame!
	if len(layouts["demo.PreAndPostAlloc"].PtrSlots()) != 1 {
		t.Fatalf("expected 1 GC ptr slot for promoted preLoc, got %d", len(layouts["demo.PreAndPostAlloc"].PtrSlots()))
	}

	// SelfRefAlloc: promoted to OpHeapAlloc!
	if got := len(layouts["demo.SelfRefAlloc"].PromotedAllocs()); got != 1 {
		t.Fatalf("SelfRefAlloc promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.SelfRefAlloc"), goir.OpHeapAlloc) != 1 {
		t.Fatal("SelfRefAlloc must promote self-referential struct to OpHeapAlloc")
	}

	// LoopAlloc: promoted to OpHeapAlloc in BOTH pkg.F and pkg.F$resume!
	if got := len(layouts["demo.LoopAlloc"].PromotedAllocs()); got != 1 {
		t.Fatalf("LoopAlloc promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.LoopAlloc"), goir.OpHeapAlloc) != 1 ||
		countOp(out.Func("demo.LoopAlloc$resume"), goir.OpHeapAlloc) != 1 {
		t.Fatal("LoopAlloc must promote loop-crossing OpAlloc to OpHeapAlloc in both initial and $resume")
	}
}

func TestLowerEdgeCasesErrorsAndPanicExit(t *testing.T) {
	if _, err := coro.Lower(nil, nil, coro.Options{}); err == nil {
		t.Fatal("Lower(nil) should return an error")
	}
	if err := coro.LowerInto(nil, nil, coro.Options{}); err == nil {
		t.Fatal("LowerInto(nil) should return an error")
	}

	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Function with BlockExit (panic) after suspend + OpPreemptCheck!
	fb := pkg.NewFuncBuilder("demo.MayPanic", sig)
	b0 := fb.NewBlock()
	bPanic := fb.NewBlock()
	bOk := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	bad := fb.Param(1)
	x := fb.Param(2)

	r, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	_, _ = b0.AddMemOp(goir.OpPreemptCheck, m1.ID(), 0, 0, 0, nil)
	b0.Set(goir.If(bad, bPanic.BlockID(), bOk.BlockID()))

	bPanic.Set(goir.Exit(x))
	sum := bOk.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), x)
	bOk.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb)

	// Invalid mode rejected cleanly.
	workBad := pkg.Derive()
	if err := coro.LowerInto(workBad, nil, coro.Options{Mode: coro.Mode(99)}); err == nil {
		t.Fatal("expected error for invalid Mode(99)")
	}
	// Frozen package rejected by LowerInto.
	if err := coro.LowerInto(pkg, nil, coro.Options{}); err == nil {
		t.Fatal("expected error calling LowerInto on frozen package")
	}

	// Nil facts conservatively lowers MayPanic (2 suspend sites: ChanRecv + PreemptCheck)
	// and preserves BlockExit in $resume cleanly!
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower(facts=nil) failed: %v", err)
	}
	fl := layouts["demo.MayPanic"]
	if fl == nil || len(fl.Sites) != 2 {
		t.Fatalf("expected 2 suspend sites (ChanRecv + PreemptCheck), got %+v", fl)
	}
	fRes := out.Func("demo.MayPanic$resume")
	hasExit := false
	for bi := range fRes.NumBlocks() {
		if fRes.Block(ssa.BlockID(bi)).Kind() == goir.BlockExit {
			hasExit = true
			break
		}
	}
	if !hasExit {
		t.Fatalf("expected BlockExit preserved in %s:\n%s", fRes.Sym(), fRes.String())
	}

	// AnalyzeFrame read-only helper matches Lower's computed layout.
	flReadOnly, err := coro.AnalyzeFrame(pkg, pkg.Func("demo.MayPanic"), nil, coro.Options{Mode: coro.ModeStackless})
	if err != nil || flReadOnly == nil || flReadOnly.Size != fl.Size || len(flReadOnly.Sites) != len(fl.Sites) {
		t.Fatalf("AnalyzeFrame mismatch: err=%v ro=%+v lower=%+v", err, flReadOnly, fl)
	}
}

func TestLowerTortureCFGs(t *testing.T) {
	// 1. Nested loops with suspend sites in BOTH outer loop and inner loop!
	t.Run("NestedLoopsDualSuspend", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.NestedLoops", sig)
		b0 := fb.NewBlock()
		bOutHdr := fb.NewBlock()
		bOutBody := fb.NewBlock()
		bInHdr := fb.NewBlock()
		bInBody := fb.NewBlock()
		bOutLatch := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		m := fb.Param(2)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bOutHdr.BlockID()))

		mOutPhi := bOutHdr.AddPhi(pkg.MemType(), m0)
		iPhi := bOutHdr.AddPhi(i64, c0.ID())
		sumOutPhi := bOutHdr.AddPhi(i64, c0.ID())
		outCond := bOutHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bOutHdr.Set(goir.If(outCond.ID(), bOutBody.BlockID(), bExit.BlockID()))

		// Outer suspend (site 1)
		rOut, mAfterOut := bOutBody.AddMemOp(goir.OpChanRecv, mOutPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sumAfterOut := bOutBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sumOutPhi.ID(), rOut[0].ID())
		bOutBody.Set(goir.Plain(bInHdr.BlockID()))

		mInPhi := bInHdr.AddPhi(pkg.MemType(), mAfterOut.ID())
		jPhi := bInHdr.AddPhi(i64, c0.ID())
		sumInPhi := bInHdr.AddPhi(i64, sumAfterOut.ID())
		inCond := bInHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, jPhi.ID(), m)
		bInHdr.Set(goir.If(inCond.ID(), bInBody.BlockID(), bOutLatch.BlockID()))

		// Inner suspend (site 2)
		rIn, mAfterIn := bInBody.AddMemOp(goir.OpChanRecv, mInPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sumInNext := bInBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sumInPhi.ID(), rIn[0].ID())
		jNext := bInBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, jPhi.ID(), c1.ID())
		bInBody.Set(goir.Plain(bInHdr.BlockID(),
			goir.PhiIncoming{Phi: mInPhi.ID(), Value: mAfterIn.ID()},
			goir.PhiIncoming{Phi: jPhi.ID(), Value: jNext.ID()},
			goir.PhiIncoming{Phi: sumInPhi.ID(), Value: sumInNext.ID()},
		))

		iNext := bOutLatch.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bOutLatch.Set(goir.Plain(bOutHdr.BlockID(),
			goir.PhiIncoming{Phi: mOutPhi.ID(), Value: mInPhi.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: sumOutPhi.ID(), Value: sumInPhi.ID()},
		))

		bExit.Set(goir.Ret(sumOutPhi.ID()))
		pkg.AddFunc(fb)

		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("NestedLoops Lower failed: %v", err)
		}
		fl := layouts["demo.NestedLoops"]
		if !fl.HasLoopSuspend() || fl.ResumeCold() || len(fl.Sites) != 2 {
			t.Fatalf("unexpected NestedLoops layout: hasLoop=%v cold=%v sites=%d",
				fl.HasLoopSuspend(), fl.ResumeCold(), len(fl.Sites))
		}
		if len(out.Func("demo.NestedLoops").Loops()) != 2 {
			t.Fatalf("initial NestedLoops lost nested loop structure: got %d loops",
				len(out.Func("demo.NestedLoops").Loops()))
		}
	})

	// 2. Single-block self-loop with parallel Phi swap (a, b = b, a + v) across suspend!
	t.Run("SelfLoopParallelPhiSwap", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.SelfLoopSwap", sig)
		b0 := fb.NewBlock()
		bLoop := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		a0 := fb.Param(1)
		bInit := fb.Param(2)
		n := fb.Param(3)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bLoop.BlockID()))

		mPhi := bLoop.AddPhi(pkg.MemType(), m0)
		iPhi := bLoop.AddPhi(i64, c0.ID())
		aPhi := bLoop.AddPhi(i64, a0)
		bPhi := bLoop.AddPhi(i64, bInit)

		// Two suspends inside the same self-loop block!
		r1, m1 := bLoop.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		r2, m2 := bLoop.AddMemOp(goir.OpChanRecv, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		tmp := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, aPhi.ID(), r1[0].ID())
		nextB := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, tmp.ID(), r2[0].ID())
		iNext := bLoop.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		cond := bLoop.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iNext.ID(), n)
		// Self-loop edge swaps (a <- bPhi, b <- nextB)!
		bLoop.Set(goir.If(cond.ID(), bLoop.BlockID(), bExit.BlockID()).WithEdgePhis(0,
			goir.PhiIncoming{Phi: mPhi.ID(), Value: m2.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: aPhi.ID(), Value: bPhi.ID()},
			goir.PhiIncoming{Phi: bPhi.ID(), Value: nextB.ID()},
		))

		bExit.Set(goir.Ret(nextB.ID()))
		pkg.AddFunc(fb)

		out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("SelfLoopSwap Lower failed: %v", err)
		}
		if !out.Func("demo.SelfLoopSwap$resume").Valid() {
			t.Fatal("missing SelfLoopSwap$resume")
		}
	})

	// 3. Unreachable dead block + dead Phi + zero-sized struct{} + pre-suspend non-escaping alloc vs address-escaped alloc.
	t.Run("UnreachableDeadPhiZeroSizedAndAllocPrecision", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ptrI64 := pkg.AddPointerType(i64)
		ptrPtrI64 := pkg.AddPointerType(ptrI64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		emptyStruct := pkg.AddStructType("demo.Empty", nil)

		sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrPtrI64, i64, emptyStruct}, []goir.TypeID{i64, emptyStruct}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.EdgeMix", sig)
		b0 := fb.NewBlock()
		bDead := fb.NewBlock()
		bJoin := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		outSlot := fb.Param(1)
		x := fb.Param(2)
		emptyVal := fb.Param(3)

		// Safe pre-suspend-only OpAlloc (loaded before suspend, address never escapes or survives) -> NOT promoted!
		preOnly, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, preOnly[0].ID(), x)
		preLoaded, m3 := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, preOnly[0].ID())

		// Escaped OpAlloc: *outSlot = &escLoc BEFORE suspend (&escLoc not used again in SSA) -> MUST promote!
		escLoc, m4 := b0.AddMemOp(goir.OpAlloc, m3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		_, m5 := b0.AddMemOp(goir.OpStore, m4.ID(), 0, 0, 0, nil, outSlot, escLoc[0].ID())

		// Suspend site #1
		r, m6 := b0.AddMemOp(goir.OpChanRecv, m5.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bJoin.BlockID()))

		// Unreachable block jumping to bJoin
		cDead := bDead.AddConstInt(i64, 999)
		bDead.Set(goir.Plain(bJoin.BlockID()))

		_ = bJoin.AddPhi(pkg.MemType(), m6.ID(), m0)
		_ = bJoin.AddPhi(i64, x, cDead.ID()) // dead Phi never used!
		livePhi := bJoin.AddPhi(i64, preLoaded[0].ID(), cDead.ID())
		sum := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, livePhi.ID(), r[0].ID())
		bJoin.Set(goir.Ret(sum.ID(), emptyVal))
		pkg.AddFunc(fb)

		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("EdgeMix Lower failed: %v", err)
		}
		fl := layouts["demo.EdgeMix"]
		// Exactly 1 promoted alloc (escLoc), NOT preOnly!
		if len(fl.PromotedAllocs()) != 1 {
			t.Fatalf("expected 1 promoted alloc (escLoc only), got %d", len(fl.PromotedAllocs()))
		}
		fInit := out.Func("demo.EdgeMix")
		if countOp(fInit, goir.OpHeapAlloc) != 1 || countOp(fInit, goir.OpAlloc) != 1 {
			t.Fatalf("expected 1 OpHeapAlloc + 1 OpAlloc in EdgeMix, got %d / %d",
				countOp(fInit, goir.OpHeapAlloc), countOp(fInit, goir.OpAlloc))
		}
		// Zero-sized struct{} MUST NOT consume any FrameSlot!
		for _, sl := range fl.Slots {
			if sl.Size == 0 {
				t.Fatalf("zero-sized value must not be spilled into FrameLayout: %+v", sl)
			}
		}
	})

	// 4. Closed-world ipa.Analyze monomorphic non-suspending OpIfaceCall vs shared stdlib conservative OpIfaceCall.
	t.Run("MonomorphicNonSuspendingIfaceVsSharedStd", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		ifaceT := pkg.AddInterfaceType("demo.Getter", nil)
		symSlot := pkg.AddSymbol("Getter.Get")

		sig := pkg.AddFuncType([]goir.TypeID{ifaceT}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("demo.UseGetter", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		g := fb.Param(0)
		res, _ := b0.AddMemOp(goir.OpIfaceCall, m0, 0, symSlot, 0, []goir.TypeID{i64}, g)
		b0.Set(goir.Ret(res[0].ID()))
		pkg.AddFunc(fb)

		sum := &goir.RawSummary{
			PkgPath: "demo",
			Funcs: []goir.FuncSummary{
				{Sym: "demo.UseGetter", IfaceCallSlots: []string{"Getter.Get"}, IsRoot: true},
				{Sym: "(*demo.Impl).Get"}, // pure non-suspending implementation!
			},
			BoxedImpls: []goir.IfaceImpl{
				{SlotKey: "Getter.Get", ConcreteMethod: "(*demo.Impl).Get"},
			},
		}

		// Closed-world: mono target (*demo.Impl).Get is non-suspending -> UseGetter NOT split!
		closedFacts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{})
		outClosed, err := coro.Lower(pkg, closedFacts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower(closedFacts) failed: %v", err)
		}
		if outClosed.Func("demo.UseGetter$resume").Valid() || outClosed.OwnsFunc(outClosed.Func("demo.UseGetter")) {
			t.Fatal("closed-world monomorphic non-suspending OpIfaceCall should not split UseGetter")
		}

		// Shared stdlib (KeepAllSafeStd): IfaceSlotForPkg is conservative -> UseGetter MUST split!
		sharedFacts := ipa.Analyze([]*goir.RawSummary{sum}, ipa.PlanOptions{KeepAllSafeStd: []string{"demo"}})
		outShared, err := coro.Lower(pkg, sharedFacts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower(sharedFacts) failed: %v", err)
		}
		if !outShared.Func("demo.UseGetter$resume").Valid() {
			t.Fatal("shared-stdlib OpIfaceCall must conservatively split UseGetter")
		}
	})
}

func TestLowerAllocPromotionParamAliasesReturn(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	ptrPtrI64 := pkg.AddPointerType(ptrI64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	idSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	splitSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{ptrI64, i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.Id", idSig)
	pkg.NewFunc("demo.Split", splitSig)
	symId := pkg.AddSymbol("demo.Id")
	symSplit := pkg.AddSymbol("demo.Split")

	// 1. q := Id(&local) where Id is !ParamEscapes(0) && ParamAliasesReturn(0):
	//    q survives across <-ch -> MUST promote local OpAlloc to OpHeapAlloc!
	sig1 := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("demo.AliasAcrossSuspend", sig1)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	ch := fb1.Param(0)
	x := fb1.Param(1)
	loc, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc[0].ID(), x)
	q, m3 := b0.AddCall(m2.ID(), symId, []goir.TypeID{ptrI64}, loc[0].ID())
	r, m4 := b0.AddMemOp(goir.OpChanRecv, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	v, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, q[0].ID())
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, v[0].ID(), r[0].ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb1)

	// 2. q := Id(&local); *out = q; <-ch -> q escapes via store before suspend -> MUST promote!
	sig2 := pkg.AddFuncType([]goir.TypeID{uptr, ptrPtrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("demo.AliasStoredBeforeSuspend", sig2)
	b2 := fb2.NewBlock()
	m20 := fb2.InitMem()
	ch2 := fb2.Param(0)
	outSlot := fb2.Param(1)
	x2 := fb2.Param(2)
	loc2, m21 := b2.AddMemOp(goir.OpAlloc, m20, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m22 := b2.AddMemOp(goir.OpStore, m21.ID(), 0, 0, 0, nil, loc2[0].ID(), x2)
	q2, m23 := b2.AddCall(m22.ID(), symId, []goir.TypeID{ptrI64}, loc2[0].ID())
	_, m24 := b2.AddMemOp(goir.OpStore, m23.ID(), 0, 0, 0, nil, outSlot, q2[0].ID())
	r2, _ := b2.AddMemOp(goir.OpChanRecv, m24.ID(), 0, 0, 0, []goir.TypeID{i64}, ch2)
	b2.Set(goir.Ret(r2[0].ID()))
	pkg.AddFunc(fb2)

	// 3. pAlias, scalar := Split(&local) where only return slot 0 aliases param 0:
	//    pAlias is used strictly before suspend and only scalar survives -> stays on native stack!
	fb3 := pkg.NewFuncBuilder("demo.AliasNonAliasingSlotOnly", sig1)
	b3 := fb3.NewBlock()
	m30 := fb3.InitMem()
	ch3 := fb3.Param(0)
	x3 := fb3.Param(1)
	loc3, m31 := b3.AddMemOp(goir.OpAlloc, m30, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m32 := b3.AddMemOp(goir.OpStore, m31.ID(), 0, 0, 0, nil, loc3[0].ID(), x3)
	spRes, m33 := b3.AddCall(m32.ID(), symSplit, []goir.TypeID{ptrI64, i64}, loc3[0].ID())
	preV, m34 := b3.AddMemOp(goir.OpLoad, m33.ID(), 0, 0, 0, []goir.TypeID{i64}, spRes[0].ID())
	r3, _ := b3.AddMemOp(goir.OpChanRecv, m34.ID(), 0, 0, 0, []goir.TypeID{i64}, ch3)
	t1 := b3.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, preV[0].ID(), spRes[1].ID())
	t2 := b3.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), r3[0].ID())
	b3.Set(goir.Ret(t2.ID()))
	pkg.AddFunc(fb3)

	facts := makeFacts("demo",
		goir.FuncSummary{
			Sym: "demo.Id",
			Escape: goir.LocalEscape{
				NoEscapeParamMask: 1,
				RetAliasParamMask: 1,
				RetSlotParamMasks: []uint64{1},
			},
		},
		goir.FuncSummary{
			Sym: "demo.Split",
			Escape: goir.LocalEscape{
				NoEscapeParamMask: 1,
				RetAliasParamMask: 1,
				RetSlotParamMasks: []uint64{1, 0},
			},
		},
		goir.FuncSummary{Sym: "demo.AliasAcrossSuspend", LocalSuspend: true, DirectCalls: []string{"demo.Id"}},
		goir.FuncSummary{Sym: "demo.AliasStoredBeforeSuspend", LocalSuspend: true, DirectCalls: []string{"demo.Id"}},
		goir.FuncSummary{Sym: "demo.AliasNonAliasingSlotOnly", LocalSuspend: true, DirectCalls: []string{"demo.Split"}},
	)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	if got := len(layouts["demo.AliasAcrossSuspend"].PromotedAllocs()); got != 1 {
		t.Fatalf("AliasAcrossSuspend promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.AliasAcrossSuspend"), goir.OpHeapAlloc) != 1 {
		t.Fatal("AliasAcrossSuspend must promote OpAlloc returned via Id across suspend")
	}

	if got := len(layouts["demo.AliasStoredBeforeSuspend"].PromotedAllocs()); got != 1 {
		t.Fatalf("AliasStoredBeforeSuspend promoted %d allocs, want 1", got)
	}
	if countOp(out.Func("demo.AliasStoredBeforeSuspend"), goir.OpHeapAlloc) != 1 {
		t.Fatal("AliasStoredBeforeSuspend must promote OpAlloc whose Id return was stored to memory")
	}

	if got := len(layouts["demo.AliasNonAliasingSlotOnly"].PromotedAllocs()); got != 0 {
		t.Fatalf("AliasNonAliasingSlotOnly promoted %d allocs, want 0 (non-aliasing slot only)", got)
	}
	if countOp(out.Func("demo.AliasNonAliasingSlotOnly"), goir.OpAlloc) != 1 {
		t.Fatal("AliasNonAliasingSlotOnly should keep OpAlloc on native stack")
	}
}

func TestLowerAllocPromotionDerivedProjectionsAndConservativeDefault(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	sliceI64 := pkg.AddSliceType(i64)
	ifaceT := pkg.AddInterfaceType("demo.Any", nil)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	symIntr := pkg.AddSymbol("runtime.customIntr")

	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. OpAlloc -> OpSliceMake -> OpSlicePtr live across suspend -> MUST promote!
	fbSlice := pkg.NewFuncBuilder("demo.SlicePtrAcrossSuspend", sig)
	b0 := fbSlice.NewBlock()
	m0 := fbSlice.InitMem()
	ch0 := fbSlice.Param(0)
	x0 := fbSlice.Param(1)
	c1 := b0.AddConstInt(i64, 1)
	loc0, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc0[0].ID(), x0)
	sl := b0.AddOp(goir.OpSliceMake, sliceI64, ssa.NoValue, 0, 0, i64, loc0[0].ID(), c1.ID(), c1.ID())
	sp := b0.AddOp(goir.OpSlicePtr, ptrI64, ssa.NoValue, 0, 0, 0, sl.ID())
	r0, m3 := b0.AddMemOp(goir.OpChanRecv, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, ch0)
	v0, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, sp.ID())
	sum0 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, v0[0].ID(), r0[0].ID())
	b0.Set(goir.Ret(sum0.ID()))
	pkg.AddFunc(fbSlice)

	// 2. OpAlloc -> OpMakeIface -> OpIfaceData live across suspend -> MUST promote!
	fbIface := pkg.NewFuncBuilder("demo.IfaceDataAcrossSuspend", sig)
	bi0 := fbIface.NewBlock()
	mi0 := fbIface.InitMem()
	chi := fbIface.Param(0)
	xi := fbIface.Param(1)
	loci, mi1 := bi0.AddMemOp(goir.OpAlloc, mi0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, mi2 := bi0.AddMemOp(goir.OpStore, mi1.ID(), 0, 0, 0, nil, loci[0].ID(), xi)
	ifc := bi0.AddOp(goir.OpMakeIface, ifaceT, ssa.NoValue, 0, 0, ptrI64, loci[0].ID())
	dp := bi0.AddOp(goir.OpIfaceData, ptrI64, ssa.NoValue, 0, 0, 0, ifc.ID())
	ri, mi3 := bi0.AddMemOp(goir.OpChanRecv, mi2.ID(), 0, 0, 0, []goir.TypeID{i64}, chi)
	vi, _ := bi0.AddMemOp(goir.OpLoad, mi3.ID(), 0, 0, 0, []goir.TypeID{i64}, dp.ID())
	sumi := bi0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vi[0].ID(), ri[0].ID())
	bi0.Set(goir.Ret(sumi.ID()))
	pkg.AddFunc(fbIface)

	// 3. OpAlloc passed to OpAtomic before suspend -> conservative default MUST promote!
	fbAtomic := pkg.NewFuncBuilder("demo.AtomicBeforeSuspend", sig)
	ba0 := fbAtomic.NewBlock()
	ma0 := fbAtomic.InitMem()
	cha := fbAtomic.Param(0)
	xa := fbAtomic.Param(1)
	loca, ma1 := ba0.AddMemOp(goir.OpAlloc, ma0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, ma2 := ba0.AddMemOp(goir.OpAtomic, ma1.ID(), 1, 0, 0, []goir.TypeID{i64}, loca[0].ID(), xa)
	ra, _ := ba0.AddMemOp(goir.OpChanRecv, ma2.ID(), 0, 0, 0, []goir.TypeID{i64}, cha)
	ba0.Set(goir.Ret(ra[0].ID()))
	pkg.AddFunc(fbAtomic)

	// 4. OpAlloc passed to OpIntrinsic before suspend -> conservative default MUST promote!
	fbIntr := pkg.NewFuncBuilder("demo.IntrinsicBeforeSuspend", sig)
	bn0 := fbIntr.NewBlock()
	mn0 := fbIntr.InitMem()
	chn := fbIntr.Param(0)
	locn, mn1 := bn0.AddMemOp(goir.OpAlloc, mn0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, mn2 := bn0.AddMemOp(goir.OpIntrinsic, mn1.ID(), 0, symIntr, 0, []goir.TypeID{i64}, locn[0].ID())
	rn, _ := bn0.AddMemOp(goir.OpChanRecv, mn2.ID(), 0, 0, 0, []goir.TypeID{i64}, chn)
	bn0.Set(goir.Ret(rn[0].ID()))
	pkg.AddFunc(fbIntr)

	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	for _, sym := range []string{
		"demo.SlicePtrAcrossSuspend",
		"demo.IfaceDataAcrossSuspend",
		"demo.AtomicBeforeSuspend",
		"demo.IntrinsicBeforeSuspend",
	} {
		if got := len(layouts[sym].PromotedAllocs()); got != 1 {
			t.Fatalf("%s promoted %d allocs, want 1", sym, got)
		}
		if countOp(out.Func(sym), goir.OpHeapAlloc) != 1 {
			t.Fatalf("%s must promote unsafe OpAlloc to OpHeapAlloc", sym)
		}
	}
}

func TestLowerDeepSinglePredChainAndErrorOnMalformedIR(t *testing.T) {
	// 1. Deep single-predecessor post-suspend chain exercises O(1) parent-linked
	//    valScope and O(1) memoized dominating TLS reuse across 64 blocks.
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	fb := pkg.NewFuncBuilder("demo.DeepChain", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	x := fb.Param(1)
	c1 := b0.AddConstInt(i64, 1)
	r0, mCur := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	curBlk := b0
	curVal := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r0[0].ID(), x).ID()
	for step := range 64 {
		next := fb.NewBlock()
		curBlk.Set(goir.Plain(next.BlockID()))
		curVal = next.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, curVal, c1.ID()).ID()
		if step == 32 {
			// Second suspend site dominated by b0 -> reuses b0's dominating %tls in O(1)!
			r2, mNext := next.AddMemOp(goir.OpChanRecv, mCur.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
			mCur = mNext
			curVal = next.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, curVal, r2[0].ID()).ID()
		}
		curBlk = next
	}
	curBlk.Set(goir.Ret(curVal))
	pkg.AddFunc(fb)

	out, err := coro.Lower(pkg, nil, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("DeepChain Lower failed: %v", err)
	}
	if got := countCallsTo(out.Func("demo.DeepChain"), coro.SymRuntimeTLSPtr); got != 1 {
		t.Fatalf("DeepChain emitted %d runtime.tlsPtr calls, want 1 (reused via O(1) IDom memoization)", got)
	}

	// 2. Malformed unterminated block returns a clean error instead of panicking.
	badPkg := goir.NewPackage("demo", 8, 8)
	bi64 := badPkg.AddBasicType(goir.TypeInt64)
	buptr := badPkg.AddBasicType(goir.TypeUnsafePtr)
	bSig := badPkg.AddFuncType([]goir.TypeID{buptr}, []goir.TypeID{bi64}, directive.CallConvGo, false)
	badFB := badPkg.NewFuncBuilder("demo.Malformed", bSig)
	bb0 := badFB.NewBlock()
	bm0 := badFB.InitMem()
	bch := badFB.Param(0)
	_, _ = bb0.AddMemOp(goir.OpChanRecv, bm0, 0, 0, 0, []goir.TypeID{bi64}, bch)
	// Deliberately omit bb0.Set(...) so bb0.Kind() == BlockInvalid!
	badPkg.AddFunc(badFB)

	if err := coro.LowerInto(badPkg, nil, coro.Options{Mode: coro.ModeStackless}); err == nil {
		t.Fatal("expected clean error on BlockInvalid terminator, got nil")
	}
}
