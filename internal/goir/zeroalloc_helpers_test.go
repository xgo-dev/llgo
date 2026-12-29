package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestPureAddressCompareUintptrAndBuildValueUsers(t *testing.T) {
	pkg := goir.NewPackage("example.com/uptr", 8, 8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	u64 := pkg.AddBasicType(goir.TypeUint64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	uintptrT := pkg.AddBasicType(goir.TypeUintptr)
	ptrI64 := pkg.AddPointerType(i64)

	// 1. Pure address comparison through add + int convert -> true.
	sigPure := pkg.AddFuncType([]goir.TypeID{ptrI64, ptrI64}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbPure := pkg.NewFuncBuilder("example.com/uptr.Pure", sigPure)
	b0 := fbPure.NewBlock()
	u1 := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbPure.Param(0))
	u2 := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbPure.Param(1))
	c8 := b0.AddConstInt(uintptrT, 8)
	u2Add := b0.AddOp(goir.OpAdd, uintptrT, ssa.NoValue, 0, 0, 0, u2.ID(), c8.ID())
	u2Cast := b0.AddOp(goir.OpConvert, u64, ssa.NoValue, 0, 0, u64, u2Add.ID())
	u1Cast := b0.AddOp(goir.OpConvert, u64, ssa.NoValue, 0, 0, u64, u1.ID())
	cmp := b0.AddOp(goir.OpCmpLT, boolT, ssa.NoValue, 0, 0, 0, u1Cast.ID(), u2Cast.ID())
	b0.Set(goir.Ret(cmp.ID()))
	pkg.AddFunc(fbPure)

	// 2. Roundtrip uintptr -> unsafe.Pointer -> false.
	sigPtr := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	fbPtr := pkg.NewFuncBuilder("example.com/uptr.Roundtrip", sigPtr)
	pb0 := fbPtr.NewBlock()
	pu := pb0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbPtr.Param(0))
	pp := pb0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, pu.ID())
	pb0.Set(goir.Ret(pp.ID()))
	pkg.AddFunc(fbPtr)

	// 3. Returned uintptr (control of BlockRet) -> false.
	sigRet := pkg.AddFuncType([]goir.TypeID{ptrI64}, []goir.TypeID{uintptrT}, directive.CallConvGo, false)
	fbRet := pkg.NewFuncBuilder("example.com/uptr.RetUintptr", sigRet)
	rb0 := fbRet.NewBlock()
	ru := rb0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbRet.Param(0))
	rb0.Set(goir.Ret(ru.ID()))
	pkg.AddFunc(fbRet)

	pkg.Freeze()

	fPure := pkg.Func("example.com/uptr.Pure")
	usersPure := goir.BuildValueUsers(fPure)
	if !goir.IsPureAddressCompareUintptr(fPure, u1.ID(), usersPure) || !goir.IsPureAddressCompareUintptr(fPure, u2.ID(), usersPure) {
		t.Fatal("expected Pure uintptr converts to be pure address comparisons")
	}

	fPtr := pkg.Func("example.com/uptr.Roundtrip")
	if goir.IsPureAddressCompareUintptr(fPtr, pu.ID(), goir.BuildValueUsers(fPtr)) {
		t.Fatal("expected Roundtrip uintptr->unsafe.Pointer to NOT be pure address compare")
	}

	fRet := pkg.Func("example.com/uptr.RetUintptr")
	if goir.IsPureAddressCompareUintptr(fRet, ru.ID(), goir.BuildValueUsers(fRet)) {
		t.Fatal("expected returned uintptr to NOT be pure address compare")
	}
}

