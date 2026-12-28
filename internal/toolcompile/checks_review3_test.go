package toolcompile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolCompileGenericBodyLimitsAndUnreachablePrint(t *testing.T) {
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

	// Instantiated generic function body with make(chan T) must enforce chan limit.
	mkBad := writeFile("mk_bad.go", "package p\nfunc mk[T any]() { _ = make(chan T) }\nfunc use() { mk[[65536]byte]() }\n")
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{mkBad}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "channel element type too large") {
		t.Fatalf("expected mk[[65536]byte]() to fail with channel element type too large, got res=%+v err=%v", res, err)
	}

	// Never-instantiated generic function referencing Box[[65536]byte] or
	// make(chan [65536]byte) must NOT fail.
	deadBox := writeFile("dead_box.go", `package p
type Box[T any] struct { C chan T }
func dead1[T any]() { var _ Box[[65536]byte] }
func dead2[T any]() { _ = make(chan [65536]byte) }
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{deadBox}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected uninstantiated generic bodies with oversized chan to pass, got res=%+v err=%v", res, err)
	}

	// Unreachable print/println statements after for-false, return, panic,
	// break, continue, goto, and infinite for{} without break must pass.
	unreachOK := writeFile("unreach_ok.go", `package p
func f1() { for false { println(struct{}{}) } }
func f2() { return; println(struct{}{}) }
func f3() { panic(1); println(struct{}{}) }
func f4() { for { break; println(struct{}{}) } }
func f5() { for i := 0; i < 1; i++ { continue; println(struct{}{}) } }
func f6() { for {}; println(struct{}{}) }
func f7(b bool) { if b { return } else { return }; println(struct{}{}) }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{unreachOK}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected unreachable println statements to pass, got res=%+v err=%v", res, err)
	}

	// Labeled statement after return and loop with break ARE reachable.
	reachBad := writeFile("reach_bad.go", `package p
func f1() { goto L; return; L: println(struct{}{}) }
func f2() { for { break }; println(struct{}{}) }
func f3() { for println(struct{}{}); false; {} }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{reachBad}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 3 {
		t.Fatalf("expected 3 reachable println diagnostics, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}

	// Cross-package generic println (via compiled -o export blob AND source dir).
	prDep := writeFile("prdep/prdep.go", "package prdep\nfunc P[T any](x T) { println(x) }\n")
	prDepObj := filepath.Join(dir, "prdep.o")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{prDep}, PkgPath: "prdep", OutputPath: prDepObj, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("compile prdep failed: res=%+v err=%v", res, err)
	}
	usePrDepOK := writeFile("use_prdep_ok.go", "package main\nimport \"prdep\"\nfunc main() { prdep.P(1) }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{usePrDepOK}, IncludeDirs: []string{dir}, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected prdep.P(1) to pass, got res=%+v err=%v", res, err)
	}
	usePrDepBad := writeFile("use_prdep_bad.go", "package main\nimport \"prdep\"\nfunc main() { prdep.P(struct{}{}) }\n")
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{usePrDepBad}, IncludeDirs: []string{dir}, CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected prdep.P(struct{}{}) to fail println check, got res=%+v err=%v", res, err)
	}

	// 70 distinct named integer types followed by P(struct{}{}) must not hit a 64-instantiation cutoff.
	var many strings.Builder
	many.WriteString("package p\nfunc P[T any](x T) { println(x) }\n")
	for i := range 70 {
		fmt.Fprintf(&many, "type I%d int\n", i)
	}
	many.WriteString("func use() {\n")
	for i := range 70 {
		fmt.Fprintf(&many, "\tP(I%d(0))\n", i)
	}
	many.WriteString("\tP(struct{}{})\n}\n")
	manyPath := writeFile("many_insts.go", many.String())
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{manyPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected P(struct{}{}) after 70 distinct named int instantiations to fail, got res=%+v err=%v", res, err)
	}

	// Composite type substitution inside generic calls: outer[T] -> inner(struct{ X T }{x}).
	compSub := writeFile("comp_sub.go", `package p
func inner[U any](u U) { println(u) }
func outer[T any](x T) { inner(struct{ X T }{x}) }
func use() { outer(1) }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{compSub}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected outer(1) -> inner(struct{ X T }{x}) to fail println check, got res=%+v err=%v", res, err)
	}
}

