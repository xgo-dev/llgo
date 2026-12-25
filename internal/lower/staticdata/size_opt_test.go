package staticdata_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/staticdata"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func TestStaticCompositeInitRelocsFromGoIR(t *testing.T) {
	const src = `package cfg

type Entry struct {
	Name  string
	Items []string
	Count int64
}

var Default = &Entry{
	Name:  "alpha",
	Items: []string{"one", "two"},
	Count: 42,
}
`
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "cfg.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	fd := directive.ParseFile(fset, file, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{
		Target:    spec,
		GoVersion: "go1.24",
		Scope:     directive.ScopeUser,
	}).Check(fset, "example.com/cfg", []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Config.Check: %v", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage: %v", err)
	}

	sum := goPkg.Summary()
	if sum == nil || sum.Reach == nil || !sum.Reach.InitPure {
		t.Fatalf("expected static &Entry composite literal to keep InitPure=true, got %+v", sum)
	}

	var defaultG *goir.Global
	for i := range goPkg.NumGlobals() {
		g := goPkg.Global(i)
		if g.Sym == "example.com/cfg.Default" {
			defaultG = &g
			break
		}
	}
	if defaultG == nil || defaultG.RelocsLen() != 1 {
		t.Fatalf("expected static GlobalReloc on example.com/cfg.Default, got %+v", defaultG)
	}

	cgu := lir.NewCGU("example.com/cfg", 8)
	if err := staticdata.Lower(goPkg, cgu, staticdata.Options{}); err != nil {
		t.Fatalf("staticdata.Lower: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	defLIR := findGlobal(cgu, "example.com/cfg.Default")
	if defLIR == nil || len(defLIR.Relocs) != 1 {
		t.Fatalf("missing static reloc on lowered Default global: %+v", defLIR)
	}
	backing := findGlobal(cgu, defLIR.Relocs[0].Sym)
	if backing == nil || len(backing.Relocs) < 2 {
		t.Fatalf("expected backing Entry global with string & slice relocs, got %+v", backing)
	}
}
