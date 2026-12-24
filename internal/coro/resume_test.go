package coro_test

import (
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLowerLoopSuspendAndHotColdResumePolicy(t *testing.T) {
	// Case A: Loop-suspending function:
	//   for i := 0; i < n; i++ { v := <-ch; sum += v }
	//   -> HasLoopSuspend() == true -> HOT (NEVER Cold/MinSize even under -Oz!)
	t.Run("LoopSuspend_AlwaysHot", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.LoopRecv", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bHdr.BlockID()))

		// Populate header with initial forward edge from b0; back-edge wired via WithEdgePhis!
		mPhi := bHdr.AddPhi(pkg.MemType(), m0)
		iPhi := bHdr.AddPhi(i64, c0.ID())
		sumPhi := bHdr.AddPhi(i64, c0.ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		recvRes, mAfter := bBody.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		sumNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, sumPhi.ID(), recvRes[0].ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mAfter.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: sumPhi.ID(), Value: sumNext.ID()},
		))

		bExit.Set(goir.Ret(sumPhi.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.LoopRecv", LocalSuspend: true})

		for _, optSize := range []bool{false, true} {
			layouts := make(map[string]*coro.FrameLayout)
			out, err := coro.Lower(pkg, facts, coro.Options{
				Mode:         coro.ModeStackless,
				OptimizeSize: optSize,
				Layouts:      layouts,
			})
			if err != nil {
				t.Fatalf("Lower(optSize=%v) failed: %v", optSize, err)
			}
			fl := layouts["demo.LoopRecv"]
			if !fl.HasLoopSuspend() {
				t.Fatal("expected HasLoopSuspend() == true")
			}
			if fl.ResumeCold() || fl.ResumeMinSize() || fl.ResumeOpt() != coro.ResumeOptHot {
				t.Fatalf("loop-suspending $resume must be HOT even when optSize=%v, got %s", optSize, fl.ResumeOpt())
			}
			if out.Func("demo.LoopRecv$resume").IsNoInline() {
				t.Fatal("hot loop-suspending $resume should not be tagged NoInline")
			}
			// Both pkg.F and pkg.F$resume MUST retain a reducible natural loop!
			if got := len(out.Func("demo.LoopRecv").Loops()); got != 1 {
				t.Fatalf("initial LoopRecv loop count = %d, want 1 (100%% reducible)", got)
			}
			if got := len(out.Func("demo.LoopRecv$resume").Loops()); got != 1 {
				t.Fatalf("LoopRecv$resume loop count = %d, want 1 (steady-state loop)", got)
			}
		}
	})

	// Case B: Small straight-line single-suspend -> Cold + MinSize!
	t.Run("SmallStraightLine_ColdMinSize", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.SmallCont", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch := fb.Param(0)
		x := fb.Param(1)
		recvRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, recvRes[0].ID(), x)
		b0.Set(goir.Ret(sum.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.SmallCont", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		fl := layouts["demo.SmallCont"]
		if fl.HasLoopSuspend() || fl.PostSuspendHasLoop() {
			t.Fatal("expected no loops for SmallCont")
		}
		if !fl.ResumeCold() || !fl.ResumeMinSize() || fl.ResumeOpt() != coro.ResumeOptColdMinSize {
			t.Fatalf("small straight-line $resume should be Cold+MinSize, got %s", fl.ResumeOpt())
		}
		if !out.Func("demo.SmallCont$resume").IsNoInline() {
			t.Fatal("cold $resume should carry PolicyNoInline")
		}
	})

	// Case C: Acyclic single entry suspend + post-suspend loop -> HOT under -O2, Cold under -Oz!
	t.Run("AcyclicSuspendWithPostLoop_HotUnderO2_ColdUnderOz", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.EntrySuspThenLoop", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		// Single suspend BEFORE loop!
		vRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bHdr.BlockID()))

		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, vRes[0].ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), iPhi.ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		))

		bExit.Set(goir.Ret(accPhi.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.EntrySuspThenLoop", LocalSuspend: true})

		// Under -O2: MUST be HOT (Proposal 03, section 3.1)!
		layoutsO2 := make(map[string]*coro.FrameLayout)
		outO2, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layoutsO2})
		if err != nil {
			t.Fatalf("Lower(-O2) failed: %v", err)
		}
		flO2 := layoutsO2["demo.EntrySuspThenLoop"]
		if flO2.HasLoopSuspend() {
			t.Fatal("suspend is before loop; HasLoopSuspend() must be false")
		}
		if !flO2.PostSuspendHasLoop() {
			t.Fatal("expected PostSuspendHasLoop() == true")
		}
		if flO2.ResumeCold() || flO2.ResumeMinSize() {
			t.Fatalf("acyclic suspend + post-suspend loop must be HOT under -O2, got %s", flO2.ResumeOpt())
		}
		if len(outO2.Func("demo.EntrySuspThenLoop$resume").Loops()) != 1 {
			t.Fatal("expected post-suspend natural loop preserved inside $resume")
		}

		// Under -Oz: acyclic function allowed to be Cold + MinSize.
		layoutsOz := make(map[string]*coro.FrameLayout)
		_, err = coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, OptimizeSize: true, Layouts: layoutsOz})
		if err != nil {
			t.Fatalf("Lower(-Oz) failed: %v", err)
		}
		if !layoutsOz["demo.EntrySuspThenLoop"].ResumeCold() {
			t.Fatal("expected Cold+MinSize under explicit -Oz for acyclic suspend")
		}
	})

	// Case D: Acyclic single suspend + heavy straight-line post-suspend body (> SmallBodyThreshold) -> HOT!
	t.Run("HeavyStraightLine_HotUnderO2", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.HeavyPost", sig)
		b0 := fb.NewBlock()
		m0 := fb.InitMem()
		ch := fb.Param(0)
		x := fb.Param(1)
		recvRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		cur := recvRes[0].ID()
		for range 20 {
			cur = b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, cur, x).ID()
		}
		b0.Set(goir.Ret(cur))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.HeavyPost", LocalSuspend: true})
		layouts := make(map[string]*coro.FrameLayout)
		_, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		fl := layouts["demo.HeavyPost"]
		if fl.PostSuspendInsts() <= coro.DefaultSmallBodyThreshold {
			t.Fatalf("PostSuspendInsts() = %d, want > %d", fl.PostSuspendInsts(), coro.DefaultSmallBodyThreshold)
		}
		if fl.ResumeCold() || fl.ResumeMinSize() {
			t.Fatalf("heavy straight-line post-suspend body must be HOT under -O2, got %s", fl.ResumeOpt())
		}
	})
}

