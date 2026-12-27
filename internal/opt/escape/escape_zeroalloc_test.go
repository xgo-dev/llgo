package escape_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/opt/escape"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func buildIPAForPkg(t *testing.T, pkg *goir.Package) *ipa.ProgramFacts {
	t.Helper()
	funcs := make([]goir.FuncSummary, 0, pkg.NumFuncs())
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() {
			continue
		}
		funcs = append(funcs, goir.FuncSummary{
			Sym:    fn.Sym(),
			IsRoot: fn.IsDefined(),
			IsDecl: fn.IsDecl(),
		})
	}
	return ipa.Analyze([]*goir.RawSummary{{
		PkgPath: pkg.PkgPath(),
		Funcs:   funcs,
	}}, ipa.PlanOptions{EntryID: pkg.PkgPath()})
}

func TestEscapeMultiBlockBytesToStringZeroCopyAndStackBuf(t *testing.T) {
	pkg := goir.NewPackage("example.com/zerocopy", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	boolT := pkg.AddBasicType(goir.TypeBool)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	strT := pkg.AddBasicType(goir.TypeString)
	bytesT := pkg.AddSliceType(u8)
	ptrU8 := pkg.AddPointerType(u8)
	mapStrI64 := pkg.AddMapType(strT, i64)

	// 1. Multi-block read-only switch-like chain + intermediate block + OpMapLookup + runtime.decoderune.
	sig := pkg.AddFuncType([]goir.TypeID{bytesT, mapStrI64}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/zerocopy.SwitchBytes", sig)
	b0 := fb.NewBlock()
	bMid := fb.NewBlock()
	b1 := fb.NewBlock()
	bYes := fb.NewBlock()
	bNo := fb.NewBlock()
	m0 := fb.InitMem()
	p := fb.Param(0)
	conv, m1 := b0.AddMemOp(goir.OpConvert, m0, 0, 0, strT, []goir.TypeID{strT}, p)
	convID := conv[0].ArgID(0)
	sA := b0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("alpha"), 0)
	eqA := b0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, conv[0].ID(), sA.ID())
	b0.Set(goir.If(eqA.ID(), bYes.BlockID(), bMid.BlockID()))

	// Intermediate pure block on path to b1.
	symDec := pkg.InternSymbol("runtime.decoderune")
	c0 := bMid.AddConstInt(i64, 0)
	_, m2 := bMid.AddMemOp(goir.OpIntrinsic, m1.ID(), 0, symDec, 0, []goir.TypeID{i32, i64}, conv[0].ID(), c0.ID())
	bMid.Set(goir.Plain(b1.BlockID()))

	_, _ = b1.AddMemOp(goir.OpMapLookup, m2.ID(), 0, 0, 0, []goir.TypeID{i64, boolT}, fb.Param(1), conv[0].ID())
	sB := b1.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("beta"), 0)
	eqB := b1.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, conv[0].ID(), sB.ID())
	b1.Set(goir.If(eqB.ID(), bYes.BlockID(), bNo.BlockID()))

	bYes.Set(goir.Ret(bYes.AddConstInt(boolT, 1).ID()))
	bNo.Set(goir.Ret(bNo.AddConstInt(boolT, 0).ID()))
	pkg.AddFunc(fb)

	// 2. Non-escaping string(b) where b IS mutated before comparison -> FlagStackBuf (not zero-copy FlagDStack!).
	sigSimple := pkg.AddFuncType([]goir.TypeID{bytesT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbMut := pkg.NewFuncBuilder("example.com/zerocopy.MutatedBytesToString", sigSimple)
	mb0 := fbMut.NewBlock()
	mm0 := fbMut.InitMem()
	mp := fbMut.Param(0)
	mconv, mm1 := mb0.AddMemOp(goir.OpConvert, mm0, 0, 0, strT, []goir.TypeID{strT}, mp)
	mconvID := mconv[0].ArgID(0)
	idx0 := mb0.AddConstInt(i64, 0)
	elemPtr := mb0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, mp, idx0.ID())
	z8 := mb0.AddConstInt(u8, 'x')
	_, _ = mb0.AddMemOp(goir.OpStore, mm1.ID(), 0, 0, 0, nil, elemPtr.ID(), z8.ID())
	sLit := mb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("hello"), 0)
	meq := mb0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, mconv[0].ID(), sLit.ID())
	mb0.Set(goir.Ret(meq.ID()))
	pkg.AddFunc(fbMut)

	// 3. Non-escaping mutable []byte("hello") -> FlagStackBuf!
	sigS2B := pkg.AddFuncType(nil, []goir.TypeID{u8}, directive.CallConvGo, false)
	fbS2B := pkg.NewFuncBuilder("example.com/zerocopy.MutableConstBytes", sigS2B)
	sb0 := fbS2B.NewBlock()
	sm0 := fbS2B.InitMem()
	lit := sb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("hello"), 0)
	bconv, sm1 := sb0.AddMemOp(goir.OpConvert, sm0, 0, 0, bytesT, []goir.TypeID{bytesT}, lit.ID())
	bconvID := bconv[0].ArgID(0)
	sc0 := sb0.AddConstInt(i64, 0)
	p0 := sb0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, bconv[0].ID(), sc0.ID())
	ch := sb0.AddConstInt(u8, 'H')
	_, sm2 := sb0.AddMemOp(goir.OpStore, sm1.ID(), 0, 0, 0, nil, p0.ID(), ch.ID())
	ld, _ := sb0.AddMemOp(goir.OpLoad, sm2.ID(), 0, 0, 0, []goir.TypeID{u8}, p0.ID())
	sb0.Set(goir.Ret(ld[0].ID()))
	pkg.AddFunc(fbS2B)

	// 4. Non-escaping mutable dynamic []byte(s) -> FlagStackBuf!
	sigDyn := pkg.AddFuncType([]goir.TypeID{strT}, []goir.TypeID{u8}, directive.CallConvGo, false)
	fbDyn := pkg.NewFuncBuilder("example.com/zerocopy.MutableDynBytes", sigDyn)
	db0 := fbDyn.NewBlock()
	dconv, dm1 := db0.AddMemOp(goir.OpConvert, fbDyn.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbDyn.Param(0))
	dconvID := dconv[0].ArgID(0)
	dp0 := db0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, dconv[0].ID(), db0.AddConstInt(i64, 0).ID())
	_, dm2 := db0.AddMemOp(goir.OpStore, dm1.ID(), 0, 0, 0, nil, dp0.ID(), db0.AddConstInt(u8, 'A').ID())
	dld, _ := db0.AddMemOp(goir.OpLoad, dm2.ID(), 0, 0, 0, []goir.TypeID{u8}, dp0.ID())
	db0.Set(goir.Ret(dld[0].ID()))
	pkg.AddFunc(fbDyn)

	// 5. Cross-suspend mutable []byte("hi") must NOT get FlagStackBuf, while read-only []byte(s) keeps FlagDStack!
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	sigSusp := pkg.AddFuncType([]goir.TypeID{uptr, strT}, []goir.TypeID{u8}, directive.CallConvGo, false)
	fbSusp := pkg.NewFuncBuilder("example.com/zerocopy.CrossSuspendConvert", sigSusp)
	xb0 := fbSusp.NewBlock()
	xlit := xb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("hi"), 0)
	xmut, xm1 := xb0.AddMemOp(goir.OpConvert, fbSusp.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, xlit.ID())
	xmutID := xmut[0].ArgID(0)
	xro, xm2 := xb0.AddMemOp(goir.OpConvert, xm1.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fbSusp.Param(1))
	xroID := xro[0].ArgID(0)
	_, xm3 := xb0.AddMemOp(goir.OpChanRecv, xm2.ID(), 0, 0, 0, []goir.TypeID{i64}, fbSusp.Param(0))
	xp := xb0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, xmut[0].ID(), xb0.AddConstInt(i64, 0).ID())
	_, xm4 := xb0.AddMemOp(goir.OpStore, xm3.ID(), 0, 0, 0, nil, xp.ID(), xb0.AddConstInt(u8, 'Z').ID())
	xrp := xb0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, xro[0].ID(), xb0.AddConstInt(i64, 0).ID())
	xld, _ := xb0.AddMemOp(goir.OpLoad, xm4.ID(), 0, 0, 0, []goir.TypeID{u8}, xrp.ID())
	xb0.Set(goir.Ret(xld[0].ID()))
	pkg.AddFunc(fbSusp)

	pkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: pkg.PkgPath(),
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/zerocopy.SwitchBytes", IsRoot: true},
			{Sym: "example.com/zerocopy.MutatedBytesToString", IsRoot: true},
			{Sym: "example.com/zerocopy.MutableConstBytes", IsRoot: true},
			{Sym: "example.com/zerocopy.MutableDynBytes", IsRoot: true},
			{Sym: "example.com/zerocopy.CrossSuspendConvert", IsRoot: true, LocalSuspend: true},
		},
	}}, ipa.PlanOptions{EntryID: pkg.PkgPath()})
	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	swFn := work.Func("example.com/zerocopy.SwitchBytes")
	if !swFn.Value(convID).HasFlag(goir.FlagDStack) {
		t.Fatalf("SwitchBytes OpConvert missing zero-copy FlagDStack:\n%s", swFn.String())
	}

	mutFn := work.Func("example.com/zerocopy.MutatedBytesToString")
	mv := mutFn.Value(mconvID)
	if mv.HasFlag(goir.FlagDStack) || !mv.HasFlag(goir.FlagStackBuf) {
		t.Fatalf("MutatedBytesToString OpConvert want FlagStackBuf (not FlagDStack), got flags=%v:\n%s", mv.Flags(), mutFn.String())
	}

	s2bFn := work.Func("example.com/zerocopy.MutableConstBytes")
	if !s2bFn.Value(bconvID).HasFlag(goir.FlagStackBuf) {
		t.Fatalf("MutableConstBytes OpConvert missing FlagStackBuf:\n%s", s2bFn.String())
	}

	dynFn := work.Func("example.com/zerocopy.MutableDynBytes")
	if !dynFn.Value(dconvID).HasFlag(goir.FlagStackBuf) {
		t.Fatalf("MutableDynBytes OpConvert missing FlagStackBuf:\n%s", dynFn.String())
	}

	suspFn := work.Func("example.com/zerocopy.CrossSuspendConvert")
	if suspFn.Value(xmutID).HasFlag(goir.FlagStackBuf) {
		t.Fatalf("CrossSuspendConvert mutable OpConvert MUST NOT get FlagStackBuf across suspend:\n%s", suspFn.String())
	}
	if !suspFn.Value(xroID).HasFlag(goir.FlagDStack) {
		t.Fatalf("CrossSuspendConvert read-only OpConvert should keep zero-copy FlagDStack:\n%s", suspFn.String())
	}
}

