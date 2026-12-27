package types

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestNoInterfaceMetadataAndExportRoundTrip(t *testing.T) {
	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}

	// Nil receiver safety.
	var nilObj *Object
	if nilObj.IsNoInterface() {
		t.Fatal("nil *Object IsNoInterface() must return false")
	}

	depSrc := `package dep

type Base struct{}
type AliasBase = Base

//go:nointerface
func (Base) ValBad() int { return 1 }

func (Base) ValGood() int { return 2 }

//go:nointerface
func (*AliasBase) PtrBad() int { return 3 }

type Gen[T any] struct{}

//go:nointerface
func (Gen[T]) GenBad() int { return 4 }

func (Gen[T]) GenGood() int { return 5 }

type hiddenBase struct{}

//go:nointerface
func (*hiddenBase) HiddenBad() int { return 6 }

type WrapHidden struct {
	hiddenBase
}

//go:nointerface
func TopLevelFunc() {}
`
	fset := token.NewFileSet()
	depFile, err := parser.ParseFile(fset, "dep.go", depSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse dep: %v", err)
	}
	depFD := directive.ParseFile(fset, depFile, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	depPkg, err := (&Config{Target: spec, Scope: directive.ScopeUser}).Check(
		fset, "example.com/dep", []*ast.File{depFile}, []*directive.FileDirectives{depFD}, nil,
	)
	if err != nil {
		t.Fatalf("check dep: %v", err)
	}

	// Top-level non-method function must NOT be marked noInterface.
	if depPkg.Lookup("TopLevelFunc").IsNoInterface() {
		t.Fatal("top-level function should not have IsNoInterface() == true")
	}

	lookupMethod := func(pkg *Package, rawPkg *gotypes.Package, typeName, methodName string) *Object {
		t.Helper()
		tn, ok := rawPkg.Scope().Lookup(typeName).(*gotypes.TypeName)
		if !ok {
			t.Fatalf("type %s not found in %s", typeName, rawPkg.Path())
		}
		named, ok := tn.Type().(*gotypes.Named)
		if !ok {
			t.Fatalf("type %s is not named", typeName)
		}
		for i := range named.NumMethods() {
			if m := named.Method(i); m.Name() == methodName {
				return pkg.Object(m)
			}
		}
		t.Fatalf("method %s.%s not found", typeName, methodName)
		return nil
	}

	if !lookupMethod(depPkg, depPkg.GoPackage(), "Base", "ValBad").IsNoInterface() {
		t.Fatal("dep Base.ValBad expected IsNoInterface() == true")
	}
	if lookupMethod(depPkg, depPkg.GoPackage(), "Base", "ValGood").IsNoInterface() {
		t.Fatal("dep Base.ValGood expected IsNoInterface() == false")
	}
	if !lookupMethod(depPkg, depPkg.GoPackage(), "Base", "PtrBad").IsNoInterface() {
		t.Fatal("dep (*AliasBase).PtrBad expected IsNoInterface() == true")
	}
	if !lookupMethod(depPkg, depPkg.GoPackage(), "Gen", "GenBad").IsNoInterface() {
		t.Fatal("dep Gen.GenBad expected IsNoInterface() == true")
	}
	if lookupMethod(depPkg, depPkg.GoPackage(), "Gen", "GenGood").IsNoInterface() {
		t.Fatal("dep Gen.GenGood expected IsNoInterface() == false")
	}

	// Verify L1 ExportSummary decodes NoInterface flags accurately.
	expSum, err := DecodeExportData(depPkg.ExportData())
	if err != nil {
		t.Fatalf("DecodeExportData: %v", err)
	}
	baseExp, ok := expSum.LookupType("Base")
	if !ok {
		t.Fatal("Base missing from ExportSummary")
	}
	foundValBad := false
	for _, m := range baseExp.Methods {
		if m.Name == "ValBad" {
			foundValBad = true
			if !m.NoInterface {
				t.Fatal("ExportSummary Base.ValBad lost NoInterface")
			}
		}
		if m.Name == "ValGood" && m.NoInterface {
			t.Fatal("ExportSummary Base.ValGood unexpectedly marked NoInterface")
		}
	}
	if !foundValBad {
		t.Fatal("ValBad missing from Base ExportSummary methods")
	}

	// Verify L1 ExportData import preserves IsNoInterface across packages,
	// including promoted methods from unexported bases and instantiated generics.
	useSrc := `package use

import "example.com/dep"

type Embed struct {
	dep.Base
}

var _ = (dep.Gen[int]{}).GenBad()
var _ = (&dep.WrapHidden{}).HiddenBad()
`
	useFile, err := parser.ParseFile(fset, "use.go", useSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse use: %v", err)
	}
	useFD := directive.ParseFile(fset, useFile, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	imp := ImporterFromExportData(map[string][]byte{
		"example.com/dep": depPkg.ExportData(),
	}, nil)
	useInfo := &gotypes.Info{
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
	}
	usePkg, err := (&Config{Target: spec, Scope: directive.ScopeUser, Importer: imp}).Check(
		fset, "example.com/use", []*ast.File{useFile}, []*directive.FileDirectives{useFD}, useInfo,
	)
	if err != nil {
		t.Fatalf("check use: %v", err)
	}

	// Check promoted method via MethodSet on Embed.
	embedTN := usePkg.GoPackage().Scope().Lookup("Embed").(*gotypes.TypeName)
	mset := gotypes.NewMethodSet(gotypes.NewPointer(embedTN.Type()))
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"ValBad", true},
		{"ValGood", false},
		{"PtrBad", true},
	} {
		sel := mset.Lookup(nil, tc.name)
		if sel == nil {
			t.Fatalf("Embed missing promoted method %s", tc.name)
		}
		if got := usePkg.Object(sel.Obj()).IsNoInterface(); got != tc.want {
			t.Fatalf("imported promoted Embed.%s IsNoInterface() = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Check instantiated generic method and unexported embedded base method from selections.
	checkedGen, checkedHidden := false, false
	for _, sel := range useInfo.Selections {
		fn, ok := sel.Obj().(*gotypes.Func)
		if !ok {
			continue
		}
		switch fn.Name() {
		case "GenBad":
			checkedGen = true
			if !usePkg.Object(fn).IsNoInterface() {
				t.Fatal("imported instantiated Gen[int].GenBad lost IsNoInterface()")
			}
		case "HiddenBad":
			checkedHidden = true
			if !usePkg.Object(fn).IsNoInterface() {
				t.Fatal("imported unexported hiddenBase.HiddenBad lost IsNoInterface()")
			}
		}
	}
	if !checkedGen || !checkedHidden {
		t.Fatalf("expected both GenBad (%v) and HiddenBad (%v) selections", checkedGen, checkedHidden)
	}
}
