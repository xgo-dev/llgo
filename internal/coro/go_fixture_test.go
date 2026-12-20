package coro

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"testing"

	"github.com/goplus/gogen/packages"
	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/littest"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// Compile the source before running the pass under test. For example,
// returns/in.go must reach rewriteHalfColoredBody with zero coro.begin calls.
func compileGoFixture(t *testing.T, name string) (llvm.Module, littest.Spec) {
	t.Helper()
	spec, err := littest.LoadSpec(filepath.Join("testdata", "littest", "go", name))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, spec.Path, nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	files := []*ast.File{f}
	imp := packages.NewImporter(fset)
	target := spec.Targets[0]
	sizes := types.SizesFor("gc", target.GOARCH)
	cfg := types.Config{Importer: imp, Sizes: sizes}
	pkg, _, err := ssautil.BuildPackage(&cfg, fset, types.NewPackage(f.Name.Name, f.Name.Name), files, ssa.SanityCheckFunctions|ssa.InstantiateGenerics)
	if err != nil {
		t.Fatal(err)
	}
	llssa.Initialize(llssa.InitAll)
	prog := llssa.NewProgram(&llssa.Target{GOOS: target.GOOS, GOARCH: target.GOARCH, CoroDeferBlocks: true})
	prog.SetRuntime(func() *types.Package {
		rt, err := importer.For("source", nil).Import(llssa.PkgRuntime)
		if err != nil {
			t.Fatal(err)
		}
		return rt
	})
	t.Cleanup(prog.Dispose)
	prog.TypeSizes(sizes)
	compiled, err := cl.NewPackage(prog, pkg, files)
	if err != nil {
		t.Fatal(err)
	}
	return compiled.Module(), spec
}
