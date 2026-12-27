package goir_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildNoInterfaceTestPkg(
	t *testing.T,
	pkgPath, src string,
	imp gotypes.Importer,
) (*types.Package, *goir.Package) {
	t.Helper()
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", pkgPath, err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("directive diagnostics(%s): %v", pkgPath, ds)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&types.Config{
		Target:   spec,
		Scope:    directive.ScopeUser,
		Importer: imp,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v", pkgPath, err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:   []*directive.FileDirectives{fd},
		GOOS:   spec.GOOS,
		GOARCH: spec.GOARCH,
		Scope:  directive.ScopeUser,
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage(%s): %v", pkgPath, err)
	}
	return tpkg, pkg
}

func TestGoIRNoInterfaceDirectGenericPromotedAndCrossPkg(t *testing.T) {
	depSrc := `package dep

type Base struct{}

//go:nointerface
func (Base) BaseBad() int { return 1 }

func (Base) BaseGood() int { return 2 }

type PtrBase struct{}

//go:nointerface
func (*PtrBase) PtrBad() int { return 3 }

func (*PtrBase) PtrGood() int { return 4 }

type Gen[T any] struct {
	Base
}

//go:nointerface
func (Gen[T]) GenBad() int { return 5 }

func (Gen[T]) GenGood() int { return 6 }

func UseDep() int {
	a := (Base{}).BaseBad()
	b := (&PtrBase{}).PtrBad()
	c := (Gen[int]{}).GenBad()
	_ = any(new(Base))
	_ = any(new(PtrBase))
	_ = any(new(Gen[int]))
	return a + b + c
}
`
	depTpkg, depPkg := buildNoInterfaceTestPkg(t, "example.com/dep", depSrc, nil)

	// 1. PolicyNoInterface set on direct, pointer, and instantiated generic methods.
	for _, sym := range []string{
		"(example.com/dep.Base).BaseBad",
		"(*example.com/dep.PtrBase).PtrBad",
		"(example.com/dep.Gen[int]).GenBad",
	} {
		fn := depPkg.Func(sym)
		if !fn.Valid() || !fn.IsDefined() || !fn.IsNoInterface() {
			t.Fatalf("%s: valid=%v defined=%v noInterface=%v, want all true", sym, fn.Valid(), fn.IsDefined(), fn.IsNoInterface())
		}
	}
	for _, sym := range []string{
		"(example.com/dep.Base).BaseGood",
		"(*example.com/dep.PtrBase).PtrGood",
		"(example.com/dep.Gen[int]).GenGood",
	} {
		fn := depPkg.Func(sym)
		if !fn.Valid() || !fn.IsDefined() || fn.IsNoInterface() {
			t.Fatalf("%s: valid=%v defined=%v noInterface=%v, want noInterface=false", sym, fn.Valid(), fn.IsDefined(), fn.IsNoInterface())
		}
	}

	// 2. Promoted wrapper synthesized ONLY for BaseGood, NEVER for BaseBad.
	if depPkg.Func("(*example.com/dep.Gen[int]).BaseBad").Valid() {
		t.Fatal("promoted wrapper must not be emitted for //go:nointerface BaseBad")
	}
	if !depPkg.Func("(*example.com/dep.Gen[int]).BaseGood").IsDefined() {
		t.Fatal("promoted wrapper missing for normal method BaseGood")
	}

	// 3. RawSummary omits //go:nointerface methods from BoxedImpls, MethodSlotKey,
	//    and MethodTypeChildren while marking FuncSummary.NoInterface = true.
	depSum := depPkg.Summary()
	for _, bi := range depSum.BoxedImpls {
		switch bi.ConcreteMethod {
		case "(example.com/dep.Base).BaseBad",
			"(*example.com/dep.PtrBase).PtrBad",
			"(example.com/dep.Gen[int]).GenBad",
			"(*example.com/dep.Gen[int]).BaseBad":
			t.Fatalf("RawSummary.BoxedImpls must exclude //go:nointerface method: %+v", bi)
		}
	}
	if fs, ok := depSum.Func("(example.com/dep.Base).BaseBad"); !ok || !fs.NoInterface || fs.MethodSlotKey != "" {
		t.Fatalf("BaseBad FuncSummary = (%+v, %v), want NoInterface=true and empty MethodSlotKey", fs, ok)
	}

	// 4. Cross-package embedding and generic instantiation preserve PolicyNoInterface.
	useSrc := `package use

import "example.com/dep"

type Wrap struct {
	dep.Gen[int]
	dep.PtrBase
}

func UseImported() int {
	var w Wrap
	x := w.BaseBad() + w.PtrBad() + w.GenBad()
	_ = any(&w)
	_ = any(new(dep.Gen[string]))
	return x
}
`
	imp := types.ImporterFromExportData(map[string][]byte{
		"example.com/dep": depTpkg.ExportData(),
	}, nil)
	_, usePkg := buildNoInterfaceTestPkg(t, "example.com/use", useSrc, imp)

	if fn := usePkg.Func("(example.com/dep.Gen[int]).GenBad"); !fn.Valid() || !fn.IsNoInterface() {
		t.Fatalf("cross-package instantiated Gen[int].GenBad: valid=%v noInterface=%v", fn.Valid(), fn.IsNoInterface())
	}
	if usePkg.Func("(example.com/dep.Gen[string]).GenBad").Valid() {
		t.Fatal("uncalled cross-package generic //go:nointerface method should not be instantiated for boxing")
	}
	for _, badWrap := range []string{
		"(*example.com/use.Wrap).BaseBad",
		"(*example.com/use.Wrap).PtrBad",
		"(*example.com/use.Wrap).GenBad",
	} {
		if usePkg.Func(badWrap).Valid() {
			t.Fatalf("cross-package promoted wrapper must not be emitted for //go:nointerface %s", badWrap)
		}
	}
	for _, goodWrap := range []string{
		"(*example.com/use.Wrap).BaseGood",
		"(*example.com/use.Wrap).PtrGood",
		"(*example.com/use.Wrap).GenGood",
	} {
		if !usePkg.Func(goodWrap).IsDefined() {
			t.Fatalf("cross-package promoted wrapper missing for normal method %s", goodWrap)
		}
	}
	for _, bi := range usePkg.Summary().BoxedImpls {
		for _, bad := range []string{"BaseBad", "PtrBad", "GenBad"} {
			if bi.SlotKey == bad+"()(int)" {
				t.Fatalf("cross-package BoxedImpls leaked //go:nointerface method: %+v", bi)
			}
		}
	}
}
