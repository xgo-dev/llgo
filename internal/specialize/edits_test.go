package specialize

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestSpecializePreservesGoDirectivesAcrossRewrittenFmtCalls(t *testing.T) {
	src := `package main

import (
	"fmt"
	"strings"
)

var y int

//go:registerparams
//go:noinline
func G(x *int) {
	y += *x
	fmt.Println("y = ", y)
}

//go:registerparams
//go:noinline
func X() {
	_ = strings.ToUpper("ok")
}

func main() {
	v := 7
	G(&v)
	X()
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "named_results.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	opts := DefaultOptions(spec)
	opts.DirectStdout = true

	res, err := AnalyzeAndRewrite(fset, nil, "main", []*ast.File{af}, opts)
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite: %v", err)
	}
	if !res.Changed() {
		t.Fatal("expected fmt.Println to be specialized")
	}

	overlaySrc := string(res.Overlays["named_results.go"])
	if strings.Contains(overlaySrc, `"fmt"`) {
		t.Fatalf("expected dead fmt import to be pruned:\n%s", overlaySrc)
	}
	if !strings.Contains(overlaySrc, `"strings"`) {
		t.Fatalf("expected live strings import to remain:\n%s", overlaySrc)
	}

	// Re-parse the rewritten overlay and validate directives: zero LLGO0102 errors,
	// and both G and X retain their //go:noinline directives.
	checkFset := token.NewFileSet()
	checkAST, err := parser.ParseFile(checkFset, "named_results.go", overlaySrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("reparse overlay: %v\n%s", err, overlaySrc)
	}
	fd := directive.ParseFile(checkFset, checkAST, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected directive diagnostics on rewritten overlay: %v\n%s", ds, overlaySrc)
	}
	noinlineFuncs := make(map[string]bool)
	for _, d := range fd.All() {
		if d.Kind == directive.KindGoNoInline {
			noinlineFuncs[d.LocalName] = true
		}
	}
	if !noinlineFuncs["G"] || !noinlineFuncs["X"] {
		t.Fatalf("expected //go:noinline on both G and X, got %v\n%s", noinlineFuncs, overlaySrc)
	}
}

func TestSpecializeNestedFmtAndDirectivePreservation(t *testing.T) {
	src := `package main

// import doc
import "fmt" // trailing

//go:noinline
func A(n int) {
	fmt.Println(fmt.Sprint("n=", n))
}

//go:noinline
func B() {}

func main() {
	A(42)
	B()
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "nested.go", src, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	spec, _ := target.Resolve("linux", "amd64", "")
	opts := DefaultOptions(spec)
	opts.DirectStdout = true

	res, err := AnalyzeAndRewrite(fset, nil, "main", []*ast.File{af}, opts)
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite: %v", err)
	}
	if !res.Changed() {
		t.Fatal("expected nested fmt calls to be specialized")
	}
	overlaySrc := string(res.Overlays["nested.go"])
	checkFset := token.NewFileSet()
	checkAST, err := parser.ParseFile(checkFset, "nested.go", overlaySrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("reparse overlay: %v\n%s", err, overlaySrc)
	}
	fd := directive.ParseFile(checkFset, checkAST, spec.GOOS, spec.GOARCH, directive.ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected directive diagnostics: %v\n%s", ds, overlaySrc)
	}
}

func TestApplySourceEditsEdgeCases(t *testing.T) {
	src := []byte("package p\n\nvar x = 1\n")
	unchanged, err := applySourceEdits(src, nil)
	if err != nil || string(unchanged) != string(src) {
		t.Fatalf("empty edits got (%q, %v)", unchanged, err)
	}
	// Overlapping edits must return an error.
	if _, err := applySourceEdits(src, []sourceEdit{
		{start: 0, end: 5, text: "a"},
		{start: 3, end: 7, text: "b"},
	}); err == nil {
		t.Fatal("expected error for overlapping source edits")
	}
	// Out-of-bounds edit must return an error.
	if _, err := applySourceEdits(src, []sourceEdit{
		{start: 0, end: len(src) + 10, text: "a"},
	}); err == nil {
		t.Fatal("expected error for out-of-bounds edit")
	}

	// Dead import spec with doc + trailing comment inside a multi-import block.
	multiImpSrc := `package main

import (
	// doc on dead fmt
	"fmt" // trailing on dead fmt
	"strings"
)

func main() {
	_ = strings.ToUpper("hi")
	fmt.Println("hi")
}
`
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "multi.go", multiImpSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := target.Resolve("linux", "amd64", "")
	opts := DefaultOptions(spec)
	opts.DirectStdout = true
	res, err := AnalyzeAndRewrite(fset, nil, "main", []*ast.File{af}, opts)
	if err != nil || !res.Changed() {
		t.Fatalf("AnalyzeAndRewrite multi.go failed: res=%+v err=%v", res, err)
	}
	outSrc := string(res.Overlays["multi.go"])
	if strings.Contains(outSrc, `"fmt"`) || strings.Contains(outSrc, "doc on dead fmt") || strings.Contains(outSrc, "trailing on dead fmt") {
		t.Fatalf("dead import comments survived pruning:\n%s", outSrc)
	}
	if !strings.Contains(outSrc, `"strings"`) {
		t.Fatalf("live strings import was dropped:\n%s", outSrc)
	}

	// Guard paths on recordSourceEdit / recordExprEdit record errors instead of silently swallowing them.
	var ctx pkgContext
	ctx.recordSourceEdit(-1, 0, 1, "x")
	if ctx.editErr == nil {
		t.Fatal("expected recordSourceEdit with out-of-range fileIdx to record editErr")
	}
	var ctx2 pkgContext
	ctx2.recordExprEdit(nil, nil)
	if ctx2.editErr == nil {
		t.Fatal("expected recordExprEdit with nil inputs to record editErr")
	}
	if _, _, _, err := buildPatchedOverlays([][]byte{[]byte("package p\n")}, [][]sourceEdit{{{start: 0, end: 99, text: "x"}}}, []string{"a.go"}, "", nil); err == nil {
		t.Fatal("expected buildPatchedOverlays edit error")
	}
	if _, _, _, err := buildPatchedOverlays([][]byte{[]byte("package p\n")}, nil, []string{"a.go"}, "h.go", []byte("not valid go {{{")); err == nil {
		t.Fatal("expected buildPatchedOverlays helper reparse error")
	}
}
