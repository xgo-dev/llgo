package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestColdEntryAllocSplitSubcase5bValidationMatrix(t *testing.T) {
	p := goir.NewPackage("example.com/sub5b", 8, 8)
	valT, ptrValT, uptr, ptrUptr, i64 := buildReflectValueStruct(p)
	boolT := p.AddBasicType(goir.TypeBool)
	uintptrT := p.AddBasicType(goir.TypeUintptr)
	anyT := p.AddInterfaceType("any", nil)

	sigSusp := p.AddFuncType(nil, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/sub5b.susp", sigSusp)
	symSusp := p.AddSymbol("example.com/sub5b.susp")

	sigUptr := p.AddFuncType([]goir.TypeID{uptr}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/sub5b.ipaNoEsc", sigUptr)
	symIPANoEsc := p.AddSymbol("example.com/sub5b.ipaNoEsc")

	p.NewFunc("example.com/sub5b.ipaNoEscMutate", sigUptr)
	symIPANoEscMutate := p.AddSymbol("example.com/sub5b.ipaNoEscMutate")

	sigPtrPair := p.AddFuncType([]goir.TypeID{ptrValT, ptrValT}, nil, directive.CallConvGo, false)
	p.NewFunc("example.com/sub5b.ipaNoEscPair", sigPtrPair)
	symIPANoEscPair := p.AddSymbol("example.com/sub5b.ipaNoEscPair")

	sigRetAlias := p.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	p.NewFunc("example.com/sub5b.ipaRetAlias", sigRetAlias)
	symIPARetAlias := p.AddSymbol("example.com/sub5b.ipaRetAlias")

	fbUE := p.NewFuncBuilder("example.com/sub5b.ueCall", sigUptr)
	fbUE.SetPolicy(goir.PolicyUintptrEscapes)
	_ = p.AddFunc(fbUE)
	symUE := p.AddSymbol("example.com/sub5b.ueCall")

	sigFn := p.AddFuncType([]goir.TypeID{boolT, valT, uptr}, []goir.TypeID{i64}, directive.CallConvGo, false)

	// Helper to build a Subcase-5b diamond: b0 allocates valT; if cond -> bCold
	// (suspends, overwrites with MemZero or Store, runs custom body on &x.ptr) -> bJoin (loads x.flag).
	buildDiamond := func(name string, useMemZero bool, coldBody func(b goir.Block, ptr, mem, paramU goir.Value) goir.Value) {
		fb := p.NewFuncBuilder("example.com/sub5b."+name, sigFn)
		b0 := fb.NewBlock()
		bCold := fb.NewBlock()
		bJoin := fb.NewBlock()
		al, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
		_, m2 := b0.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, al[0].ID(), fb.Param(1))
		b0.Set(goir.If(fb.Param(0), bCold.BlockID(), bJoin.BlockID()))

		_, ms := bCold.AddCall(m2.ID(), symSusp, nil)
		var mw goir.Value
		if useMemZero {
			_, mw = bCold.AddMemOp(goir.OpMemZero, ms.ID(), 0, 0, 0, nil, al[0].ID())
		} else {
			_, mw = bCold.AddMemOp(goir.OpStore, ms.ID(), 0, 0, 0, nil, al[0].ID(), fb.Param(1))
		}
		mOut := coldBody(bCold, al[0], mw, fb.Value(fb.Param(2)))
		bCold.Set(goir.Plain(bJoin.BlockID()))

		mJoin := bJoin.AddPhi(p.MemType(), m2.ID(), mOut.ID())
		ld := bJoin.AddOp(goir.OpLoad, valT, mJoin.ID(), 0, 0, 0, al[0].ID())
		fl := bJoin.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, ld.ID())
		bJoin.Set(goir.Ret(fl.ID()))
		_ = p.AddFunc(fb)
	}

	// 1. Positive Subcase-5b: OpMemZero write + OpLoad/OpCmpEQ/OpStore-to-field/OpMemZero-field + IPA non-escaping call.
	buildDiamond("AcceptIPANoEscAndFieldOps", true, func(b goir.Block, ptr, mem, paramU goir.Value) goir.Value {
		f := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ptr.ID())
		nilP := b.AddConstNil(ptrUptr)
		_ = b.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, f.ID(), nilP.ID())
		_ = b.AddOp(goir.OpLoad, uptr, mem.ID(), 0, 0, 0, f.ID())
		_, m1 := b.AddMemOp(goir.OpStore, mem.ID(), 0, 0, 0, nil, f.ID(), paramU.ID())
		_, m2 := b.AddMemOp(goir.OpMemZero, m1.ID(), 0, 0, 0, nil, f.ID())
		u := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f.ID())
		_, m3 := b.AddCall(m2.ID(), symIPANoEsc, nil, u.ID())
		return m3
	})

	// 2. Negative Subcase-5b: OpConvert to uintptr inside region -> MUST reject!
	buildDiamond("RejectUintptrConvert", false, func(b goir.Block, ptr, mem, _ goir.Value) goir.Value {
		f := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ptr.ID())
		_ = b.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, f.ID())
		return mem
	})

	// 3. Negative Subcase-5b: PolicyUintptrEscapes call -> MUST reject!
	buildDiamond("RejectUintptrEscapesCall", false, func(b goir.Block, ptr, mem, _ goir.Value) goir.Value {
		f := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ptr.ID())
		u := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f.ID())
		_, m1 := b.AddCall(mem.ID(), symUE, nil, u.ID())
		return m1
	})

	// 4. Negative Subcase-5b: IPA return-aliasing call -> MUST reject!
	buildDiamond("RejectIPARetAlias", false, func(b goir.Block, ptr, mem, _ goir.Value) goir.Value {
		f := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ptr.ID())
		u := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f.ID())
		_, m1 := b.AddCall(mem.ID(), symIPARetAlias, []goir.TypeID{uptr}, u.ID())
		return m1
	})

	// 5. Negative Subcase-5b: OpMakeIface boxes &x.ptr -> MUST reject!
	buildDiamond("RejectMakeIface", false, func(b goir.Block, ptr, mem, _ goir.Value) goir.Value {
		f := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ptr.ID())
		_, m1 := b.AddMemOp(goir.OpMakeIface, mem.ID(), 0, 0, ptrUptr, []goir.TypeID{anyT}, f.ID())
		return m1
	})

	// 5b. Negative Subcase-5b: non-readonly NoEscape call (e.g. strings.Builder.copyCheck
	//     storing abi.NoEscape(b) into b.addr) -> MUST reject!
	buildDiamond("RejectIPANoEscMutate", false, func(b goir.Block, ptr, mem, _ goir.Value) goir.Value {
		f := b.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ptr.ID())
		u := b.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, f.ID())
		_, m1 := b.AddCall(mem.ID(), symIPANoEscMutate, nil, u.ID())
		return m1
	})

	// 6. Negative Mode-2: pure block with successor and NO memory-producing op after Addr -> MUST reject!
	fbNoMem := p.NewFuncBuilder("example.com/sub5b.RejectMode2PureSucc", sigFn)
	nb0 := fbNoMem.NewBlock()
	nbCold := fbNoMem.NewBlock()
	nbJoin := fbNoMem.NewBlock()
	nal, nm1 := nb0.AddMemOp(goir.OpAlloc, fbNoMem.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, nm2 := nb0.AddMemOp(goir.OpStore, nm1.ID(), 0, 0, 0, nil, nal[0].ID(), fbNoMem.Param(1))
	nb0.Set(goir.If(fbNoMem.Param(0), nbCold.BlockID(), nbJoin.BlockID()))
	nf := nbCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, nal[0].ID())
	nu := nbCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, nf.ID())
	nbCold.Set(goir.Plain(nbJoin.BlockID()))
	nPhi := nbJoin.AddPhi(uptr, fbNoMem.Param(2), nu.ID())
	_, _ = nbJoin.AddCall(nm2.ID(), symUE, nil, nPhi.ID())
	c0 := nbJoin.AddConstInt(i64, 0)
	nbJoin.Set(goir.Ret(c0.ID()))
	_ = p.AddFunc(fbNoMem)

	// 7. Two Mode-2 allocs sharing one non-terminal block with surviving calls
	//    -> BOTH split cleanly into bCold (0 allocs in b0)!
	fbM2C := p.NewFuncBuilder("example.com/sub5b.Mode2ConflictGuard", p.AddFuncType([]goir.TypeID{boolT, valT, valT}, nil, directive.CallConvGo, false))
	cb0 := fbM2C.NewBlock()
	cbCold := fbM2C.NewBlock()
	cbEnd := fbM2C.NewBlock()
	ca1, cm1 := cb0.AddMemOp(goir.OpAlloc, fbM2C.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, cm2 := cb0.AddMemOp(goir.OpStore, cm1.ID(), 0, 0, 0, nil, ca1[0].ID(), fbM2C.Param(1))
	ca2, cm3 := cb0.AddMemOp(goir.OpAlloc, cm2.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, cm4 := cb0.AddMemOp(goir.OpStore, cm3.ID(), 0, 0, 0, nil, ca2[0].ID(), fbM2C.Param(2))
	cb0.Set(goir.If(fbM2C.Param(0), cbCold.BlockID(), cbEnd.BlockID()))
	_, cms := cbCold.AddCall(cm4.ID(), symSusp, nil)
	cf1 := cbCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ca1[0].ID())
	cu1 := cbCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, cf1.ID())
	_, cm5 := cbCold.AddCall(cms.ID(), symIPANoEsc, nil, cu1.ID())
	cf2 := cbCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, ca2[0].ID())
	cu2 := cbCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, cf2.ID())
	_, cm6 := cbCold.AddCall(cm5.ID(), symIPANoEsc, nil, cu2.ID())
	cbCold.Set(goir.Plain(cbEnd.BlockID()))
	_ = cbEnd.AddPhi(p.MemType(), cm4.ID(), cm6.ID())
	cbEnd.Set(goir.Ret())
	_ = p.AddFunc(fbM2C)

	// 8. Two Mode-2 allocs sharing the exact same call in a terminal BlockRet
	//    -> BOTH materialize sequentially before the shared call (0 allocs in b0)!
	fbTermC := p.NewFuncBuilder("example.com/sub5b.Mode2SharedTerminalCallGuard", p.AddFuncType([]goir.TypeID{boolT, valT, valT}, nil, directive.CallConvGo, false))
	tb0 := fbTermC.NewBlock()
	tbCold := fbTermC.NewBlock()
	tbFast := fbTermC.NewBlock()
	ta1, tm1 := tb0.AddMemOp(goir.OpAlloc, fbTermC.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, tm2 := tb0.AddMemOp(goir.OpStore, tm1.ID(), 0, 0, 0, nil, ta1[0].ID(), fbTermC.Param(1))
	ta2, tm3 := tb0.AddMemOp(goir.OpAlloc, tm2.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, tm4 := tb0.AddMemOp(goir.OpStore, tm3.ID(), 0, 0, 0, nil, ta2[0].ID(), fbTermC.Param(2))
	tb0.Set(goir.If(fbTermC.Param(0), tbCold.BlockID(), tbFast.BlockID()))
	_, tms := tbCold.AddCall(tm4.ID(), symSusp, nil)
	_, _ = tbCold.AddCall(tms.ID(), symIPANoEscPair, nil, ta1[0].ID(), ta2[0].ID())
	tbCold.Set(goir.Ret())
	tbFast.Set(goir.Ret())
	_ = p.AddFunc(fbTermC)

	// 9. Exact Mode-2 surviving-memory-op conflict guard: plan2's SSA-prefix
	//    store is the SOLE memory op in plan1's non-terminal Mode-2 block, and
	//    its single-pred successor has NO memory OpPhi, so plan2 MUST stay in b0
	//    to avoid stranding plan1's materialized memory!
	fbSoleMem := p.NewFuncBuilder("example.com/sub5b.Mode2SoleMemGuard", p.AddFuncType([]goir.TypeID{boolT, valT, valT}, []goir.TypeID{i64}, directive.CallConvGo, false))
	sb0 := fbSoleMem.NewBlock()
	sbCold := fbSoleMem.NewBlock()
	sbNext := fbSoleMem.NewBlock()
	sbFast := fbSoleMem.NewBlock()
	sa1, sm1 := sb0.AddMemOp(goir.OpAlloc, fbSoleMem.InitMem(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, sm2 := sb0.AddMemOp(goir.OpStore, sm1.ID(), 0, 0, 0, nil, sa1[0].ID(), fbSoleMem.Param(1))
	sa2, sm3 := sb0.AddMemOp(goir.OpAlloc, sm2.ID(), 0, 0, valT, []goir.TypeID{ptrValT})
	_, sm4 := sb0.AddMemOp(goir.OpStore, sm3.ID(), 0, 0, 0, nil, sa2[0].ID(), fbSoleMem.Param(2))
	sb0.Set(goir.If(fbSoleMem.Param(0), sbCold.BlockID(), sbFast.BlockID()))
	sf1 := sbCold.AddOp(goir.OpFieldAddr, ptrUptr, ssa.NoValue, 1, 0, 0, sa1[0].ID())
	su1 := sbCold.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, sf1.ID())
	_, sm5 := sbCold.AddMemOp(goir.OpStore, sm4.ID(), 0, 0, 0, nil, sa2[0].ID(), fbSoleMem.Param(1))
	sbCold.Set(goir.Plain(sbNext.BlockID()))
	_, smCall := sbNext.AddCall(sm5.ID(), symUE, nil, su1.ID())
	_, smSusp := sbNext.AddCall(smCall.ID(), symSusp, nil)
	sld2 := sbNext.AddOp(goir.OpLoad, valT, smSusp.ID(), 0, 0, 0, sa2[0].ID())
	sfl2 := sbNext.AddOp(goir.OpSelectN, i64, ssa.NoValue, 2, 0, 0, sld2.ID())
	sbNext.Set(goir.Ret(sfl2.ID()))
	sbFast.Set(goir.Ret(sbFast.AddConstInt(i64, 0).ID()))
	_ = p.AddFunc(fbSoleMem)

	if err := p.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{{
		PkgPath: "example.com/sub5b",
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/sub5b.susp", LocalSuspend: true},
			{Sym: "example.com/sub5b.ipaNoEsc", Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
			{Sym: "example.com/sub5b.ipaNoEscMutate", Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 0}},
			{Sym: "example.com/sub5b.ipaNoEscPair", Escape: goir.LocalEscape{NoEscapeParamMask: 3, ReadOnlyParamMask: 3}},
			{Sym: "example.com/sub5b.ipaRetAlias", Escape: goir.LocalEscape{NoEscapeParamMask: 1, RetAliasParamMask: 1}},
			{Sym: "example.com/sub5b.ueCall"},
			{Sym: "example.com/sub5b.AcceptIPANoEscAndFieldOps", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ipaNoEsc"}},
			{Sym: "example.com/sub5b.RejectUintptrConvert", DirectCalls: []string{"example.com/sub5b.susp"}},
			{Sym: "example.com/sub5b.RejectUintptrEscapesCall", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ueCall"}},
			{Sym: "example.com/sub5b.RejectIPARetAlias", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ipaRetAlias"}},
			{Sym: "example.com/sub5b.RejectMakeIface", DirectCalls: []string{"example.com/sub5b.susp"}},
			{Sym: "example.com/sub5b.RejectIPANoEscMutate", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ipaNoEscMutate"}},
			{Sym: "example.com/sub5b.RejectMode2PureSucc", DirectCalls: []string{"example.com/sub5b.ueCall"}},
			{Sym: "example.com/sub5b.Mode2ConflictGuard", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ipaNoEsc"}},
			{Sym: "example.com/sub5b.Mode2SharedTerminalCallGuard", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ipaNoEscPair"}},
			{Sym: "example.com/sub5b.Mode2SoleMemGuard", DirectCalls: []string{"example.com/sub5b.susp", "example.com/sub5b.ueCall"}},
		},
	}}, [32]byte{4})

	work := p.Derive()
	if err := escape.Run(work, facts, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify: %v", err)
	}

	fnAcc := work.Func("example.com/sub5b.AcceptIPANoEscAndFieldOps")
	if b0S, b0H := countAllocOpsInBlock(fnAcc, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("AcceptIPANoEscAndFieldOps b0 want 0 allocs, got stack=%d heap=%d:\n%s", b0S, b0H, fnAcc.String())
	}
	if allS, allH := countAllAllocOps(fnAcc); allS != 1 || allH != 0 {
		t.Fatalf("AcceptIPANoEscAndFieldOps want stack=1 heap=0, got stack=%d heap=%d:\n%s", allS, allH, fnAcc.String())
	}

	for _, sym := range []string{
		"example.com/sub5b.RejectUintptrConvert",
		"example.com/sub5b.RejectUintptrEscapesCall",
		"example.com/sub5b.RejectIPARetAlias",
		"example.com/sub5b.RejectMakeIface",
		"example.com/sub5b.RejectIPANoEscMutate",
		"example.com/sub5b.RejectMode2PureSucc",
	} {
		fn := work.Func(sym)
		if b0S, b0H := countAllocOpsInBlock(fn, 0); b0S != 0 || b0H != 1 {
			t.Fatalf("%s must stay OpHeapAlloc in b0, got stack=%d heap=%d:\n%s", sym, b0S, b0H, fn.String())
		}
	}

	fnM2C := work.Func("example.com/sub5b.Mode2ConflictGuard")
	if b0S, b0H := countAllocOpsInBlock(fnM2C, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("Mode2ConflictGuard want both allocs split out of b0, got b0 stack=%d heap=%d:\n%s", b0S, b0H, fnM2C.String())
	}
	if allS, allH := countAllAllocOps(fnM2C); allS != 2 || allH != 0 {
		t.Fatalf("Mode2ConflictGuard want 2 stack allocs in cold block, got stack=%d heap=%d:\n%s", allS, allH, fnM2C.String())
	}

	fnTermC := work.Func("example.com/sub5b.Mode2SharedTerminalCallGuard")
	if b0S, b0H := countAllocOpsInBlock(fnTermC, 0); b0S != 0 || b0H != 0 {
		t.Fatalf("Mode2SharedTerminalCallGuard want both allocs split out of b0, got b0 stack=%d heap=%d:\n%s", b0S, b0H, fnTermC.String())
	}
	if allS, allH := countAllAllocOps(fnTermC); allS != 2 || allH != 0 {
		t.Fatalf("Mode2SharedTerminalCallGuard want 2 stack allocs before shared call, got stack=%d heap=%d:\n%s", allS, allH, fnTermC.String())
	}

	fnSole := work.Func("example.com/sub5b.Mode2SoleMemGuard")
	if b0S, b0H := countAllocOpsInBlock(fnSole, 0); b0S+b0H != 1 {
		t.Fatalf("Mode2SoleMemGuard want 1 split + 1 b0 alloc preserved by surviving-mem guard, got b0 stack=%d heap=%d:\n%s", b0S, b0H, fnSole.String())
	}
}
