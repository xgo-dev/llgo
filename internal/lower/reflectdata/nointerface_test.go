package reflectdata_test

import (
	"encoding/binary"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestReflectdataOmitsNoInterfaceMethodsFromUncommonAndItabs(t *testing.T) {
	const tflagUncommon uint8 = 1 << 0
	const ws int64 = 8
	const abiTypeSz int64 = 48

	pkg := goir.NewPackage("example.com/noif", ws, ws)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	tID := pkg.AddStructType("example.com/noif.Box", nil)
	ptrTID := pkg.AddPointerType(tID)
	onlyBadID := pkg.AddStructType("example.com/noif.OnlyBad", nil)
	ptrOnlyBadID := pkg.AddPointerType(onlyBadID)

	ifaceSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, 0, false)
	badIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "Bad", SigID: ifaceSig}})
	goodIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "Good", SigID: ifaceSig}})
	ptrBadIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "PtrBad", SigID: ifaceSig}})

	valSig := pkg.AddFuncType([]goir.TypeID{tID}, []goir.TypeID{i64}, 0, false)
	ptrSig := pkg.AddFuncType([]goir.TypeID{ptrTID}, []goir.TypeID{i64}, 0, false)
	onlyBadSig := pkg.AddFuncType([]goir.TypeID{onlyBadID}, []goir.TypeID{i64}, 0, false)

	addRetMethod := func(sym string, sig goir.TypeID, retVal int64, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sig)
		fb.SetPolicy(pol)
		b0 := fb.NewBlock()
		c := b0.AddOp(goir.OpConstInt, i64, ssa.NoValue, retVal, 0, 0)
		b0.Set(goir.Ret(c.ID()))
		pkg.AddFunc(fb)
	}

	addRetMethod("(example.com/noif.Box).Bad", valSig, 1, goir.PolicyNoInterface)
	addRetMethod("(example.com/noif.Box).Good", valSig, 2, 0)
	addRetMethod("(*example.com/noif.Box).PtrBad", ptrSig, 3, goir.PolicyNoInterface)
	addRetMethod("(example.com/noif.OnlyBad).Bad", onlyBadSig, 4, goir.PolicyNoInterface)

	// Include direct OpMakeIface conversions to BOTH Bad and Good interfaces so
	// emitItables step 2 and lower.Run are exercised on static nointerface boxing.
	useSig := pkg.AddFuncType([]goir.TypeID{ptrTID}, []goir.TypeID{badIfaceID, goodIfaceID}, 0, false)
	fbUse := pkg.NewFuncBuilder("example.com/noif.Use", useSig)
	b0 := fbUse.NewBlock()
	bIface, m1 := b0.AddMemOp(goir.OpMakeIface, fbUse.InitMem(), 0, 0, ptrTID, []goir.TypeID{badIfaceID}, fbUse.Param(0))
	gIface, _ := b0.AddMemOp(goir.OpMakeIface, m1.ID(), 0, 0, ptrTID, []goir.TypeID{goodIfaceID}, fbUse.Param(0))
	b0.Set(goir.Ret(bIface[0].ID(), gIface[0].ID()))
	pkg.AddFunc(fbUse)

	pkg.Freeze()

	cgu := lir.NewCGU(pkg.PkgPath(), ws)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	// 1. Box (struct) and *Box (pointer) must list ONLY Good in UncommonType.
	checkOnlyMethod := func(typ goir.Type, uncommonOff int64, wantMethod string) {
		t.Helper()
		g := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), typ))
		if g == nil {
			t.Fatalf("missing descriptor for %s", typ)
		}
		if g.Data[2*ws+4]&tflagUncommon == 0 {
			t.Fatalf("%s missing tflagUncommon", typ)
		}
		mcount := binary.LittleEndian.Uint16(g.Data[uncommonOff+4 : uncommonOff+6])
		xcount := binary.LittleEndian.Uint16(g.Data[uncommonOff+6 : uncommonOff+8])
		if mcount != 1 || xcount != 1 {
			t.Fatalf("%s: Mcount=%d Xcount=%d, want 1/1 (only %s)", typ, mcount, xcount, wantMethod)
		}
		moff := int64(binary.LittleEndian.Uint32(g.Data[uncommonOff+8 : uncommonOff+12]))
		nameOff := int32(binary.LittleEndian.Uint32(g.Data[uncommonOff+moff : uncommonOff+moff+4]))
		gotName, _ := decodeABINameAt(g.Data, nameOff)
		if gotName != wantMethod {
			t.Fatalf("%s: method[0] = %q, want %q", typ, gotName, wantMethod)
		}
	}

	checkOnlyMethod(pkg.Type(tID), abiTypeSz+4*ws, "Good")
	checkOnlyMethod(pkg.Type(ptrTID), abiTypeSz+ws, "Good")

	// 2. OnlyBad has 0 exported methods (Mcount=0 on named value type, no uncommon on *OnlyBad).
	gOnlyBad := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(onlyBadID)))
	if gOnlyBad == nil {
		t.Fatal("missing descriptor for OnlyBad")
	}
	if mcount := binary.LittleEndian.Uint16(gOnlyBad.Data[abiTypeSz+4*ws+4 : abiTypeSz+4*ws+6]); mcount != 0 {
		t.Fatalf("OnlyBad Mcount = %d, want 0", mcount)
	}
	gPtrOnlyBad := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), pkg.Type(ptrOnlyBadID)))
	if gPtrOnlyBad == nil {
		t.Fatal("missing descriptor for *OnlyBad")
	}
	if gPtrOnlyBad.Data[2*ws+4]&tflagUncommon != 0 {
		t.Fatal("*OnlyBad should not carry tflagUncommon when all methods are //go:nointerface")
	}

	// 3. Itabs must NOT be emitted for Bad or PtrBad, and MUST be emitted for Good.
	for _, tc := range []struct {
		name     string
		iface    goir.Type
		concrete goir.Type
		wantItab bool
	}{
		{"Bad/Box", pkg.Type(badIfaceID), pkg.Type(tID), false},
		{"Bad/*Box", pkg.Type(badIfaceID), pkg.Type(ptrTID), false},
		{"PtrBad/*Box", pkg.Type(ptrBadIfaceID), pkg.Type(ptrTID), false},
		{"Bad/OnlyBad", pkg.Type(badIfaceID), pkg.Type(onlyBadID), false},
		{"Good/Box", pkg.Type(goodIfaceID), pkg.Type(tID), true},
		{"Good/*Box", pkg.Type(goodIfaceID), pkg.Type(ptrTID), true},
	} {
		sym := reflectdata.ITabSymbol(tc.iface, tc.concrete)
		got := findGlobal(cgu, sym) != nil
		if got != tc.wantItab {
			t.Fatalf("%s: itab %s emitted=%v, want %v", tc.name, sym, got, tc.wantItab)
		}
	}

	// 4. Full lower.Run must cleanly lower Use (falling back to runtime.assertI2ITab
	//    instead of referencing an undefined rtti.itab.* for Bad) and pass CGU.Verify.
	lowered, err := lower.Run(pkg, nil, lower.Options{})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	badItabSym := reflectdata.ITabSymbol(pkg.Type(badIfaceID), pkg.Type(ptrTID))
	if findGlobal(lowered, badItabSym) != nil {
		t.Fatalf("lower.Run unexpectedly emitted %s", badItabSym)
	}
}