func TestTypeMapperExportedUnnamedAndCycleStructs(t *testing.T) {
	src := goir.NewPackage("example.com/src", 8, 8)
	i64 := src.AddBasicType(goir.TypeInt64)
	u8 := src.AddBasicType(goir.TypeUint8)

	unnamedSt := src.AddStructType("", []goir.FieldDesc{{Name: "a", TypeID: i64}})
	exportedSt := src.AddAlignedStructType("example.com/src.Digest", 8, []goir.FieldDesc{
		{Name: "H", TypeID: src.AddArrayType(i64, 4)},
		{Name: "Buf", TypeID: src.AddSliceType(u8)},
	})
	hostSt := src.AddHostStructType("example.com/src.HostHdr", 16, 8, []goir.FieldDesc{
		{Name: "X", Offset: 0, TypeID: i64},
		{Name: "Y", Offset: 8, TypeID: i64},
	})
	privSt := src.AddStructType("example.com/src.privBox", []goir.FieldDesc{{Name: "x", TypeID: i64}})
	mapT := src.AddMapType(i64, exportedSt)
	fnT := src.AddFuncType([]goir.TypeID{src.AddPointerType(exportedSt)}, []goir.TypeID{unnamedSt}, directive.CallConvGo, false)

	// Recursive exported struct (self-referential pointer) must be rejected cleanly without infinite recursion.
	cycSt := src.DeclareNamedType("example.com/src.Node")
	ptrCyc := src.AddPointerType(cycSt)
	src.CompleteStructType(cycSt, []goir.FieldDesc{{Name: "Next", TypeID: ptrCyc}})

	src.Freeze()

	dst := goir.NewPackage("example.com/dst", 8, 8)
	tm := goir.NewTypeMapper(dst)

	for _, tid := range []goir.TypeID{unnamedSt, exportedSt, hostSt, mapT, fnT} {
		want := src.Type(tid)
		if !tm.CanMap(want) {
			t.Fatalf("expected CanMap(%s) == true", want)
		}
		mapped, err := tm.MapType(want, true, nil)
		if err != nil {
			t.Fatalf("MapType(%s) failed: %v", want, err)
		}
		if !dst.Type(mapped).Identical(want) {
			t.Fatalf("mapped type %s != want %s", dst.Type(mapped), want)
		}
	}
	if tm.CanMap(src.Type(privSt)) {
		t.Fatal("expected CanMap on unexported struct privBox == false")
	}
	if _, err := tm.MapType(src.Type(privSt), true, nil); err == nil {
		t.Fatal("expected MapType on unexported struct privBox to fail")
	}
	if tm.CanMap(src.Type(cycSt)) {
		t.Fatal("expected CanMap on cyclic struct Node == false")
	}
}

