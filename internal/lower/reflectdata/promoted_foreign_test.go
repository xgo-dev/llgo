package reflectdata_test

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/goir/summary"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestForeignEmbeddedUnexportedPromotedMethodItab(t *testing.T) {
	// 3-package diamond:
	//   example.com/base defines List{Tag int} with unexported method underlying() int
	//     and interface Pointer{ underlying() int }.
	//   example.com/mid embeds base.List in DerivedList.
	//   example.com/caller boxes mid.DerivedList into base.Pointer.
	pkg := goir.NewPackage("example.com/caller", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	baseList := pkg.AddStructType("example.com/base.List", []goir.FieldDesc{
		{Name: "Tag", TypeID: intT},
	})
	derivedList := pkg.AddStructType("example.com/mid.DerivedList", []goir.FieldDesc{
		{Name: "List", TypeID: baseList, Embedded: true},
	})
	mSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
	ptrIface := pkg.AddInterfaceType("example.com/base.Pointer", []goir.MethodDesc{
		{Name: "underlying", PkgPath: "example.com/base", SigID: mSig},
	})

	// External declaration for embedded concrete method (emitted by goir build_promoted).
	embMethodSig := pkg.AddFuncType([]goir.TypeID{baseList}, []goir.TypeID{intT}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("(example.com/base.List).underlying", embMethodSig))

	// Caller function boxing mid.DerivedList into base.Pointer.
	boxSig := pkg.AddFuncType([]goir.TypeID{derivedList}, []goir.TypeID{ptrIface}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/caller.Box", boxSig)
	b0 := fb.NewBlock()
	ifaces, _ := b0.AddMemOp(goir.OpMakeIface, fb.InitMem(), 0, 0, derivedList, []goir.TypeID{ptrIface}, fb.Param(0))
	b0.Set(goir.Ret(ifaces[0].ID()))
	pkg.AddFunc(fb)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/caller", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{GoVersion: "go1.27"}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Ensure no global or function references the undefined direct symbol
	// "(example.com/mid.DerivedList).underlying", and that a hash-disambiguated
	// rtti.promoted.* wrapper is emitted and wired into the itab.
	const badSym = "(example.com/mid.DerivedList).underlying"
	var sawPromotedWrapper bool
	for _, fn := range cgu.Funcs {
		if fn.Spec.Sym == badSym {
			t.Fatalf("unexpected undefined direct method decl %q", badSym)
		}
		if strings.HasPrefix(fn.Spec.Sym, "rtti.promoted.") && strings.HasSuffix(fn.Spec.Sym, ".underlying") && fn.NumBlocks() > 0 {
			sawPromotedWrapper = true
		}
	}
	if !sawPromotedWrapper {
		t.Fatal("expected defined rtti.promoted.*.underlying wrapper for foreign embedded unexported method")
	}
	var sawItabPromotedReloc bool
	for i := range cgu.Globals {
		g := &cgu.Globals[i]
		for _, r := range g.Relocs {
			if r.Sym == badSym {
				t.Fatalf("global %q references undefined symbol %q", g.Sym, badSym)
			}
			if strings.HasPrefix(g.Sym, "rtti.itab.") && strings.Contains(r.Sym, "rtti.promoted.") {
				sawItabPromotedReloc = true
			}
		}
	}
	if !sawItabPromotedReloc {
		t.Fatal("expected rtti.itab.* to reference rtti.promoted.* wrapper")
	}
}

func TestOptInjectedForeignTypeNotEmittedInUpstreamPkg(t *testing.T) {
	// Simulate upstream package "fmt" after cross-package devirtualization
	// injected downstream receiver type "main.TSPtr" (and "*main.TSPtr") into
	// fmt's type table without main.TSPtr existing in fmt's pre-opt RawSummary.
	pkg := goir.NewPackage("fmt", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	localS := pkg.AddStructType("fmt.localFmt", []goir.FieldDesc{
		{Name: "N", TypeID: intT},
	})
	injectedT := pkg.AddStructType("main.TSPtr", []goir.FieldDesc{
		{Name: "X", TypeID: intT},
	})
	injectedPtr := pkg.AddPointerType(injectedT)
	emptyIface := pkg.AddInterfaceType("", nil)

	// Devirtualized call site only performs OpIfaceData + OpLoad + OpCall.
	goStrSig := pkg.AddFuncType([]goir.TypeID{injectedT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("(main.TSPtr).GoString", goStrSig))

	fnSig := pkg.AddFuncType([]goir.TypeID{emptyIface}, []goir.TypeID{strT}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("fmt.callDevirt", fnSig)
	b0 := fb.NewBlock()
	dp := b0.AddOp(goir.OpIfaceData, injectedPtr, ssa.NoValue, 0, 0, 0, fb.Param(0))
	loaded, mem1 := b0.AddMemOp(goir.OpLoad, fb.InitMem(), 0, 0, 0, []goir.TypeID{injectedT}, dp.ID())
	res, _ := b0.AddCall(mem1.ID(), pkg.InternSymbol("(main.TSPtr).GoString"), []goir.TypeID{strT}, loaded[0].ID())
	b0.Set(goir.Ret(res[0].ID()))
	pkg.AddFunc(fb)

	// Attach RawSummary containing only fmt.localFmt (not main.TSPtr).
	pkg.SetSummary(&summary.RawSummary{
		PkgPath:           "fmt",
		TypelinkLeafTypes: []string{goir.CanonicalTypeKey(pkg.Type(localS))},
		HasTypelinks:      true,
	})
	pkg.Freeze()

	cgu := lir.NewCGU("fmt", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:          "go1.27",
		OpenWorldTypelinks: true,
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	localSym := reflectdata.TypeSymbol("fmt", pkg.Type(localS))
	if findLIRGlobal(cgu, localSym) == nil {
		t.Fatalf("expected local descriptor %q to be emitted", localSym)
	}
	for _, tid := range []goir.TypeID{injectedT, injectedPtr} {
		sym := reflectdata.TypeSymbol("fmt", pkg.Type(tid))
		if findLIRGlobal(cgu, sym) != nil {
			t.Fatalf("upstream package unexpectedly emitted hollow descriptor %q for devirtualized foreign type", sym)
		}
		if tl := findLIRGlobal(cgu, "fmt.$typelinks"); tl != nil {
			for _, r := range tl.Relocs {
				if r.Sym == sym {
					t.Fatalf("fmt.$typelinks unexpectedly registered devirtualized foreign type %q", sym)
				}
			}
		}
	}
}

func TestForeignStructDoesNotPromoteOverriddenExportedIfaceMethod(t *testing.T) {
	// Models k8s.io/apimachinery/pkg/runtime.WithVersionEncoder boxed in a
	// downstream package (serializer) under two scenarios:
	//  1. Normal Stage-2 lowering: Stage 2 emits a bodyless external decl for
	//     foreign direct method (rt.Wrapper).Encode, while EmbedOnly (no direct
	//     methods) still promotes embedded Point.String.
	//  2. Stage-4 opt-injected foreign struct (absent from pre-opt
	//     RawSummary.TypelinkLeafTypes) without direct method decl: Stage 6
	//     still refuses to synthesize a bogus rtti.promoted.*.Encode wrapper.
	for _, optInjected := range []bool{false, true} {
		name := "direct_decl"
		if optInjected {
			name = "opt_injected"
		}
		t.Run(name, func(t *testing.T) {
			pkg := goir.NewPackage("example.com/ser", 8, 8)
			intT := pkg.AddBasicType(goir.TypeInt)
			mSig := pkg.AddFuncType(nil, []goir.TypeID{intT}, directive.CallConvGo, false)
			encIface := pkg.AddInterfaceType("example.com/rt.Encoder", []goir.MethodDesc{
				{Name: "Encode", SigID: mSig},
				{Name: "ID", SigID: mSig},
			})
			wrapperT := pkg.AddStructType("example.com/rt.Wrapper", []goir.FieldDesc{
				{Name: "Encoder", TypeID: encIface, Offset: 0, Embedded: true},
			})
			pointT := pkg.AddStructType("example.com/base.Point", []goir.FieldDesc{
				{Name: "X", TypeID: intT, Offset: 0},
			})
			embedOnlyT := pkg.AddStructType("example.com/mid.EmbedOnly", []goir.FieldDesc{
				{Name: "Point", TypeID: pointT, Offset: 0, Embedded: true},
			})

			// Promoted wrapper for Wrapper.ID (non-overridden interface method).
			idSig := pkg.AddFuncType([]goir.TypeID{wrapperT}, []goir.TypeID{intT}, directive.CallConvGo, false)
			fbID := pkg.NewFuncBuilder("(example.com/rt.Wrapper).ID", idSig)
			fbID.SetPolicy(goir.PolicyLinkOnce | goir.PolicyWrapper)
			bID := fbID.NewBlock()
			bID.Set(goir.Ret(bID.AddConstInt(intT, 1).ID()))
			pkg.AddFunc(fbID)

			// External decl for base.Point.Sum so mid.EmbedOnly promotes Sum.
			sumSig := pkg.AddFuncType([]goir.TypeID{pointT}, []goir.TypeID{intT}, directive.CallConvGo, false)
			pkg.AddFunc(pkg.NewFuncBuilder("(example.com/base.Point).Sum", sumSig))

			if !optInjected {
				// Stage-2 bodyless external decl for overriding direct method Wrapper.Encode.
				pkg.AddFunc(pkg.NewFuncBuilder("(example.com/rt.Wrapper).Encode", idSig))
			}

			// Downstream function boxes rt.Wrapper into rt.Encoder.
			boxSig := pkg.AddFuncType([]goir.TypeID{wrapperT}, []goir.TypeID{encIface}, directive.CallConvGo, false)
			fbBox := pkg.NewFuncBuilder("example.com/ser.Make", boxSig)
			b0 := fbBox.NewBlock()
			ifaces, _ := b0.AddMemOp(goir.OpMakeIface, fbBox.InitMem(), 0, 0, wrapperT, []goir.TypeID{encIface}, fbBox.Param(0))
			b0.Set(goir.Ret(ifaces[0].ID()))
			pkg.AddFunc(fbBox)

			sum := &goir.RawSummary{
				PkgPath: "example.com/ser",
				TypelinkLeafTypes: []string{
					goir.CanonicalTypeKey(pkg.Type(embedOnlyT)),
					goir.CanonicalTypeKey(pkg.Type(pointT)),
				},
			}
			if !optInjected {
				sum.TypelinkLeafTypes = append(sum.TypelinkLeafTypes, goir.CanonicalTypeKey(pkg.Type(wrapperT)))
			}
			pkg.SetSummary(sum)
			pkg.Freeze()

			cgu := lir.NewCGU("example.com/ser", 8)
			if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
				GoVersion:          "go1.27",
				OpenWorldTypelinks: true,
			}); err != nil {
				t.Fatalf("reflectdata.Lower: %v", err)
			}
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}

			for _, fn := range cgu.Funcs {
				if strings.HasPrefix(fn.Spec.Sym, "rtti.promoted.") && strings.HasSuffix(fn.Spec.Sym, ".Encode") {
					t.Fatalf("unexpected synthesized promoted wrapper %q overriding foreign direct method Encode", fn.Spec.Sym)
				}
			}
			itabSym := reflectdata.ITabSymbol(pkg.Type(encIface), pkg.Type(wrapperT))
			itabG := findLIRGlobal(cgu, itabSym)
			if itabG == nil {
				t.Fatalf("missing itab %q", itabSym)
			}
			var sawDirectEncode bool
			for _, r := range itabG.Relocs {
				if strings.Contains(r.Sym, "rtti.promoted.") && strings.HasSuffix(r.Sym, ".Encode") {
					t.Fatalf("itab %q wired bogus promoted Encode wrapper %q", itabSym, r.Sym)
				}
				if r.Sym == "rtti.thunk.(example.com/rt.Wrapper).Encode" {
					sawDirectEncode = true
				}
			}
			if !sawDirectEncode {
				t.Fatalf("itab %q did not reference direct Wrapper.Encode thunk; relocs=%+v", itabSym, itabG.Relocs)
			}

			// Non-opt-injected foreign EmbedOnly must still emit promoted Sum.
			var sawEmbedOnlySum bool
			for _, fn := range cgu.Funcs {
				if strings.HasPrefix(fn.Spec.Sym, "rtti.promoted.") && strings.HasSuffix(fn.Spec.Sym, ".Sum") {
					sawEmbedOnlySum = true
					break
				}
			}
			if !sawEmbedOnlySum {
				t.Fatal("foreign EmbedOnly missing promoted Sum wrapper")
			}
		})
	}
}

func TestPointerReceiverShadowsEmbeddedValueMethods(t *testing.T) {
	// Models k8s.io/client-go/rest.Config (and nested depth shadowing):
	//   Inner defines value methods String() and Keep().
	//   Base defines value method Deep(); Mid embeds Base and defines (*Mid).Deep().
	//   Outer embeds Inner and Mid, and defines (*Outer).String().
	// Value type Outer must expose ONLY Keep (String shadowed by *Outer at depth 0;
	// Deep shadowed by *Mid at depth 1), while *Outer exposes Deep, Keep, String.
	const ws int64 = 8
	const abiTypeSz int64 = 48

	pkg := goir.NewPackage("example.com/shadow", ws, ws)
	i64 := pkg.AddBasicType(goir.TypeInt64)
	innerID := pkg.AddStructType("example.com/shadow.Inner", []goir.FieldDesc{{Name: "A", TypeID: i64}})
	baseID := pkg.AddStructType("example.com/shadow.Base", []goir.FieldDesc{{Name: "B", TypeID: i64}})
	midID := pkg.AddStructType("example.com/shadow.Mid", []goir.FieldDesc{
		{Name: "Base", TypeID: baseID, Offset: 0, Embedded: true},
	})
	ptrMidID := pkg.AddPointerType(midID)
	outerID := pkg.AddStructType("example.com/shadow.Outer", []goir.FieldDesc{
		{Name: "Inner", TypeID: innerID, Offset: 0, Embedded: true},
		{Name: "Mid", TypeID: midID, Offset: 8, Embedded: true},
	})
	ptrOuterID := pkg.AddPointerType(outerID)

	mIfaceSig := pkg.AddFuncType(nil, []goir.TypeID{i64}, directive.CallConvGo, false)
	strIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "String", SigID: mIfaceSig}})
	deepIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "Deep", SigID: mIfaceSig}})
	keepIfaceID := pkg.AddInterfaceType("", []goir.MethodDesc{{Name: "Keep", SigID: mIfaceSig}})

	addMethod := func(sym string, recv goir.TypeID, retVal int64) {
		sig := pkg.AddFuncType([]goir.TypeID{recv}, []goir.TypeID{i64}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder(sym, sig)
		b0 := fb.NewBlock()
		b0.Set(goir.Ret(b0.AddConstInt(i64, retVal).ID()))
		pkg.AddFunc(fb)
	}
	addMethod("(example.com/shadow.Inner).String", innerID, 1)
	addMethod("(example.com/shadow.Inner).Keep", innerID, 2)
	addMethod("(example.com/shadow.Base).Deep", baseID, 3)
	addMethod("(*example.com/shadow.Mid).Deep", ptrMidID, 4)
	addMethod("(*example.com/shadow.Outer).String", ptrOuterID, 5)
	pkg.Freeze()

	cgu := lir.NewCGU("example.com/shadow", ws)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:          "go1.27",
		OpenWorldTypelinks: true,
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	readMethodNames := func(typ goir.Type, uncommonOff int64) []string {
		t.Helper()
		g := findGlobal(cgu, reflectdata.TypeSymbol(pkg.PkgPath(), typ))
		if g == nil {
			t.Fatalf("missing descriptor for %s", typ)
		}
		mcount := int(binary.LittleEndian.Uint16(g.Data[uncommonOff+4 : uncommonOff+6]))
		moff := int64(binary.LittleEndian.Uint32(g.Data[uncommonOff+8 : uncommonOff+12]))
		names := make([]string, 0, mcount)
		for i := range mcount {
			nameOff := int32(binary.LittleEndian.Uint32(g.Data[uncommonOff+moff+int64(i)*16 : uncommonOff+moff+int64(i)*16+4]))
			name, _ := decodeABINameAt(g.Data, nameOff)
			names = append(names, name)
		}
		return names
	}

	gotVal := strings.Join(readMethodNames(pkg.Type(outerID), abiTypeSz+4*ws), ",")
	if gotVal != "Keep" {
		t.Fatalf("Outer value methods = %q, want %q", gotVal, "Keep")
	}
	gotPtr := strings.Join(readMethodNames(pkg.Type(ptrOuterID), abiTypeSz+ws), ",")
	if gotPtr != "Deep,Keep,String" {
		t.Fatalf("*Outer pointer methods = %q, want %q", gotPtr, "Deep,Keep,String")
	}
	for _, tc := range []struct {
		name     string
		iface    goir.TypeID
		concrete goir.TypeID
		want     bool
	}{
		{"String/Outer", strIfaceID, outerID, false},
		{"Deep/Outer", deepIfaceID, outerID, false},
		{"Keep/Outer", keepIfaceID, outerID, true},
		{"String/*Outer", strIfaceID, ptrOuterID, true},
		{"Deep/*Outer", deepIfaceID, ptrOuterID, true},
		{"Keep/*Outer", keepIfaceID, ptrOuterID, true},
	} {
		sym := reflectdata.ITabSymbol(pkg.Type(tc.iface), pkg.Type(tc.concrete))
		if got := findGlobal(cgu, sym) != nil; got != tc.want {
			t.Fatalf("%s: itab %s emitted=%v, want %v", tc.name, sym, got, tc.want)
		}
	}
}