func TestLowerDiscardedResultVoidAndMultiReturn(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	retI64Sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	pkg.NewFunc("demo.GetVal", retI64Sig)
	symGetVal := pkg.AddSymbol("demo.GetVal")

	// 1. Void function discarding child's int64 return value -> passes nil retOut to child resume!
	voidSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	fbVoid := pkg.NewFuncBuilder("demo.DiscardAndVoid", voidSig)
	vb0 := fbVoid.NewBlock()
	vm0 := fbVoid.InitMem()
	_, _ = vb0.AddCall(vm0, symGetVal, []goir.TypeID{i64}) // return value completely unused!
	vb0.Set(goir.Ret())
	pkg.AddFunc(fbVoid)

	// 2. Multi-return function (int64, bool) receiving (int64, bool) from OpChanRecv.
	multiSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{i64, boolT}, directive.CallConvGo, false)
	fbMulti := pkg.NewFuncBuilder("demo.RecvOk", multiSig)
	mb0 := fbMulti.NewBlock()
	mm0 := fbMulti.InitMem()
	ch := fbMulti.Param(0)
	res, _ := mb0.AddMemOp(goir.OpChanRecv, mm0, 0, 0, 0, []goir.TypeID{i64, boolT}, ch)
	mb0.Set(goir.Ret(res[0].ID(), res[1].ID()))
	pkg.AddFunc(fbMulti)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.GetVal", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.DiscardAndVoid", DirectCalls: []string{"demo.GetVal"}},
		goir.FuncSummary{Sym: "demo.RecvOk", LocalSuspend: true},
	)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	// DiscardAndVoid$resume must pass ConstNil as arg[3] (retOut) of OpCallIndirect
	// and allocate 0 retSlot OpAllocs!
	fVoidRes := out.Func("demo.DiscardAndVoid$resume")
	if countOp(fVoidRes, goir.OpAlloc) != 0 {
		t.Fatalf("DiscardAndVoid$resume should allocate 0 retSlots when result discarded, got %d:\n%s",
			countOp(fVoidRes, goir.OpAlloc), fVoidRes.String())
	}
	foundNilRetOut := false
	for bi := range fVoidRes.NumBlocks() {
		b := fVoidRes.Block(ssa.BlockID(bi))
		for i := range b.NumValues() {
			v := fVoidRes.Value(b.ValueID(i))
			if v.Op() == goir.OpCallIndirect && v.NumArgs() == 4 && v.Arg(3).Op() == goir.OpConstNil {
				foundNilRetOut = true
			}
		}
	}
	if !foundNilRetOut {
		t.Fatalf("DiscardAndVoid$resume must pass nil retSlotArg to child.ResumeFn:\n%s", fVoidRes.String())
	}

	// RecvOk$resume must guard retOut != nil and store BOTH fields on the non-nil branch!
	fMultiRes := out.Func("demo.RecvOk$resume")
	verifyConditionalRetOutStore(t, fMultiRes)
	verifyUnlinkBeforeFree(t, fMultiRes)
}