func TestSummaryEscapeBytealgNoEscapeScalarCopyAndDeadFactory(t *testing.T) {
	pkg := goir.NewPackage("example.com/sumtest", 8, 8)
	u8 := pkg.AddBasicType(goir.TypeUint8)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	i32 := pkg.AddBasicType(goir.TypeInt32)
	boolT := pkg.AddBasicType(goir.TypeBool)
	strT := pkg.AddBasicType(goir.TypeString)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	uintptrT := pkg.AddBasicType(goir.TypeUintptr)
	bytesT := pkg.AddSliceType(u8)
	ptrU8 := pkg.AddPointerType(u8)
	ptrI64 := pkg.AddPointerType(i64)
	hasherT := pkg.AddInterfaceType("example.com/sumtest.Hasher", []goir.MethodDesc{
		{Name: "Reset", SigID: pkg.AddFuncType(nil, nil, directive.CallConvGo, false)},
	})

	// 1. internal/bytealg.Equal decl -> NoEscape + ReadOnly on both params.
	eqSig := pkg.AddFuncType([]goir.TypeID{bytesT, bytesT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	pkg.NewFunc("internal/bytealg.Equal", eqSig)

	// 2. internal/abi.NoEscape def -> NoEscape + ReadOnly.
	neSig := pkg.AddFuncType([]goir.TypeID{uptr}, []goir.TypeID{uptr}, directive.CallConvGo, false)
	fbNE := pkg.NewFuncBuilder("internal/abi.NoEscape", neSig)
	neb0 := fbNE.NewBlock()
	neb0.Set(goir.Ret(fbNE.Param(0)))
	pkg.AddFunc(fbNE)
	symNE := pkg.InternSymbol("internal/abi.NoEscape")

	// 3. Helper using scalar OpSliceCopy, runtime.decoderune, unsafe.String, abi.NoEscape, and pure uintptr compare.
	sigUse := pkg.AddFuncType([]goir.TypeID{bytesT, bytesT, strT, ptrU8, ptrI64}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbUse := pkg.NewFuncBuilder("example.com/sumtest.UseHelpers", sigUse)
	ub0 := fbUse.NewBlock()
	m := fbUse.InitMem()
	// Copy scalar bytes from param 1 into param 0 -> param 1 does NOT escape!
	_, m1 := ub0.AddMemOp(goir.OpSliceCopy, m, 0, 0, 0, []goir.TypeID{i64}, fbUse.Param(0), fbUse.Param(1))
	// runtime.decoderune on param 2 -> read-only, non-escaping.
	symDec := pkg.InternSymbol("runtime.decoderune")
	c0 := ub0.AddConstInt(i64, 0)
	_, m2 := ub0.AddMemOp(goir.OpIntrinsic, m1.ID(), 0, symDec, 0, []goir.TypeID{i32, i64}, fbUse.Param(2), c0.ID())
	// unsafe.String on param 3 -> non-escaping if unused/only len read.
	symUS := pkg.InternSymbol("unsafe.String")
	us, m3 := ub0.AddMemOp(goir.OpIntrinsic, m2.ID(), 0, symUS, 0, []goir.TypeID{strT}, fbUse.Param(3), c0.ID())
	_ = ub0.AddOp(goir.OpStringLen, i64, ssa.NoValue, 0, 0, 0, us[0].ID())
	// abi.NoEscape on param 4 + pure uintptr compare.
	raw4 := ub0.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, fbUse.Param(4))
	_, _ = ub0.AddCall(m3.ID(), symNE, []goir.TypeID{uptr}, raw4.ID())
	up4 := ub0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbUse.Param(4))
	cZero := ub0.AddConstInt(uintptrT, 0)
	cmp := ub0.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, up4.ID(), cZero.ID())
	ub0.Set(goir.Ret(cmp.ID()))
	pkg.AddFunc(fbUse)

	// 4. Factory with const-dead `if false` returning unknown fallback; live branch boxes *int64.
	pkg.NewFunc("example.com/sumtest.Boring", pkg.AddFuncType(nil, []goir.TypeID{hasherT}, directive.CallConvGo, false))
	symBoring := pkg.InternSymbol("example.com/sumtest.Boring")
	sigFac := pkg.AddFuncType(nil, []goir.TypeID{hasherT}, directive.CallConvGo, false)
	fbFac := pkg.NewFuncBuilder("example.com/sumtest.NewHasher", sigFac)
	fb0 := fbFac.NewBlock()
	fbDead := fbFac.NewBlock()
	fbLive := fbFac.NewBlock()
	fb0.Set(goir.If(fb0.AddConstInt(boolT, 0).ID(), fbDead.BlockID(), fbLive.BlockID()))
	deadH, _ := fbDead.AddCall(fbFac.InitMem(), symBoring, []goir.TypeID{hasherT})
	fbDead.Set(goir.Ret(deadH[0].ID()))
	alloc, lm1 := fbLive.AddMemOp(goir.OpHeapAlloc, fbFac.InitMem(), 0, 0, i64, []goir.TypeID{ptrI64})
	ifc, _ := fbLive.AddMemOp(goir.OpMakeIface, lm1.ID(), 0, 0, ptrI64, []goir.TypeID{hasherT}, alloc[0].ID())
	fbLive.Set(goir.Ret(ifc[0].ID()))
	pkg.AddFunc(fbFac)

	pkg.Freeze()
	sum := goir.ComputeSummary(pkg)
	bySym := make(map[string]goir.FuncSummary, len(sum.Funcs))
	for _, fs := range sum.Funcs {
		bySym[fs.Sym] = fs
	}

	if eq := bySym["internal/bytealg.Equal"].Escape; eq.NoEscapeParamMask != 3 || eq.ReadOnlyParamMask != 3 {
		t.Fatalf("bytealg.Equal escape = %+v, want NoEscape=3 ReadOnly=3", eq)
	}
	if ne := bySym["internal/abi.NoEscape"].Escape; ne.NoEscapeParamMask != 1 || ne.ReadOnlyParamMask != 1 {
		t.Fatalf("abi.NoEscape escape = %+v, want NoEscape=1 ReadOnly=1", ne)
	}
	if use := bySym["example.com/sumtest.UseHelpers"].Escape; use.NoEscapeParamMask != 0x1f {
		t.Fatalf("UseHelpers NoEscapeParamMask = %#x, want 0x1f", use.NoEscapeParamMask)
	}
	if fac := bySym["example.com/sumtest.NewHasher"]; fac.FactoryReturnType != "*int64" {
		t.Fatalf("NewHasher FactoryReturnType = %q, want *int64", fac.FactoryReturnType)
	}
	if cost := goir.ComputeInlineCost(pkg.Func("example.com/sumtest.NewHasher")); cost <= 0 || cost > 20 {
		t.Fatalf("NewHasher ComputeInlineCost with dead branch = %d, expected small positive cost", cost)
	}
}

