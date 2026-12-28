package toolcompile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestToolCompileDirectiveScopeAndGenericMapLimits(t *testing.T) {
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

	// Remote //go:linkname instantiation rejected even when local var IS declared.
	lnDeclared := writeFile("ln_decl.go", "package p\nimport _ \"unsafe\"\nvar X int\n//go:linkname X lib.F[go.shape.int]\n")
	res, err := Compile(context.Background(), Options{Dir: dir, Files: []string{lnDeclared}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "//go:linkname reference of an instantiation is not allowed") {
		t.Fatalf("expected linkname instantiation error for declared var X, got res=%+v err=%v", res, err)
	}

	// Generic map types skip uninstantiated type params and check concrete instantiations.
	genMapOK := writeFile("genmap_ok.go", "package p\ntype M[T any] map[int][1<<28]T\nvar _ M[byte]\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{genMapOK}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected M[byte] with [1<<28]byte elem to pass, got res=%+v err=%v", res, err)
	}

	genMapBad := writeFile("genmap_bad.go", "package p\ntype M[T any] map[int]T\nfunc f(M[[1<<31]byte]) {}\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{genMapBad}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "map element type too large") {
		t.Fatalf("expected M[[1<<31]byte] to fail with map element type too large, got res=%+v err=%v", res, err)
	}

	// Standard runtime package classification for restricted pragmas.
	wbSrc := "package rt\n//go:nowritebarrier\nfunc f() {}\n"
	for _, pkg := range []string{"internal/abi", "internal/bytealg"} {
		p := writeFile("rt_"+strings.ReplaceAll(pkg, "/", "_")+".go", wbSrc)
		res, err = Compile(context.Background(), Options{
			Dir: dir, Files: []string{p}, PkgPath: pkg, Std: true, CacheDir: cacheDir,
		})
		if err != nil || res.Failed {
			t.Fatalf("-std -p %s should allow //go:nowritebarrier, got res=%+v err=%v", pkg, res, err)
		}
	}
	badRT := writeFile("rt_abc.go", wbSrc)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{badRT}, PkgPath: "internal/runtime/abc", Std: true, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "//go:nowritebarrier only allowed in runtime") {
		t.Fatalf("-std -p internal/runtime/abc should reject //go:nowritebarrier, got res=%+v err=%v", res, err)
	}
	// Explicit -+ still allows runtime pragmas regardless of package path.
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{badRT}, PkgPath: "internal/runtime/abc", CompilingRT: true, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("-+ should allow //go:nowritebarrier, got res=%+v err=%v", res, err)
	}

	// Whitespace immediately after "//go:" is a normal comment, not a directive.
	spaceDir := writeFile("space_dir.go", "package p\n//go: build bad\n//go: noinline\nvar x int\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{spaceDir}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected '//go: build' and '//go: noinline' to be ignored as comments, got res=%+v err=%v", res, err)
	}

	// //go:nointerface placement is ignored unless GOEXPERIMENT=fieldtrack.
	niEOF := writeFile("ni_eof.go", "package p\n//go:nointerface\nvar x int\n//go:nointerface\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{niEOF}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected //go:nointerface without fieldtrack to be ignored, got res=%+v err=%v", res, err)
	}
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{niEOF}, UnlimitedErrs: true, CacheDir: cacheDir,
		EnvOverrides: map[string]string{"GOEXPERIMENT": "fieldtrack"},
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 misplaced directive errors with fieldtrack, got res=%+v err=%v", res, err)
	}

	// //go:cgo_ldflag "-lm"" (stray trailing quote) accepted in std/runtime.
	ldTrail := writeFile("ld_trail.go", "package rt\n//go:cgo_ldflag \"-lm\"\"\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{ldTrail}, Std: true, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected //go:cgo_ldflag with trailing stray quote to pass in std, got res=%+v err=%v", res, err)
	}

	// //go:wasmimport / //go:wasmexport placement errors must NOT be stripped.
	wasmBad := writeFile("wasm_bad.go", "package p\n//go:wasmimport env foo\nvar x int\n//go:wasmexport bar\nvar y int\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{wasmBad}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed {
		t.Fatalf("expected wasmimport/wasmexport placement errors, got res=%+v err=%v", res, err)
	}
	wMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(wMsg, "//go:wasmimport") || !strings.Contains(wMsg, "//go:wasmexport") {
		t.Fatalf("missing wasm placement diagnostics:\n%s", wMsg)
	}
}