func TestLowerSuspendingVsNonSuspendingDefer(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	deferSig := pkg.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	pkg.NewFunc("demo.SuspDefer", deferSig)
	pkg.NewFunc("demo.PureDefer", deferSig)
	symSuspDefer := pkg.AddSymbol("demo.SuspDefer")
	symPureDefer := pkg.AddSymbol("demo.PureDefer")

	fnSig := pkg.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Suspending defer: OpDeferRun MUST become a suspend site and &found promoted to heap!
	fbSusp := pkg.NewFuncBuilder("demo.WithSuspDefer", fnSig)
	b0 := fbSusp.NewBlock()
	m0 := fbSusp.InitMem()
	x := fbSusp.Param(0)
	found, m1 := b0.AddMemOp(goir.OpAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, found[0].ID(), x)
	dp, m3 := b0.AddMemOp(goir.OpDeferPush, m2.ID(), 0, symSuspDefer, 0, []goir.TypeID{uptr}, found[0].ID())
	_, m4 := b0.AddMemOp(goir.OpDeferRun, m3.ID(), 0, 0, 0, nil, dp[0].ID())
	retVal, _ := b0.AddMemOp(goir.OpLoad, m4.ID(), 0, 0, 0, []goir.TypeID{i64}, found[0].ID())
	b0.Set(goir.Ret(retVal[0].ID()))
	pkg.AddFunc(fbSusp)

	// 2. Non-suspending defer: 0 suspend sites -> untouched, zero-clone!
	fbPure := pkg.NewFuncBuilder("demo.WithPureDefer", fnSig)
	pb0 := fbPure.NewBlock()
	pm0 := fbPure.InitMem()
	px := fbPure.Param(0)
	pFound, pm1 := pb0.AddMemOp(goir.OpAlloc, pm0, 0, 0, i64, []goir.TypeID{ptrI64})
	_, pm2 := pb0.AddMemOp(goir.OpStore, pm1.ID(), 0, 0, 0, nil, pFound[0].ID(), px)
	pdp, pm3 := pb0.AddMemOp(goir.OpDeferPush, pm2.ID(), 0, symPureDefer, 0, []goir.TypeID{uptr}, pFound[0].ID())
	_, pm4 := pb0.AddMemOp(goir.OpDeferRun, pm3.ID(), 0, 0, 0, nil, pdp[0].ID())
	pRetVal, _ := pb0.AddMemOp(goir.OpLoad, pm4.ID(), 0, 0, 0, []goir.TypeID{i64}, pFound[0].ID())
	pb0.Set(goir.Ret(pRetVal[0].ID()))
	pkg.AddFunc(fbPure)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.SuspDefer", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.PureDefer"},
		goir.FuncSummary{Sym: "demo.WithSuspDefer", DirectCalls: []string{"demo.SuspDefer"}},
		goir.FuncSummary{Sym: "demo.WithPureDefer", DirectCalls: []string{"demo.PureDefer"}},
	)
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	if !out.Func("demo.WithSuspDefer$resume").Valid() {
		t.Fatal("expected demo.WithSuspDefer$resume for suspending defer")
	}
	if len(layouts["demo.WithSuspDefer"].PromotedAllocs()) != 1 {
		t.Fatalf("expected named return alloc promoted across suspending defer, got %d",
			len(layouts["demo.WithSuspDefer"].PromotedAllocs()))
	}
	if out.Func("demo.WithPureDefer$resume").Valid() || out.OwnsFunc(out.Func("demo.WithPureDefer")) {
		t.Fatal("non-suspending defer must not split or clone WithPureDefer")
	}
}

