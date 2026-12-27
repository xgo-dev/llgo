package irgate_test

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt/prove"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// TestCrossPkgWeakNilCheckPreserved verifies that //llgointernal:weak symbols
// exported from a ScopeStdPatch package preserve their nil check and indirect
// call non-nil guard through prove, lower, and LLVM IR emission in a user
// consumer package.
func TestCrossPkgWeakNilCheckPreserved(t *testing.T) {
	t.Parallel()
	lin64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	buildPkg := func(pkgPath string, scope directive.PackageScope, src string, exports map[string][]byte) (*goir.Package, []byte) {
		t.Helper()
		fset := token.NewFileSet()
		f, err := goparser.ParseFile(fset, pkgPath+".go", src, goparser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", pkgPath, err)
		}
		fd := directive.ParseFile(fset, f, lin64.GOOS, lin64.GOARCH, scope)
		if ds := fd.Diagnostics(); len(ds) > 0 {
			t.Fatalf("directive %s: %v", pkgPath, ds)
		}
		info := &gotypes.Info{
			Types:      make(map[ast.Expr]gotypes.TypeAndValue),
			Defs:       make(map[*ast.Ident]gotypes.Object),
			Uses:       make(map[*ast.Ident]gotypes.Object),
			Implicits:  make(map[ast.Node]gotypes.Object),
			Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
			Scopes:     make(map[ast.Node]*gotypes.Scope),
			Instances:  make(map[*ast.Ident]gotypes.Instance),
		}
		tcfg := &types.Config{Target: lin64, Scope: scope}
		if len(exports) > 0 {
			tcfg.Importer = types.ImporterFromExportData(exports, nil)
		}
		tpkg, err := tcfg.Check(fset, pkgPath, []*ast.File{f}, []*directive.FileDirectives{fd}, info)
		if err != nil {
			t.Fatalf("check %s: %v", pkgPath, err)
		}
		gpkg, err := goir.BuildPackage(goir.BuildConfig{
			Dirs:         []*directive.FileDirectives{fd},
			GOOS:         lin64.GOOS,
			GOARCH:       lin64.GOARCH,
			Scope:        scope,
			GoWordSize:   lin64.WordSize(),
			PhysAddrSize: lin64.PtrSize(),
		}, tpkg, fset, []*ast.File{f}, info)
		if err != nil {
			t.Fatalf("goir %s: %v", pkgPath, err)
		}
		return gpkg, tpkg.ExportData()
	}

	_, depExp := buildPkg("example.com/weakdep", directive.ScopeStdPatch, `package weakdep
//llgointernal:weak
//llgo:link OptVar C.cross_opt_var
var OptVar int32
//llgointernal:weak
//llgo:link OptFn C.cross_opt_fn
func OptFn() int32 { return 0 }
var StrongVar int32
`, nil)

	consumerPkg, _ := buildPkg("example.com/weakuse", directive.ScopeUser, `package weakuse
import "example.com/weakdep"
func DerefWeakAndStrong() int32 {
	wp := &weakdep.OptVar
	sp := &weakdep.StrongVar
	wf := weakdep.OptFn
	return *wp + *sp + wf()
}
`, map[string][]byte{"example.com/weakdep": depExp})

	work := consumerPkg.Derive()
	if err := prove.Run(work, prove.Options{Cache: &ssa.Cache{}}); err != nil {
		t.Fatalf("prove.Run: %v", err)
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze: %v", err)
	}
	fn := work.Func("example.com/weakuse.DerefWeakAndStrong")
	var nilChecks, uncheckedIndirect int
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op() == goir.OpNilCheck {
				nilChecks++
			}
			if v.Op() == goir.OpCallIndirect && !v.HasFlag(goir.FlagNonNil) {
				uncheckedIndirect++
			}
		}
	}
	if nilChecks != 1 || uncheckedIndirect != 1 {
		t.Fatalf("cross-pkg weak prove expected 1 kept NilCheck (OptVar) and 1 unchecked CallIndirect (OptFn), got %d/%d:\n%s",
			nilChecks, uncheckedIndirect, fn.String())
	}

	cgu, err := lower.Run(work, nil, lower.Options{Target: lin64})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: lin64, EmitIR: true})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		`@cross_opt_var = extern_weak global i32`,
		`declare extern_weak i32 @cross_opt_fn()`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("cross-pkg weak LLVM IR missing %q:\n%s", want, ir)
		}
	}
}