func TestEscapePureAddressCompareUintptrAndAbiNoEscape(t *testing.T) {
	pkg := goir.NewPackage("example.com/ptrcheck", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	uintptrT := pkg.AddBasicType(goir.TypeUintptr)
	boolT := pkg.AddBasicType(goir.TypeBool)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrI64 := pkg.AddPointerType(i64)
	ptrU8 := pkg.AddPointerType(u8)

	noEscSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	pkg.NewFunc("internal/abi.NoEscape", noEscSig)
	symNoEsc := pkg.InternSymbol("internal/abi.NoEscape")

	// 1. Pure address comparison uintptr(p) <= uintptr(q)+8 does NOT escape p or q.
	sigCmp := pkg.AddFuncType(nil, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbCmp := pkg.NewFuncBuilder("example.com/ptrcheck.PureAddrCmp", sigCmp)
	b0 := fbCmp.NewBlock()
	m0 := fbCmp.InitMem()
	a1, m1 := b0.AddMemOp(goir.OpHeapAlloc, m0, 0, 0, i64, []goir.TypeID{ptrI64})
	a1ID := a1[0].ArgID(0)
	a2, _ := b0.AddMemOp(goir.OpHeapAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	a2ID := a2[0].ArgID(0)
	u1 := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, a1[0].ID())
	u2 := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, a2[0].ID())
	c8 := b0.AddConstInt(uintptrT, 8)
	u2Plus := b0.AddOp(goir.OpAdd, uintptrT, ssa.NoValue, 0, 0, 0, u2.ID(), c8.ID())
	cmp := b0.AddOp(goir.OpCmpLE, boolT, ssa.NoValue, 0, 0, 0, u1.ID(), u2Plus.ID())
	b0.Set(goir.Ret(cmp.ID()))
	pkg.AddFunc(fbCmp)

	// 2. Converting uintptr back to unsafe.Pointer and returning MUST STILL escape!
	sigEsc := pkg.AddFuncType(nil, []goir.TypeID{uptr}, directive.CallConvGo, false)
	fbEsc := pkg.NewFuncBuilder("example.com/ptrcheck.UintptrRoundtripEscapes", sigEsc)
	eb0 := fbEsc.NewBlock()
	ea, _ := eb0.AddMemOp(goir.OpHeapAlloc, fbEsc.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	eaID := ea[0].ArgID(0)
	eu := eb0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, ea[0].ID())
	ep := eb0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, eu.ID())
	eb0.Set(goir.Ret(ep.ID()))
	pkg.AddFunc(fbEsc)

	// 3. internal/abi.NoEscape + unsafe.String non-escaping local stays stack OpAlloc.
	sigNE := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbNE := pkg.NewFuncBuilder("example.com/ptrcheck.AbiNoEscapeLocal", sigNE)
	nb0 := fbNE.NewBlock()
	na, nm1 := nb0.AddMemOp(goir.OpHeapAlloc, fbNE.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	naID := na[0].ArgID(0)
	raw := nb0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, na[0].ID())
	neRes, nm2 := nb0.AddCall(nm1.ID(), symNoEsc, []goir.TypeID{uptr}, raw.ID())
	typed := nb0.AddOp(goir.OpConvert, ptrI64, ssa.NoValue, 0, 0, ptrI64, neRes[0].ID())
	ld, nm3 := nb0.AddMemOp(goir.OpLoad, nm2.ID(), 0, 0, 0, []goir.TypeID{i64}, typed.ID())
	bu, nm4 := nb0.AddMemOp(goir.OpHeapAlloc, nm3.ID(), 0, 0, u8, []goir.TypeID{ptrU8})
	buID := bu[0].ArgID(0)
	symUS := pkg.InternSymbol("unsafe.String")
	us, _ := nb0.AddMemOp(goir.OpIntrinsic, nm4.ID(), 0, symUS, 0, []goir.TypeID{strT}, bu[0].ID(), nb0.AddConstInt(i64, 1).ID())
	ul := nb0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, us[0].ID())
	sum := nb0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, ld[0].ID(), ul.ID())
	nb0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fbNE)

	pkg.Freeze()
	facts := buildIPAForPkg(t, pkg)
	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	cmpFn := work.Func("example.com/ptrcheck.PureAddrCmp")
	if cmpFn.Value(a1ID).Op() != goir.OpAlloc || cmpFn.Value(a2ID).Op() != goir.OpAlloc {
		t.Fatalf("PureAddrCmp allocs should stay on stack:\n%s", cmpFn.String())
	}

	escFn := work.Func("example.com/ptrcheck.UintptrRoundtripEscapes")
	if escFn.Value(eaID).Op() != goir.OpHeapAlloc {
		t.Fatalf("UintptrRoundtripEscapes MUST remain OpHeapAlloc:\n%s", escFn.String())
	}

	neFn := work.Func("example.com/ptrcheck.AbiNoEscapeLocal")
	if neFn.Value(naID).Op() != goir.OpAlloc || neFn.Value(buID).Op() != goir.OpAlloc {
		t.Fatalf("AbiNoEscapeLocal allocs should stay on stack OpAlloc:\n%s", neFn.String())
	}
}

