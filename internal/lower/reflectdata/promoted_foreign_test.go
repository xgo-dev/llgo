package reflectdata_test

import (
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