func TestToolCompileNoInterfaceAliasCrossPkgAndConversions(t *testing.T) {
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

	// Generic *types.Alias preserves its own TypeParams order before Unalias.
	aliasOK := writeFile("alias_ok.go", `package p
type I interface{ M() }
type Bad struct{}
//go:nointerface
func (Bad) M() {}
type Good struct{}
func (Good) M() {}
type Pair[X I, Y any] struct{}
type Swap[A any, B I] = Pair[B, A]
var _ Swap[Bad, Good]
`)
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{aliasOK}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected Swap[Bad, Good] to pass (Bad matches A=any, Good matches B=I), got res=%+v err=%v", res, err)
	}
	aliasBad := writeFile("alias_bad.go", `package p
type I interface{ M() }
type Bad struct{}
//go:nointerface
func (Bad) M() {}
type Good struct{}
func (Good) M() {}
type Pair[X I, Y any] struct{}
type Swap[A any, B I] = Pair[B, A]
var _ Swap[Good, Bad]
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{aliasBad}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "does not satisfy I") {
		t.Fatalf("expected Swap[Good, Bad] to fail, got res=%+v err=%v", res, err)
	}

	// Cross-package IsNoInterface metadata preserved through toolcompile.importer
	// (both source-dir import and compiled export-blob import via -I).
	depSrc := writeFile("dep/dep.go", "package dep\ntype T struct{}\n//go:nointerface\nfunc (T) M() {}\n")
	depObj := filepath.Join(dir, "dep.o")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{depSrc}, PkgPath: "dep", OutputPath: depObj, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("compile dep failed: res=%+v err=%v", res, err)
	}
	useDep := writeFile("use_dep.go", "package main\nimport \"dep\"\ntype I interface{ M() }\nvar _ I = dep.T{}\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{useDep}, IncludeDirs: []string{dir}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "M method is marked 'nointerface'") {
		t.Fatalf("expected cross-package export-file nointerface error, got res=%+v err=%v", res, err)
	}
	// Also test source-dir import (remove dep.o into a separate subdir).
	srcWS := filepath.Join(dir, "srcws")
	writeFile("srcws/sdep/sdep.go", "package sdep\ntype T struct{}\n//go:nointerface\nfunc (T) M() {}\n")
	useSrcDep := writeFile("srcws/main.go", "package main\nimport \"sdep\"\ntype I interface{ M() }\nvar _ I = sdep.T{}\n")
	res, err = Compile(context.Background(), Options{
		Dir: srcWS, Files: []string{useSrcDep}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "M method is marked 'nointerface'") {
		t.Fatalf("expected cross-package source-dir nointerface error, got res=%+v err=%v", res, err)
	}

	// Composite literals, type assertions, short-decl reassignment,
	// tuple returns, and variadic call with omitted tail.
	convSrc := writeFile("ni_conv.go", `package p
type I interface{ M() }
type T struct{}
//go:nointerface
func (T) M() {}
type S struct{ f I }
func pair() (T, int) { return T{}, 1 }
func take(I, ...int) {}
func retTuple() (I, int) { return pair() }
func use(x I) {
	_ = []I{T{}}
	_ = map[int]I{0: T{}}
	_ = S{f: T{}}
	_ = x.(T)
	var v I
	v, y := T{}, 1
	_, _ = v, y
	take(T{})
}
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{convSrc}, UnlimitedErrs: true, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 7 {
		t.Fatalf("expected 7 nointerface conversion errors (tuple return, slice, map, struct, assert, short-decl, variadic), got %d: %+v err=%v",
			len(res.Diagnostics), res.Diagnostics, err)
	}
}

