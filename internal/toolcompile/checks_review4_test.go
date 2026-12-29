package toolcompile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolCompileFlowBreakLabelsTerminatorsAndImportedArrayLimits(t *testing.T) {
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

	// Reachable break inside `if done { break }` exits infinite loop so trailing
	// println(struct{}{}) IS reachable and must fail.
	ifBreak := writeFile("if_break.go", "package p\nfunc F(done bool) { for { if done { break } }; println(struct{}{}) }\n")
	res, err := Compile(context.Background(), Options{Dir: dir, Files: []string{ifBreak}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected println after `for { if done { break } }` to fail, got res=%+v err=%v", res, err)
	}

	// Array-only imported generic body (`new([4]T)` instantiated with `[1<<49]byte`)
	// must trigger address-space limit error across package boundaries.
	arrDep := writeFile("arrdep/arrdep.go", "package arrdep\nfunc F[T any]() { _ = new([4]T) }\n")
	arrDepObj := filepath.Join(dir, "arrdep.o")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{arrDep}, PkgPath: "arrdep", OutputPath: arrDepObj,
		GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("compile arrdep failed: res=%+v err=%v", res, err)
	}
	useArrDep := writeFile("use_arrdep.go", "package main\nimport \"arrdep\"\nfunc main() { arrdep.F[[1<<49]byte]() }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{useArrDep}, IncludeDirs: []string{dir},
		GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "type larger than address space") {
		t.Fatalf("expected arrdep.F[[1<<49]byte]() to fail with type larger than address space, got res=%+v err=%v", res, err)
	}

	// 35-level doubling-struct generic wrapper chain completes in O(V+E) time
	// without exponential TypeString expansion and diagnoses f0 printing struct.
	var chain strings.Builder
	chain.WriteString("package p\nfunc f0[T any](x T) { println(x) }\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&chain, "func f%d[T any](x T) { f%d(struct{ A, B T }{x, x}) }\n", i, i-1)
	}
	chain.WriteString("func use() { f35(1) }\n")
	chainPath := writeFile("chain35.go", chain.String())
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{chainPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected 35-level doubling-struct generic chain to fail println in f0, got res=%+v err=%v", res, err)
	}

	// Captured type parameter inside a function-local named type (`type S struct{ x T }`).
	localNamed := writeFile("local_named.go", `package p
func F[T any]() {
	type S struct{ x T }
	_ = make(chan S)
}
func use() { F[[65536]byte]() }
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{localNamed}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "channel element type too large") {
		t.Fatalf("expected local named type chan S inside F[[65536]byte]() to fail, got res=%+v err=%v", res, err)
	}

	// Unreachable loop label after return stays unreachable; reachable goto target IS checked.
	deadLoopLabel := writeFile("dead_loop_lbl.go", `package p
func F() {
	return
L:
	for {
		println(struct{}{})
		break L
	}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{deadLoopLabel}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected unreachable loop label after return to pass, got res=%+v err=%v", res, err)
	}

	liveGotoLabel := writeFile("live_goto_lbl.go", `package p
func F(cond bool) {
	if cond {
		goto L
	}
	return
L:
	println(struct{}{})
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{liveGotoLabel}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected reachable goto target label after return to fail println check, got res=%+v err=%v", res, err)
	}

	// Terminating select {}, exhaustive select, exhaustive switch with fallthrough,
	// and exhaustive type switch make trailing statements unreachable.
	termOK := writeFile("term_ok.go", `package p
func s1() { select {}; println(struct{}{}) }
func s2(c chan int) {
	select {
	case <-c:
		return
	default:
		return
	}
	println(struct{}{})
}
func s3(x int) {
	switch x {
	case 1:
		fallthrough
	case 2:
		return
	default:
		panic(1)
	}
	println(struct{}{})
}
func s4(x any) {
	switch x.(type) {
	case int:
		return
	default:
		return
	}
	println(struct{}{})
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{termOK}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected terminating select/switch/type-switch cases to pass, got res=%+v err=%v", res, err)
	}

	// Switch with fallthrough into non-terminating case or breaking out does NOT terminate.
	termBad := writeFile("term_bad.go", `package p
func b1(x int) {
	switch x {
	case 1:
		fallthrough
	case 2:
		_ = 1
	default:
		return
	}
	println(struct{}{})
}
func b2(x int) {
	switch x {
	case 1:
		if x > 0 {
			break
		}
		return
	default:
		return
	}
	println(struct{}{})
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{termBad}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 println diagnostics for non-terminating switches, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}
}

func TestToolCompileNoInterfaceNamedConstraintsFuncPtrLitRangeHeaderAndEOF(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cacheDir := sharedToolCompileCache(t)
	ftEnv := map[string]string{"GOEXPERIMENT": "fieldtrack"}

	writeFile := func(name, src string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Named constraint interface (Items), union map delete with distinct value types,
	// constrained function type param call, and pointer-elided composite literal.
	niCases := writeFile("ni_named_ptr.go", `package p
type I interface{ M() }
type N int
//go:nointerface
func (N) M() {}

type Items interface{ ~[]I }
func add[S Items](s S, n N) { _ = append(s, n) }

func delUnion[M ~map[I]int | ~map[I]string](m M, n N) { delete(m, n) }

func invoke[F ~func(I)](f F, n N) { f(n) }

type S struct{ v I }
func ptrLit(n N) { _ = []*S{{n}} }
`)
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{niCases}, UnlimitedErrs: true, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 4 {
		t.Fatalf("expected 4 nointerface errors (named Items, delete union map, constrained func, []*S{{n}}), got %d: %+v err=%v",
			len(res.Diagnostics), res.Diagnostics, err)
	}

	// Outer 2-var channel range containing inner 3-var slice range keeps BOTH diagnostics.
	nestedRange := writeFile("nested_range.go", `package p
func f(ch chan int, s []int) {
	var a, b, c int
	_, _, _ = a, b, c
	for a, b = range ch {
		for a, b, c = range s {}
	}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{nestedRange}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 diagnostics for nested chan+slice ranges, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}
	nrMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(nrMsg, "range clause permits at most two iteration variables") ||
		!strings.Contains(nrMsg, "permits only one iteration variable") {
		t.Fatalf("missing expected nested range diagnostics:\n%s", nrMsg)
	}

	// Closed composite literal with missing comma followed by an unclosed function
	// must preserve BOTH the missing-comma error AND the missing-'}' EOF error.
	commaAndEOF := writeFile("comma_eof.go", "package p\nvar _ = []int{\n\t1\n\t2,\n}\nfunc f() {\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{commaAndEOF}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected both composite-literal comma error and EOF error, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}
	ceMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(ceMsg, "composite literal") || !strings.Contains(ceMsg, "unexpected EOF") {
		t.Fatalf("unexpected comma+EOF diagnostics:\n%s", ceMsg)
	}

	// //line generated.go:1 before detached //go:noescape still binds to bodied func and rejects it.
	lineNoEscape := writeFile("line_noescape.go", "package p\n\n//line generated.go:1\n//go:noescape\n\nfunc f(p *int) {}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{lineNoEscape}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "can only use //go:noescape with external func implementations") {
		t.Fatalf("expected //go:noescape after //line generated.go:1 to bind and reject bodied func, got res=%+v err=%v", res, err)
	}
}