func TestNoEscapeUintptrAndAtomicEscapeSummaries(t *testing.T) {
	pkg := goir.NewPackage("example.com/noesc", 8, 8)
	u32 := pkg.AddBasicType(goir.TypeUint32)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	ptrU32 := pkg.AddPointerType(u32)
	uptr := pkg.AddBasicType(goir.TypeUnsafePtr)
	uintptrT := pkg.AddBasicType(goir.TypeUintptr)
	boolT := pkg.AddBasicType(goir.TypeBool)

	// Decl: //go:noescape helper taking uintptr.
	declSig := pkg.AddFuncType([]goir.TypeID{uintptrT}, nil, directive.CallConvGo, false)
	fbDecl := pkg.NewFuncBuilder("example.com/noesc.NoEscDecl", declSig)
	fbDecl.SetPolicy(goir.PolicyNoEscape)
	pkg.AddFunc(fbDecl)
	symDecl := pkg.InternSymbol("example.com/noesc.NoEscDecl")

	escDeclSig := pkg.AddFuncType([]goir.TypeID{uintptrT}, nil, directive.CallConvGo, false)
	pkg.NewFunc("example.com/noesc.EscDecl", escDeclSig)
	symEscDecl := pkg.InternSymbol("example.com/noesc.EscDecl")

	symSys := pkg.InternSymbol("llgointernal.syscall")
	symCNoEsc := pkg.InternSymbol("c_noesc_fn")
	symCEsc := pkg.InternSymbol("c_esc_fn")

	// 1. Function passing ptr->uintptr through arithmetic + int convert into
	// FlagNoEscape OpIntrinsic, FlagNoEscape OpForeignCall, and PolicyNoEscape OpCall:
	// ALL 3 params must stay non-escaping!
	_ = u32
	_ = ptrU32
	sigOK := pkg.AddFuncType([]goir.TypeID{uptr, uptr, uptr}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	fbOK := pkg.NewFuncBuilder("example.com/noesc.AllNoEscape", sigOK)
	b0 := fbOK.NewBlock()
	u0 := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbOK.Param(0))
	u0Add := b0.AddOp(goir.OpAdd, uintptrT, ssa.NoValue, 0, 0, 0, u0.ID(), b0.AddConstInt(uintptrT, 8).ID())
	u0I64 := b0.AddOp(goir.OpConvert, i64, ssa.NoValue, 0, 0, i64, u0Add.ID())
	res1, m1 := b0.AddMemOp(goir.OpIntrinsic, fbOK.InitMem(), 0, symSys, 0, []goir.TypeID{uintptrT}, u0I64.ID())
	fbOK.Value(res1[0].ArgID(0)).SetFlags(goir.FlagNoEscape)
	_, m2 := b0.AddMemOp(goir.OpForeignCall, m1.ID(), 0, symCNoEsc, 0, nil, fbOK.Param(1))
	m2.SetFlags(goir.FlagNoEscape)
	u2 := b0.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbOK.Param(2))
	_, _ = b0.AddCall(m2.ID(), symDecl, nil, u2.ID())
	cmp := b0.AddOp(goir.OpCmpNE, boolT, ssa.NoValue, 0, 0, 0, u0.ID(), b0.AddConstInt(uintptrT, 0).ID())
	b0.Set(goir.Ret(cmp.ID()))
	pkg.AddFunc(fbOK)

	// 2. Negative cases: escaping foreign call, escaping syscall (no FlagNoEscape),
	// escaping Policy=0 OpCall, ptr reconstruction, and returning uintptr.
	sigBad := pkg.AddFuncType([]goir.TypeID{uptr, uptr, uptr, uptr, uptr}, []goir.TypeID{uintptrT}, directive.CallConvGo, false)
	fbBad := pkg.NewFuncBuilder("example.com/noesc.EscapingCases", sigBad)
	bb := fbBad.NewBlock()
	_, bm1 := bb.AddMemOp(goir.OpForeignCall, fbBad.InitMem(), 0, symCEsc, 0, nil, fbBad.Param(0))
	bu1 := bb.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbBad.Param(1))
	_, bm2 := bb.AddMemOp(goir.OpIntrinsic, bm1.ID(), 0, symSys, 0, []goir.TypeID{uintptrT}, bu1.ID())
	bu2 := bb.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbBad.Param(2))
	_, bm3 := bb.AddCall(bm2.ID(), symEscDecl, nil, bu2.ID())
	bu3 := bb.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbBad.Param(3))
	bu3Ptr := bb.AddOp(goir.OpConvert, uptr, ssa.NoValue, 0, 0, uptr, bu3.ID())
	_, _ = bb.AddMemOp(goir.OpForeignCall, bm3.ID(), 0, symCEsc, 0, nil, bu3Ptr.ID())
	bu4 := bb.AddOp(goir.OpConvert, uintptrT, ssa.NoValue, 0, 0, uintptrT, fbBad.Param(4))
	bb.Set(goir.Ret(bu4.ID()))
	pkg.AddFunc(fbBad)

	pkg.Freeze()
	fOK := pkg.Func("example.com/noesc.AllNoEscape")
	usersOK := goir.BuildValueUsers(fOK)
	if !goir.IsNoEscapeCallOnlyUintptr(pkg, fOK, u0.ID(), usersOK) || !goir.IsNoEscapeCallOnlyUintptr(pkg, fOK, u2.ID(), usersOK) {
		t.Fatal("expected IsNoEscapeCallOnlyUintptr=true for FlagNoEscape intrinsic and PolicyNoEscape call")
	}
	fBad := pkg.Func("example.com/noesc.EscapingCases")
	usersBad := goir.BuildValueUsers(fBad)
	for _, id := range []ssa.ValueID{bu1.ID(), bu2.ID(), bu3.ID(), bu4.ID()} {
		if goir.IsNoEscapeCallOnlyUintptr(pkg, fBad, id, usersBad) {
			t.Fatalf("expected IsNoEscapeCallOnlyUintptr=false for escaping value %s", id)
		}
	}

	sum := goir.ComputeSummary(pkg)
	bySym := make(map[string]goir.FuncSummary, len(sum.Funcs))
	for _, fs := range sum.Funcs {
		bySym[fs.Sym] = fs
	}
	if esc := bySym["example.com/noesc.AllNoEscape"].Escape; esc.NoEscapeParamMask != 0x07 {
		t.Fatalf("AllNoEscape NoEscapeParamMask = %#x, want 0x07", esc.NoEscapeParamMask)
	}
	if esc := bySym["example.com/noesc.EscapingCases"].Escape; esc.NoEscapeParamMask != 0 {
		t.Fatalf("EscapingCases NoEscapeParamMask = %#x, want 0", esc.NoEscapeParamMask)
	}
}