func TestEscapeZeroCopyBytesToStringRejectsLeafMutationAndLongConstString(t *testing.T) {
	pkg := goir.NewPackage("example.com/zcsound", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrU8 := pkg.AddPointerType(u8)
	bytesT := pkg.AddSliceType(u8)

	// Leaf function `zero(p *byte) { *p = 0 }` has no calls/loops -> IsPureLeaf == true,
	// yet mutates memory through p!
	sigZero := pkg.AddFuncType([]goir.TypeID{ptrU8}, nil, directive.CallConvGo, false)
	fbZ := pkg.NewFuncBuilder("example.com/zcsound.zero", sigZero)
	zb0 := fbZ.NewBlock()
	c0 := zb0.AddConstInt(u8, 0)
	_, _ = zb0.AddMemOp(goir.OpStore, fbZ.InitMem(), 0, 0, 0, nil, fbZ.Param(0), c0.ID())
	zb0.Set(goir.Ret())
	pkg.AddFunc(fbZ)
	symZero := pkg.InternSymbol("example.com/zcsound.zero")

	// func Check(b []byte) bool { s := string(b); zero(&b[0]); return s == "abc" }
	sigChk := pkg.AddFuncType([]goir.TypeID{bytesT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbC := pkg.NewFuncBuilder("example.com/zcsound.Check", sigChk)
	cb0 := fbC.NewBlock()
	sRes, cm1 := cb0.AddMemOp(goir.OpConvert, fbC.InitMem(), 0, 0, strT, []goir.TypeID{strT}, fbC.Param(0))
	convID := sRes[0].ArgID(0)
	idx0 := cb0.AddConstInt(i64, 0)
	p0 := cb0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, fbC.Param(0), idx0.ID())
	_, _ = cb0.AddCall(cm1.ID(), symZero, nil, p0.ID())
	litAbc := cb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("abc"), 0)
	eq := cb0.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, sRes[0].ID(), litAbc.ID())
	cb0.Set(goir.Ret(eq.ID()))
	pkg.AddFunc(fbC)

	// Unaliased local make([]byte, 4) -> string(b) across unrelated call IS safe for zero-copy!
	sigLoc := pkg.AddFuncType(nil, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbLoc := pkg.NewFuncBuilder("example.com/zcsound.LocalSliceZeroCopy", sigLoc)
	lbLoc := fbLoc.NewBlock()
	mkB, lmLoc1 := lbLoc.AddMemOp(goir.OpSliceMake, fbLoc.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, lbLoc.AddConstInt(i64, 4).ID())
	sLoc, lmLoc2 := lbLoc.AddMemOp(goir.OpConvert, lmLoc1.ID(), 0, 0, strT, []goir.TypeID{strT}, mkB[0].ID())
	locConvID := sLoc[0].ArgID(0)
	nilPtr := lbLoc.AddConstNil(ptrU8)
	_, _ = lbLoc.AddCall(lmLoc2.ID(), symZero, nil, nilPtr.ID())
	lit4 := lbLoc.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("abcd"), 0)
	eqLoc := lbLoc.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, sLoc[0].ID(), lit4.ID())
	lbLoc.Set(goir.Ret(eqLoc.ID()))
	pkg.AddFunc(fbLoc)

	// Long constant string (>256B) converted to mutable []byte must NOT receive FlagStackBuf.
	longStr := string(make([]byte, 300))
	sigLong := pkg.AddFuncType(nil, []goir.TypeID{u8}, directive.CallConvGo, false)
	fbL := pkg.NewFuncBuilder("example.com/zcsound.LongConstMut", sigLong)
	lb0 := fbL.NewBlock()
	litLong := lb0.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol(longStr), 0)
	bRes, lm1 := lb0.AddMemOp(goir.OpConvert, fbL.InitMem(), 0, 0, bytesT, []goir.TypeID{bytesT}, litLong.ID())
	longConvID := bRes[0].ArgID(0)
	l0 := lb0.AddConstInt(i64, 0)
	lp := lb0.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, bRes[0].ID(), l0.ID())
	c1 := lb0.AddConstInt(u8, 1)
	_, lm2 := lb0.AddMemOp(goir.OpStore, lm1.ID(), 0, 0, 0, nil, lp.ID(), c1.ID())
	ld, _ := lb0.AddMemOp(goir.OpLoad, lm2.ID(), 0, 0, 0, []goir.TypeID{u8}, lp.ID())
	lb0.Set(goir.Ret(ld[0].ID()))
	pkg.AddFunc(fbL)

	pkg.Freeze()
	facts := buildIPAForPkg(t, pkg)
	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}

	chkFn := work.Func("example.com/zcsound.Check")
	if chkFn.Value(convID).HasFlag(goir.FlagDStack) {
		t.Fatalf("Check MUST NOT zero-copy string(b) across mutating leaf call zero(&b[0]):\n%s", chkFn.String())
	}

	locFn := work.Func("example.com/zcsound.LocalSliceZeroCopy")
	if !locFn.Value(locConvID).HasFlag(goir.FlagDStack) {
		t.Fatalf("LocalSliceZeroCopy unaliased local slice should allow zero-copy FlagDStack:\n%s", locFn.String())
	}

	longFn := work.Func("example.com/zcsound.LongConstMut")
	if longFn.Value(longConvID).HasFlag(goir.FlagStackBuf) {
		t.Fatalf("LongConstMut (>256B const string) MUST NOT set FlagStackBuf:\n%s", longFn.String())
	}
}

