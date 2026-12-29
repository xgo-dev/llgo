package ipa_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestOpenWorldMarksVisibleTypeOwnerPackagesReachable verifies that in
// open-world builds (UsesDynamicIfaceMethod), owning packages of visible
// method-bearing types and their synthesized *T pointer types remain reachable
// even when no direct function call enters that package.
func TestOpenWorldMarksVisibleTypeOwnerPackagesReachable(t *testing.T) {
	hostPkg := &goir.RawSummary{
		PkgPath: "example.com/host",
		Reach:   &goir.ReachSummary{InitPure: true},
		Funcs: []goir.FuncSummary{
			{Sym: "(*example.com/host.T).Value", MethodSlotKey: "Value()(int)"},
			{Sym: "(*example.com/host.T).Reset", MethodSlotKey: "Reset()()"},
			{Sym: "example.com/host.deadFunc"},
		},
		MethodTypeChildren: []goir.MethodTypeEdge{
			{Receiver: "*N(\"example.com/host.T\")", MethodKey: "Value()(int)", Types: []string{"int"}},
			{Receiver: "*N(\"example.com/host.T\")", MethodKey: "Reset()()"},
		},
	}

	mainPkg := &goir.RawSummary{
		PkgPath: "main",
		Reach:   &goir.ReachSummary{InitPure: true, Imports: []string{"example.com/host"}},
		Funcs: []goir.FuncSummary{
			{
				Sym:                    "main.main",
				IsRoot:                 true,
				UsesDynamicIfaceMethod: true,
				BoxedTypes:             []string{"N(\"example.com/host.T\")"},
			},
		},
	}

	pf := ipa.Analyze([]*goir.RawSummary{hostPkg, mainPkg}, ipa.PlanOptions{EntryID: "main"})
	if df, ok := pf.PkgFacts("example.com/host"); !ok || !df.Reachable {
		t.Fatalf("example.com/host expected reachable in open-world build, got ok=%v reachable=%v", ok, df.Reachable)
	}
	if !pf.Func("(*example.com/host.T).Value").Reachable() {
		t.Fatal("(*example.com/host.T).Value must be reachable when example.com/host.T is boxed in open-world build")
	}
	if !pf.Func("(*example.com/host.T).Reset").Reachable() {
		t.Fatal("(*example.com/host.T).Reset must be reachable when example.com/host.T is boxed in open-world build")
	}
	if pf.Func("example.com/host.deadFunc").Reachable() {
		t.Fatal("example.com/host.deadFunc must remain unreachable")
	}
}

// TestSummaryEmitsZeroArgMethodTypeEdgeAndBoxedPtrElemPromotedMethods checks
// both goir.BuildPackage promoted-method synthesis for the element type of a
// boxed *Outer and Package.Summary emitting MethodTypeEdge for zero-arg methods.
func TestSummaryEmitsZeroArgMethodTypeEdgeAndBoxedPtrElemPromotedMethods(t *testing.T) {
	src := `package p

type Inner struct{ N int }
func (i Inner) Get() int { return i.N }

type Outer struct {
	Inner
}

type Resetter struct{ X int }
func (r *Resetter) Reset() { r.X = 0 }

var sink any

func Entry() {
	sink = (*Outer)(nil)
	var r Resetter
	r.Reset()
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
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
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/p", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check: %v", err)
	}
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("BuildPackage: %v", err)
	}

	sum := pkg.Summary()
	sawValPromoted := false
	for _, fn := range sum.Funcs {
		if fn.Sym == "(example.com/p.Outer).Get" {
			sawValPromoted = true
			break
		}
	}
	if !sawValPromoted {
		t.Fatal("expected BuildPackage to synthesize promoted value method (example.com/p.Outer).Get for element of boxed *Outer")
	}

	sawResetEdge := false
	for _, edge := range sum.MethodTypeChildren {
		if strings.Contains(edge.Receiver, "Resetter") && strings.HasPrefix(edge.MethodKey, "Reset(") {
			sawResetEdge = true
			break
		}
	}
	if !sawResetEdge {
		t.Fatalf("expected MethodTypeEdge for zero-arg method (*example.com/p.Resetter).Reset, got %+v", sum.MethodTypeChildren)
	}
}
