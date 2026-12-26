package types

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func checkInternalWeakSource(t *testing.T, pkgPath, src string, spec *target.Spec, scope directive.PackageScope) (*Package, *gotypes.Info, error) {
	t.Helper()
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "emb.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, scope)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	tpkg, err := (&Config{
		Target:    spec,
		Scope:     scope,
		GoVersion: "go1.24",
	}).Check(fset, pkgPath, []*ast.File{af}, []*directive.FileDirectives{fd}, info)
	return tpkg, info, err
}

func TestInternalWeakMetadataAndExportRoundTrip(t *testing.T) {
	// Verify nil-receiver safety on IsWeak getter.
	var nilObj *Object
	if nilObj.IsWeak() {
		t.Fatal("nil *Object IsWeak() must return false")
	}

	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatal(err)
	}
	src := `package rt

//llgointernal:weak
var HeapStart byte

//llgointernal:weak
func DefaultHook() {}
`
	tpkg, _, err := checkInternalWeakSource(t, "runtime", src, spec, directive.ScopeRuntime)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}

	scope := tpkg.GoPackage().Scope()
	if !tpkg.Object(scope.Lookup("HeapStart")).IsWeak() {
		t.Fatal("HeapStart expected IsWeak() == true")
	}
	if !tpkg.Object(scope.Lookup("DefaultHook")).IsWeak() {
		t.Fatal("DefaultHook expected IsWeak() == true")
	}

	// Verify L1 ExportData round-trip preserves Weak on vars and funcs.
	sum, err := DecodeExportData(tpkg.ExportData())
	if err != nil {
		t.Fatalf("DecodeExportData: %v", err)
	}
	ev, ok := sum.LookupVar("HeapStart")
	if !ok || !ev.Weak {
		t.Fatalf("decoded ExportVar HeapStart = %+v ok=%v", ev, ok)
	}
	ef, ok := sum.LookupFunc("DefaultHook")
	if !ok || !ef.Weak {
		t.Fatalf("decoded ExportFunc DefaultHook = %+v ok=%v", ef, ok)
	}

	// ScopeUser must reject //llgointernal:weak with LLGO0103.
	if _, _, err := checkInternalWeakSource(t, "example.com/user", src, spec, directive.ScopeUser); err == nil || !strings.Contains(err.Error(), "LLGO0103") {
		t.Fatalf("expected LLGO0103 in ScopeUser, got: %v", err)
	}
}
