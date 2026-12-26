package goir_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

func checkPkgForGenericsTest(
	t *testing.T,
	spec *target.Spec,
	pkgPath string,
	src string,
	imp gotypes.Importer,
) (*types.Package, *token.FileSet, []*ast.File, []*directive.FileDirectives, *gotypes.Info) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "pkg.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", pkgPath, err)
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
		Importer:  imp,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(%s): %v (diags: %v)", pkgPath, err, tpkg.Diagnostics())
	}
	return tpkg, fset, []*ast.File{file}, []*directive.FileDirectives{fd}, info
}

func buildPkgForGenericsTest(
	t *testing.T,
	spec *target.Spec,
	tpkg *types.Package,
	fset *token.FileSet,
	files []*ast.File,
	dirs []*directive.FileDirectives,
	info *gotypes.Info,
	provider goir.GenericSourceProvider,
) (*goir.Package, *lir.CGU, string) {
	t.Helper()
	pkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:                  dirs,
		GOOS:                  spec.GOOS,
		GOARCH:                spec.GOARCH,
		Scope:                 directive.ScopeUser,
		GoWordSize:            spec.WordSize(),
		PhysAddrSize:          spec.PtrSize(),
		GenericSourceProvider: provider,
	}, tpkg, fset, files, info)
	if err != nil {
		t.Fatalf("goir.BuildPackage(%s): %v", tpkg.Path(), err)
	}
	if err := pkg.Verify(); err != nil {
		t.Fatalf("goir.Verify(%s): %v", tpkg.Path(), err)
	}
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec})
	if err != nil {
		t.Fatalf("lower.Run(%s): %v", tpkg.Path(), err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify(%s): %v", tpkg.Path(), err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
	if err != nil {
		t.Fatalf("llvm.EmitIR(%s): %v", tpkg.Path(), err)
	}
	return pkg, cgu, ir
}

func assertLinkOnceDefined(t *testing.T, pkg *goir.Package, cgu *lir.CGU, ir string, sym string) {
	t.Helper()
	gf := pkg.Func(sym)
	if !gf.Valid() || !gf.IsDefined() {
		t.Fatalf("missing defined GoIR func %q in %s", sym, pkg.PkgPath())
	}
	if !gf.IsLinkOnce() {
		t.Fatalf("GoIR func %q missing PolicyLinkOnce", sym)
	}
	lf := cgu.Func(sym)
	if lf == nil || lf.NumBlocks() == 0 {
		t.Fatalf("missing defined LIR func %q in %s", sym, pkg.PkgPath())
	}
	if lf.Spec.Linkage != lir.LinkWeakODR {
		t.Fatalf("LIR func %q linkage = %v, want LinkWeakODR", sym, lf.Spec.Linkage)
	}
	wantHeader := `define weak_odr `
	if !strings.Contains(ir, `"`+sym+`"`) || !strings.Contains(ir, wantHeader) {
		t.Fatalf("LLVM IR missing weak_odr definition for %q", sym)
	}
}

// TestCrossPackageGenericFuncMethodAndHelper verifies Regression Test 1:
// lib defines Map[T, U], helper[T], and (*Box[T]).Get() -> L1 ExportData ->
// app imports lib strictly via L1 ExportData -> full defined GoIR/LIR bodies
// with LinkOnceODR, passing Verify() and emitting valid LLVM IR.
func TestCrossPackageGenericFuncMethodAndHelper(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	libSrc := `package lib

type Box[T any] struct {
	V T
}

func (b *Box[T]) Get() T {
	return helper(b.V)
}

func helper[T any](x T) T {
	return x
}

func Map[T, U any](xs []T, f func(T) U) []U {
	out := make([]U, len(xs))
	for i, x := range xs {
		out[i] = f(helper(x))
	}
	return out
}

func MakeAdder[T ~int](delta T) func(T) T {
	return func(x T) T { return x + delta }
}
`
	libPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/lib", libSrc, nil)

	appImp := types.ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
	}, nil)
	appSrc := `package app

import "example.com/lib"

type StringGetter interface {
	Get() string
}

func Run(xs []int, b *lib.Box[string]) ([]int, string, int) {
	add3 := lib.MakeAdder[int](3)
	mapped := lib.Map[int, int](xs, add3)
	var g StringGetter = b
	_ = g
	return mapped, b.Get(), add3(10)
}
`
	tpkg, fset, files, dirs, info := checkPkgForGenericsTest(t, spec, "example.com/app", appSrc, appImp)
	pkg, cgu, ir := buildPkgForGenericsTest(t, spec, tpkg, fset, files, dirs, info, nil)

	for _, sym := range []string{
		"example.com/lib.Map[int,int]",
		"example.com/lib.helper[int]",
		"(*example.com/lib.Box[string]).Get",
		"example.com/lib.helper[string]",
		"example.com/lib.MakeAdder[int]",
		"example.com/lib.MakeAdder[int]$func1",
	} {
		assertLinkOnceDefined(t, pkg, cgu, ir, sym)
	}
}

