package toolcompile

import (
	"context"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolCompileIgnoredNoInterfaceExportAndNestedLimits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	writeFile := func(rel, src string) string {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Misplaced //go:nointerface without fieldtrack must still emit valid L1
	// export data to -o and be importable by downstream consumers via -I.
	depSrc := writeFile("ni_dep/dep.go", "package nidep\n//go:nointerface\nvar X int\nconst V = 42\n")
	depObj := filepath.Join(dir, "nidep.o")
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{depSrc}, PkgPath: "nidep", OutputPath: depObj, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected misplaced //go:nointerface without fieldtrack to succeed, got res=%+v err=%v", res, err)
	}
	if len(res.ExportData) == 0 {
		t.Fatal("expected non-empty ExportData when //go:nointerface is ignored without fieldtrack")
	}
	objInfo, statErr := os.Stat(depObj)
	if statErr != nil || objInfo.Size() == 0 {
		t.Fatalf("expected non-empty -o output file %s, stat=%v err=%v", depObj, objInfo, statErr)
	}
	useSrc := writeFile("use_nidep.go", "package main\nimport \"nidep\"\nvar _ int = nidep.X + nidep.V\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{useSrc}, IncludeDirs: []string{dir}, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected consumer importing nidep.o via -I to succeed, got res=%+v err=%v", res, err)
	}

	// Nested component type limits inside instantiated generic structs and
	// function signatures.
	boxOK := writeFile("box_ok.go", "package p\ntype Box[T any] struct { C chan T }\nvar B Box[byte]\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{boxOK}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected Box[byte] to pass, got res=%+v err=%v", res, err)
	}

	boxBad := writeFile("box_bad.go", "package p\ntype Box[T any] struct { C chan T }\nvar B Box[[65536]byte]\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{boxBad}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "channel element type too large") {
		t.Fatalf("expected Box[[65536]byte] to fail with channel element type too large, got res=%+v err=%v", res, err)
	}

	sigBad := writeFile("sig_bad.go", "package p\nfunc g[T any](chan T) {}\nvar _ = g[[65536]byte]\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{sigBad}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "channel element type too large") {
		t.Fatalf("expected g[[65536]byte] signature to fail with channel element type too large, got res=%+v err=%v", res, err)
	}

	// //go:cgo_ldflag rejects 3 trailing quotes (`"-lm"""`), allowing at most
	// one stray trailing quote (`"-lm""`).
	ldThree := writeFile("ld_three.go", "package rt\n//go:cgo_ldflag \"-lm\"\"\"\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{ldThree}, Std: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), `usage: //go:cgo_ldflag "arg"`) {
		t.Fatalf("expected //go:cgo_ldflag \"-lm\"\"\" to fail with usage error, got res=%+v err=%v", res, err)
	}

	// Non-ASCII Unicode whitespace (NBSP \u00a0) immediately after "//go:" must
	// be treated as a plain comment, not a directive.
	nbspDir := writeFile("nbsp_dir.go", "package p\n//go:\u00a0build bad\n//go:\u00a0noinline\n//go:\u00a0linkname missing target\nvar x int\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{nbspDir}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected '//go:\\u00a0...' comments to be ignored, got res=%+v err=%v", res, err)
	}
}

