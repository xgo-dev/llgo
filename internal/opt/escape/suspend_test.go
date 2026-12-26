package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestEscapeCrossSuspendPromotion(t *testing.T) {
	p := goir.NewPackage("example.com/coroesc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	takePtrSig := p.AddFuncType([]goir.TypeID{ptrI64}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/coroesc.Yield", voidSig)
	p.NewFunc("example.com/coroesc.NoYield", voidSig)
	p.NewFunc("example.com/coroesc.YieldWithPtr", takePtrSig)

	symYield := p.AddSymbol("example.com/coroesc.Yield")
	symNoYield := p.AddSymbol("example.com/coroesc.NoYield")
	symYieldWithPtr := p.AddSymbol("example.com/coroesc.YieldWithPtr")

	fnSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// (a) OpHeapAlloc whose pointer is used across a MaySuspend call stays OpHeapAlloc
	//     (preserving FlagNoScan for pointer-free int64, clearing it for *int64).
	fbA := p.NewFuncBuilder("example.com/coroesc.HeapAcrossSuspend", fnSig)
	bA := fbA.NewBlock()
	aScalar, mA1 := bA.AddMemOp(goir.OpHeapAlloc, fbA.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	aScalarID := aScalar[0].Arg(0).ID()
	aPtr, mA2 := bA.AddMemOp(goir.OpHeapAlloc, mA1.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	aPtrID := aPtr[0].Arg(0).ID()
	_, mA3 := bA.AddMemOp(goir.OpStore, mA2.ID(), 0, 0, 0, nil, aScalar[0].ID(), fbA.Param(0))
	_, mA4 := bA.AddMemOp(goir.OpStore, mA3.ID(), 0, 0, 0, nil, aPtr[0].ID(), aScalar[0].ID())
	_, mA5 := bA.AddCall(mA4.ID(), symYield, nil)
	loadedPtr, mA6 := bA.AddMemOp(goir.OpLoad, mA5.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, aPtr[0].ID())
	loadedVal, _ := bA.AddMemOp(goir.OpLoad, mA6.ID(), 0, 0, 0, []goir.TypeID{i64}, loadedPtr[0].ID())
	bA.Set(goir.Ret(loadedVal[0].ID()))
	_ = p.AddFunc(fbA)

	// (b) OpAlloc whose pointer is used across a MaySuspend call is promoted to OpHeapAlloc + FlagNoScan.
	fbB := p.NewFuncBuilder("example.com/coroesc.StackAllocAcrossSuspend", fnSig)
	bB := fbB.NewBlock()
	bAlloc, mB1 := bB.AddMemOp(goir.OpAlloc, fbB.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	bAllocID := bAlloc[0].Arg(0).ID()
	_, mB2 := bB.AddMemOp(goir.OpStore, mB1.ID(), 0, 0, 0, nil, bAlloc[0].ID(), fbB.Param(0))
	_, mB3 := bB.AddCall(mB2.ID(), symYield, nil)
	bLoad, _ := bB.AddMemOp(goir.OpLoad, mB3.ID(), 0, 0, 0, []goir.TypeID{i64}, bAlloc[0].ID())
	bB.Set(goir.Ret(bLoad[0].ID()))
	_ = p.AddFunc(fbB)

	// (c) OpHeapAlloc strictly BEFORE a MaySuspend call whose pointer uses all finish
	//     before the suspend call (loaded scalar value stays live across suspend,
	//     but pointer itself is dead at suspend) is STILL promoted to OpAlloc + FlagNoScan.
	fbC := p.NewFuncBuilder("example.com/coroesc.DeadBeforeSuspend", fnSig)
	bC := fbC.NewBlock()
	cAlloc, mC1 := bC.AddMemOp(goir.OpHeapAlloc, fbC.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	cAllocID := cAlloc[0].Arg(0).ID()
	_, mC2 := bC.AddMemOp(goir.OpStore, mC1.ID(), 0, 0, 0, nil, cAlloc[0].ID(), fbC.Param(0))
	cVal, mC3 := bC.AddMemOp(goir.OpLoad, mC2.ID(), 0, 0, 0, []goir.TypeID{i64}, cAlloc[0].ID())
	_, _ = bC.AddCall(mC3.ID(), symYield, nil)
	bC.Set(goir.Ret(cVal[0].ID()))
	_ = p.AddFunc(fbC)

	// (d) OpHeapAlloc strictly AFTER a MaySuspend call is promoted to OpAlloc + FlagNoScan.
	fbD := p.NewFuncBuilder("example.com/coroesc.AfterSuspend", fnSig)
	bD := fbD.NewBlock()
	_, mD1 := bD.AddCall(fbD.InitMem(), symYield, nil)
	dAlloc, mD2 := bD.AddMemOp(goir.OpHeapAlloc, mD1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	dAllocID := dAlloc[0].Arg(0).ID()
	_, mD3 := bD.AddMemOp(goir.OpStore, mD2.ID(), 0, 0, 0, nil, dAlloc[0].ID(), fbD.Param(0))
	dVal, _ := bD.AddMemOp(goir.OpLoad, mD3.ID(), 0, 0, 0, []goir.TypeID{i64}, dAlloc[0].ID())
	bD.Set(goir.Ret(dVal[0].ID()))
	_ = p.AddFunc(fbD)

	// (e) Identical cross-call pattern when facts.Func(fn.Sym()).MaySuspend() == false
	//     promotes to OpAlloc + FlagNoScan.
	fbE := p.NewFuncBuilder("example.com/coroesc.NonSuspendingFunc", fnSig)
	bE := fbE.NewBlock()
	eAlloc, mE1 := bE.AddMemOp(goir.OpHeapAlloc, fbE.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	eAllocID := eAlloc[0].Arg(0).ID()
	_, mE2 := bE.AddMemOp(goir.OpStore, mE1.ID(), 0, 0, 0, nil, eAlloc[0].ID(), fbE.Param(0))
	_, mE3 := bE.AddCall(mE2.ID(), symNoYield, nil)
	eLoad, _ := bE.AddMemOp(goir.OpLoad, mE3.ID(), 0, 0, 0, []goir.TypeID{i64}, eAlloc[0].ID())
	bE.Set(goir.Ret(eLoad[0].ID()))
	_ = p.AddFunc(fbE)

	// (f) OpHeapAlloc passed directly to a MaySuspend call (even with NoEscapeParamMask
	//     and no caller uses after the call) must stay OpHeapAlloc.
	fbF := p.NewFuncBuilder("example.com/coroesc.PassedToSuspendingCall", fnSig)
	bF := fbF.NewBlock()
	fAlloc, mF1 := bF.AddMemOp(goir.OpHeapAlloc, fbF.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	fAllocID := fAlloc[0].Arg(0).ID()
	_, mF2 := bF.AddMemOp(goir.OpStore, mF1.ID(), 0, 0, 0, nil, fAlloc[0].ID(), fbF.Param(0))
	_, _ = bF.AddCall(mF2.ID(), symYieldWithPtr, nil, fAlloc[0].ID())
	bF.Set(goir.Ret(fbF.Param(0)))
	_ = p.AddFunc(fbF)

	// (g1) OpHeapAlloc whose pointer is LIVE across OpPreemptCheck stays OpHeapAlloc
	//      when loop preemption is enabled, and promotes to OpAlloc under PolicyNoLoopPreempt.
	buildLoopPreemptLive := func(name string, policy goir.FuncPolicy) ssa.ValueID {
		fb := p.NewFuncBuilder(name, fnSig)
		fb.SetPolicy(policy)
		b0 := fb.NewBlock()
		bHead := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		lAlloc, m0 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		b0.Set(goir.Plain(bHead.BlockID()))

		iPhi := bHead.AddPhi(i64, c0.ID())
		mPhi := bHead.AddPhi(p.MemType(), m0.ID())
		cond := bHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), fb.Param(0))
		bHead.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		_, mp1 := bBody.AddMemOp(goir.OpPreemptCheck, mPhi.ID(), 0, 0, 0, nil)
		_, mp2 := bBody.AddMemOp(goir.OpStore, mp1.ID(), 0, 0, 0, nil, lAlloc[0].ID(), iPhi.ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHead.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mp2.ID()},
		))
		res, _ := bExit.AddMemOp(goir.OpLoad, mPhi.ID(), 0, 0, 0, []goir.TypeID{i64}, lAlloc[0].ID())
		bExit.Set(goir.Ret(res[0].ID()))
		_ = p.AddFunc(fb)
		return lAlloc[0].Arg(0).ID()
	}
	loopSuspID := buildLoopPreemptLive("example.com/coroesc.SuspendLoopAlloc", 0)
	loopNoPreemptID := buildLoopPreemptLive("example.com/coroesc.NoPreemptLoopAlloc", goir.PolicyNoLoopPreempt)

	// (g2) Multi-block loop-local OpAlloc whose live range spans bBody -> {bThen, bElse} -> bJoin
	//      and is DEAD at the header OpPreemptCheck stays stack-allocated (liveness-based).
	fbG2 := p.NewFuncBuilder("example.com/coroesc.LoopLocalDeadAtPoll", fnSig)
	g0 := fbG2.NewBlock()
	gHead := fbG2.NewBlock()
	gBody := fbG2.NewBlock()
	gThen := fbG2.NewBlock()
	gElse := fbG2.NewBlock()
	gJoin := fbG2.NewBlock()
	gExit := fbG2.NewBlock()
	gc0 := g0.AddConstInt(i64, 0)
	gc1 := g0.AddConstInt(i64, 1)
	gc2 := g0.AddConstInt(i64, 2)
	g0.Set(goir.Plain(gHead.BlockID()))

	giPhi := gHead.AddPhi(i64, gc0.ID())
	gsPhi := gHead.AddPhi(i64, gc0.ID())
	gmPhi := gHead.AddPhi(p.MemType(), fbG2.InitMem())
	_, gmPoll := gHead.AddMemOp(goir.OpPreemptCheck, gmPhi.ID(), 0, 0, 0, nil)
	gCond := gHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, giPhi.ID(), fbG2.Param(0))
	gHead.Set(goir.If(gCond.ID(), gBody.BlockID(), gExit.BlockID()))

	gAlloc, gmAlloc := gBody.AddMemOp(goir.OpAlloc, gmPoll.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	gAllocID := gAlloc[0].Arg(0).ID()
	gBranch := gBody.AddOp(goir.OpCmpEQ, boolT, 0, 0, 0, 0, giPhi.ID(), gc0.ID())
	gBody.Set(goir.If(gBranch.ID(), gThen.BlockID(), gElse.BlockID()))

	_, gmThen := gThen.AddMemOp(goir.OpStore, gmAlloc.ID(), 0, 0, 0, nil, gAlloc[0].ID(), gc1.ID())
	gThen.Set(goir.Plain(gJoin.BlockID()))

	_, gmElse := gElse.AddMemOp(goir.OpStore, gmAlloc.ID(), 0, 0, 0, nil, gAlloc[0].ID(), gc2.ID())
	gElse.Set(goir.Plain(gJoin.BlockID()))

	gmJoin := gJoin.AddPhi(p.MemType(), gmThen.ID(), gmElse.ID())
	gLoaded, gmLoad := gJoin.AddMemOp(goir.OpLoad, gmJoin.ID(), 0, 0, 0, []goir.TypeID{i64}, gAlloc[0].ID())
	gsNext := gJoin.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, gsPhi.ID(), gLoaded[0].ID())
	giNext := gJoin.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, giPhi.ID(), gc1.ID())
	gJoin.Set(goir.Plain(gHead.BlockID(),
		goir.PhiIncoming{Phi: giPhi.ID(), Value: giNext.ID()},
		goir.PhiIncoming{Phi: gsPhi.ID(), Value: gsNext.ID()},
		goir.PhiIncoming{Phi: gmPhi.ID(), Value: gmLoad.ID()},
	))
	gExit.Set(goir.Ret(gsPhi.ID()))
	_ = p.AddFunc(fbG2)

	// (h) Polymorphic OpIfaceCall conservatively treats the call as a suspend site
	//     when fn.MaySuspend() is true, keeping a live-across allocation on heap.
	ifaceT := p.AddInterfaceType("example.com/coroesc.Runner", nil)
	ifaceSig := p.AddFuncType([]goir.TypeID{ifaceT, i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	symPolySlot := p.AddSymbol("Runner.Run")
	fbH := p.NewFuncBuilder("example.com/coroesc.PolyIfaceAcrossSuspend", ifaceSig)
	bH := fbH.NewBlock()
	hAlloc, mH1 := bH.AddMemOp(goir.OpHeapAlloc, fbH.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	hAllocID := hAlloc[0].Arg(0).ID()
	_, mH2 := bH.AddMemOp(goir.OpStore, mH1.ID(), 0, 0, 0, nil, hAlloc[0].ID(), fbH.Param(1))
	_, mH3 := bH.AddMemOp(goir.OpIfaceCall, mH2.ID(), 0, symPolySlot, 0, nil, fbH.Param(0))
	hLoad, _ := bH.AddMemOp(goir.OpLoad, mH3.ID(), 0, 0, 0, []goir.TypeID{i64}, hAlloc[0].ID())
	bH.Set(goir.Ret(hLoad[0].ID()))
	_ = p.AddFunc(fbH)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/coroesc",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/coroesc.Yield", LocalSuspend: true},
				{Sym: "example.com/coroesc.NoYield", LocalSuspend: false},
				{
					Sym:          "example.com/coroesc.YieldWithPtr",
					LocalSuspend: true,
					Escape:       goir.LocalEscape{NoEscapeParamMask: 1 << 0},
				},
				{Sym: "example.com/coroesc.HeapAcrossSuspend", DirectCalls: []string{"example.com/coroesc.Yield"}},
				{Sym: "example.com/coroesc.StackAllocAcrossSuspend", DirectCalls: []string{"example.com/coroesc.Yield"}},
				{Sym: "example.com/coroesc.DeadBeforeSuspend", DirectCalls: []string{"example.com/coroesc.Yield"}},
				{Sym: "example.com/coroesc.AfterSuspend", DirectCalls: []string{"example.com/coroesc.Yield"}},
				{Sym: "example.com/coroesc.NonSuspendingFunc", DirectCalls: []string{"example.com/coroesc.NoYield"}},
				{Sym: "example.com/coroesc.PassedToSuspendingCall", DirectCalls: []string{"example.com/coroesc.YieldWithPtr"}},
				{Sym: "example.com/coroesc.SuspendLoopAlloc", LocalSuspend: true},
				{Sym: "example.com/coroesc.NoPreemptLoopAlloc", LocalSuspend: true},
				{Sym: "example.com/coroesc.LoopLocalDeadAtPoll", LocalSuspend: true},
				{Sym: "example.com/coroesc.PolyIfaceAcrossSuspend", IfaceCallSlots: []string{"Runner.Run"}},
			},
		},
	}, salt)

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	// (a) HeapAcrossSuspend: both stay OpHeapAlloc; int64 gets FlagNoScan, *int64 does not.
	fnA := work.Func("example.com/coroesc.HeapAcrossSuspend")
	if v := fnA.Value(aScalarID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() || v.UsesDStack() {
		t.Fatalf("(a) scalar alloc across suspend: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}
	if v := fnA.Value(aPtrID); v.Op() != goir.OpHeapAlloc || v.IsNoScan() || v.UsesDStack() {
		t.Fatalf("(a) pointer alloc across suspend: got op=%s flags=%#x, want OpHeapAlloc without FlagNoScan", v.Op(), v.Flags())
	}

	// (b) StackAllocAcrossSuspend: OpAlloc promoted to OpHeapAlloc + FlagNoScan.
	if v := work.Func("example.com/coroesc.StackAllocAcrossSuspend").Value(bAllocID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() {
		t.Fatalf("(b) OpAlloc across suspend: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (c) DeadBeforeSuspend: promoted to OpAlloc + FlagNoScan.
	if v := work.Func("example.com/coroesc.DeadBeforeSuspend").Value(cAllocID); v.Op() != goir.OpAlloc || !v.IsNoScan() {
		t.Fatalf("(c) dead-before-suspend alloc: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (d) AfterSuspend: promoted to OpAlloc + FlagNoScan.
	if v := work.Func("example.com/coroesc.AfterSuspend").Value(dAllocID); v.Op() != goir.OpAlloc || !v.IsNoScan() {
		t.Fatalf("(d) after-suspend alloc: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (e) NonSuspendingFunc: promoted to OpAlloc + FlagNoScan.
	if v := work.Func("example.com/coroesc.NonSuspendingFunc").Value(eAllocID); v.Op() != goir.OpAlloc || !v.IsNoScan() {
		t.Fatalf("(e) non-suspending func alloc: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (f) PassedToSuspendingCall: stays OpHeapAlloc + FlagNoScan.
	if v := work.Func("example.com/coroesc.PassedToSuspendingCall").Value(fAllocID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() {
		t.Fatalf("(f) alloc passed to suspending call: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (g1) Allocation live across OpPreemptCheck vs PolicyNoLoopPreempt loop.
	if v := work.Func("example.com/coroesc.SuspendLoopAlloc").Value(loopSuspID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() {
		t.Fatalf("(g1) alloc live across OpPreemptCheck: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}
	if v := work.Func("example.com/coroesc.NoPreemptLoopAlloc").Value(loopNoPreemptID); v.Op() != goir.OpAlloc || !v.IsNoScan() {
		t.Fatalf("(g1) alloc in PolicyNoLoopPreempt loop: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (g2) Multi-block loop-local OpAlloc dead at header OpPreemptCheck stays on stack.
	if v := work.Func("example.com/coroesc.LoopLocalDeadAtPoll").Value(gAllocID); v.Op() != goir.OpAlloc || !v.IsNoScan() {
		t.Fatalf("(g2) multi-block loop-local alloc dead at poll: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (h) Polymorphic OpIfaceCall keeps live-across alloc on heap.
	if v := work.Func("example.com/coroesc.PolyIfaceAcrossSuspend").Value(hAllocID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() {
		t.Fatalf("(h) alloc across polymorphic OpIfaceCall: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}
}
