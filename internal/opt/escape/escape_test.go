package escape_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestEscapeGuardsFrozenAndNil(t *testing.T) {
	if err := escape.Run(nil, nil, escape.Options{}); err == nil {
		t.Fatal("expected error on nil package")
	}
	p := goir.NewPackage("example.com/p", 8, 8)
	p.Freeze()
	if err := escape.Run(p, nil, escape.Options{}); err == nil {
		t.Fatal("expected error on frozen package")
	}
}

func TestEscapeAllocPromotionHeapRetentionAndZeroClone(t *testing.T) {
	p := goir.NewPackage("example.com/esc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)

	// 1. Non-escaping OpHeapAlloc of int64 -> promoted to OpAlloc + FlagNoScan.
	f1Sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb1 := p.NewFuncBuilder("example.com/esc.LocalInt", f1Sig)
	b1 := fb1.NewBlock()
	alloc1Res, mem1 := b1.AddMemOp(goir.OpHeapAlloc, fb1.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	alloc1ID := alloc1Res[0].Arg(0).ID()
	_, mem2 := b1.AddMemOp(goir.OpStore, mem1.ID(), 0, 0, 0, nil, alloc1Res[0].ID(), fb1.Param(0))
	load1, _ := b1.AddMemOp(goir.OpLoad, mem2.ID(), 0, 0, 0, []goir.TypeID{i64}, alloc1Res[0].ID())
	b1.Set(goir.Ret(load1[0].ID()))
	_ = p.AddFunc(fb1)

	// 2. Escaping OpAlloc (returned pointer) -> demoted to OpHeapAlloc + FlagNoScan.
	f2Sig := p.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb2 := p.NewFuncBuilder("example.com/esc.ReturnPtr", f2Sig)
	b2 := fb2.NewBlock()
	alloc2Res, _ := b2.AddMemOp(goir.OpAlloc, fb2.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	alloc2ID := alloc2Res[0].Arg(0).ID()
	b2.Set(goir.Ret(alloc2Res[0].ID()))
	_ = p.AddFunc(fb2)

	// 3. Container load-back escape: p := new(*int64); q := new(int64); *p = q; r := *p; return r
	//    p does NOT escape (OpAlloc, NO FlagNoScan because *int64 has pointers);
	//    q DOES escape through *p -> r -> return (OpHeapAlloc + FlagNoScan).
	fb3 := p.NewFuncBuilder("example.com/esc.LoadBackEscape", f2Sig)
	b3 := fb3.NewBlock()
	pRes, m31 := b3.AddMemOp(goir.OpHeapAlloc, fb3.InitMem(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	pAllocID := pRes[0].Arg(0).ID()
	qRes, m32 := b3.AddMemOp(goir.OpHeapAlloc, m31.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	qAllocID := qRes[0].Arg(0).ID()
	_, m33 := b3.AddMemOp(goir.OpStore, m32.ID(), 0, 0, 0, nil, pRes[0].ID(), qRes[0].ID())
	rRes, _ := b3.AddMemOp(goir.OpLoad, m33.ID(), 0, 0, 0, []goir.TypeID{ptrI64}, pRes[0].ID())
	b3.Set(goir.Ret(rRes[0].ID()))
	_ = p.AddFunc(fb3)

	// 4. Untouched function with no allocations -> zero-cloned.
	fb4 := p.NewFuncBuilder("example.com/esc.Untouched", f1Sig)
	b4 := fb4.NewBlock()
	b4.Set(goir.Ret(fb4.Param(0)))
	_ = p.AddFunc(fb4)
	p.Freeze()

	var diag bytes.Buffer
	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{Cache: &ssa.Cache{}, Debug: 1, DiagWriter: &diag}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	v1 := work.Func("example.com/esc.LocalInt").Value(alloc1ID)
	if v1.Op() != goir.OpAlloc || !v1.IsNoScan() || v1.UsesDStack() {
		t.Fatalf("LocalInt alloc: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v1.Op(), v1.Flags())
	}

	v2 := work.Func("example.com/esc.ReturnPtr").Value(alloc2ID)
	if v2.Op() != goir.OpHeapAlloc || !v2.IsNoScan() {
		t.Fatalf("ReturnPtr alloc: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v2.Op(), v2.Flags())
	}

	fn3 := work.Func("example.com/esc.LoadBackEscape")
	vp := fn3.Value(pAllocID)
	vq := fn3.Value(qAllocID)
	if vp.Op() != goir.OpAlloc || vp.IsNoScan() {
		t.Fatalf("LoadBackEscape container p: got op=%s flags=%#x, want OpAlloc without FlagNoScan", vp.Op(), vp.Flags())
	}
	if vq.Op() != goir.OpHeapAlloc || !vq.IsNoScan() {
		t.Fatalf("LoadBackEscape inner q: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", vq.Op(), vq.Flags())
	}

	if work.OwnsFunc(work.Func("example.com/esc.Untouched")) {
		t.Fatal("untouched function must remain zero-cloned")
	}
}

func TestEscapeSingle64KiBAndCumulative128KiBCaps(t *testing.T) {
	p := goir.NewPackage("example.com/caps", 8, 8)
	u8 := p.AddBasicType(goir.TypeUint8)
	arr64K := p.AddArrayType(u8, escape.MaxStackObjBytes)
	arrOver64K := p.AddArrayType(u8, escape.MaxStackObjBytes+1)
	arr48K := p.AddArrayType(u8, 48<<10)
	ptr64K := p.AddPointerType(arr64K)
	ptrOver64K := p.AddPointerType(arrOver64K)
	ptr48K := p.AddPointerType(arr48K)

	voidSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)

	// Single exact 64 KiB -> promoted to OpAlloc + FlagDStack + FlagNoScan.
	// Single 64 KiB + 1 -> exceeds MaxStackObjBytes -> stays OpHeapAlloc (no FlagDStack).
	fb1 := p.NewFuncBuilder("example.com/caps.SingleCap", voidSig)
	b1 := fb1.NewBlock()
	rExact, m1 := b1.AddMemOp(goir.OpHeapAlloc, fb1.InitMem(), 0, 0, arr64K, []goir.TypeID{ptr64K})
	exactID := rExact[0].Arg(0).ID()
	rOver, _ := b1.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, arrOver64K, []goir.TypeID{ptrOver64K})
	overID := rOver[0].Arg(0).ID()
	b1.Set(goir.Ret())
	_ = p.AddFunc(fb1)

	// Cumulative cap: three 48 KiB buffers (48 + 48 = 96 <= 128; +48 = 144 > 128).
	fb2 := p.NewFuncBuilder("example.com/caps.CumulativeCap", voidSig)
	b2 := fb2.NewBlock()
	rA, mA := b2.AddMemOp(goir.OpHeapAlloc, fb2.InitMem(), 0, 0, arr48K, []goir.TypeID{ptr48K})
	rB, mB := b2.AddMemOp(goir.OpHeapAlloc, mA.ID(), 0, 0, arr48K, []goir.TypeID{ptr48K})
	rC, _ := b2.AddMemOp(goir.OpHeapAlloc, mB.ID(), 0, 0, arr48K, []goir.TypeID{ptr48K})
	idA, idB, idC := rA[0].Arg(0).ID(), rB[0].Arg(0).ID(), rC[0].Arg(0).ID()
	b2.Set(goir.Ret())
	_ = p.AddFunc(fb2)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	fn1 := work.Func("example.com/caps.SingleCap")
	vExact := fn1.Value(exactID)
	vOver := fn1.Value(overID)
	if vExact.Op() != goir.OpAlloc || !vExact.UsesDStack() || !vExact.IsNoScan() {
		t.Fatalf("exact 64 KiB alloc: got op=%s flags=%#x, want OpAlloc + FlagDStack + FlagNoScan", vExact.Op(), vExact.Flags())
	}
	if vOver.Op() != goir.OpHeapAlloc || vOver.UsesDStack() || !vOver.IsNoScan() {
		t.Fatalf("64 KiB + 1 alloc: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan (no FlagDStack)", vOver.Op(), vOver.Flags())
	}

	fn2 := work.Func("example.com/caps.CumulativeCap")
	if fn2.Value(idA).Op() != goir.OpAlloc || !fn2.Value(idA).UsesDStack() {
		t.Fatalf("first 48 KiB alloc must be promoted to OpAlloc + FlagDStack")
	}
	if fn2.Value(idB).Op() != goir.OpAlloc || !fn2.Value(idB).UsesDStack() {
		t.Fatalf("second 48 KiB alloc (96 KiB cumulative) must be promoted to OpAlloc + FlagDStack")
	}
	if fn2.Value(idC).Op() != goir.OpHeapAlloc || fn2.Value(idC).UsesDStack() {
		t.Fatalf("third 48 KiB alloc (144 KiB > 128 KiB cap) must remain OpHeapAlloc without FlagDStack")
	}
}

func TestEscapeReadOnlyStringToBytesZeroCopy(t *testing.T) {
	p := goir.NewPackage("example.com/str", 8, 8)
	strT := p.AddBasicType(goir.TypeString)
	u8 := p.AddBasicType(goir.TypeUint8)
	bytesT := p.AddSliceType(u8)
	i64 := p.AddBasicType(goir.TypeInt64)

	roSig := p.AddFuncType([]goir.TypeID{bytesT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	p.NewFunc("example.com/str.HashRO", roSig)
	p.NewFunc("example.com/str.MutateInPlace", roSig)

	symRO := p.AddSymbol("example.com/str.HashRO")
	symMut := p.AddSymbol("example.com/str.MutateInPlace")

	callerSig := p.AddFuncType([]goir.TypeID{strT}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// 1. Read-only callee -> zero-copy []byte(s) gets FlagNoScan | FlagDStack!
	fbRO := p.NewFuncBuilder("example.com/str.UseRO", callerSig)
	bRO := fbRO.NewBlock()
	convRO, m1 := bRO.AddMemOp(goir.OpConvert, fbRO.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbRO.Param(0))
	convROID := convRO[0].Arg(0).ID()
	resRO, _ := bRO.AddCall(m1.ID(), symRO, []goir.TypeID{i64}, convRO[0].ID())
	bRO.Set(goir.Ret(resRO[0].ID()))
	_ = p.AddFunc(fbRO)

	// 2. Non-read-only callee (even though NoEscape!) -> cannot zero-copy (no FlagDStack).
	fbMut := p.NewFuncBuilder("example.com/str.UseMut", callerSig)
	bMut := fbMut.NewBlock()
	convMut, m2 := bMut.AddMemOp(goir.OpConvert, fbMut.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbMut.Param(0))
	convMutID := convMut[0].Arg(0).ID()
	resMut, _ := bMut.AddCall(m2.ID(), symMut, []goir.TypeID{i64}, convMut[0].ID())
	bMut.Set(goir.Ret(resMut[0].ID()))
	_ = p.AddFunc(fbMut)

	// 3. Local element mutation via OpIndexAddr + OpStore -> cannot zero-copy (no FlagDStack).
	ptrU8 := p.AddPointerType(u8)
	fbLocalMut := p.NewFuncBuilder("example.com/str.LocalMut", callerSig)
	bLM := fbLocalMut.NewBlock()
	convLM, m3 := bLM.AddMemOp(goir.OpConvert, fbLocalMut.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbLocalMut.Param(0))
	convLMID := convLM[0].Arg(0).ID()
	c0 := bLM.AddConstInt(i64, 0)
	cX := bLM.AddConstInt(u8, 'x')
	elemPtr := bLM.AddOp(goir.OpIndexAddr, ptrU8, 0, 0, 0, 0, convLM[0].ID(), c0.ID())
	_, _ = bLM.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, elemPtr.ID(), cX.ID())
	bLM.Set(goir.Ret(c0.ID()))
	_ = p.AddFunc(fbLocalMut)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/str",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/str.UseRO", DirectCalls: []string{"example.com/str.HashRO"}},
				{Sym: "example.com/str.UseMut", DirectCalls: []string{"example.com/str.MutateInPlace"}},
				{Sym: "example.com/str.LocalMut"},
				{
					Sym: "example.com/str.HashRO",
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 1 << 0,
						ReadOnlyParamMask: 1 << 0,
					},
				},
				{
					Sym: "example.com/str.MutateInPlace",
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 1 << 0,
						ReadOnlyParamMask: 0, // Mutates!
					},
				},
			},
		},
	}, salt)

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	vRO := work.Func("example.com/str.UseRO").Value(convROID)
	if !vRO.UsesDStack() || !vRO.IsNoScan() {
		t.Fatalf("read-only non-escaping []byte(s) should be zero-copy (FlagDStack|FlagNoScan), got flags=%#x", vRO.Flags())
	}
	vMut := work.Func("example.com/str.UseMut").Value(convMutID)
	if vMut.UsesDStack() {
		t.Fatalf("mutated []byte(s) must NOT be marked zero-copy (FlagDStack), got flags=%#x", vMut.Flags())
	}
	vLM := work.Func("example.com/str.LocalMut").Value(convLMID)
	if vLM.UsesDStack() {
		t.Fatalf("locally stored []byte(s) must NOT be marked zero-copy (FlagDStack), got flags=%#x", vLM.Flags())
	}
}

func TestEscapeSelectiveTwoReturnSlotFlowAndCoarseFallback(t *testing.T) {
	p := goir.NewPackage("example.com/slots", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	ptrI64 := p.AddPointerType(i64)

	pairSig := p.AddFuncType([]goir.TypeID{ptrI64, ptrI64}, []goir.TypeID{ptrI64, ptrI64}, directive.CallConvGo, false)
	p.NewFunc("example.com/slots.PairExact", pairSig)
	p.NewFunc("example.com/slots.PairCoarse", pairSig)

	symExact := p.AddSymbol("example.com/slots.PairExact")
	symCoarse := p.AddSymbol("example.com/slots.PairCoarse")

	callerSig := p.AddFuncType(nil, []goir.TypeID{ptrI64}, directive.CallConvGo, false)

	buildCaller := func(name string, calleeSym goir.SymID) (ssa.ValueID, ssa.ValueID) {
		fb := p.NewFuncBuilder(name, callerSig)
		b0 := fb.NewBlock()
		aRes, m1 := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
		bRes, m2 := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		callRes, _ := b0.AddCall(m2.ID(), calleeSym, []goir.TypeID{ptrI64, ptrI64}, aRes[0].ID(), bRes[0].ID())
		// Return ONLY slot 0; slot 1 is discarded!
		b0.Set(goir.Ret(callRes[0].ID()))
		_ = p.AddFunc(fb)
		return aRes[0].Arg(0).ID(), bRes[0].Arg(0).ID()
	}

	exactA, exactB := buildCaller("example.com/slots.CallerExact", symExact)
	coarseA, coarseB := buildCaller("example.com/slots.CallerCoarse", symCoarse)
	p.Freeze()

	var salt [32]byte
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{
		{
			PkgPath: "example.com/slots",
			Funcs: []goir.FuncSummary{
				{Sym: "example.com/slots.CallerExact", DirectCalls: []string{"example.com/slots.PairExact"}},
				{Sym: "example.com/slots.CallerCoarse", DirectCalls: []string{"example.com/slots.PairCoarse"}},
				{
					Sym: "example.com/slots.PairExact",
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 0b11,
						RetAliasParamMask: 0b11,
						RetSlotParamMasks: []uint64{0b01, 0b10}, // param0 -> slot0, param1 -> slot1
					},
				},
				{
					Sym: "example.com/slots.PairCoarse",
					Escape: goir.LocalEscape{
						NoEscapeParamMask: 0b11,
						RetAliasParamMask: 0b11, // Coarse only (RetSlotParamMasks omitted -> HasExactReturnSlots == false)
					},
				},
			},
		},
	}, salt)

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	fnExact := work.Func("example.com/slots.CallerExact")
	if fnExact.Value(exactA).Op() != goir.OpHeapAlloc {
		t.Fatalf("exact slot 0 (returned) param0 must stay OpHeapAlloc, got %s", fnExact.Value(exactA).Op())
	}
	if fnExact.Value(exactB).Op() != goir.OpAlloc {
		t.Fatalf("exact slot 1 (discarded) param1 must promote to OpAlloc, got %s", fnExact.Value(exactB).Op())
	}

	fnCoarse := work.Func("example.com/slots.CallerCoarse")
	if fnCoarse.Value(coarseA).Op() != goir.OpHeapAlloc || fnCoarse.Value(coarseB).Op() != goir.OpHeapAlloc {
		t.Fatalf("coarse fallback must conservatively keep BOTH allocs OpHeapAlloc, got (%s, %s)",
			fnCoarse.Value(coarseA).Op(), fnCoarse.Value(coarseB).Op())
	}
}

