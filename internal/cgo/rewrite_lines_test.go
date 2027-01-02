package cgo

import (
	"context"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestRewritePreservesFilePathsLinesAndColumns(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package main

/*
extern int helper_add(int x);
extern void touch_ptr(void *p);
*/
import "C"

import "os"

//go:noinline
//export llgo_cb
func llgo_cb(v C.int, p *C.void) C.int {
	local := int32(v) + 2
	C.touch_ptr(p)
	println(local)
	return C.int(local)
}

func main() {
	_ = os.Args
	_ = C.helper_add(1)
	after := len(os.Args) + 1
	_ = after
}
`
	for _, filename := range []string{"mixed.go", "sub/mixed.go", "/abs/sub/mixed.go"} {
		t.Run(filename, func(t *testing.T) {
			fset, parsed, sources := parsePackageForTest(t, spec, map[string]string{filename: src})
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

			origFset := token.NewFileSet()
			origFile, err := goparser.ParseFile(origFset, filename, src, goparser.ParseComments)
			if err != nil {
				t.Fatalf("parse orig: %v", err)
			}
			rwFset := token.NewFileSet()
			rwFile, err := goparser.ParseFile(rwFset, filename, res.RewrittenFiles[0].Content, goparser.ParseComments)
			if err != nil {
				t.Fatalf("reparse rewritten file: %v\n%s", err, res.RewrittenFiles[0].Content)
			}

			origFuncs := make(map[string]*ast.FuncDecl)
			for _, d := range origFile.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Name != nil {
					origFuncs[fd.Name.Name] = fd
				}
			}

			checkPos := func(label string, gotPos, wantPos token.Position) {
				t.Helper()
				if gotPos.Filename != filename {
					t.Fatalf("%s filename = %q, want %q\nrewritten:\n%s", label, gotPos.Filename, filename, res.RewrittenFiles[0].Content)
				}
				if gotPos.Line != wantPos.Line || gotPos.Column != wantPos.Column {
					t.Fatalf("%s pos = %s:%d:%d, want %s:%d:%d\nrewritten:\n%s",
						label, gotPos.Filename, gotPos.Line, gotPos.Column,
						wantPos.Filename, wantPos.Line, wantPos.Column,
						res.RewrittenFiles[0].Content)
				}
			}

			for _, d := range rwFile.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Name == nil {
					continue
				}
				origFD := origFuncs[fd.Name.Name]
				if origFD == nil {
					t.Fatalf("unexpected func %s", fd.Name.Name)
				}
				checkPos("func "+fd.Name.Name, rwFset.Position(fd.Pos()), origFset.Position(origFD.Pos()))
				if len(fd.Body.List) != len(origFD.Body.List) {
					t.Fatalf("func %s stmt count = %d, want %d", fd.Name.Name, len(fd.Body.List), len(origFD.Body.List))
				}
				// Verify every body statement (before and after rewritten C.* calls)
				// preserves exact filename, line, and column.
				for i, st := range fd.Body.List {
					checkPos(fd.Name.Name+" stmt", rwFset.Position(st.Pos()), origFset.Position(origFD.Body.List[i].Pos()))
				}
			}
		})
	}
}