func TestToolCompilePrintCyclesParserAndRangeEdgeCases(t *testing.T) {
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

	// print/println skips uninstantiated generic bodies & dead if-false,
	// checks concrete generic instantiations, unwraps parens, and unpacks tuples.
	prOK := writeFile("pr_ok.go", `package p
func dead() { if false { println(struct{}{}) } }
func uninst[T any]() { println(struct{}{}) }
func genOK[T any](x T) { println(x) }
func useOK() { genOK(1) }
`)
	res, err := Compile(context.Background(), Options{Dir: dir, Files: []string{prOK}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected dead if-false and uninstantiated generic println to pass, got res=%+v err=%v", res, err)
	}

	prBad := writeFile("pr_bad.go", `package p
func pair() (struct{}, int) { return struct{}{}, 1 }
func genBad[T any](x T) { println(x) }
func useBad() {
	(println)(struct{}{})
	println(pair())
	genBad(struct{}{})
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{prBad}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 3 {
		t.Fatalf("expected 3 print/println errors (paren, tuple, generic inst), got %d: %+v err=%v",
			len(res.Diagnostics), res.Diagnostics, err)
	}

	// Terminated lexical error followed by unclosed block preserves EOF error.
	lexEOF := writeFile("lex_eof.go", "package p\nvar _ = 'ab'\nfunc f() {\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{lexEOF}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected both rune error and EOF missing-'}' error, got %+v err=%v", res, err)
	}
	leMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(leMsg, "more than one character in rune literal") || !strings.Contains(leMsg, "unexpected EOF") {
		t.Fatalf("unexpected lex+EOF diagnostics:\n%s", leMsg)
	}

	// Linear O(V+E) memoization on 40-level shared alias DAG.
	var dag strings.Builder
	dag.WriteString("package p\ntype A0 = struct{ x int }\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&dag, "type A%d = struct{ X, Y *A%d }\n", i, i-1)
	}
	dag.WriteString("type I interface{ M(A40) }\n")
	dagPath := writeFile("iface_dag.go", dag.String())
	start := time.Now()
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{dagPath}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected acyclic 40-level alias DAG to pass, got res=%+v err=%v", res, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("anonymous interface cycle check took %v on 40-level DAG (expected linear time)", time.Since(start))
	}

	// Multi-var range fallback only applies to bare identifier resolved at stmt.Pos().
	rangeMethod := writeFile("range_sel.go", `package p
type C chan int
func (C) Items() []int { return nil }
func f(n C) {
	var a, b, c int
	_, _, _ = a, b, c
	for a, b, c = range n.Items() {}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{rangeMethod}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "range clause permits at most two iteration variables") {
		t.Fatalf("expected n.Items() to stay 'at most two iteration variables', got res=%+v err=%v", res, err)
	}

	rangeShadow := writeFile("range_shadow.go", `package p
func f(s []int) {
	var a, b, c int
	_, _, _ = a, b, c
	for a, b, c = range s {}
	var s2 chan int
	_ = s2
	{
		for a, b, c = range s {}
		var s chan int
		_ = s
	}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{rangeShadow}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed {
		t.Fatalf("expected range_shadow errors, got res=%+v err=%v", res, err)
	}
	if strings.Contains(joinDiagMessages(res.Diagnostics), "permits only one iteration variable") {
		t.Fatalf("later-declared shadow var s hijacked range lookup:\n%s", joinDiagMessages(res.Diagnostics))
	}

	// goto enclosing function resolved by AST Pos/End (two closures on same line).
	gotoSameLine := writeFile("goto_sameline.go", "package p\nfunc f() {\n\t_ = func() { L: _ = 0 }; _ = func() { goto L; {\n\tL:\n\t} }\n}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{gotoSameLine}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "goto L jumps into block starting at "+gotoSameLine+":3") {
		t.Fatalf("expected goto in second same-line closure to resolve to line 3, got res=%+v err=%v", res, err)
	}

	// Out-of-range offsets in parse_diag helpers must not panic.
	if got := prevTokenKeywordOnLine([]byte("package p"), 999); got != "" {
		t.Fatalf("prevTokenKeywordOnLine(999) = %q, want empty", got)
	}
	if got := prevTokenKeywordOnLine([]byte("package p"), -5); got != "" {
		t.Fatalf("prevTokenKeywordOnLine(-5) = %q, want empty", got)
	}
	if !isOnlyCommentsOrSpaceToEOF([]byte("package p"), 999) {
		t.Fatal("isOnlyCommentsOrSpaceToEOF(999) expected true")
	}
	if isOnlyCommentsOrSpaceToEOF([]byte("package p"), -5) {
		t.Fatal("isOnlyCommentsOrSpaceToEOF(-5) expected false")
	}
}