func TestEscapeSmallMapSliceClosureBoxAndLoopCarried(t *testing.T) {
	p := goir.NewPackage("example.com/misc", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	ptrI64 := p.AddPointerType(i64)
	sliceI64 := p.AddSliceType(i64)
	mapT := p.AddMapType(i64, i64)
	ifaceT := p.AddInterfaceType("example.com/misc.Any", nil)
	fnT := p.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	symClosure := p.AddSymbol("example.com/misc.closureBody")

	sig := p.AddFuncType([]goir.TypeID{i64}, []goir.TypeID{ptrI64}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("example.com/misc.AllKinds", sig)
	b0 := fb.NewBlock()
	bHead := fb.NewBlock()
	bBody := fb.NewBlock()
	bExit := fb.NewBlock()

	m0 := fb.InitMem()
	c4 := b0.AddConstInt(i64, 4)
	c64 := b0.AddConstInt(i64, 64)
	c0 := b0.AddConstInt(i64, 0)
	c1 := b0.AddConstInt(i64, 1)
	nilPtr := b0.AddConstNil(ptrI64)

	// Small non-escaping map -> FlagStackMap | FlagNoScan
	smallMap, m1 := b0.AddMemOp(goir.OpMapMake, m0, 0, 0, mapT, []goir.TypeID{mapT}, c4.ID())
	smallMapID := smallMap[0].Arg(0).ID()
	// Large non-escaping map (hint 64 > 8) -> NO FlagStackMap
	bigMap, m2 := b0.AddMemOp(goir.OpMapMake, m1.ID(), 0, 0, mapT, []goir.TypeID{mapT}, c64.ID())
	bigMapID := bigMap[0].Arg(0).ID()
	// Non-escaping constant-size slice -> FlagDStack | FlagNoScan
	localSlice, m3 := b0.AddMemOp(goir.OpSliceMake, m2.ID(), 0, 0, sliceI64, []goir.TypeID{sliceI64}, c4.ID())
	localSliceID := localSlice[0].Arg(0).ID()
	// Non-escaping closure & interface box -> FlagDStack | FlagNoScan
	localClos, m4 := b0.AddMemOp(goir.OpMakeClosure, m3.ID(), 0, symClosure, 0, []goir.TypeID{fnT}, c4.ID())
	localClosID := localClos[0].Arg(0).ID()
	localBox, m5 := b0.AddMemOp(goir.OpMakeIface, m4.ID(), 0, 0, i64, []goir.TypeID{ifaceT}, c4.ID())
	localBoxID := localBox[0].Arg(0).ID()

	b0.Set(goir.Plain(bHead.BlockID()))

	// Loop containing:
	// - loopCarriedAlloc flowing into header Phi (MUST stay OpHeapAlloc!)
	// - loopTempAlloc never leaving iteration (MUST promote to OpAlloc!)
	iPhi := bHead.AddPhi(i64, c0.ID())
	carriedPhi := bHead.AddPhi(ptrI64, nilPtr.ID())
	memPhi := bHead.AddPhi(p.MemType(), m5.ID())
	cond := bHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), fb.Param(0))
	bHead.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

	carriedRes, ml1 := bBody.AddMemOp(goir.OpHeapAlloc, memPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	carriedAllocID := carriedRes[0].Arg(0).ID()
	tempRes, ml2 := bBody.AddMemOp(goir.OpHeapAlloc, ml1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	tempAllocID := tempRes[0].Arg(0).ID()
	iNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
	bBody.Set(goir.Plain(bHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: carriedPhi.ID(), Value: carriedRes[0].ID()},
		goir.PhiIncoming{Phi: memPhi.ID(), Value: ml2.ID()},
	))

	// Return nilPtr (NOT carriedPhi!) to verify loop-carried Phi ALONE keeps carriedAlloc heap!
	bExit.Set(goir.Ret(nilPtr.ID()))
	_ = p.AddFunc(fb)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	fn := work.Func("example.com/misc.AllKinds")
	if !fn.Value(smallMapID).HasFlag(goir.FlagStackMap) || !fn.Value(smallMapID).IsNoScan() {
		t.Fatalf("small non-escaping map should have FlagStackMap|FlagNoScan, got %#x", fn.Value(smallMapID).Flags())
	}
	if fn.Value(bigMapID).HasFlag(goir.FlagStackMap) {
		t.Fatalf("large-hint map must NOT have FlagStackMap, got %#x", fn.Value(bigMapID).Flags())
	}
	if !fn.Value(localSliceID).UsesDStack() || !fn.Value(localSliceID).IsNoScan() {
		t.Fatalf("small constant-cap non-escaping slice should have FlagDStack|FlagNoScan, got %#x", fn.Value(localSliceID).Flags())
	}
	if !fn.Value(localClosID).UsesDStack() || !fn.Value(localClosID).IsNoScan() {
		t.Fatalf("non-escaping closure should have FlagDStack|FlagNoScan, got %#x", fn.Value(localClosID).Flags())
	}
	if !fn.Value(localBoxID).UsesDStack() || !fn.Value(localBoxID).IsNoScan() {
		t.Fatalf("non-escaping interface box should have FlagDStack|FlagNoScan, got %#x", fn.Value(localBoxID).Flags())
	}
	if fn.Value(carriedAllocID).Op() != goir.OpHeapAlloc {
		t.Fatalf("loop-carried allocation flowing into header Phi must stay OpHeapAlloc, got %s", fn.Value(carriedAllocID).Op())
	}
	if fn.Value(tempAllocID).Op() != goir.OpAlloc {
		t.Fatalf("loop-local temporary allocation must promote to OpAlloc, got %s", fn.Value(tempAllocID).Op())
	}
	_ = strings.Contains(fn.String(), "AllKinds")
}

func TestEscapeSliceCopyChanSelectAtomicThreeArgSliceMakeAndUnknownAlloc(t *testing.T) {
	p := goir.NewPackage("example.com/escbugs", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)
	slicePtrI64 := p.AddSliceType(ptrI64)
	sliceI64 := p.AddSliceType(i64)

	// 1. OpSliceCopy(dst, src) with pointer elements:
	//    p := new(int64); src := make([]*int64, 1); src[0] = p;
	//    dst := make([]*int64, 1); copy(dst, src); return dst
	//    p MUST escape (stay OpHeapAlloc) because copy transfers p into returned dst!
	copySig := p.AddFuncType(nil, []goir.TypeID{slicePtrI64}, directive.CallConvGo, false)
	fbCopy := p.NewFuncBuilder("example.com/escbugs.SliceCopyPtrEscape", copySig)
	bC := fbCopy.NewBlock()
	c0 := bC.AddConstInt(i64, 0)
	c1 := bC.AddConstInt(i64, 1)
	pRes, mc1 := bC.AddMemOp(goir.OpHeapAlloc, fbCopy.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	pAllocID := pRes[0].Arg(0).ID()
	srcRes, mc2 := bC.AddMemOp(goir.OpSliceMake, mc1.ID(), 0, 0, slicePtrI64, []goir.TypeID{slicePtrI64}, c1.ID())
	srcIdx := bC.AddOp(goir.OpIndexAddr, ptrPtrI64, 0, 0, 0, 0, srcRes[0].ID(), c0.ID())
	_, mc3 := bC.AddMemOp(goir.OpStore, mc2.ID(), 0, 0, 0, nil, srcIdx.ID(), pRes[0].ID())
	dstRes, mc4 := bC.AddMemOp(goir.OpSliceMake, mc3.ID(), 0, 0, slicePtrI64, []goir.TypeID{slicePtrI64}, c1.ID())
	_, _ = bC.AddMemOp(goir.OpSliceCopy, mc4.ID(), 0, 0, 0, nil, dstRes[0].ID(), srcRes[0].ID())
	bC.Set(goir.Ret(dstRes[0].ID()))
	_ = p.AddFunc(fbCopy)

	// 2. OpChanSelect & OpAtomic escape:
	//    - allocation passed to OpChanSelect MUST stay OpHeapAlloc.
	//    - allocation stored via OpAtomic into OpParam **int64 MUST stay OpHeapAlloc.
	selSig := p.AddFuncType([]goir.TypeID{ptrPtrI64}, nil, directive.CallConvGo, false)
	fbSel := p.NewFuncBuilder("example.com/escbugs.SelectAndAtomic", selSig)
	bS := fbSel.NewBlock()
	selAlloc, ms1 := bS.AddMemOp(goir.OpHeapAlloc, fbSel.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	selAllocID := selAlloc[0].Arg(0).ID()
	_, ms2 := bS.AddMemOp(goir.OpChanSelect, ms1.ID(), 0, 0, 0, nil, selAlloc[0].ID())
	atomAlloc, ms3 := bS.AddMemOp(goir.OpHeapAlloc, ms2.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	atomAllocID := atomAlloc[0].Arg(0).ID()
	_, _ = bS.AddMemOp(goir.OpAtomic, ms3.ID(), 0, 0, 0, nil, fbSel.Param(0), atomAlloc[0].ID())
	bS.Set(goir.Ret())
	_ = p.AddFunc(fbSel)

	// 3. 3-arg cmd/compile OpSliceMake(ptr, len, cap):
	//    - small len=4, huge cap=100000 (>64 KiB): MUST NOT be tagged FlagDStack!
	//    - returning OpSliceMake(ptr, 4, 8): backing ptr MUST escape (OpHeapAlloc)!
	//    - non-escaping OpSliceMake(ptr, 2, 4): gets FlagDStack | FlagNoScan!
	smSig := p.AddFuncType(nil, []goir.TypeID{sliceI64}, directive.CallConvGo, false)
	fbSM := p.NewFuncBuilder("example.com/escbugs.ThreeArgSliceMake", smSig)
	bSM := fbSM.NewBlock()
	lenSmall := bSM.AddConstInt(i64, 4)
	capHuge := bSM.AddConstInt(i64, 100000)
	capSmall := bSM.AddConstInt(i64, 8)
	nilBase := bSM.AddConstNil(ptrI64)

	hugeRes, msm1 := bSM.AddMemOp(goir.OpSliceMake, fbSM.InitMem(), 0, 0, sliceI64, []goir.TypeID{sliceI64}, nilBase.ID(), lenSmall.ID(), capHuge.ID())
	hugeSliceID := hugeRes[0].Arg(0).ID()

	smallRes, msm2 := bSM.AddMemOp(goir.OpSliceMake, msm1.ID(), 0, 0, sliceI64, []goir.TypeID{sliceI64}, nilBase.ID(), lenSmall.ID(), capSmall.ID())
	smallSliceID := smallRes[0].Arg(0).ID()

	backingRes, msm3 := bSM.AddMemOp(goir.OpHeapAlloc, msm2.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	backingAllocID := backingRes[0].Arg(0).ID()
	retSlice, _ := bSM.AddMemOp(goir.OpSliceMake, msm3.ID(), 0, 0, sliceI64, []goir.TypeID{sliceI64}, backingRes[0].ID(), lenSmall.ID(), capSmall.ID())
	bSM.Set(goir.Ret(retSlice[0].ID()))
	_ = p.AddFunc(fbSM)

	// 4. OpHeapAlloc with invalid/missing element type (AuxType=0, result=unsafe.Pointer):
	//    MUST stay OpHeapAlloc (never promoted with objBytes == 0).
	unkSig := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	fbUnk := p.NewFuncBuilder("example.com/escbugs.UnknownElemAlloc", unkSig)
	bU := fbUnk.NewBlock()
	unkRes, _ := bU.AddMemOp(goir.OpHeapAlloc, fbUnk.InitMem(), 0, 0, 0, []goir.TypeID{uptr})
	unkAllocID := unkRes[0].Arg(0).ID()
	bU.Set(goir.Ret())
	_ = p.AddFunc(fbUnk)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	if got := work.Func("example.com/escbugs.SliceCopyPtrEscape").Value(pAllocID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("pointer copied into returned slice via OpSliceCopy MUST stay OpHeapAlloc, got %s", got.Op())
	}

	fnSel := work.Func("example.com/escbugs.SelectAndAtomic")
	if got := fnSel.Value(selAllocID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("allocation passed to OpChanSelect MUST stay OpHeapAlloc, got %s", got.Op())
	}
	if got := fnSel.Value(atomAllocID); got.Op() != goir.OpHeapAlloc {
		t.Fatalf("allocation stored into param via OpAtomic MUST stay OpHeapAlloc, got %s", got.Op())
	}

	fnSM := work.Func("example.com/escbugs.ThreeArgSliceMake")
	if fnSM.Value(hugeSliceID).UsesDStack() {
		t.Fatalf("3-arg OpSliceMake(ptr, 4, 100000) exceeds 64 KiB cap and must NOT get FlagDStack")
	}
	if !fnSM.Value(smallSliceID).UsesDStack() || !fnSM.Value(smallSliceID).IsNoScan() {
		t.Fatalf("non-escaping 3-arg OpSliceMake(ptr, 4, 8) should get FlagDStack|FlagNoScan, got %#x", fnSM.Value(smallSliceID).Flags())
	}
	if fnSM.Value(backingAllocID).Op() != goir.OpHeapAlloc {
		t.Fatalf("backing ptr wrapped in returned 3-arg OpSliceMake MUST escape (OpHeapAlloc), got %s", fnSM.Value(backingAllocID).Op())
	}

	vUnk := work.Func("example.com/escbugs.UnknownElemAlloc").Value(unkAllocID)
	if vUnk.Op() != goir.OpHeapAlloc || vUnk.IsNoScan() || vUnk.UsesDStack() {
		t.Fatalf("unknown-elem OpHeapAlloc must stay OpHeapAlloc without FlagNoScan/FlagDStack, got op=%s flags=%#x",
			vUnk.Op(), vUnk.Flags())
	}
}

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

	// (d) OpHeapAlloc strictly AFTER a MaySuspend call (outside suspending loops)
	//     is STILL promoted to OpAlloc + FlagNoScan.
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

	// (g) OpHeapAlloc inside a loop containing OpPreemptCheck stays OpHeapAlloc when
	//     loop preemption is enabled, and promotes to OpAlloc when PolicyNoLoopPreempt is set.
	buildLoopPreempt := func(name string, policy goir.FuncPolicy) ssa.ValueID {
		fb := p.NewFuncBuilder(name, fnSig)
		fb.SetPolicy(policy)
		b0 := fb.NewBlock()
		bHead := fb.NewBlock()
		bBody := fb.NewBlock()
		bExit := fb.NewBlock()
		c0 := b0.AddConstInt(i64, 0)
		c1 := b0.AddConstInt(i64, 1)
		b0.Set(goir.Plain(bHead.BlockID()))

		iPhi := bHead.AddPhi(i64, c0.ID())
		mPhi := bHead.AddPhi(p.MemType(), fb.InitMem())
		cond := bHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), fb.Param(0))
		bHead.Set(goir.If(cond.ID(), bBody.BlockID(), bExit.BlockID()))

		_, mp1 := bBody.AddMemOp(goir.OpPreemptCheck, mPhi.ID(), 0, 0, 0, nil)
		lAlloc, mp2 := bBody.AddMemOp(goir.OpHeapAlloc, mp1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
		_, mp3 := bBody.AddMemOp(goir.OpStore, mp2.ID(), 0, 0, 0, nil, lAlloc[0].ID(), iPhi.ID())
		iNext := bBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), c1.ID())
		bBody.Set(goir.Plain(bHead.BlockID(),
			goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
			goir.PhiIncoming{Phi: mPhi.ID(), Value: mp3.ID()},
		))
		bExit.Set(goir.Ret(iPhi.ID()))
		_ = p.AddFunc(fb)
		return lAlloc[0].Arg(0).ID()
	}
	loopSuspID := buildLoopPreempt("example.com/coroesc.SuspendLoopAlloc", 0)
	loopNoPreemptID := buildLoopPreempt("example.com/coroesc.NoPreemptLoopAlloc", goir.PolicyNoLoopPreempt)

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

	// (g) Suspending loop vs PolicyNoLoopPreempt loop.
	if v := work.Func("example.com/coroesc.SuspendLoopAlloc").Value(loopSuspID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() {
		t.Fatalf("(g) alloc in suspending loop: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}
	if v := work.Func("example.com/coroesc.NoPreemptLoopAlloc").Value(loopNoPreemptID); v.Op() != goir.OpAlloc || !v.IsNoScan() {
		t.Fatalf("(g) alloc in PolicyNoLoopPreempt loop: got op=%s flags=%#x, want OpAlloc + FlagNoScan", v.Op(), v.Flags())
	}

	// (h) Polymorphic OpIfaceCall keeps live-across alloc on heap.
	if v := work.Func("example.com/coroesc.PolyIfaceAcrossSuspend").Value(hAllocID); v.Op() != goir.OpHeapAlloc || !v.IsNoScan() {
		t.Fatalf("(h) alloc across polymorphic OpIfaceCall: got op=%s flags=%#x, want OpHeapAlloc + FlagNoScan", v.Op(), v.Flags())
	}
}