func TestEscapeMultiBlockBytesToStringReadOnlyCallAndInterveningMutation(t *testing.T) {
	pkg := goir.NewPackage("example.com/zcmulti", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrU8 := pkg.AddPointerType(u8)
	bytesT := pkg.AddSliceType(u8)

	pkg.NewFunc("example.com/zcmulti.ReadStr", pkg.AddFuncType([]goir.TypeID{strT}, []goir.TypeID{i64}, directive.CallConvGo, false))
	symReadStr := pkg.InternSymbol("example.com/zcmulti.ReadStr")
	pkg.NewFunc("example.com/zcmulti.SuspReadStr", pkg.AddFuncType([]goir.TypeID{strT}, []goir.TypeID{i64}, directive.CallConvGo, false))
	symSuspRead := pkg.InternSymbol("example.com/zcmulti.SuspReadStr")

	// 1. Read-only non-suspending call user -> zero-copy FlagDStack allowed.
	sigRO := pkg.AddFuncType([]goir.TypeID{bytesT}, []goir.TypeID{i64}, directive.CallConvGo, false)
	fbRO := pkg.NewFuncBuilder("example.com/zcmulti.ReadOnlyCallOK", sigRO)
	rb0 := fbRO.NewBlock()
	sRO, rm1 := rb0.AddMemOp(goir.OpConvert, fbRO.InitMem(), 0, 0, strT, []goir.TypeID{strT}, fbRO.Param(0))
	roConvID := sRO[0].ArgID(0)
	resRO, _ := rb0.AddCall(rm1.ID(), symReadStr, []goir.TypeID{i64}, sRO[0].ID())
	rb0.Set(goir.Ret(resRO[0].ID()))
	pkg.AddFunc(fbRO)

	// 2. Suspending call user -> zero-copy rejected (FlagStackBuf only if non-suspending fn, here rejected!).
	fbSusp := pkg.NewFuncBuilder("example.com/zcmulti.SuspCallReject", sigRO)
	sb0 := fbSusp.NewBlock()
	sS, sm1 := sb0.AddMemOp(goir.OpConvert, fbSusp.InitMem(), 0, 0, strT, []goir.TypeID{strT}, fbSusp.Param(0))
	suspConvID := sS[0].ArgID(0)
	resS, _ := sb0.AddCall(sm1.ID(), symSuspRead, []goir.TypeID{i64}, sS[0].ID())
	sb0.Set(goir.Ret(resS[0].ID()))
	pkg.AddFunc(fbSusp)

	// 3. Multi-block path with intervening store in intermediate block -> zero-copy rejected!
	sigMid := pkg.AddFuncType([]goir.TypeID{bytesT, boolT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbMid := pkg.NewFuncBuilder("example.com/zcmulti.MidBlockMutReject", sigMid)
	mb0 := fbMid.NewBlock()
	mbMid := fbMid.NewBlock()
	mbUse := fbMid.NewBlock()
	sM, mm1 := mb0.AddMemOp(goir.OpConvert, fbMid.InitMem(), 0, 0, strT, []goir.TypeID{strT}, fbMid.Param(0))
	midConvID := sM[0].ArgID(0)
	mb0.Set(goir.If(fbMid.Param(1), mbMid.BlockID(), mbUse.BlockID()))
	p0 := mbMid.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, fbMid.Param(0), mbMid.AddConstInt(i64, 0).ID())
	_, mm2 := mbMid.AddMemOp(goir.OpStore, mm1.ID(), 0, 0, 0, nil, p0.ID(), mbMid.AddConstInt(u8, 'x').ID())
	mbMid.Set(goir.Plain(mbUse.BlockID()))
	_ = mbUse.AddPhi(pkg.MemType(), mm1.ID(), mm2.ID())
	lit := mbUse.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("ok"), 0)
	eqM := mbUse.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, sM[0].ID(), lit.ID())
	mbUse.Set(goir.Ret(eqM.ID()))
	pkg.AddFunc(fbMid)

	// 4. Multi-block path with intervening store inside use block BEFORE use -> zero-copy rejected!
	fbUseMut := pkg.NewFuncBuilder("example.com/zcmulti.UseBlockMutReject", sigMid)
	ub0 := fbUseMut.NewBlock()
	ub1 := fbUseMut.NewBlock()
	ub2 := fbUseMut.NewBlock()
	sU, um1 := ub0.AddMemOp(goir.OpConvert, fbUseMut.InitMem(), 0, 0, strT, []goir.TypeID{strT}, fbUseMut.Param(0))
	useConvID := sU[0].ArgID(0)
	ub0.Set(goir.If(fbUseMut.Param(1), ub1.BlockID(), ub2.BlockID()))
	up0 := ub1.AddOp(goir.OpIndexAddr, ptrU8, ssa.NoValue, 0, 0, 0, fbUseMut.Param(0), ub1.AddConstInt(i64, 0).ID())
	_, _ = ub1.AddMemOp(goir.OpStore, um1.ID(), 0, 0, 0, nil, up0.ID(), ub1.AddConstInt(u8, 'y').ID())
	litU := ub1.AddOp(goir.OpConstString, strT, ssa.NoValue, 0, pkg.InternSymbol("hi"), 0)
	eqU := ub1.AddOp(goir.OpCmpEQ, boolT, ssa.NoValue, 0, 0, 0, sU[0].ID(), litU.ID())
	ub1.Set(goir.Ret(eqU.ID()))
	ub2.Set(goir.Ret(ub2.AddConstInt(boolT, 0).ID()))
	pkg.AddFunc(fbUseMut)

	pkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: pkg.PkgPath(),
		Funcs: []goir.FuncSummary{
			{Sym: "example.com/zcmulti.ReadOnlyCallOK", IsRoot: true, DirectCalls: []string{"example.com/zcmulti.ReadStr"}},
			{Sym: "example.com/zcmulti.SuspCallReject", IsRoot: true, DirectCalls: []string{"example.com/zcmulti.SuspReadStr"}},
			{Sym: "example.com/zcmulti.MidBlockMutReject", IsRoot: true},
			{Sym: "example.com/zcmulti.UseBlockMutReject", IsRoot: true},
			{Sym: "example.com/zcmulti.ReadStr", Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
			{Sym: "example.com/zcmulti.SuspReadStr", LocalSuspend: true, Escape: goir.LocalEscape{NoEscapeParamMask: 1, ReadOnlyParamMask: 1}},
		},
	}}, ipa.PlanOptions{EntryID: pkg.PkgPath()})

	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	if !work.Func("example.com/zcmulti.ReadOnlyCallOK").Value(roConvID).HasFlag(goir.FlagDStack) {
		t.Fatal("ReadOnlyCallOK should allow zero-copy FlagDStack")
	}
	if work.Func("example.com/zcmulti.SuspCallReject").Value(suspConvID).HasFlag(goir.FlagDStack) {
		t.Fatal("SuspCallReject MUST NOT allow zero-copy FlagDStack across suspending call")
	}
	if work.Func("example.com/zcmulti.MidBlockMutReject").Value(midConvID).HasFlag(goir.FlagDStack) {
		t.Fatal("MidBlockMutReject MUST NOT allow zero-copy FlagDStack across mid-block store")
	}
	if work.Func("example.com/zcmulti.UseBlockMutReject").Value(useConvID).HasFlag(goir.FlagDStack) {
		t.Fatal("UseBlockMutReject MUST NOT allow zero-copy FlagDStack across use-block store")
	}
}