func TestLowerCompositePtrBitmapAndCFrameLimit(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	strT := pkg.AddBasicType(goir.TypeString)
	sliceI64 := pkg.AddSliceType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	// Mixed struct: { p *int64 @0; n int64 @8; q *int64 @16 } -> ptrs at words 0 and 2, NOT word 1!
	mixedT := pkg.AddStructType("demo.Mixed", []goir.FieldDesc{
		{Name: "p", TypeID: ptrI64},
		{Name: "n", TypeID: i64},
		{Name: "q", TypeID: ptrI64},
	})

	// 1. Composite pointer bitmap test.
	sig1 := pkg.AddFuncType([]goir.TypeID{uptr, strT, sliceI64, mixedT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := pkg.NewFuncBuilder("demo.CompositeBitmap", sig1)
	b0 := fb1.NewBlock()
	m0 := fb1.InitMem()
	ch := fb1.Param(0)
	s := fb1.Param(1)
	sl := fb1.Param(2)
	mx := fb1.Param(3)

	r, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	sLen := b0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, s)
	slLen := b0.AddOp(goir.OpSliceLen, i64, ssa.NoValue, 0, 0, 0, sl)
	// Keep mx live via a dummy store to a post-suspend alloc.
	mxSlot, m2 := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, mixedT, []goir.TypeID{pkg.AddPointerType(mixedT)})
	_, _ = b0.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, mxSlot[0].ID(), mx)
	t1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), sLen.ID())
	t2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), slLen.ID())
	b0.Set(goir.Ret(t2.ID()))
	pkg.AddFunc(fb1)

	// 2. Large frame (> 512B) -> UsesCFrame() MUST be false!
	bigArrT := pkg.AddArrayType(i64, 70) // 560 bytes > 512B CFrameMaxSize
	ptrBigArr := pkg.AddPointerType(bigArrT)
	sig2 := pkg.AddFuncType([]goir.TypeID{uptr, bigArrT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb2 := pkg.NewFuncBuilder("demo.BigFrame", sig2)
	bb0 := fb2.NewBlock()
	bm0 := fb2.InitMem()
	bch := fb2.Param(0)
	big := fb2.Param(1)
	br, bm1 := bb0.AddMemOp(goir.OpChanRecv, bm0, 0, 0, 0, []goir.TypeID{i64}, bch)
	bSlot, bm2 := bb0.AddMemOp(goir.OpAlloc, bm1.ID(), 0, 0, bigArrT, []goir.TypeID{ptrBigArr})
	_, _ = bb0.AddMemOp(goir.OpStore, bm2.ID(), 0, 0, 0, nil, bSlot[0].ID(), big)
	bb0.Set(goir.Ret(br[0].ID()))
	pkg.AddFunc(fb2)

	facts := makeFacts("demo",
		goir.FuncSummary{Sym: "demo.CompositeBitmap", LocalSuspend: true},
		goir.FuncSummary{Sym: "demo.BigFrame", LocalSuspend: true},
	)
	layouts := make(map[string]*coro.FrameLayout)
	_, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}

	fl1 := layouts["demo.CompositeBitmap"]
	if !fl1.UsesCFrame() {
		t.Fatalf("CompositeBitmap (%dB) should use cframe", fl1.Size)
	}
	// Check EVERY slot's exact pointer word bits!
	for _, sl := range fl1.Slots {
		baseW := int(sl.Offset / 8)
		switch sl.Type.Kind() {
		case goir.TypeString:
			if !fl1.HasPtrAtWord(baseW) || fl1.HasPtrAtWord(baseW+1) {
				t.Fatalf("string slot @%d: got words (%v,%v), want (true,false)",
					sl.Offset, fl1.HasPtrAtWord(baseW), fl1.HasPtrAtWord(baseW+1))
			}
		case goir.TypeSlice:
			if !fl1.HasPtrAtWord(baseW) || fl1.HasPtrAtWord(baseW+1) || fl1.HasPtrAtWord(baseW+2) {
				t.Fatalf("slice slot @%d: got words (%v,%v,%v), want (true,false,false)",
					sl.Offset, fl1.HasPtrAtWord(baseW), fl1.HasPtrAtWord(baseW+1), fl1.HasPtrAtWord(baseW+2))
			}
		case goir.TypeStruct:
			if !fl1.HasPtrAtWord(baseW) || fl1.HasPtrAtWord(baseW+1) || !fl1.HasPtrAtWord(baseW+2) {
				t.Fatalf("Mixed struct slot @%d: got words (%v,%v,%v), want (true,false,true)",
					sl.Offset, fl1.HasPtrAtWord(baseW), fl1.HasPtrAtWord(baseW+1), fl1.HasPtrAtWord(baseW+2))
			}
		}
	}

	fl2 := layouts["demo.BigFrame"]
	if fl2.Size <= coro.CFrameMaxSize || fl2.UsesCFrame() {
		t.Fatalf("BigFrame (Size=%d) must exceed %dB and have UsesCFrame()==false", fl2.Size, coro.CFrameMaxSize)
	}
}