// TestCrossPackageTransitiveAndMultiHopGenerics verifies Regression Test 2:
// lib.Public[T] calls unexported generic lib.privateHelper[T], AND mid.Wrap[T]
// calls lib.Public[T] without referencing any lib type in mid's exported sig.
func TestCrossPackageTransitiveAndMultiHopGenerics(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	libSrc := `package lib

const offset = 5

func Public[T ~int | ~int64](x T) T {
	return privateHelper(x)
}

func privateHelper[T ~int | ~int64](x T) T {
	return privateLeaf(x) + T(offset)
}

func privateLeaf[T ~int | ~int64](x T) T {
	return x * 2
}
`
	libPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/lib", libSrc, nil)

	midImp := types.ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
	}, nil)
	midSrc := `package mid

import "example.com/lib"

func Wrap[T ~int | ~int64](x T) T {
	return lib.Public(x) + 1
}
`
	midPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/mid", midSrc, midImp)

	// app imports ONLY mid (not lib directly!), strictly via L1 ExportData.
	appImp := types.ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
		"example.com/mid": midPkg.ExportData(),
	}, nil)
	appSrc := `package app

import "example.com/mid"

func Compute(x int64) int64 {
	return mid.Wrap(x)
}
`
	tpkg, fset, files, dirs, info := checkPkgForGenericsTest(t, spec, "example.com/app", appSrc, appImp)
	pkg, cgu, ir := buildPkgForGenericsTest(t, spec, tpkg, fset, files, dirs, info, nil)

	for _, sym := range []string{
		"example.com/mid.Wrap[int64]",
		"example.com/lib.Public[int64]",
		"example.com/lib.privateHelper[int64]",
		"example.com/lib.privateLeaf[int64]",
	} {
		assertLinkOnceDefined(t, pkg, cgu, ir, sym)
	}
}

// TestCrossPackageGenericSourceProviderOverride verifies BuildConfig.GenericSourceProvider
// supplies generic bodies even when the imported *gotypes.Package did not come from L1 ExportData.
func TestCrossPackageGenericSourceProviderOverride(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	libSrc := `package lib
func Double[T ~int](x T) T { return x + x }
`
	libPkg, _, _, _, _ := checkPkgForGenericsTest(t, spec, "example.com/lib", libSrc, nil)
	// Import raw *gotypes.Package via plain fakeImporter (NO L1 ExportData metadata!).
	imp := fakeImporter{pkgs: map[string]*gotypes.Package{"example.com/lib": libPkg.GoPackage()}}

	appSrc := `package app
import "example.com/lib"
func Run(n int) int { return lib.Double(n) }
`
	tpkg, fset, files, dirs, info := checkPkgForGenericsTest(t, spec, "example.com/app", appSrc, imp)
	provider := func(pkgPath string) (*types.GenericPackage, bool) {
		if pkgPath == "example.com/lib" {
			return &types.GenericPackage{
				PkgPath: "example.com/lib",
				PkgName: "lib",
				Files:   []types.GenericFile{{Name: "lib.go", Source: libSrc}},
			}, true
		}
		return nil, false
	}
	pkg, cgu, ir := buildPkgForGenericsTest(t, spec, tpkg, fset, files, dirs, info, provider)
	assertLinkOnceDefined(t, pkg, cgu, ir, "example.com/lib.Double[int]")
}