func TestNoEscapeForeignIntrinsicAndRuntimeNoSplitSuspendSkip(t *testing.T) {
	pkg := goir.NewPackage("runtime", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrI64 := pkg.AddPointerType(i64)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	uintptrT := pkg.AddBasicType(goir.TypeUintptr)

	symSys := pkg.InternSymbol("llgointernal.syscall")
	symCNoEsc := pkg.InternSymbol("c_noesc_out")
	symCEsc := pkg.InternSymbol("c_esc_out")
	symSusp := pkg.InternSymbol("runtime.maySuspendCallee")
	pkg.NewFunc("runtime.maySuspendCallee", pkg.AddFuncType(nil, nil, directive.CallConvGo, false))

	// //go:nosplit runtime function allocating 3 locals:
	//  - allocF passed to FlagNoEscape OpForeignCall -> stays OpAlloc (stack)
	//  - allocS converted to uintptr & passed to FlagNoEscape OpIntrinsic -> stays OpAlloc (stack)
	//  - allocE passed to escaping OpForeignCall (no FlagNoEscape) -> promoted to OpHeapAlloc
	// Plus a call to a MaySuspend callee while allocF/allocS are live across it:
	// PolicyNoSplit in package runtime must skip cross-suspend heap promotion!
	sig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("runtime.noSplitLocalStack", sig)
	fb.SetPolicy(goir.PolicyNoSplit)
	b0 := fb.NewBlock()

	af, m1 := b0.AddMemOp(goir.OpAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	allocFID := af[0].ArgID(0)
	as, m2 := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	allocSID := as[0].ArgID(0)
	ae, m3 := b0.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	allocEID := ae[0].ArgID(0)

	pfU := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, af[0].ID())
	_, m4 := b0.AddMemOp(goir.OpForeignCall, m3.ID(), 0, symCNoEsc, 0, nil, pfU.ID())
	m4.SetFlags(goir.FlagNoEscape)

	psU := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, as[0].ID())
	psInt := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, psU.ID())
	res5, m5 := b0.AddMemOp(goir.OpIntrinsic, m4.ID(), 0, symSys, 0, []goir.TypeID{uintptrT}, psInt.ID())
	fb.Value(res5[0].ArgID(0)).SetFlags(goir.FlagNoEscape)

	peU := b0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, ae[0].ID())
	_, m6 := b0.AddMemOp(goir.OpForeignCall, m5.ID(), 0, symCEsc, 0, nil, peU.ID())

	// Cross-suspend site while af and as remain live for loads below.
	_, m7 := b0.AddCall(m6.ID(), symSusp, nil)
	vf, m8 := b0.AddMemOp(goir.OpLoad, m7.ID(), 0, 0, 0, []goir.TypeID{i64}, af[0].ID())
	vs, _ := b0.AddMemOp(goir.OpLoad, m8.ID(), 0, 0, 0, []goir.TypeID{i64}, as[0].ID())
	sum := b0.AddOp(goir.OpAdd, i64, ssa.NoValue, 0, 0, 0, vf[0].ID(), vs[0].ID())
	b0.Set(goir.Ret(sum.ID()))
	pkg.AddFunc(fb)

	pkg.Freeze()
	facts := ipa.Analyze([]*goir.RawSummary{{
		PkgPath: "runtime",
		Funcs: []goir.FuncSummary{
			{Sym: "runtime.noSplitLocalStack", IsRoot: true, DirectCalls: []string{"runtime.maySuspendCallee"}},
			{Sym: "runtime.maySuspendCallee", LocalSuspend: true},
		},
	}}, ipa.PlanOptions{EntryID: "runtime"})

	work := pkg.Derive()
	if err := escape.Run(work, facts, escape.Options{}); err != nil {
		t.Fatalf("escape.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	fn := work.Func("runtime.noSplitLocalStack")
	if got := fn.Value(allocFID).Op(); got != goir.OpAlloc {
		t.Fatalf("FlagNoEscape OpForeignCall alloc op = %v, want OpAlloc", got)
	}
	if got := fn.Value(allocSID).Op(); got != goir.OpAlloc {
		t.Fatalf("FlagNoEscape OpIntrinsic uintptr alloc op = %v, want OpAlloc", got)
	}
	if got := fn.Value(allocEID).Op(); got != goir.OpHeapAlloc {
		t.Fatalf("escaping OpForeignCall alloc op = %v, want OpHeapAlloc", got)
	}
}

func TestEscapeIntrinsicsAndLoopStoreSoundness(t *testing.T) {
	// 1. Intrinsics (unsafe.Slice, llgointernal.syscall, llvm.memcpy) prevent UAF stack promotion
	//    and prevent zero-copy FlagDStack on []byte(s).
	p := goir.NewPackage("example.com/escintr", 8, 8)
	i64 := p.AddBasicType(goir.TypeInt64)
	boolT := p.AddBasicType(goir.TypeBool)
	u8 := p.AddBasicType(goir.TypeUint8)
	strT := p.AddBasicType(goir.TypeString)
	bytesT := p.AddSliceType(u8)
	ptrI64 := p.AddPointerType(i64)
	ptrPtrI64 := p.AddPointerType(ptrI64)
	uptr := p.AddBasicType(goir.TypeUnsafePtr)
	sliceI64 := p.AddSliceType(i64)

	fb := p.NewFuncBuilder("example.com/escintr.UseIntrinsics", p.AddFuncType([]goir.TypeID{uptr, strT}, []goir.TypeID{sliceI64}, directive.CallConvGo, false))
	b0 := fb.NewBlock()
	c1, c8 := b0.AddConstInt(i64, 1), b0.AddConstInt(i64, 8)

	aSliceLocal, m0b := b0.AddMemOp(goir.OpHeapAlloc, fb.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	aSliceLocalID := aSliceLocal[0].Arg(0).ID()
	_, m1 := b0.AddMemOp(goir.OpIntrinsic, m0b.ID(), 0, p.AddSymbol("unsafe.Slice"), 0, []goir.TypeID{sliceI64}, aSliceLocal[0].ID(), c1.ID())

	aSliceEsc, m1b := b0.AddMemOp(goir.OpAlloc, m1.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	aSliceEscID := aSliceEsc[0].Arg(0).ID()
	retSlice, m2 := b0.AddMemOp(goir.OpIntrinsic, m1b.ID(), 0, p.AddSymbol("unsafe.Slice"), 0, []goir.TypeID{sliceI64}, aSliceEsc[0].ID(), c1.ID())

	aSys, m3 := b0.AddMemOp(goir.OpAlloc, m2.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	aSysID := aSys[0].Arg(0).ID()
	_, m4 := b0.AddMemOp(goir.OpIntrinsic, m3.ID(), 0, p.AddSymbol("llgointernal.syscall"), 0, []goir.TypeID{i64}, aSys[0].ID())

	aMem, m7 := b0.AddMemOp(goir.OpAlloc, m4.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	aMemID := aMem[0].Arg(0).ID()
	symMemcpy := p.AddSymbol("llvm.memcpy.p0.p0.i64")
	_, m8 := b0.AddMemOp(goir.OpLLVMIntrinsic, m7.ID(), 0, symMemcpy, 0, nil, fb.Param(0), aMem[0].ID(), c8.ID())

	conv, m9 := b0.AddMemOp(goir.OpConvert, m8.ID(), 0, 0, bytesT, []goir.TypeID{bytesT}, fb.Param(1))
	convID := conv[0].Arg(0).ID()
	_, _ = b0.AddMemOp(goir.OpLLVMIntrinsic, m9.ID(), 0, symMemcpy, 0, nil, conv[0].ID(), fb.Param(0), c8.ID())
	b0.Set(goir.Ret(retSlice[0].ID()))
	_ = p.AddFunc(fb)

	// 2. Loop alloc stored into outer-loop box stays heap; stored into inner-loop box promotes to stack.
	lfb := p.NewFuncBuilder("example.com/escintr.LoopStore", p.AddFuncType([]goir.TypeID{i64}, nil, directive.CallConvGo, false))
	lb0, lbHead, lbBody, lbExit := lfb.NewBlock(), lfb.NewBlock(), lfb.NewBlock(), lfb.NewBlock()
	lc0, lc1 := lb0.AddConstInt(i64, 0), lb0.AddConstInt(i64, 1)
	outerBox, lm1 := lb0.AddMemOp(goir.OpHeapAlloc, lfb.InitMem(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	outerBoxID := outerBox[0].Arg(0).ID()
	lb0.Set(goir.Plain(lbHead.BlockID()))

	iPhi := lbHead.AddPhi(i64, lc0.ID())
	mPhi := lbHead.AddPhi(p.MemType(), lm1.ID())
	lbHead.Set(goir.If(lbHead.AddOp(goir.OpCmpLT, boolT, 0, 0, 0, 0, iPhi.ID(), lfb.Param(0)).ID(), lbBody.BlockID(), lbExit.BlockID()))

	escInLoop, ml1 := lbBody.AddMemOp(goir.OpHeapAlloc, mPhi.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	escInLoopID := escInLoop[0].Arg(0).ID()
	_, ml2 := lbBody.AddMemOp(goir.OpStore, ml1.ID(), 0, 0, 0, nil, outerBox[0].ID(), escInLoop[0].ID())
	innerBox, ml3 := lbBody.AddMemOp(goir.OpHeapAlloc, ml2.ID(), 0, 0, ptrI64, []goir.TypeID{ptrPtrI64})
	innerBoxID := innerBox[0].Arg(0).ID()
	localInLoop, ml4 := lbBody.AddMemOp(goir.OpHeapAlloc, ml3.ID(), 0, 0, i64, []goir.TypeID{ptrI64})
	localInLoopID := localInLoop[0].Arg(0).ID()
	_, ml5 := lbBody.AddMemOp(goir.OpStore, ml4.ID(), 0, 0, 0, nil, innerBox[0].ID(), localInLoop[0].ID())
	iNext := lbBody.AddOp(goir.OpAdd, i64, 0, 0, 0, 0, iPhi.ID(), lc1.ID())
	lbBody.Set(goir.Plain(lbHead.BlockID(),
		goir.PhiIncoming{Phi: iPhi.ID(), Value: iNext.ID()},
		goir.PhiIncoming{Phi: mPhi.ID(), Value: ml5.ID()},
	))
	lbExit.Set(goir.Ret())
	_ = p.AddFunc(lfb)
	p.Freeze()

	work := p.Derive()
	if err := escape.Run(work, nil, escape.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("escape.Run failed: %v", err)
	}
	if err := work.Verify(); err != nil {
		t.Fatalf("work.Verify failed: %v", err)
	}

	fn := work.Func("example.com/escintr.UseIntrinsics")
	if got := fn.Value(aSliceLocalID).Op(); got != goir.OpAlloc {
		t.Fatalf("non-escaping unsafe.Slice arg must promote to OpAlloc, got %s", got)
	}
	for _, tc := range []struct {
		name string
		id   ssa.ValueID
	}{{"escaping unsafe.Slice", aSliceEscID}, {"llgointernal.syscall", aSysID}, {"llvm.memcpy", aMemID}} {
		if got := fn.Value(tc.id).Op(); got != goir.OpHeapAlloc {
			t.Fatalf("%s arg must remain OpHeapAlloc, got %s", tc.name, got)
		}
	}
	if fn.Value(convID).UsesDStack() {
		t.Fatal("[]byte(s) passed to OpLLVMIntrinsic must not use FlagDStack")
	}

	lfn := work.Func("example.com/escintr.LoopStore")
	if lfn.Value(outerBoxID).Op() != goir.OpAlloc || lfn.Value(escInLoopID).Op() != goir.OpHeapAlloc ||
		lfn.Value(innerBoxID).Op() != goir.OpAlloc || lfn.Value(localInLoopID).Op() != goir.OpAlloc {
		t.Fatalf("LoopStore promotion mismatch: outer=%s esc=%s inner=%s local=%s",
			lfn.Value(outerBoxID).Op(), lfn.Value(escInLoopID).Op(),
			lfn.Value(innerBoxID).Op(), lfn.Value(localInLoopID).Op())
	}
}