func TestToolCompilePragmaBlankLineNoInterfaceContainersAndParseEdgeCases(t *testing.T) {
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

	// Blank line between //go:nointerface and func (N) M() {} still binds //go:nointerface.
	blankNI := writeFile("blank_ni.go", `package p
type I interface{ M() }
type N struct{}
//go:nointerface

func (N) M() {}
var _ I = N{}
`)
	res, err := Compile(context.Background(), Options{
		Dir: dir, Files: []string{blankNI}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "M method is marked 'nointerface'") {
		t.Fatalf("expected blank-line //go:nointerface to bind to (N).M and reject I = N{}, got res=%+v err=%v", res, err)
	}

	// Constrained container type parameters, tuple-arg append/delete,
	// equality comparisons, and expression switch cases under fieldtrack.
	niExtra := writeFile("ni_extra.go", `package p
type I interface{ M() }
type N int
//go:nointerface
func (N) M() {}

func useMap[M ~map[I]int](m M, v N) {
	_ = m[v]
	delete(m, v)
}
func useSlice[S ~[]I](s S, v N) {
	_ = append(s, v)
}
func useChan[C ~chan I | ~chan<- I](c C, v N) {
	c <- v
}
func useRange[S ~[]N](s S) {
	var dst I
	for _, dst = range s {
		_ = dst
	}
}
func pairDel() (map[I]int, N) { return nil, 1 }
func pairApp() ([]I, N) { return nil, 1 }
func useMore(i I) {
	delete(pairDel())
	_ = append(pairApp())
	_ = i == N(1)
	_ = N(1) != i
	switch i {
	case N(1):
	}
	switch N(1) {
	case i:
	}
}
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{niExtra}, UnlimitedErrs: true, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || len(res.Diagnostics) != 11 {
		t.Fatalf("expected 11 nointerface errors (constrained map/del/append/chan/range, tuple del/append, 2 eq, 2 switch), got %d: %+v err=%v",
			len(res.Diagnostics), res.Diagnostics, err)
	}

	// Same-line 3-var slice range + 2-var chan range must keep BOTH diagnostics.
	sameLineMix := writeFile("sameline_mix.go", `package p
func f(s []int, ch chan int) {
	var a, b, c int
	_, _, _ = a, b, c
	for a, b, c = range s {}; for a, b = range ch {}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{sameLineMix}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 diagnostics for same-line slice+chan ranges, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}
	mixMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(mixMsg, "range clause permits at most two iteration variables") ||
		!strings.Contains(mixMsg, "permits only one iteration variable") {
		t.Fatalf("missing expected mixed range diagnostics:\n%s", mixMsg)
	}

	// //go:noinline\textra (tab after pragma name) is ignored; //go:nocheckptr
	// and //go:registerparams above var are diagnosed as misplaced directives.
	tabPragma := writeFile("tab_pragma.go", "package p\n//go:noinline\textra\nvar x int\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{tabPragma}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected //go:noinline\\textra to be ignored, got res=%+v err=%v", res, err)
	}
	ncRp := writeFile("nc_rp.go", "package p\n//go:nocheckptr\nvar x int\n//go:registerparams\nvar y int\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{ncRp}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 misplaced compiler directive errors for nocheckptr/registerparams, got %+v err=%v", res, err)
	}

	// Multiline unterminated raw string suppresses spurious EOF unwind error.
	rawStr := writeFile("raw_unterm.go", "package p\nfunc f() {\n\tvar s = `line1\nline2\n}\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{rawStr}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 1 {
		t.Fatalf("expected single raw string not terminated diagnostic without EOF cascade, got %+v err=%v", res, err)
	}
	if !strings.Contains(res.Diagnostics[0].Message, "raw string literal not terminated") {
		t.Fatalf("unexpected raw string diagnostic: %+v", res.Diagnostics)
	}
}
