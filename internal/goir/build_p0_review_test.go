package goir_test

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
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

func buildWithGoVersion(t *testing.T, pkgPath, goVer, src string) (*goir.Package, error) {
	t.Helper()
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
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
		GoVersion: goVer,
		Scope:     directive.ScopeUser,
	}).Check(fset, pkgPath, []*ast.File{file}, []*directive.FileDirectives{fd}, info)
	if err != nil {
		t.Fatalf("types.Check(%s) failed: %v", goVer, err)
	}
	return goir.BuildPackage(goir.BuildConfig{
		Dirs:         []*directive.FileDirectives{fd},
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeUser,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, []*ast.File{file}, info)
}

func TestP0RangeOverFuncDeferRejectedAndNestedFuncLitAllowed(t *testing.T) {
	badSrc := `package rdefer

func cleanup(x int) {}

func Bad(seq func(func(int) bool)) {
	for v := range seq {
		defer cleanup(v)
	}
}
`
	if _, err := buildWithGoVersion(t, "example.com/rdefer", "go1.24", badSrc); err == nil || !strings.Contains(err.Error(), "defer inside range-over-func") {
		t.Fatalf("expected error for defer inside range-over-func body, got: %v", err)
	}

	okSrc := `package rdeferok

func cleanup(x int) {}

func Ok(seq func(func(int) bool)) {
	for v := range seq {
		func() {
			defer cleanup(v)
		}()
	}
}
`
	pkg, err := buildWithGoVersion(t, "example.com/rdeferok", "go1.24", okSrc)
	if err != nil {
		t.Fatalf("defer inside nested FuncLit in range-over-func should succeed, got: %v", err)
	}
	verifyLowerClean(t, pkg, nil)
}

func TestP0LoopVarGoVersionGating(t *testing.T) {
	src := `package loopver

func ForClosure(n int) []func() int {
	var fns []func() int
	for i := 0; i < n; i++ {
		fns = append(fns, func() int { return i })
	}
	return fns
}

func ForAddr(n int) []*int {
	var ptrs []*int
	for i := 0; i < n; i++ {
		ptrs = append(ptrs, &i)
	}
	return ptrs
}

func RangeClosure(xs []int) []func() int {
	var fns []func() int
	for k, v := range xs {
		fns = append(fns, func() int { return k + v })
	}
	return fns
}
`
	// Go 1.21: loop variables MUST share one storage cell allocated outside the loop.
	pkg21, err := buildWithGoVersion(t, "example.com/loopver21", "go1.21", src)
	if err != nil {
		t.Fatalf("BuildPackage(go1.21) failed: %v", err)
	}
	for _, name := range []string{"ForClosure", "ForAddr", "RangeClosure"} {
		fn := pkg21.Func("example.com/loopver21." + name)
		if hasOpInLoop(fn, goir.OpAlloc) || hasOpInLoop(fn, goir.OpHeapAlloc) {
			t.Fatalf("go1.21 %s must NOT allocate loop variable per iteration inside loop:\n%s", name, fn.String())
		}
	}
	verifyLowerClean(t, pkg21, nil)

	// Per-file //go:build go1.21 override inside a go1.24 package must also preserve shared semantics.
	overrideSrc := "//go:build go1.21\n\n" + src
	pkgOverride, err := buildWithGoVersion(t, "example.com/loopverov", "go1.24", overrideSrc)
	if err != nil {
		t.Fatalf("BuildPackage(go1.24 + //go:build go1.21) failed: %v", err)
	}
	for _, name := range []string{"ForClosure", "ForAddr", "RangeClosure"} {
		fn := pkgOverride.Func("example.com/loopverov." + name)
		if hasOpInLoop(fn, goir.OpAlloc) || hasOpInLoop(fn, goir.OpHeapAlloc) {
			t.Fatalf("file-level go1.21 override %s must NOT allocate loop variable per iteration:\n%s", name, fn.String())
		}
	}

	// Go 1.24: loop variables MUST allocate per iteration inside the loop.
	pkg24, err := buildWithGoVersion(t, "example.com/loopver24", "go1.24", src)
	if err != nil {
		t.Fatalf("BuildPackage(go1.24) failed: %v", err)
	}
	if !hasOpInLoop(pkg24.Func("example.com/loopver24.ForClosure"), goir.OpHeapAlloc) {
		t.Fatal("go1.24 ForClosure must allocate per-iteration OpHeapAlloc inside loop")
	}
	if !hasOpInLoop(pkg24.Func("example.com/loopver24.ForAddr"), goir.OpAlloc) {
		t.Fatal("go1.24 ForAddr must allocate per-iteration OpAlloc inside loop")
	}
	if !hasOpInLoop(pkg24.Func("example.com/loopver24.RangeClosure"), goir.OpHeapAlloc) {
		t.Fatal("go1.24 RangeClosure must allocate per-iteration OpHeapAlloc inside loop")
	}
}

func TestP0SelectSinglePackedAllocationInLoop(t *testing.T) {
	src := `package selperf

func SelectLoop(n int, a, b <-chan int, c chan<- int) int {
	sum := 0
	for i := 0; i < n; i++ {
		select {
		case v := <-a:
			sum += v
		case v, ok := <-b:
			if ok {
				sum += v
			}
		case c <- i:
			sum++
		}
	}
	return sum
}
`
	pkg := buildFromSource(t, "example.com/selperf", src, nil, directive.ScopeUser, nil, nil)
	facts := ipa.NewFactsFromSummaries([]*goir.RawSummary{pkg.Summary()}, [32]byte{9})
	optPkg, err := opt.Run(pkg, facts, opt.Options{})
	if err != nil {
		t.Fatalf("opt.Run failed: %v", err)
	}
	fn := optPkg.Func("example.com/selperf.SelectLoop")
	if got := countOp(fn, goir.OpHeapAlloc); got != 1 {
		t.Fatalf("3-case select in loop must pack cases and send/recv slots into 1 OpHeapAlloc, got %d:\n%s", got, fn.String())
	}
	verifyLowerClean(t, optPkg, nil)
}

func TestExplicitFloatConvertPreservesOpConvert(t *testing.T) {
	src := `package fpconv

func Explicit64(a, b, c float64) float64 {
	return float64(a*b) + c
}

func Explicit32(a, b, c float32) float32 {
	return float32(a*b) + c
}

func Implicit64(a, b, c float64) float64 {
	return a*b + c
}
`
	pkg := buildFromSource(t, "example.com/fpconv", src, nil, directive.ScopeUser, nil, nil)
	if got := countOp(pkg.Func("example.com/fpconv.Explicit64"), goir.OpConvert); got != 1 {
		t.Fatalf("expected 1 OpConvert for explicit float64(a*b), got %d", got)
	}
	if got := countOp(pkg.Func("example.com/fpconv.Explicit32"), goir.OpConvert); got != 1 {
		t.Fatalf("expected 1 OpConvert for explicit float32(a*b), got %d", got)
	}
	if got := countOp(pkg.Func("example.com/fpconv.Implicit64"), goir.OpConvert); got != 0 {
		t.Fatalf("expected 0 OpConvert for implicit a*b+c, got %d", got)
	}
}