func TestLowerIfaceCallChanSelectAndSwitchPostCFG(t *testing.T) {
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	ifaceT := pkg.AddInterfaceType("demo.Worker", nil)
	symSlot := pkg.AddSymbol("Worker.Do")

	sig := pkg.AddFuncType([]goir.TypeID{ifaceT, uptr, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.DispatchWork", sig)
	b0 := fb.NewBlock()
	bDef := fb.NewBlock()
	bC1 := fb.NewBlock()
	bC2 := fb.NewBlock()
	bJoin := fb.NewBlock()

	m0 := fb.InitMem()
	w := fb.Param(0)
	ch := fb.Param(1)
	tag := fb.Param(2)

	// Site 1: unresolved OpIfaceCall (conservatively suspends!)
	r1, m1 := b0.AddMemOp(goir.OpIfaceCall, m0, 0, symSlot, 0, []goir.TypeID{i64}, w)
	b0.Set(goir.Switch(tag, bDef.BlockID(),
		goir.SwitchCase{Value: 1, Target: bC1.BlockID()},
		goir.SwitchCase{Value: 2, Target: bC2.BlockID()},
	))

	// Default: no suspend
	c0 := bDef.AddConstInt(i64, 0)
	bDef.Set(goir.Plain(bJoin.BlockID()))

	// Case 1: OpChanSend (site 2)
	_, mC1 := bC1.AddMemOp(goir.OpChanSend, m1.ID(), 0, 0, 0, nil, ch, r1[0].ID())
	c10 := bC1.AddConstInt(i64, 10)
	bC1.Set(goir.Plain(bJoin.BlockID()))

	// Case 2: OpChanSelect (site 3)
	selRes, mC2 := bC2.AddMemOp(goir.OpChanSelect, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
	bC2.Set(goir.Plain(bJoin.BlockID()))

	_ = bJoin.AddPhi(pkg.MemType(), m1.ID(), mC1.ID(), mC2.ID())
	vPhi := bJoin.AddPhi(i64, c0.ID(), c10.ID(), selRes[0].ID())
	res := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vPhi.ID(), r1[0].ID())
	bJoin.Set(goir.Ret(res.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{
		Sym:            "demo.DispatchWork",
		IfaceCallSlots: []string{"Worker.Do"},
		LocalSuspend:   true,
	})
	layouts := make(map[string]*coro.FrameLayout)
	out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts})
	if err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	fl := layouts["demo.DispatchWork"]
	if fl == nil || len(fl.Sites) != 3 {
		t.Fatalf("expected 3 suspend sites (IfaceCall, ChanSend, ChanSelect), got %+v", fl)
	}
	fRes := out.Func("demo.DispatchWork$resume")
	if !fRes.Valid() {
		t.Fatal("missing DispatchWork$resume")
	}
	verifyUnlinkBeforeFree(t, fRes)
	verifyConditionalRetOutStore(t, fRes)
}

func TestLowerRealFrameLayoutScannedByFormalBitmapScanner(t *testing.T) {
	// Bridge real Stage 5 coro.Lower FrameLayout output directly into
	// scanFrameChainByBitmap from corosplit_formal_test.go!
	pkg := goir.NewPackage("demo", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)

	sig := pkg.AddFuncType([]goir.TypeID{uptr, ptrI64, ptrI64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("demo.ParentScan", sig)
	b0 := fb.NewBlock()
	m0 := fb.InitMem()
	ch := fb.Param(0)
	p1 := fb.Param(1)
	p2 := fb.Param(2)
	k := fb.Param(3)

	r, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
	v1, m2 := b0.AddMemOp(goir.OpLoad, m1.ID(), 0, 0, 0, []goir.TypeID{i64}, p1)
	v2, _ := b0.AddMemOp(goir.OpLoad, m2.ID(), 0, 0, 0, []goir.TypeID{i64}, p2)
	s1 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, r[0].ID(), v1[0].ID())
	s2 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s1.ID(), v2[0].ID())
	s3 := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, s2.ID(), k)
	b0.Set(goir.Ret(s3.ID()))
	pkg.AddFunc(fb)

	facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.ParentScan", LocalSuspend: true})
	layouts := make(map[string]*coro.FrameLayout)
	if _, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless, Layouts: layouts}); err != nil {
		t.Fatalf("Lower failed: %v", err)
	}
	fl := layouts["demo.ParentScan"]
	if fl == nil || len(fl.PtrSlots()) != 2 || len(fl.Slots) != 3 {
		t.Fatalf("unexpected layout: slots=%d ptrSlots=%d", len(fl.Slots), len(fl.PtrSlots()))
	}

	childFL := coro.NewFrameLayout(8, 8)
	parentWords := make([]uint64, fl.Size/fl.ABI.WordSize)
	parentWords[0] = 0x2000 // Child link @ word 0
	parentWords[fl.Slots[0].Offset/8] = 0xAAA1
	parentWords[fl.Slots[1].Offset/8] = 0xBBB2
	parentWords[fl.Slots[2].Offset/8] = 0xDEAD // scalar k -> MUST NOT be scanned as GC root!

	heap := map[uint64]*rawCoroFrame{
		0x1000: {layout: fl, words: parentWords},
		0x2000: {layout: childFL, words: make([]uint64, childFL.Size/childFL.ABI.WordSize)},
	}
	roots, err := scanFrameChainByBitmap(heap, 0x1000)
	if err != nil {
		t.Fatalf("scanFrameChainByBitmap failed on real coro.Lower FrameLayout: %v", err)
	}
	slices.Sort(roots)
	if !slices.Equal(roots, []uint64{0xAAA1, 0xBBB2}) {
		t.Fatalf("bitmap-scanned roots = %#x, want [0xaaa1 0xbbb2]", roots)
	}
}

