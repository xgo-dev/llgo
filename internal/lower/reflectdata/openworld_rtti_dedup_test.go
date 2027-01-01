package reflectdata_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestOpenWorldDemandDrivenPrunesSSAInternalTypesAndKeepsDeclared(t *testing.T) {
	pkg := goir.NewPackage("example.com/ow", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	anyT := pkg.AddInterfaceType("", nil)
	errT := pkg.AddInterfaceType("error", nil)

	// Declared named struct with no pointer methods + local alloca *Plain / **Plain.
	plainT := pkg.DeclareNamedType("example.com/ow.Plain")
	pkg.CompleteStructType(plainT, []goir.FieldDesc{
		{Name: "V", PkgPath: "example.com/ow", TypeID: intT, Offset: 0},
	})
	ptrPlainT := pkg.AddPointerType(plainT)
	ptrPtrPlainT := pkg.AddPointerType(ptrPlainT)

	// Declared named struct with a pointer-receiver method -> *WithMeth must stay.
	withMethT := pkg.DeclareNamedType("example.com/ow.WithMeth")
	pkg.CompleteStructType(withMethT, []goir.FieldDesc{
		{Name: "Name", PkgPath: "example.com/ow", TypeID: strT, Offset: 0},
	})
	ptrWithMethT := pkg.AddPointerType(withMethT)
	ptrPtrWithMethT := pkg.AddPointerType(ptrWithMethT)
	methSig := pkg.AddFuncType([]goir.TypeID{ptrWithMethT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	mfb := pkg.NewFuncBuilder("(*example.com/ow.WithMeth).String", methSig)
	mb0 := mfb.NewBlock()
	mb0.Set(goir.Ret(mb0.AddOp(goir.OpConstZero, strT, ssa.NoValue, 0, 0, 0).ID()))
	pkg.AddFunc(mfb)

	// Unused SSA-internal function signature (never boxed, never asserted, never in a field/method).
	internalFnSig := pkg.AddFuncType([]goir.TypeID{intT, strT, uptrT}, []goir.TypeID{intT, errT}, directive.CallConvGo, false)
	ptrInternalFn := pkg.AddPointerType(internalFnSig)
	hfb := pkg.NewFuncBuilder("example.com/ow.internalHelper", internalFnSig)
	hb0 := hfb.NewBlock()
	zInt := hb0.AddOp(goir.OpConstInt, intT, ssa.NoValue, 0, 0, 0)
	zErr := hb0.AddOp(goir.OpConstZero, errT, ssa.NoValue, 0, 0, 0)
	hb0.Set(goir.Ret(zInt.ID(), zErr.ID()))
	pkg.AddFunc(hfb)

	// Boxed function type: must be emitted and registered in $typelinks.
	boxedFnSig := pkg.AddFuncType([]goir.TypeID{intT}, []goir.TypeID{strT}, directive.CallConvGo, false)
	entrySig := pkg.AddFuncType([]goir.TypeID{boxedFnSig}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	efb := pkg.NewFuncBuilder("example.com/ow.BoxFn", entrySig)
	eb0 := efb.NewBlock()
	boxed, _ := eb0.AddMemOp(goir.OpMakeIface, efb.InitMem(), 0, 0, boxedFnSig, []goir.TypeID{anyT}, efb.Param(0))
	eb0.Set(goir.Ret(boxed[0].ID()))
	pkg.AddFunc(efb)

	_ = ptrPtrPlainT
	_ = ptrPtrWithMethT
	_ = ptrInternalFn
	pkg.Freeze()

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("example.com/ow", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:           "go1.27",
		Target:              spec,
		HideInternalSymbols: true,
		OpenWorldTypelinks:  true,
		DemandDriven:        true,
		LiveFuncs: map[string]bool{
			"example.com/ow.BoxFn":              true,
			"example.com/ow.internalHelper":     true,
			"(*example.com/ow.WithMeth).String": true,
		},
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// Declared named types, method-bearing *WithMeth, and boxed func must be emitted.
	for _, tid := range []goir.TypeID{plainT, withMethT, ptrWithMethT, boxedFnSig} {
		sym := reflectdata.TypeSymbol("example.com/ow", pkg.Type(tid))
		if findLIRGlobal(cgu, sym) == nil {
			t.Fatalf("expected demanded/declared descriptor %s", sym)
		}
	}
	// Unused SSA-internal func signature and unboxed alloca pointers must NOT be emitted.
	for _, tid := range []goir.TypeID{internalFnSig, ptrInternalFn, ptrPlainT, ptrPtrPlainT, ptrPtrWithMethT} {
		sym := reflectdata.TypeSymbol("example.com/ow", pkg.Type(tid))
		if findLIRGlobal(cgu, sym) != nil {
			t.Fatalf("unexpected SSA-internal descriptor emitted under OpenWorld+DemandDriven: %s", sym)
		}
	}

	// Predeclared types (int, string, unsafe.Pointer, error, any) must NOT be in non-runtime $typelinks.
	tl := findLIRGlobal(cgu, "example.com/ow.$typelinks")
	if tl == nil {
		t.Fatal("missing example.com/ow.$typelinks")
	}
	tlSyms := make(map[string]bool, len(tl.Relocs))
	for _, r := range tl.Relocs {
		tlSyms[r.Sym] = true
	}
	for _, tid := range []goir.TypeID{plainT, withMethT, ptrWithMethT, boxedFnSig} {
		sym := reflectdata.TypeSymbol("example.com/ow", pkg.Type(tid))
		if !tlSyms[sym] {
			t.Fatalf("expected %s in $typelinks", sym)
		}
	}
	for _, tid := range []goir.TypeID{intT, strT, uptrT, anyT, errT} {
		sym := reflectdata.TypeSymbol("example.com/ow", pkg.Type(tid))
		if tlSyms[sym] {
			t.Fatalf("predeclared type %s must not be registered in non-runtime $typelinks", sym)
		}
	}
}

func TestCompilerSyntheticAuxStructsExcludedFromFullRTTIAndTypelinks(t *testing.T) {
	pkg := goir.NewPackage("example.com/auxfilt", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrIntT := pkg.AddPointerType(intT)

	// Compiler-synthetic structs (PkgPath == ""):
	multiRetT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "r0", TypeID: intT, Offset: 0},
		{Name: "r1", TypeID: strT, Offset: 8},
	})
	ptrMultiRetT := pkg.AddPointerType(multiRetT)
	closureEnvT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "cap0", TypeID: ptrIntT, Offset: 0},
		{Name: "cap1", TypeID: ptrIntT, Offset: 8},
	})
	ptrClosureEnvT := pkg.AddPointerType(closureEnvT)
	deferEnvT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "a0", TypeID: intT, Offset: 0},
	})
	emptyNameAuxT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "", TypeID: ptrIntT, Offset: 0},
	})
	deferNodeT := pkg.AddStructType("example.com/auxfilt.F$deferNode$0", []goir.FieldDesc{
		{Name: "next", TypeID: ptrIntT, Offset: 0},
	})
	ptrDeferNodeT := pkg.AddPointerType(deferNodeT)

	// Real user unnamed struct that happens to use "r0"/"r1" field names AND is
	// explicitly boxed via OpMakeIface must still emit full RTTI + $fields + $typelinks!
	anyT := pkg.AddInterfaceType("", nil)
	userStructT := pkg.AddStructType("", []goir.FieldDesc{
		{Name: "r0", PkgPath: "example.com/auxfilt", TypeID: intT, Offset: 0},
		{Name: "r1", PkgPath: "example.com/auxfilt", TypeID: strT, Offset: 8},
		{Name: "r2", PkgPath: "example.com/auxfilt", TypeID: intT, Offset: 24},
	})
	boxSig := pkg.AddFuncType([]goir.TypeID{userStructT}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	bfb := pkg.NewFuncBuilder("example.com/auxfilt.BoxUser", boxSig)
	bb0 := bfb.NewBlock()
	boxed, _ := bb0.AddMemOp(goir.OpMakeIface, bfb.InitMem(), 0, 0, userStructT, []goir.TypeID{anyT}, bfb.Param(0))
	bb0.Set(goir.Ret(boxed[0].ID()))
	pkg.AddFunc(bfb)
	pkg.Freeze()

	// Non-demand OpenWorld lowering: synthetic structs emit minimal GC-only descriptors
	// with zero $fields and zero $typelinks, while userStructT emits full RTTI + $fields.
	cgu := lir.NewCGU("example.com/auxfilt", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:          "go1.27",
		OpenWorldTypelinks: true,
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	tl := findLIRGlobal(cgu, "example.com/auxfilt.$typelinks")
	tlSyms := make(map[string]bool)
	if tl != nil {
		for _, r := range tl.Relocs {
			tlSyms[r.Sym] = true
		}
	}
	for _, tid := range []goir.TypeID{multiRetT, ptrMultiRetT, closureEnvT, ptrClosureEnvT, deferEnvT, emptyNameAuxT, deferNodeT, ptrDeferNodeT} {
		sym := reflectdata.TypeSymbol("example.com/auxfilt", pkg.Type(tid))
		g := findLIRGlobal(cgu, sym)
		if g == nil {
			t.Fatalf("missing minimal descriptor %s", sym)
		}
		if len(g.Data) > 48 {
			t.Fatalf("synthetic aux %s size = %d B, want 48 B minimal GC-only descriptor", sym, len(g.Data))
		}
		if findLIRGlobal(cgu, sym+"$fields") != nil {
			t.Fatalf("synthetic aux %s must not emit $fields", sym)
		}
		if tlSyms[sym] {
			t.Fatalf("synthetic aux %s must not be registered in $typelinks", sym)
		}
	}

	userSym := reflectdata.TypeSymbol("example.com/auxfilt", pkg.Type(userStructT))
	if findLIRGlobal(cgu, userSym+"$fields") == nil {
		t.Fatalf("user unnamed struct %s with PkgPath must retain $fields", userSym)
	}
	if !tlSyms[userSym] {
		t.Fatalf("user unnamed struct %s with PkgPath must be registered in $typelinks", userSym)
	}
}

func TestTypelinksDeduplicatesForeignNamedAndReachableForeignChildren(t *testing.T) {
	pkg := goir.NewPackage("example.com/app", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	strT := pkg.AddBasicType(goir.TypeString)
	anyT := pkg.AddInterfaceType("", nil)

	// Foreign interface declared in example.com/dep with two methods:
	//   OnlyDep() [2]int  (only reached via dep.Iface -> must NOT duplicate in app.$typelinks)
	//   Shared() []string (also directly boxed in app -> MUST be promoted into app.$typelinks)
	arr2Int := pkg.AddArrayType(intT, 2)
	sliceStr := pkg.AddSliceType(strT)
	onlyDepSig := pkg.AddFuncType(nil, []goir.TypeID{arr2Int}, directive.CallConvGo, false)
	sharedSig := pkg.AddFuncType(nil, []goir.TypeID{sliceStr}, directive.CallConvGo, false)
	depIface := pkg.AddInterfaceType("example.com/dep.Iface", []goir.MethodDesc{
		{Name: "OnlyDep", SigID: onlyDepSig},
		{Name: "Shared", SigID: sharedSig},
	})
	depStruct := pkg.AddStructType("example.com/dep.Data", []goir.FieldDesc{
		{Name: "N", PkgPath: "example.com/dep", TypeID: intT, Offset: 0},
	})
	// Generic instantiation of foreign type: must stay registered in app.$typelinks.
	genBox := pkg.AddStructType("example.com/dep.Box[example.com/app.Local]", []goir.FieldDesc{
		{Name: "X", PkgPath: "example.com/dep", TypeID: intT, Offset: 0},
	})
	localT := pkg.AddStructType("example.com/app.Local", []goir.FieldDesc{
		{Name: "I", PkgPath: "example.com/app", TypeID: depIface, Offset: 0},
		{Name: "D", PkgPath: "example.com/app", TypeID: depStruct, Offset: 16},
		{Name: "G", PkgPath: "example.com/app", TypeID: genBox, Offset: 24},
	})

	// External call into example.com/dep proves dep is reachable in this binary.
	depFnSig := pkg.AddFuncType(nil, nil, directive.CallConvGo, false)
	pkg.AddFunc(pkg.NewFuncBuilder("example.com/dep.Touch", depFnSig))

	runSig := pkg.AddFuncType([]goir.TypeID{sliceStr}, []goir.TypeID{anyT}, directive.CallConvGo, false)
	rfb := pkg.NewFuncBuilder("example.com/app.Run", runSig)
	rb0 := rfb.NewBlock()
	_, mem1 := rb0.AddCall(rfb.InitMem(), pkg.InternSymbol("example.com/dep.Touch"), nil)
	boxed, _ := rb0.AddMemOp(goir.OpMakeIface, mem1.ID(), 0, 0, sliceStr, []goir.TypeID{anyT}, rfb.Param(0))
	rb0.Set(goir.Ret(boxed[0].ID()))
	pkg.AddFunc(rfb)
	pkg.Freeze()

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("example.com/app", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:           "go1.27",
		Target:              spec,
		HideInternalSymbols: true,
		OpenWorldTypelinks:  true,
		DemandDriven:        true,
		LiveFuncs:           map[string]bool{"example.com/app.Run": true},
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	tl := findLIRGlobal(cgu, "example.com/app.$typelinks")
	if tl == nil {
		t.Fatal("missing example.com/app.$typelinks")
	}
	tlSyms := make(map[string]bool, len(tl.Relocs))
	for _, r := range tl.Relocs {
		tlSyms[r.Sym] = true
	}

	// Local named type, generic instantiation, and directly boxed []string must be in app.$typelinks.
	for _, tid := range []goir.TypeID{localT, genBox, sliceStr} {
		sym := reflectdata.TypeSymbol("example.com/app", pkg.Type(tid))
		if !tlSyms[sym] {
			t.Fatalf("expected %s in app.$typelinks", sym)
		}
	}
	// Foreign non-generic named types and children reached exclusively through dep.Iface must NOT duplicate.
	for _, tid := range []goir.TypeID{depIface, depStruct, onlyDepSig, arr2Int} {
		sym := reflectdata.TypeSymbol("example.com/app", pkg.Type(tid))
		if tlSyms[sym] {
			t.Fatalf("foreign type/child %s unexpectedly duplicated in app.$typelinks", sym)
		}
	}
}

func TestRel32SharedABINameAndTFlagExtraStar(t *testing.T) {
	pkg := goir.NewPackage("example.com/star", 8, 8)
	intT := pkg.AddBasicType(goir.TypeInt)
	recT := pkg.DeclareNamedType("example.com/star.Record")
	pkg.CompleteStructType(recT, []goir.FieldDesc{
		{Name: "ID", PkgPath: "example.com/star", TypeID: intT, Offset: 0},
	})
	ptrRecT := pkg.AddPointerType(recT)
	mSig := pkg.AddFuncType([]goir.TypeID{ptrRecT}, []goir.TypeID{intT}, directive.CallConvGo, false)
	mfb := pkg.NewFuncBuilder("(*example.com/star.Record).Get", mSig)
	mb0 := mfb.NewBlock()
	mb0.Set(goir.Ret(mb0.AddOp(goir.OpConstInt, intT, ssa.NoValue, 1, 0, 0).ID()))
	pkg.AddFunc(mfb)
	pkg.Freeze()

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	cgu := lir.NewCGU("example.com/star", 8)
	if err := reflectdata.Lower(pkg, cgu, reflectdata.Options{
		GoVersion:           "go1.27",
		Target:              spec,
		HideInternalSymbols: true,
	}); err != nil {
		t.Fatalf("reflectdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	recSym := reflectdata.TypeSymbol("example.com/star", pkg.Type(recT))
	ptrSym := reflectdata.TypeSymbol("example.com/star", pkg.Type(ptrRecT))
	recG := findLIRGlobal(cgu, recSym)
	ptrG := findLIRGlobal(cgu, ptrSym)
	if recG == nil || ptrG == nil {
		t.Fatalf("missing descriptors: rec=%v ptr=%v", recG != nil, ptrG != nil)
	}
	// Record sets tflagExtraStar (bit 1); *Record does NOT.
	if recG.Data[20]&(1<<1) == 0 {
		t.Fatalf("Record tflag=0x%x missing tflagExtraStar", recG.Data[20])
	}
	if ptrG.Data[20]&(1<<1) != 0 {
		t.Fatalf("*Record tflag=0x%x unexpectedly set tflagExtraStar", ptrG.Data[20])
	}
	// Exact StructType + UncommonType size (80 + 16 = 96B) with zero embedded inline name tail.
	if len(recG.Data) != 96 {
		t.Fatalf("Record descriptor size = %d B, want exact 96 B with zero inline abi.Name tail", len(recG.Data))
	}
	// Both Record and *Record relocate abi.Type.Str (+40) via RelocBaseRel32 to the exact same rtti.name.* global.
	strReloc := func(g *lir.Global) string {
		for _, r := range g.Relocs {
			if r.Offset == 40 && r.Kind == lir.RelocBaseRel32 {
				return r.Sym
			}
		}
		return ""
	}
	recNameSym := strReloc(recG)
	ptrNameSym := strReloc(ptrG)
	if !strings.HasPrefix(recNameSym, "rtti.name.") || recNameSym != ptrNameSym {
		t.Fatalf("Record and *Record must share one rtti.name.* global via RelocBaseRel32, got (%q, %q)", recNameSym, ptrNameSym)
	}
	nameG := findLIRGlobal(cgu, recNameSym)
	if nameG == nil || !nameG.Const || !nameG.UnnamedAddr || nameG.Linkage != lir.LinkOnceODR || nameG.Vis != lir.VisHidden {
		t.Fatalf("shared name global %q attributes invalid: %+v", recNameSym, nameG)
	}
	if !strings.Contains(string(nameG.Data), "*star.Record") {
		t.Fatalf("shared name global %q payload %q missing *star.Record", recNameSym, string(nameG.Data))
	}
}
