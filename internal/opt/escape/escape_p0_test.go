package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestEscapeIntrinsicsPreventStackPromotion(t *testing.T) {
	p := goir.NewPackage("example.com/escintr", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	u8 := p.AddBasicType(goir.TypeUint8)
	strT := p.AddBasicType(goir.TypeString)
	bytesT := p.AddSliceType(u8)
	ptrI64 := p.AddPointerType(i64)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	sliceI64 := p.AddSliceType(i64)

	symUnsafeSlice := p.AddSymbol("unsafe.Slice")
	symSyscall := p.AddSymbol("llgo.syscall")
	symAsm := p.AddSymbol("llgo.asm")
	symMemcpy := p.AddSymbol("llvm.memcpy.p0.p0.i64")

	// 1. Local OpAlloc / OpHeapAlloc passed to OpIntrinsic (unsafe.Slice, llgo.syscall, llgo.asm)
	//    and OpLLVMIntrinsic (llvm.memcpy) MUST stay on heap (prevent UAF!).
	sig := p.AddFuncType([]goir.TypeID{uptr, strT}, nil, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/escintr.UseIntrinsics", sig)
	b0 := fb.NewBlock()
	c1 := b0.AddConstInt(i64, 1)
	c8 := b0.AddConstInt(i64, 8)

	aSlice, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	aSliceID := aSlice[0].Arg(0).ID()
	_, m2 := b0.AddMemOp(goir.OpIntrinsic, m1.ID(), 0, symUnsafeSlice, 0, []goir.TypeID{sliceI64}, aSlice[0].ID(), c1.ID())

	aSys, m3 := b0.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	aSysID := aSys[0].Arg(0).ID()
	_, m4 := b0.AddMemOp(goir.OpIntrinsic, m3.ID(), 0, symSyscall, 0, []goir.TypeID{i64}, aSys[0].ID())

	aAsm, m5 := b0.AddMemOp(goir.OpHeapAlloc, m4.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	aAsmID := aAsm[0].Arg(0).ID()
	_, m6 := b0.AddMemOp(goir.OpIntrinsic, m5.ID(), 0, symAsm, 0, nil, aAsm[0].ID())

	aMem, m7 := b0.AddMemOp(goir.OpAlloc, m6.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	aMemID := aMem[0].Arg(0).ID()
	_, m8 := b0.AddMemOp(goir.OpLLVMIntrinsic, m7.ID(), 0, symMemcpy, 0, nil, fb.Param(0), aMem[0].ID(), c8.ID())

	// []byte(s) passed to OpLLVMIntrinsic MUST be marked mutated/escaping (NO zero-copy FlagDStack).
	conv, m9 := b0.AddMemOp(goir.OpConvert, m8.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fb.Param(1))
	convID := conv[0].Arg(0).ID()
	_, _ = b0.AddMemOp(goir.OpLLVMIntrinsic, m9.ID(), 0, symMemcpy, 0, nil, conv[0].ID(), fb.Param(0), c8.ID())

	b0.Set(goir.Ret())
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	fn := work.Func("example.com/escintr.UseIntrinsics")
	for _, tc := range []struct {
		name string
		id   ssa.ValueID
	}{
		{"unsafe.Slice", aSliceID},
		{"llgo.syscall", aSysID},
		{"llgo.asm", aAsmID},
		{"llvm.memcpy", aMemID},
	} {
		if got := fn.Value(tc.id); got.Op() != goir.OpHeapAlloc {
			t.Fatalf("%s arg must be demoted/kept OpHeapAlloc to prevent UAF, got %s", tc.name, got.Op())
		}
	}
	if fn.Value(convID).UsesDStack() {
		t.Fatalf("[]byte(s) passed to OpLLVMIntrinsic must NOT be zero-copy (FlagDStack)")
	}
}

func TestEscapeLoopStoreAdjAndReusableBFSVisited(t *testing.T) {
	p := goir.NewPackage("example.com/loopadj", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)

	sig := p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/loopadj.StoreOutVsInLoop", sig)
	b0 := fb.NewBlock()
	bHead := fb.NewBlock()
	bBody := fb.NewBlock()
	bExit := fb.NewBlock()

	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	// Outer-loop container (does not escape function itself, so stays OpAlloc).
	outerBox, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	outerBoxID := outerBox[0].Arg(0).ID()
	b0.Set(goir.Plain(bHead.BlockID()))

	iPhi := bHead.AddPhi(i64, c0.ID())
	mPhi := bHead.AddPhi(p.MemType(), m1.ID())
	cond := bHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), fb.Param(0))
	bHead.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	// Allocation 1: stored into outerBox (defined OUTSIDE loop) -> MUST stay OpHeapAlloc!
	escInLoop, ml1 := bBody.AddMemOp(goir.OpHeapAlloc, mPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	escInLoopID := escInLoop[0].Arg(0).ID()
	_, ml2 := bBody.AddMemOp(goir.OpStore, ml1.ID(), 0, 0, 0, nil, outerBox[0].ID(), escInLoop[0].ID())

	// Allocation 2: stored into innerBox (defined INSIDE same loop) -> BOTH promote to OpAlloc!
	innerBox, ml3 := bBody.AddMemOp(goir.OpHeapAlloc, ml2.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	innerBoxID := innerBox[0].Arg(0).ID()
	localInLoop, ml4 := bBody.AddMemOp(goir.OpHeapAlloc, ml3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	localInLoopID := localInLoop[0].Arg(0).ID()
	_, ml5 := bBody.AddMemOp(goir.OpStore, ml4.ID(), 0, 0, 0, nil, innerBox[0].ID(), localInLoop[0].ID())

	// Extra independent loop-local allocs exercising generation-stamped visited reuse.
	curMem := ml5
	var extraIDs []ssa.ValueID
	for range 8 {
		ex, nextM := bBody.AddMemOp(goir.OpHeapAlloc, curMem.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		extraIDs = append(extraIDs, ex[0].Arg(0).ID())
		curMem = nextM
	}

	iNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bBody.Set(goir.Plain(bHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: curMem.ID()},
	))
	bExit.Set(goir.Ret())
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	fn := work.Func("example.com/loopadj.StoreOutVsInLoop")
	if fn.Value(outerBoxID).Op() != goir.OpAlloc {
		t.Fatalf("outerBox should promote to OpAlloc, got %s", fn.Value(outerBoxID).Op())
	}
	if fn.Value(escInLoopID).Op() != goir.OpHeapAlloc {
		t.Fatalf("loop alloc stored into outer-loop box MUST stay OpHeapAlloc, got %s", fn.Value(escInLoopID).Op())
	}
	if fn.Value(innerBoxID).Op() != goir.OpAlloc || fn.Value(localInLoopID).Op() != goir.OpAlloc {
		t.Fatalf("loop-contained alloc + innerBox should promote to OpAlloc, got (%s, %s)",
			fn.Value(innerBoxID).Op(), fn.Value(localInLoopID).Op())
	}
	for i, id := range extraIDs {
		if fn.Value(id).Op() != goir.OpAlloc {
			t.Fatalf("extra loop-local alloc[%d] should promote to OpAlloc, got %s", i, fn.Value(id).Op())
		}
	}
}

func TestEscapeSpecFactsOverlayAvoidsFalseCrossSuspendHeap(t *testing.T) {
	p := goir.NewPackage("example.com/specesc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	specSym := "example.com/specesc.$spec.Helper$p0=Pure"
	p.NewFunc(specSym, voidSig)
	symSpec := p.AddSymbol(specSym)

	fnSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/specesc.Caller", fnSig)
	b0 := fb.NewBlock()
	loc, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	locID := loc[0].Arg(0).ID()
	_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, loc[0].ID(), fb.Param(0))
	_, m3 := b0.AddCall(m2.ID(), symSpec, nil)
	ld, _ := b0.AddMemOp(goir.OpLoad, m3.ID(), 0, 0, 0, []goir.TypeID{i64}, loc[0].ID())
	b0.Set(goir.Ret(ld[0].ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/specesc",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/specesc.Caller", LocalSuspend: true},
		},
	}}, [32]byte{7})

	// Without SpecFacts overlay: unknown $spec symbol conservatively suspends -> OpHeapAlloc.
	workNoOverlay := p.Derive()
	if err := escape.Run(workNoOverlay, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run (no overlay) failed: %v", err)
	}
	if got := workNoOverlay.Func("example.com/specesc.Caller").Value(locID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("without SpecFacts overlay, unknown $spec must keep loc OpHeapAlloc, got %s", got.Op())
	}

	// With SpecFacts overlay (MaySuspend=false): loc promotes to OpAlloc!
	workOverlay := p.Derive()
	overlay := map[string]ipa.FuncFacts{
		specSym: ipa.NewFuncFacts(true, false, false, false, ipa.EscapeSummary{}),
	}
	if err := escape.Run(workOverlay, facts, escape.Options{SpecFacts: overlay}); err != nil {
		t.Fatalf("escape.Run (with overlay) failed: %v", err)
	}
	if got := workOverlay.Func("example.com/specesc.Caller").Value(locID); got.Op() != goir.OpAlloc {
		t.Fatalf("with SpecFacts overlay (MaySuspend=false), loc must promote to OpAlloc, got %s", got.Op())
	}
}