// assertNoTrivialPhis verifies that every OpPhi in fn has at least two distinct
// non-self incoming values (i.e. zero Phi(x, x) or Phi(x, phi) redundancies)
// and returns (totalDataPhis, totalMemPhis).
func assertNoTrivialPhis(t *testing.T, fn goir.Func) (dataPhis, memPhis int) {
	t.Helper()
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for pos := range b.NumValues() {
			vid := b.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() != goir.OpPhi {
				continue
			}
			var first ssa.ValueID
			distinct := 0
			for ai := range v.NumArgs() {
				arg := v.ArgID(ai)
				if arg == vid {
					continue
				}
				if distinct == 0 {
					first = arg
					distinct = 1
				} else if arg != first {
					distinct++
					break
				}
			}
			if distinct < 2 {
				t.Fatalf("%s b%d emitted trivial OpPhi %s (isMem=%v):\n%s",
					fn.Sym(), bi, v.String(), v.IsMemory(), fn.String())
			}
			if v.IsMemory() {
				memPhis++
			} else {
				dataPhis++
			}
		}
	}
	return dataPhis, memPhis
}

func TestResumeSSAPlannerEliminatesTrivialPhis(t *testing.T) {
	// (a) Diamond if/else after a suspend site: live values x and y defined before
	//     the diamond and used after the merge must NOT get trivial OpPhi(v, v)
	//     (nor trivial memory OpPhi(m, m)) in pkg.F$resume.
	t.Run("DiamondAfterSuspend_NoTrivialPhi", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, boolT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.DiamondPostSuspend", sig)
		b0 := fb.NewBlock()
		bThen := fb.NewBlock()
		bElse := fb.NewBlock()
		bJoin := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		cond := fb.Param(1)
		x := fb.Param(2)

		recvRes, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		y := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, recvRes[0].ID(), x)
		b0.Set(goir.If(cond, bThen.BlockID(), bElse.BlockID()))

		c10 := bThen.AddConstInt(i64, 10)
		a := bThen.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, y.ID(), c10.ID())
		bThen.Set(goir.Plain(bJoin.BlockID()))

		c20 := bElse.AddConstInt(i64, 20)
		b := bElse.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, y.ID(), c20.ID())
		bElse.Set(goir.Plain(bJoin.BlockID()))

		branchPhi := bJoin.AddPhi(i64, a.ID(), b.ID())
		t1 := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, branchPhi.ID(), x)
		res := bJoin.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, t1.ID(), y.ID())
		bJoin.Set(goir.Ret(res.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.DiamondPostSuspend", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fRes := out.Func("demo.DiamondPostSuspend$resume")
		dataPhis, memPhis := assertNoTrivialPhis(t, fRes)
		// Exactly ONE data Phi (branchPhi = Phi(a, b)) and ZERO memory Phis!
		if dataPhis != 1 || memPhis != 0 {
			t.Fatalf("DiamondPostSuspend$resume Phis = (%d data, %d mem), want (1 data, 0 mem):\n%s",
				dataPhis, memPhis, fRes.String())
		}
	})

	// (b) Post-suspend pure loop: loop-variant (i, acc) keep their 2 non-trivial
	//     Phis while loop-invariant live values (r0, inv, n) do NOT get trivial
	//     OpPhi(v, phi) at the 2-pred loop header.
	t.Run("PostSuspendLoopInvariant_NoTrivialHeaderPhi", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.PostLoopInv", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		inv := fb.Param(2)

		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		r0, _ := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bHdr.BlockID()))

		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, r0[0].ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		step := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), inv)
		accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, step.ID(), r0[0].ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		))

		outVal := bExit.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), inv)
		bExit.Set(goir.Ret(outVal.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.PostLoopInv", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fRes := out.Func("demo.PostLoopInv$resume")
		dataPhis, memPhis := assertNoTrivialPhis(t, fRes)
		// Exactly 2 data Phis (iPhi, accPhi) and 0 memory Phis (loop body is pure)!
		if dataPhis != 2 || memPhis != 0 {
			t.Fatalf("PostLoopInv$resume Phis = (%d data, %d mem), want (2 data, 0 mem):\n%s",
				dataPhis, memPhis, fRes.String())
		}
	})

	// (c) Loop containing a suspend site PLUS entry suspend and post-loop diamond:
	//     genuinely distinct fast-path vs reloaded definitions at the post-suspend
	//     multi-edge merge AND loop header MUST emit exact non-trivial OpPhis, while
	//     the post-loop diamond emits zero trivial Phis and passes full Verify().
	t.Run("LoopSuspendMultiEdgeMerge_ExactNonTrivialPhis", func(t *testing.T) {
		pkg := goir.NewPackage("demo", 8, 8)
		i64 := pkg.AddBasicType(goir.TypeInt64)
		boolT := pkg.AddBasicType(goir.TypeBool)
		uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
		sig := pkg.AddFuncType([]goir.TypeID{uptr, i64, i64, boolT}, []goir.TypeID{i64}, directive.CallConvGo, false)

		fb := pkg.NewFuncBuilder("demo.LoopSuspendMerge", sig)
		b0 := fb.NewBlock()
		bHdr := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()
		bL := fb.NewBlock()
		bR := fb.NewBlock()
		bDone := fb.NewBlock()

		m0 := fb.InitMem()
		ch := fb.Param(0)
		n := fb.Param(1)
		inv := fb.Param(2)
		flag := fb.Param(3)

		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		// Site 1 before loop: gives bHdr 2 preds inside $resume (b0.seg1 + back-edge).
		r0, m1 := b0.AddMemOp(goir.OpChanRecv, m0, 0, 0, 0, []goir.TypeID{i64}, ch)
		b0.Set(goir.Plain(bHdr.BlockID()))

		mPhi := bHdr.AddPhi(pkg.MemType(), m1.ID())
		iPhi := bHdr.AddPhi(i64, c0.ID())
		accPhi := bHdr.AddPhi(i64, r0[0].ID())
		cond := bHdr.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, iPhi.ID(), n)
		bHdr.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		// Site 2 inside loop: post-site merge joins fast-path bBody.seg0 with rnChildDone[1].
		r1, m2 := bBody.AddMemOp(goir.OpChanRecv, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, ch)
		tSum := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), r1[0].ID())
		accNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, tSum.ID(), inv)
		iNext := bBody.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHdr.BlockID(),
			goir.PhiIncoming{Phi: mPhi.ID(), Value: m2.ID()},
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: accPhi.ID(), Value: accNext.ID()},
		))

		// Post-loop diamond using accPhi and inv without redefining them.
		bExit.Set(goir.If(flag, bL.BlockID(), bR.BlockID()))
		c5 := bL.AddConstInt(i64, 5)
		lv := bL.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), c5.ID())
		bL.Set(goir.Plain(bDone.BlockID()))
		c7 := bR.AddConstInt(i64, 7)
		rv := bR.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, accPhi.ID(), c7.ID())
		bR.Set(goir.Plain(bDone.BlockID()))

		pick := bDone.AddPhi(i64, lv.ID(), rv.ID())
		final1 := bDone.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, pick.ID(), accPhi.ID())
		final2 := bDone.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, final1.ID(), inv)
		bDone.Set(goir.Ret(final2.ID()))
		pkg.AddFunc(fb)

		facts := makeFacts("demo", goir.FuncSummary{Sym: "demo.LoopSuspendMerge", LocalSuspend: true})
		out, err := coro.Lower(pkg, facts, coro.Options{Mode: coro.ModeStackless})
		if err != nil {
			t.Fatalf("Lower failed: %v", err)
		}
		if err := out.Verify(); err != nil {
			t.Fatalf("Verify failed: %v", err)
		}

		fRes := out.Func("demo.LoopSuspendMerge$resume")
		dataPhis, memPhis := assertNoTrivialPhis(t, fRes)
		// Must have genuinely non-trivial data & memory Phis at the loop header,
		// fast-path vs resumed site-2 merge, and post-loop pick merge, with zero
		// trivial Phis anywhere in $resume.
		if dataPhis < 4 || memPhis < 2 {
			t.Fatalf("expected non-trivial loop/merge Phis, got (%d data, %d mem):\n%s",
				dataPhis, memPhis, fRes.String())
		}
		// Initial entry pkg.F retains its 100% reducible natural loop while
		// $resume cleanly lowers the two-entry (pre-loop + in-loop) resume loop.
		if len(out.Func("demo.LoopSuspendMerge").Loops()) != 1 {
			t.Fatalf("expected 1 reducible natural loop in initial LoopSuspendMerge, got %d",
				len(out.Func("demo.LoopSuspendMerge").Loops()))
		}
	})
}
