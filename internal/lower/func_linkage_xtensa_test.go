package lower_test

import (
	"go/ast"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func lowerLinkageForTarget(t *testing.T, spec *target.Spec, src string, optSize bool) *lir.CGU {
	t.Helper()
	fset := token.NewFileSet()
	pf, err := parser.ParseFile(fset, "p.go", []byte(src), spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if err != nil {
		t.Fatalf("parse: %v", err)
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
		Target:    spec,
		GoVersion: "go1.25",
		Scope:     directive.ScopeUser,
	}).Check(fset, "main", []*ast.File{pf.AST}, []*directive.FileDirectives{pf.Directives}, info)
	if err != nil {
		t.Fatalf("typecheck: %v", err)
	}
	gpkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{pf.Directives},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{pf.AST}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{gpkg.Summary()}, ipa.PlanOptions{EntryID: "main"})
	cgu, err := lower.Run(gpkg, facts, lower.Options{
		Target:              spec,
		GCCaps:              gc.ProfilePrecise.Caps(),
		HideInternalSymbols: true,
		OptimizeSize:        optSize,
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}
	return cgu
}

func TestPkgInternalLinkageKeepsXtensaSizeBuildsExternal(t *testing.T) {
	const src = `package main

func helper(x int) int {
	return x*3 + 1
}

func main() {
	println(helper(7))
}
`
	spec, err := target.Resolve("", "", "esp32s3")
	if err != nil {
		t.Fatal(err)
	}
	sz := lowerLinkageForTarget(t, spec, src, true).Func("main.helper")
	if sz == nil {
		t.Fatal("missing main.helper")
	}
	if sz.Spec.Linkage != lir.LinkExternal {
		t.Fatalf("xtensa -Oz helper linkage = %v, want LinkExternal", sz.Spec.Linkage)
	}
	speed := lowerLinkageForTarget(t, spec, src, false).Func("main.helper")
	if speed == nil {
		t.Fatal("missing main.helper (speed)")
	}
	if speed.Spec.Linkage != lir.LinkInternal {
		t.Fatalf("xtensa speed helper linkage = %v, want LinkInternal", speed.Spec.Linkage)
	}
}
