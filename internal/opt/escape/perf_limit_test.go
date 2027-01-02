package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestZeroOnlyAllocEliminationAndGuards(t *testing.T) {
	p := goir.NewPackage("example.com/zeroelim", 8, 8)
	u32 := p.AddBasicType(goir.TypeUint32)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	bigNoScanArr := p.AddArrayType(u32, 4096) // 16 KiB pointer-free
	ptrBigNoScan := p.AddPointerType(bigNoScanArr)
	ptrArr := p.AddArrayType(ptrI64, 32) // 256 B pointer-bearing
	ptrPtrArr := p.AddPointerType(ptrArr)

	// 1. Large pointer-free OpStore(dst, OpConstZero) -> OpMemZero(dst), dead OpConstZero dropped.
	sigNoScan := p.AddFuncType([]goir.TypeID{ptrBigNoScan}, nil, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/zeroelim.ZeroConstStore", sigNoScan)
	b1 := fb1.NewBlock()
	z1 := b1.AddOp(goir.OpConstZero, bigNoScanArr, ssa.NoValue, 0, 0, 0)
	_ = b1.AddOp(goir.OpStore, 0, fb1.InitMem(), 0, 0, 0, fb1.Param(0), z1.ID())
	b1.Set(goir.Ret())
	_ = p.AddFunc(fb1)

	// 2. Read-only zero-initialized OpAlloc copied via OpMemCopy -> OpMemZero(dst), zero OpAlloc.
	fb2 := p.NewFuncBuilder("example.com/zeroelim.ZeroAllocCopy", sigNoScan)
	b2 := fb2.NewBlock()
	al2, m2a := b2.AddMemOp(goir.OpAlloc, fb2.InitMem(), 0, 0, bigNoScanArr, []goir.TypeID{ptrBigNoScan})
	m2b := b2.AddOp(goir.OpMemZero, 0, m2a.ID(), 0, 0, bigNoScanArr, al2[0].ID())
	_ = b2.AddOp(goir.OpMemCopy, 0, m2b.ID(), 0, 0, bigNoScanArr, fb2.Param(0), al2[0].ID())
	b2.Set(goir.Ret())
	_ = p.AddFunc(fb2)

	// 3. Guard: pointer-bearing OpStore(dst, OpConstZero) MUST NOT be rewritten to raw OpMemZero.
	sigPtr := p.AddFuncType([]goir.TypeID{ptrPtrArr}, nil, directive.CallConvGo, false)
	fb3 := p.NewFuncBuilder("example.com/zeroelim.GuardPtrZeroStore", sigPtr)
	b3 := fb3.NewBlock()
	z3 := b3.AddOp(goir.OpConstZero, ptrArr, ssa.NoValue, 0, 0, 0)
	_ = b3.AddOp(goir.OpStore, 0, fb3.InitMem(), 0, 0, 0, fb3.Param(0), z3.ID())
	b3.Set(goir.Ret())
	_ = p.AddFunc(fb3)

	// 4. Guard: mutated OpAlloc copied via OpMemCopy MUST NOT be eliminated.
	fb4 := p.NewFuncBuilder("example.com/zeroelim.GuardMutatedAllocCopy", sigNoScan)
	b4 := fb4.NewBlock()
	al4, m4a := b4.AddMemOp(goir.OpAlloc, fb4.InitMem(), 0, 0, bigNoScanArr, []goir.TypeID{ptrBigNoScan})
	m4b := b4.AddOp(goir.OpMemZero, 0, m4a.ID(), 0, 0, bigNoScanArr, al4[0].ID())
	c0 := b4.AddConstInt(i64, 0)
	elemPtr := b4.AddOp(goir.OpIndexAddr, p.AddPointerType(u32), ssa.NoValue, 0, 0, 0, al4[0].ID(), c0.ID())
	c7 := b4.AddConstInt(u32, 7)
	m4c := b4.AddOp(goir.OpStore, 0, m4b.ID(), 0, 0, 0, elemPtr.ID(), c7.ID())
	_ = b4.AddOp(goir.OpMemCopy, 0, m4c.ID(), 0, 0, bigNoScanArr, fb4.Param(0), al4[0].ID())
	b4.Set(goir.Ret())
	_ = p.AddFunc(fb4)

	if err := escape.Run(p, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := p.Verify(); err != nil {
		t.Fatalf("p.Verify: %v", err)
	}

	fn1 := p.Func("example.com/zeroelim.ZeroConstStore")
	if countOpEscape(fn1, goir.OpMemZero) != 1 || countOpEscape(fn1, goir.OpConstZero) != 0 {
		t.Fatalf("ZeroConstStore should rewrite OpStore(OpConstZero) -> OpMemZero:\n%s", fn1.String())
	}

	fn2 := p.Func("example.com/zeroelim.ZeroAllocCopy")
	if countOpEscape(fn2, goir.OpAlloc) != 0 || countOpEscape(fn2, goir.OpHeapAlloc) != 0 ||
		countOpEscape(fn2, goir.OpMemCopy) != 0 || countOpEscape(fn2, goir.OpMemZero) != 1 {
		t.Fatalf("ZeroAllocCopy should eliminate read-only zero OpAlloc and emit OpMemZero(dst):\n%s", fn2.String())
	}

	fn3 := p.Func("example.com/zeroelim.GuardPtrZeroStore")
	if countOpEscape(fn3, goir.OpMemZero) != 0 || countOpEscape(fn3, goir.OpStore) != 1 {
		t.Fatalf("GuardPtrZeroStore MUST preserve OpStore for pointer-bearing array:\n%s", fn3.String())
	}

	fn4 := p.Func("example.com/zeroelim.GuardMutatedAllocCopy")
	if countOpEscape(fn4, goir.OpMemCopy) != 1 || (countOpEscape(fn4, goir.OpAlloc)+countOpEscape(fn4, goir.OpHeapAlloc)) != 1 {
		t.Fatalf("GuardMutatedAllocCopy MUST preserve mutated alloc and OpMemCopy:\n%s", fn4.String())
	}
}

func TestPkgEscapeRefinementRecursiveClosureAndGuards(t *testing.T) {
	p := goir.NewPackage("example.com/pkgref", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	cbSig := p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false)
	envStruct := p.AddStructType("env", []goir.FieldDesc{
		{Name: "cell", TypeID: ptrI64},
	})
	ptrEnv := p.AddPointerType(envStruct)

	symHelper := p.AddSymbol("example.com/pkgref.helper")
	symClo := p.AddSymbol("example.com/pkgref.apply$func1")
	symApply := p.AddSymbol("example.com/pkgref.apply")
	symEscClo := p.AddSymbol("example.com/pkgref.esc$func1")
	symSink := p.AddSymbol("example.com/pkgref.globalSink")

	p.AddGlobal(goir.Global{Sym: "example.com/pkgref.globalSink", TypeID: cbSig})

	// helper(x int64, cb func(int64)) { cb(x) }
	fbH := p.NewFuncBuilder("example.com/pkgref.helper", p.AddFuncType([]goir.TypeID{i64, cbSig}, nil, directive.CallConvGo, false))
	bH := fbH.NewBlock()
	_, _ = bH.AddMemOp(goir.OpCallIndirect, fbH.InitMem(), 0, 0, cbSig, nil, fbH.Param(1), fbH.Param(0))
	bH.Set(goir.Ret())
	_ = p.AddFunc(fbH)

	// apply$func1(x int64) with env { cell *int64 }: updates *cell, calls apply(x-1) when x > 0.
	fbC := p.NewFuncBuilder("example.com/pkgref.apply$func1", cbSig)
	bC0 := fbC.NewBlock()
	bCRec := fbC.NewBlock()
	bCDone := fbC.NewBlock()
	envPtr := bC0.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	cellField := bC0.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, envPtr.ID())
	cellPtr := bC0.AddOp(goir.OpLoad, ptrI64, fbC.InitMem(), 0, 0, 0, cellField.ID())
	curVal := bC0.AddOp(goir.OpLoad, i64, fbC.InitMem(), 0, 0, 0, cellPtr.ID())
	sum := bC0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, curVal.ID(), fbC.Param(0))
	mC3 := bC0.AddOp(goir.OpStore, 0, fbC.InitMem(), 0, 0, 0, cellPtr.ID(), sum.ID())
	c0 := bC0.AddConstInt(i64, 0)
	gt := bC0.AddOp(goir.OpCmpGT, boolT, ssa.NoValue, 0, 0, 0, fbC.Param(0), c0.ID())
	bC0.Set(goir.If(gt.ID(), bCRec.BlockID(), bCDone.BlockID()))

	c1 := bCRec.AddConstInt(i64, 1)
	nextX := bCRec.AddOp(goir.OpSub, i64, ssa.NoValue, 0, 0, 0, fbC.Param(0), c1.ID())
	_, _ = bCRec.AddMemOp(goir.OpCall, mC3.ID(), 0, symApply, 0, []goir.TypeID{i64}, nextX.ID())
	bCRec.Set(goir.Plain(bCDone.BlockID()))
	bCDone.Set(goir.Ret())
	_ = p.AddFunc(fbC)

	// apply(n int64) int64: allocates capture cell, makes recursive closure, passes to helper.
	fbA := p.NewFuncBuilder("example.com/pkgref.apply", p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false))
	bA := fbA.NewBlock()
	cellA, mA1 := bA.AddMemOp(goir.OpHeapAlloc, fbA.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	mA2 := bA.AddOp(goir.OpStore, 0, mA1.ID(), 0, 0, 0, cellA[0].ID(), fbA.Param(0))
	cloA, mA3 := bA.AddMemOp(goir.OpMakeClosure, mA2.ID(), 0, symClo, 0, []goir.TypeID{cbSig}, cellA[0].ID())
	_, mA4 := bA.AddMemOp(goir.OpCall, mA3.ID(), 0, symHelper, 0, nil, fbA.Param(0), cloA[0].ID())
	resA := bA.AddOp(goir.OpLoad, i64, mA4.ID(), 0, 0, 0, cellA[0].ID())
	bA.Set(goir.Ret(resA.ID()))
	_ = p.AddFunc(fbA)

	// Escaping guard: closure stored into package global MUST keep capture cell OpHeapAlloc.
	fbEC := p.NewFuncBuilder("example.com/pkgref.esc$func1", cbSig)
	bEC := fbEC.NewBlock()
	envEC := bEC.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	cellF := bEC.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, envEC.ID())
	cp := bEC.AddOp(goir.OpLoad, ptrI64, fbEC.InitMem(), 0, 0, 0, cellF.ID())
	_ = bEC.AddOp(goir.OpStore, 0, fbEC.InitMem(), 0, 0, 0, cp.ID(), fbEC.Param(0))
	bEC.Set(goir.Ret())
	_ = p.AddFunc(fbEC)

	fbE := p.NewFuncBuilder("example.com/pkgref.escapingClosure", p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false))
	bE := fbE.NewBlock()
	cellE, mE1 := bE.AddMemOp(goir.OpHeapAlloc, fbE.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	mE2 := bE.AddOp(goir.OpStore, 0, mE1.ID(), 0, 0, 0, cellE[0].ID(), fbE.Param(0))
	cloE, mE3 := bE.AddMemOp(goir.OpMakeClosure, mE2.ID(), 0, symEscClo, 0, []goir.TypeID{cbSig}, cellE[0].ID())
	gAddr := bE.AddOp(goir.OpGlobalAddr, p.AddPointerType(cbSig), ssa.NoValue, 0, symSink, 0)
	_ = bE.AddOp(goir.OpStore, 0, mE3.ID(), 0, 0, 0, gAddr.ID(), cloE[0].ID())
	bE.Set(goir.Ret())
	_ = p.AddFunc(fbE)

	// Base IPA summaries deliberately start without NoEscapeParamMask on helper/apply
	// or EnvFieldNoEscapeMask on apply$func1 so refinePkgEscape must solve the mutual
	// recursion and capture-cell non-escape directly from the package GoIR bodies.
	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "example.com/pkgref",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/pkgref.apply", IsRoot: true, DirectCalls: []string{"example.com/pkgref.helper", "example.com/pkgref.apply$func1"}},
			{Sym: "example.com/pkgref.apply$func1", DirectCalls: []string{"example.com/pkgref.apply"}},
			{Sym: "example.com/pkgref.helper"},
			{Sym: "example.com/pkgref.escapingClosure", IsRoot: true, DirectCalls: []string{"example.com/pkgref.esc$func1"}},
			{Sym: "example.com/pkgref.esc$func1"},
		},
	}}, ipa.PlanOptions{})

	if err := escape.Run(p, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := escape.VerifySoundness(p, facts, nil); err != nil {
		t.Fatalf("escape.VerifySoundness: %v", err)
	}

	fnApply := p.Func("example.com/pkgref.apply")
	if countOpEscape(fnApply, goir.OpHeapAlloc) != 0 {
		t.Fatalf("apply recursive non-escaping capture cell must be promoted to OpAlloc:\n%s", fnApply.String())
	}
	if countOpEscape(fnApply, goir.OpAlloc) != 1 {
		t.Fatalf("apply expected 1 stack OpAlloc capture cell:\n%s", fnApply.String())
	}
	foundStackClo := false
	for bi := range fnApply.NumBlocks() {
		b := fnApply.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpMakeClosure && v.HasFlag(goir.FlagDStack) {
				foundStackClo = true
			}
		}
	}
	if !foundStackClo {
		t.Fatalf("apply OpMakeClosure must be stack-allocated (FlagDStack):\n%s", fnApply.String())
	}

	fnEsc := p.Func("example.com/pkgref.escapingClosure")
	if countOpEscape(fnEsc, goir.OpHeapAlloc) != 1 {
		t.Fatalf("escapingClosure capture cell MUST remain OpHeapAlloc:\n%s", fnEsc.String())
	}
	for bi := range fnEsc.NumBlocks() {
		b := fnEsc.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpMakeClosure && v.HasFlag(goir.FlagDStack) {
				t.Fatalf("escapingClosure OpMakeClosure MUST NOT get FlagDStack:\n%s", fnEsc.String())
			}
		}
	}
}

