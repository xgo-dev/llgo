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

func TestToolCompileLocalNamedInterningPermutationsLongChainAndPolyRec(t *testing.T) {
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

	// 25-deep wrapper chain declaring local `type S struct{ X T }` and calling
	// next[S]() twice must reuse the interned local named type and deduplicate
	// cleanly in O(N) instead of 2^25.
	var locChain strings.Builder
	locChain.WriteString("package p\nfunc f0[T any]() { var v T; println(v) }\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&locChain, "func f%d[T any]() { type S struct{ X T }; f%d[S](); f%d[S]() }\n", i, i-1, i-1)
	}
	locChain.WriteString("func use() { f25[int]() }\n")
	locPath := writeFile("local_chain25.go", locChain.String())
	res, err := Compile(context.Background(), Options{Dir: dir, Files: []string{locPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected 25-deep local-named wrapper chain to deduplicate and fail in f0, got res=%+v err=%v", res, err)
	}

	// 9-parameter finite rotation reaching println(struct{}{}) on step 9 must NOT
	// be dropped by a fixed per-function recursion count limit.
	rot9 := writeFile("rot9.go", `package p
func rot[T1, T2, T3, T4, T5, T6, T7, T8, T9 any](a T1, b T2, c T3, d T4, e T5, f T6, g T7, h T8, i T9) {
	println(a)
	rot(b, c, d, e, f, g, h, i, a)
}
func use() { rot(1, 2, 3, 4, 5, 6, 7, 8, struct{}{}) }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{rot9}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected 9-param rotation to reach struct{} on step 9 and fail, got res=%+v err=%v", res, err)
	}

	// >260 distinct non-recursive generic wrapper chain must reach the leaf.
	var longChain strings.Builder
	longChain.WriteString("package p\nfunc w0[T any](x T) { println(x) }\n")
	for i := 1; i <= 265; i++ {
		fmt.Fprintf(&longChain, "func w%d[T any](x T) { w%d(x) }\n", i, i-1)
	}
	longChain.WriteString("func use() { w265(struct{}{}) }\n")
	longPath := writeFile("long265.go", longChain.String())
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{longPath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected 265-deep wrapper chain to reach w0 and fail, got res=%+v err=%v", res, err)
	}

	// Truly infinite polymorphic recursion (`f[[]T]()`) must terminate cleanly
	// without hanging or OOM when genericReachWalker traverses it directly
	// (even if go/types itself also rejects direct instantiation cycles).
	polySrc := "package p\nfunc rec[T any](x T) {\n\tprintln(x)\n\trec([]T{x})\n}\nfunc use() { rec(1) }\n"
	polyFset := token.NewFileSet()
	polyAF, polyPErr := goparser.ParseFile(polyFset, "poly_rec.go", polySrc, 0)
	if polyPErr != nil {
		t.Fatal(polyPErr)
	}
	polyInfo := newTypesInfo(1)
	polyConf := gotypes.Config{Error: func(error) {}}
	_, _ = polyConf.Check("p", polyFset, []*ast.File{polyAF}, polyInfo)
	polyWalker := makeGenericReachWalker(polyFset, []*ast.File{polyAF}, nil, polyInfo, nil, nil, nil)
	polyWalker.run()
	if len(polyWalker.queue) > maxPolyGrowthSteps+1 {
		t.Fatalf("expected polymorphic recursion queue <= %d, got %d", maxPolyGrowthSteps+1, len(polyWalker.queue))
	}
	if diags := checkPrintBuiltinArgs(polyFset, []*ast.File{polyAF}, nil, polyInfo, nil); len(diags) != 0 {
		t.Fatalf("expected valid slice polymorphic recursion to produce 0 print diags, got %+v", diags)
	}

	// Equivalent interface spellings (`interface{ M() T }` vs
	// `interface{ interface{ M() T } }`) hash identically and dedup cleanly
	// across a 25-deep wrapper chain.
	fset := token.NewFileSet()
	af, perr := goparser.ParseFile(fset, "iface_hash.go", "package p\ntype I1 = interface{ M() int }\ntype I2 = interface{ interface{ M() int } }\n", 0)
	if perr != nil {
		t.Fatal(perr)
	}
	var conf gotypes.Config
	pkg, terr := conf.Check("p", fset, []*ast.File{af}, nil)
	if terr != nil {
		t.Fatal(terr)
	}
	h1 := hashTypeArgsDAG([]gotypes.Type{pkg.Scope().Lookup("I1").Type()})
	h2 := hashTypeArgsDAG([]gotypes.Type{pkg.Scope().Lookup("I2").Type()})
	if h1 != h2 {
		t.Fatalf("equivalent interface hashes differ: %#x != %#x", h1, h2)
	}

	var ifaceChain strings.Builder
	ifaceChain.WriteString("package p\nfunc g0[T any]() { println(struct{}{}) }\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&ifaceChain, "func g%d[T any]() { g%d[interface{ M() T }](); g%d[interface{ interface{ M() T } }]() }\n", i, i-1, i-1)
	}
	ifaceChain.WriteString("func use() { g25[int]() }\n")
	ifacePath := writeFile("iface_chain25.go", ifaceChain.String())
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{ifacePath}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected 25-deep equivalent-interface wrapper chain to dedup and fail in g0, got res=%+v err=%v", res, err)
	}
}

func TestToolCompileStackedLabelsForLoopPostSharedConstraintsAndInnerEOF(t *testing.T) {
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

	// Stacked labels `A: B: _ = 1; println(struct{}{}); goto A` jumped to at B
	// must execute both B's body and the enclosing fallthrough tail.
	stackedLbl := writeFile("stacked_lbl.go", `package p
func f() {
	goto B
A:
B:
	_ = 1
	println(struct{}{})
	goto A
}
`)
	res, err := Compile(context.Background(), Options{Dir: dir, Files: []string{stackedLbl}, CacheDir: cacheDir})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "illegal types for operand: println") {
		t.Fatalf("expected stacked label B to resume enclosing tail println, got res=%+v err=%v", res, err)
	}

	// `for true {}` and `for { if false { break } }` never fall through;
	// `for ; ; println(struct{}{}) { return }` and `{ break }` never reach Post.
	loopDead := writeFile("loop_dead.go", `package p
func f1() { for true {}; println(struct{}{}) }
func f2() { for { if false { break } }; println(struct{}{}) }
func f3() { for ; ; println(struct{}{}) { return } }
func f4() { for ; ; println(struct{}{}) { break } }
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{loopDead}, CacheDir: cacheDir})
	if err != nil || res.Failed {
		t.Fatalf("expected unreachable post/after-loop println cases to pass, got res=%+v err=%v", res, err)
	}

	// Reachable continue DOES reach for-loop Post (both direct and via switch).
	loopLivePost := writeFile("loop_live_post.go", `package p
func f1(cond bool) {
	for ; ; println(struct{}{}) {
		if cond {
			continue
		}
		return
	}
}
func f2(x int) {
	for ; ; println(struct{}{}) {
		switch x {
		case 1:
			continue
		}
		return
	}
}
`)
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{loopLivePost}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected 2 reachable for-loop Post println errors, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}

	// Shared constraint interface (`Maps`) in `type C interface{ Maps | ~int; Maps }`
	// must retain its terms during intersection so `delete(m, n)` is checked.
	sharedC := writeFile("shared_constraint.go", `package p
type I interface{ M() }
type N int
//go:nointerface
func (N) M() {}
type Maps interface{ ~map[I]int }
type C interface {
	Maps | ~int
	Maps
}
func delShared[M C](m M, n N) { delete(m, n) }
`)
	res, err = Compile(context.Background(), Options{
		Dir: dir, Files: []string{sharedC}, CacheDir: cacheDir, EnvOverrides: ftEnv,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "M method is marked 'nointerface'") {
		t.Fatalf("expected shared constraint intersection to diagnose delete(m, n), got res=%+v err=%v", res, err)
	}

	// Closed composite literal with missing comma followed by an unclosed
	// `if true {` inside the SAME function must preserve BOTH diagnostics.
	innerEOF := writeFile("inner_eof.go", "package p\nfunc f() {\n\t_ = []int{\n\t\t1\n\t\t2,\n\t}\n\tif true {\n")
	res, err = Compile(context.Background(), Options{Dir: dir, Files: []string{innerEOF}, UnlimitedErrs: true, CacheDir: cacheDir})
	if err != nil || !res.Failed || len(res.Diagnostics) != 2 {
		t.Fatalf("expected both composite-literal comma error and same-function EOF error, got %d: %+v err=%v", len(res.Diagnostics), res.Diagnostics, err)
	}
	inMsg := joinDiagMessages(res.Diagnostics)
	if !strings.Contains(inMsg, "composite literal") || !strings.Contains(inMsg, "unexpected EOF") {
		t.Fatalf("unexpected inner_eof diagnostics:\n%s", inMsg)
	}
}