// TestDualPackageLinkOnceODRDeduplication verifies Regression Test 3:
// Two distinct packages app1 and app2 both instantiate lib.Id[int]; both emit
// LinkOnceODR, and when host clang is available, compiling app1.o + app2.o and
// linking them together succeeds with zero duplicate-symbol errors and executes
// with exact results.
func TestDualPackageLinkOnceODRDeduplication(t *testing.T) {
	hostSpec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		hostSpec, err = target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatal(err)
		}
	}

	libSrc := `package lib

func Id[T any](x T) T {
	return x
}
`
	libPkg, _, _, _, _ := checkPkgForGenericsTest(t, hostSpec, "example.com/lib", libSrc, nil)
	blobs := map[string][]byte{"example.com/lib": libPkg.ExportData()}

	app1Src := `package app1

import "example.com/lib"

//export app1_call
func App1Call(x int32) int32 {
	return int32(lib.Id[int](int(x)) + 10)
}
`
	app2Src := `package app2

import "example.com/lib"

//export app2_call
func App2Call(x int32) int32 {
	return int32(lib.Id[int](int(x)) + 20)
}
`
	tpkg1, fset1, files1, dirs1, info1 := checkPkgForGenericsTest(t, hostSpec, "example.com/app1", app1Src, types.ImporterFromExportData(blobs, nil))
	pkg1, cgu1, ir1 := buildPkgForGenericsTest(t, hostSpec, tpkg1, fset1, files1, dirs1, info1, nil)

	tpkg2, fset2, files2, dirs2, info2 := checkPkgForGenericsTest(t, hostSpec, "example.com/app2", app2Src, types.ImporterFromExportData(blobs, nil))
	pkg2, cgu2, ir2 := buildPkgForGenericsTest(t, hostSpec, tpkg2, fset2, files2, dirs2, info2, nil)

	assertLinkOnceDefined(t, pkg1, cgu1, ir1, "example.com/lib.Id[int]")
	assertLinkOnceDefined(t, pkg2, cgu2, ir2, "example.com/lib.Id[int]")

	// End-to-end native object compilation + link deduplication check when host clang is available.
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" || runtime.GOOS == "windows" {
		return
	}
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		return
	}

	dir := t.TempDir()
	compileIR := func(name, ir string) string {
		llPath := filepath.Join(dir, name+".ll")
		objPath := filepath.Join(dir, name+".o")
		if err := os.WriteFile(llPath, []byte(ir), 0o644); err != nil {
			t.Fatal(err)
		}
		clangArgs := []string{"-c", "-x", "ir", llPath, "-o", objPath}
		if runtime.GOOS == "linux" {
			clangArgs = append([]string{"-ffunction-sections", "-fdata-sections"}, clangArgs...)
		}
		if out, err := exec.Command(clangPath, clangArgs...).CombinedOutput(); err != nil {
			t.Fatalf("clang -c %s: %v\n%s", llPath, err, out)
		}
		return objPath
	}
	obj1 := compileIR("app1", ir1)
	obj2 := compileIR("app2", ir2)

	mainC := filepath.Join(dir, "main.c")
	mainO := filepath.Join(dir, "main.o")
	driver := `extern int app1_call(int x);
extern int app2_call(int x);
int main(void) { return app1_call(5) + app2_call(7); }
`
	if err := os.WriteFile(mainC, []byte(driver), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(clangPath, "-c", mainC, "-o", mainO).CombinedOutput(); err != nil {
		t.Fatalf("clang -c main.c: %v\n%s", err, out)
	}

	outBin := filepath.Join(dir, "dedup_test")
	if _, err := linker.Link(context.Background(), linker.Config{
		Target: hostSpec,
		Tools:  &toolchain.NativeToolchain{Clang: clangPath},
		Output: outBin,
		Inputs: []linker.Input{
			{Path: mainO, Kind: linker.InputObject},
			{Path: obj1, Kind: linker.InputObject},
			{Path: obj2, Kind: linker.InputObject},
		},
	}); err != nil {
		t.Fatalf("linking app1.o + app2.o with shared LinkOnceODR lib.Id[int] failed: %v", err)
	}

	// app1_call(5) = 15, app2_call(7) = 27 -> total exit code = 42.
	runErr := exec.Command(outBin).Run()
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("linked binary exit = %v, want exit code 42", runErr)
	}
}