func TestToolCompileGenericPrintReachabilityAndPromotedMethods(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)

	writeFile := func(name, src string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Promoted method on Outer[struct{}] embedding Base[int] binds Base's
	// declaring receiver type arg (int), not Outer's type arg (struct{}).
	promOK := writeFile("prom_ok.go", `package p
type Base[T any] struct{}
func (Base[T]) P(x T) { println(x) }
type Outer[T any] struct{ Base[int] }
func main() {
	var o Outer[struct{}]
	o.P(1)
}
`)
	res, err := Compile(context.Background(), Options{Dir: dir, Files: []string{promOK}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected Outer[struct{}].P(1) via embedded Base[int] to pass, got res=%+v err=%v", res, err)
	}

	// Non-generic Outer embedding Base[struct{}] must fail when P prints struct{}.
	promBad := writeFile("prom_bad.go", `package p
type Base[T any] struct{}
func (Base[T]) P(x T) { println(x) }
type Outer struct{ Base[struct{}] }
func main() {
	var o Outer
	o.P(struct{}{})
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{promBad}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected Outer embedding Base[struct{}] to fail println check, got res=%+v err=%v", res, err)
	}

	// Transitive generic call chain schedules inner[struct{}].
	transBad := writeFile("trans_bad.go", `package p
func inner[T any](x T) { println(x) }
func outer[T any](x T) { inner(x) }
func use() { outer(struct{}{}) }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{transBad}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected transitive outer(struct{}{}) -> inner(x) to fail println check, got res=%+v err=%v", res, err)
	}

	// Never-instantiated generic function calling inner(struct{}{}) must pass.
	deadGen := writeFile("dead_gen.go", `package p
func inner[T any](x T) { println(x) }
func dead[T any]() { inner(struct{}{}) }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{deadGen}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected uninstantiated dead[T]() calling inner(struct{}{}) to pass, got res=%+v err=%v", res, err)
	}
}

func TestToolCompileNoInterfaceTypeParamVariadicMapRangeAndSourceDep(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)
	ftEnv := map[string]string{"GOEXPERIMENT": "fieldtrack"}

	writeFile := func(rel, src string) string {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Type-parameter destination T(n) is a generic type conversion, not
	// interface boxing, while instantiating f[N] still fails constraint check.
	tpConvOK := writeFile("tp_conv_ok.go", `package p
type N int
//go:nointerface
func (N) M() {}
type Good int
func (Good) M() {}
func f[T interface{ ~int; M() }](n N) T { return T(n) }
var _ = f[Good](0)
`)
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{tpConvOK}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected T(n) inside generic func and f[Good](0) to pass, got res=%+v err=%v", res, err)
	}

	tpConvBad := writeFile("tp_conv_bad.go", `package p
type N int
//go:nointerface
func (N) M() {}
func f[T interface{ ~int; M() }](n N) T { return T(n) }
var _ = f[N](0)
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{tpConvBad}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "does not satisfy") {
		t.Fatalf("expected f[N](0) to fail constraint check, got res=%+v err=%v", res, err)
	}

	// Tuple arguments expanded before variadic matching, map index keys,
	// delete/append builtins, and for-range assignments.
	extraConv := writeFile("extra_conv.go", `package p
type I interface{ M() }
type T struct{}
//go:nointerface
func (T) M() {}
func pairTT() (T, T) { return T{}, T{} }
func pairIntT() (int, T) { return 1, T{} }
func takeVar(...I) {}
func takePrefix(int, ...I) {}
func use(m map[I]int, s []I) {
	takeVar(pairTT())
	takePrefix(pairIntT())
	_ = m[T{}]
	delete(m, T{})
	_ = append(s, T{})
	var dst I
	for _, dst = range []T{} {
		_ = dst
	}
	for dst = range map[T]int{} {
		_ = dst
	}
	for dst = range make(chan T) {
		_ = dst
	}
}
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{extraConv}, UnlimitedErrs: true, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 8 {
		t.Fatalf("expected 8 nointerface errors (2 tuple-variadic, map index, delete, append, 3 for-range), got %d: %+v err=%v",
			len(res.Diagnostics), res.Diagnostics, err)
	}

	// Source-directory dependencies must run toolcompile post-checks before
	// being accepted or cached.
	badDepWS := filepath.Join(dir, "baddepws")
	writeFile("baddepws/baddep/baddep.go", "package baddep\nfunc F() { println(struct{}{}) }\n")
	mainBadDep := writeFile("baddepws/main.go", "package main\nimport \"baddep\"\nfunc main() { baddep.F() }\n")
	res, err = Compile(context.Background(), Options{
		Dir: badDepWS, Files: []string{mainBadDep}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected invalid source-dir dependency to fail compilation, got res=%+v err=%v", res, err)
	}

	// Discarding `found 'ILLEGAL'` must not suppress an independent EOF error.
	atEOF := writeFile("at_eof.go", "package p\nvar x = @\nfunc f() {\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{atEOF}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected both invalid character and EOF errors, got %+v err=%v", res, err)
	}
	atMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(atMsg, "invalid character") || !strings.Contains(atMsg, "unexpected EOF") {
		t.Fatalf("unexpected at_eof diagnostics:\n%s", atMsg)
	}

	// Two 3-var range loops on the same line refine only the channel range.
	sameLineRange := writeFile("sameline_range.go", `package p
func f(s []int, ch chan int) {
	var a, b, c int
	_, _, _ = a, b, c
	for a, b, c = range s {}; for a, b, c = range ch {}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{sameLineRange}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 range diagnostics on same line, got %+v err=%v", res, err)
	}
	if res.Diagnostics[0].Message != "range clause permits at most two iteration variables" {
		t.Fatalf("first range diag = %q, want at-most-two message", res.Diagnostics[0].Message)
	}
	if res.Diagnostics[1].Message != "range over ch (variable of type chan int) permits only one iteration variable" {
		t.Fatalf("second range diag = %q, want chan single-var message", res.Diagnostics[1].Message)
	}
}

func TestToolCompileDAGWalkVisitBounds(t *testing.T) {
	t.Parallel()

	// Build a 40-level binary alias DAG in memory and verify deterministic
	// O(V+E) visit counts for both anonInterfaceCycleFinder and notInHeapChecker.
	var src strings.Builder
	src.WriteString("package p\ntype A0 = struct{ x int }\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&src, "type A%d = struct{ X, Y *A%d }\n", i, i-1)
	}
	src.WriteString("type B0 = struct{ x int }\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&src, "type B%d = struct{ X, Y B%d }\n", i, i-1)
	}
	src.WriteString("type I interface{ M(A40) }\n")

	fset := token.NewFileSet()
	af, err := goparser.ParseFile(fset, "dag.go", src.String(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var conf gotypes.Config
	pkg, err := conf.Check("p", fset, []*ast.File{af}, nil)
	if err != nil {
		t.Fatal(err)
	}

	iface := pkg.Scope().Lookup("I").Type().Underlying().(*gotypes.Interface)
	var finder anonInterfaceCycleFinder
	if finder.hasCycle(iface) {
		t.Fatal("expected acyclic 40-level alias DAG to report hasCycle == false")
	}
	if finder.visits > 300 {
		t.Fatalf("anonInterfaceCycleFinder.visits = %d on 40-level binary DAG, want <= 300", finder.visits)
	}

	b40 := pkg.Scope().Lookup("B40").Type()
	var nih notInHeapChecker
	if nih.isNotInHeap(b40) {
		t.Fatal("expected plain 40-level struct alias DAG to report isNotInHeap == false")
	}
	if nih.visits > 200 {
		t.Fatalf("notInHeapChecker.visits = %d on 40-level binary DAG, want <= 200", nih.visits)
	}

	// Verify positive notInHeapChecker propagation through a 40-level DAG.
	cgoPkg := gotypes.NewPackage("runtime/cgo", "cgo")
	incObj := gotypes.NewTypeName(token.NoPos, cgoPkg, "Incomplete", nil)
	incType := gotypes.NewNamed(incObj, gotypes.NewStruct(nil, nil), nil)
	cur := gotypes.Type(incType)
	for i := 0; i < 40; i++ {
		f1 := gotypes.NewField(token.NoPos, pkg, "X", cur, false)
		f2 := gotypes.NewField(token.NoPos, pkg, "Y", cur, false)
		cur = gotypes.NewStruct([]*gotypes.Var{f1, f2}, nil)
	}
	var nihPos notInHeapChecker
	if !nihPos.isNotInHeap(cur) {
		t.Fatal("expected 40-level DAG rooted at runtime/cgo.Incomplete to report isNotInHeap == true")
	}
	if nihPos.visits > 200 {
		t.Fatalf("positive notInHeapChecker.visits = %d on 40-level DAG, want <= 200", nihPos.visits)
	}
}