func TestReflectdataNoInterfaceShadowsEmbeddedMethod(t *testing.T) {
	const ws int64 = 8

	pkg := goir.NewPackage("example.com/noifshadow", ws, ws)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	embID := pkg.AddStructType("example.com/noifshadow.Emb", nil)
	shadowID := pkg.AddStructType("example.com/noifshadow.Shadow", []goir.FieldDesc{
		{Name: "Emb", TypeID: embID, Offset: 0, Embedded: true},
	})
	ptrShadowID := pkg.AddPointerType(shadowID)

	ifaceSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, 0, false)
	eGoodIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "EGood", SigID: ifaceSig}})

	embSig := pkg.AddFuncType([]goir.TypeID{embID}, []goir.TypeID{i64}, 0, false)
	shadowSig := pkg.AddFuncType([]goir.TypeID{shadowID}, []goir.TypeID{i64}, 0, false)

	addRetMethod := func(sym string, sig goir.TypeID, retVal int64, pol goir.FuncPolicy) {
		fb := pkg.NewFuncBuilder(sym, sig)
		fb.SetPolicy(pol)
		b0 := fb.NewBlock()
		c := b0.AddOp(goir.OpConstInt, i64, ssa.NoValue, retVal, 0, 0)
		b0.Set(goir.Ret(c.ID()))
		pkg.AddFunc(fb)
	}

	addRetMethod("(example.com/noifshadow.Emb).EGood", embSig, 1, 0)
	addRetMethod("(example.com/noifshadow.Shadow).EGood", shadowSig, 2, goir.PolicyNoInterface)
	pkg.Freeze()

	cgu := lir.NewCGU(pkg.PkgPath(), ws)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}

	for _, tc := range []struct {
		name     string
		concrete goir.Type
		wantItab bool
	}{
		{"Emb", pkg.Type(embID), true},
		{"Shadow", pkg.Type(shadowID), false},
		{"*Shadow", pkg.Type(ptrShadowID), false},
	} {
		sym := reflectdata.ITabSymbol(pkg.Type(eGoodIfaceID), tc.concrete)
		if got := findGlobal(cgu, sym) != nil; got != tc.wantItab {
			t.Fatalf("%s: itab %s emitted=%v, want %v", tc.name, sym, got, tc.wantItab)
		}
	}
}
