package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestColdSplitReadOnlyClosureAndFieldChainHoist(t *testing.T) {
	p := goir.NewPackage("example.com/rocs", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	pairT := p.AddStructType("Pair", []goir.FieldDesc{
		{Name: "A", TypeID: i64},
		{Name: "B", TypeID: ptrI64},
	})
	ptrPairT := p.AddPointerType(pairT)

	envPairT := p.AddStructType("envPair", []goir.FieldDesc{
		{Name: "p", TypeID: ptrPairT},
	})
	ptrEnvPairT := p.AddPointerType(envPairT)

	sigFn0 := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	sigDo := p.AddFuncType([]goir.TypeID{sigFn0}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/rocs.doSlow", sigDo)
	symDoSlow := p.AddSymbol("example.com/rocs.doSlow")

	sigSink := p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/rocs.sink", sigSink)
	symSink := p.AddSymbol("example.com/rocs.sink")

	sigLazy := p.AddFuncType([]goir.TypeID{ptrPairT}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/rocs.lazyInit", sigLazy)
	symLazy := p.AddSymbol("example.com/rocs.lazyInit")

	// Read-only closure body: loads *env.p and reads field A without mutating or escaping cell.
	fbROClo := p.NewFuncBuilder("example.com/rocs.roClosure", sigFn0)
	cb0 := fbROClo.NewBlock()
	env := cb0.AddOp(goir.OpClosureEnv, ptrEnvPairT, ssa.NoValue, 0, 0, 0)
	fEnv := cb0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrPairT), ssa.NoValue, 0, 0, 0, env.ID())
	cell := cb0.AddOp(goir.OpLoad, ptrPairT, fbROClo.InitMem(), 0, 0, 0, fEnv.ID())
	faA := cb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, cell.ID())
	valA := cb0.AddOp(goir.OpLoad, i64, fbROClo.InitMem(), 0, 0, 0, faA.ID())
	_, _ = cb0.AddCall(fbROClo.InitMem(), symSink, nil, valA.ID())
	cb0.Set(goir.Ret())
	_ = p.AddFunc(fbROClo)
	symROClo := p.AddSymbol("example.com/rocs.roClosure")

	// Mutating closure body: writes through *env.p -> must NOT exit back to SSA.
	fbMutClo := p.NewFuncBuilder("example.com/rocs.mutClosure", sigFn0)
	mb0 := fbMutClo.NewBlock()
	mEnv := mb0.AddOp(goir.OpClosureEnv, ptrEnvPairT, ssa.NoValue, 0, 0, 0)
	mfEnv := mb0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrPairT), ssa.NoValue, 0, 0, 0, mEnv.ID())
	mCell := mb0.AddOp(goir.OpLoad, ptrPairT, fbMutClo.InitMem(), 0, 0, 0, mfEnv.ID())
	mFaA := mb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, mCell.ID())
	c7 := mb0.AddConstInt(i64, 7)
	_, _ = mb0.AddMemOp(goir.OpStore, fbMutClo.InitMem(), 0, 0, 0, nil, mFaA.ID(), c7.ID())
	mb0.Set(goir.Ret())
	_ = p.AddFunc(fbMutClo)
	symMutClo := p.AddSymbol("example.com/rocs.mutClosure")

	// 1. Cold read-only closure cell exiting back to SSA (sync.Once.Do pattern).
	sigTestClo := p.AddFuncType([]goir.TypeID{boolT, pairT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	buildCloCase := func(name string, cloSym goir.SymID) {
		fb := p.NewFuncBuilder("example.com/rocs."+name, sigTestClo)
		b0 := fb.NewBlock()
		bCold := fb.NewBlock()
		bJoin := fb.NewBlock()
		al, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, pairT, []goir.TypeID{ptrPairT})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, al[0].ID(), fb.Param(1))
		b0.Set(goir.If(fb.Param(0), bCold.BlockID(), bJoin.BlockID()))

		clo, m3 := bCold.AddMemOp(goir.OpMakeClosure, m2.ID(), 0, cloSym, 0, []goir.TypeID{sigFn0}, al[0].ID())
		_, m4 := bCold.AddCall(m3.ID(), symDoSlow, nil, clo[0].ID())
		bCold.Set(goir.Plain(bJoin.BlockID()))

		mJoin := bJoin.AddPhi(p.MemType(), m2.ID(), m4.ID())
		ld := bJoin.AddOp(goir.OpLoad, pairT, mJoin.ID(), 0, 0, 0, al[0].ID())
		res := bJoin.AddOp(goir.OpSelectN, i64, ssa.NoValue, 0, 0, 0, ld.ID())
		bJoin.Set(goir.Ret(res.ID()))
		_ = p.AddFunc(fb)
	}
	buildCloCase("SplitReadOnlyClosureCell", symROClo)
	buildCloCase("KeepMutatingClosureCell", symMutClo)

	// 2. Read-only struct field chain + IDom hoist across cold inner lazyInit (extensionMap.Has pattern).
	sigHoist := p.AddFuncType([]goir.TypeID{boolT, boolT, pairT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbH := p.NewFuncBuilder("example.com/rocs.SplitFieldChainWithHoist", sigHoist)
	hb0 := fbH.NewBlock()
	hbFast := fbH.NewBlock()
	hbColdHdr := fbH.NewBlock()
	hbLazy := fbH.NewBlock()
	hbAfterLazy := fbH.NewBlock()

	hal, hm1 := hb0.AddMemOp(goir.OpAlloc, fbH.InitMem(), 0, 0, pairT, []goir.TypeID{ptrPairT})
	_, hm2 := hb0.AddMemOp(goir.OpStore, hm1.ID(), 0, 0, 0, nil, hal[0].ID(), fbH.Param(2))
	hfa0 := hb0.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, hal[0].ID())
	hld0 := hb0.AddOp(goir.OpLoad, i64, hm2.ID(), 0, 0, 0, hfa0.ID())
	hb0.Set(goir.If(fbH.Param(0), hbFast.BlockID(), hbColdHdr.BlockID()))

	hbFast.Set(goir.Ret(hld0.ID()))

	hfa1 := hbColdHdr.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 1, 0, 0, hal[0].ID())
	hld1 := hbColdHdr.AddOp(goir.OpLoad, ptrI64, hm2.ID(), 0, 0, 0, hfa1.ID())
	_, hm3 := hbColdHdr.AddMemOp(goir.OpNilCheck, hm2.ID(), 0, 0, 0, nil, hld1.ID())
	hbColdHdr.Set(goir.If(fbH.Param(1), hbLazy.BlockID(), hbAfterLazy.BlockID()))

	_, hm4 := hbLazy.AddCall(hm3.ID(), symLazy, nil, hal[0].ID())
	hbLazy.Set(goir.Plain(hbAfterLazy.BlockID()))

	hmJoin := hbAfterLazy.AddPhi(p.MemType(), hm3.ID(), hm4.ID())
	hfa2 := hbAfterLazy.AddOp(goir.OpFieldAddr, ptrI64, ssa.NoValue, 0, 0, 0, hal[0].ID())
	hld2 := hbAfterLazy.AddOp(goir.OpLoad, i64, hmJoin.ID(), 0, 0, 0, hfa2.ID())
	hbAfterLazy.Set(goir.Ret(hld2.ID()))
	_ = p.AddFunc(fbH)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/rocs",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/rocs.doSlow", LocalSuspend: true},
			{Sym: "example.com/rocs.sink"},
			{Sym: "example.com/rocs.lazyInit", LocalSuspend: true},
			{Sym: "example.com/rocs.roClosure", DirectCalls: []string{"example.com/rocs.sink"}},
			{Sym: "example.com/rocs.mutClosure"},
			{Sym: "example.com/rocs.SplitReadOnlyClosureCell", DirectCalls: []string{"example.com/rocs.doSlow"}},
			{Sym: "example.com/rocs.KeepMutatingClosureCell", DirectCalls: []string{"example.com/rocs.doSlow"}},
			{Sym: "example.com/rocs.SplitFieldChainWithHoist", DirectCalls: []string{"example.com/rocs.lazyInit"}},
		},
	}}, [32]byte{5})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	fnRO := work.Func("example.com/rocs.SplitReadOnlyClosureCell")
	if b0S, b0H := countAllocOpsInBlock(fnRO, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("SplitReadOnlyClosureCell b0 want 0 allocs, got stack=%d heap=%d:\n%s", b0S, b0H, fnRO.String())
	}

	fnMut := work.Func("example.com/rocs.KeepMutatingClosureCell")
	if b0S, b0H := countAllocOpsInBlock(fnMut, 0); b0S != 0 || b0H != 1 {
		t.Fatalf("KeepMutatingClosureCell b0 want 1 heap alloc, got stack=%d heap=%d:\n%s", b0S, b0H, fnMut.String())
	}

	fnH := work.Func("example.com/rocs.SplitFieldChainWithHoist")
	if b0S, b0H := countAllocOpsInBlock(fnH, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("SplitFieldChainWithHoist b0 want 0 allocs, got stack=%d heap=%d:\n%s", b0S, b0H, fnH.String())
	}
	if allS, allH := countAllAllocOps(fnH); allS+allH != 1 {
		t.Fatalf("SplitFieldChainWithHoist want 1 cold alloc, got stack=%d heap=%d:\n%s", allS, allH, fnH.String())
	}
}
