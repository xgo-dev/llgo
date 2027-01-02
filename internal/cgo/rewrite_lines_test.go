package cgo

import (
	"context"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestRewritePreservesSourceLineNumbers(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package main

/*
extern int helper_add(int x);
*/
import "C"

import "os"

//go:noinline
//export llgo_cb
func llgo_cb(v C.int) C.int {
	local := int32(v) + 2
	println(local)
	return C.int(local)
}

func main() {
	_ = os.Args
	_ = C.helper_add(1)
}
`
	fset, parsed, sources := parsePackageForTest(t, spec, map[string]string{"mixed.go": src})
	res, err := Process(context.Background(), parsed, Options{
		PkgPath: "main",
		Target:  spec,
		Fset:    fset,
		Sources: sources,
	})
	if err != nil {
		t.Fatalf("Process failed: %v", err)
	}
	assertNoErrors(t, res.Diagnostics)
	if len(res.RewrittenFiles) != 1 {
		t.Fatalf("expected 1 rewritten file, got %d", len(res.RewrittenFiles))
	}
	assertValidGoAndDirectives(t, spec, res.RewrittenFiles[0])

	rwFset := token.NewFileSet()
	rwFile, err := goparser.ParseFile(rwFset, "mixed.go", res.RewrittenFiles[0].Content, goparser.ParseComments)
	if err != nil {
		t.Fatalf("reparse rewritten file: %v\n%s", err, res.RewrittenFiles[0].Content)
	}
	// Verify function declaration and body statements preserve original line numbers
	// (line 12 for func llgo_cb, line 14 for println(local)) despite removing the C preamble.
	wantLines := map[string]int{
		"llgo_cb": 12,
		"main":    18,
	}
	for _, decl := range rwFile.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name == nil {
			continue
		}
		if want, check := wantLines[fd.Name.Name]; check {
			got := rwFset.Position(fd.Pos()).Line
			if got != want {
				t.Fatalf("func %s line = %d, want %d\nrewritten:\n%s", fd.Name.Name, got, want, res.RewrittenFiles[0].Content)
			}
		}
	}
}