func TestByValClosurePromotionAfterMemZero(t *testing.T) {
	p := goir.NewPackage("example.com/byvalzero", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	cbSig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	envStruct := p.AddStructType("env", []goir.FieldDesc{
		{Name: "cell", TypeID: ptrI64},
	})
	ptrEnv := p.AddPointerType(envStruct)

	symClo := p.AddSymbol("example.com/byvalzero.make$func1")

	fbClo := p.NewFuncBuilder("example.com/byvalzero.make$func1", cbSig)
	bC := fbClo.NewBlock()
	envPtr := bC.AddOp(goir.OpClosureEnv, ptrEnv, ssa.NoValue, 0, 0, 0)
	cellF := bC.AddOp(goir.OpFieldAddr, p.AddPointerType(ptrI64), ssa.NoValue, 0, 0, 0, envPtr.ID())
	cellPtr := bC.AddOp(goir.OpLoad, ptrI64, fbClo.InitMem(), 0, 0, 0, cellF.ID())
	val := bC.AddOp(goir.OpLoad, i64, fbClo.InitMem(), 0, 0, 0, cellPtr.ID())
	sum := bC.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, val.ID(), fbClo.Param(0))
	bC.Set(goir.Ret(sum.ID()))
	_ = p.AddFunc(fbClo)

	fbMake := p.NewFuncBuilder("example.com/byvalzero.Make", p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{cbSig}, directive.CallConvGo, false))
	bM := fbMake.NewBlock()
	cell, m1 := bM.AddMemOp(goir.OpHeapAlloc, fbMake.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	m2 := bM.AddOp(goir.OpMemZero, 0, m1.ID(), 0, 0, i64, cell[0].ID())
	m3 := bM.AddOp(goir.OpStore, 0, m2.ID(), 0, 0, 0, cell[0].ID(), fbMake.Param(0))
	clo, _ := bM.AddMemOp(goir.OpMakeClosure, m3.ID(), 0, symClo, 0, []goir.TypeID{cbSig}, cell[0].ID())
	bM.Set(goir.Ret(clo[0].ID()))
	_ = p.AddFunc(fbMake)

	if err := escape.Run(p, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := p.Verify(); err != nil {
		t.Fatalf("p.Verify: %v", err)
	}

	fnMake := p.Func("example.com/byvalzero.Make")
	if countOpEscape(fnMake, goir.OpHeapAlloc) != 0 {
		t.Fatalf("Make OpMemZero+single-store cell should be promoted by value (zero OpHeapAlloc):\n%s", fnMake.String())
	}
	foundNoScan := false
	for bi := range fnMake.NumBlocks() {
		b := fnMake.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == goir.OpMakeClosure && v.HasFlag(goir.FlagNoScan) && v.NumArgs() == 1 && v.Arg(0).Type().Kind() == goir.TypeInt64 {
				foundNoScan = true
			}
		}
	}
	if !foundNoScan {
		t.Fatalf("Make OpMakeClosure should capture int64 by value with FlagNoScan:\n%s", fnMake.String())
	}
}
