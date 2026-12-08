// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/types"
)

func TestFrontendImportsOneCachedBody(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	dir := t.TempDir()
	dep := filepath.Join(dir, "dep")
	if err := os.Mkdir(dep, 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.org/body\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dep, "f.go"), "package dep\nfunc F() int {return 41}\n")
	build := func(n, want int, expectImport bool) {
		t.Helper()
		marker := strings.Repeat(" ", n)
		writeFile(t, filepath.Join(dir, "main.go"), "package main\nimport \"example.org/body/dep\"\nfunc main(){"+marker+"println(dep.F()+1)}\n")
		conf := NewDefaultConf(ModeBuild)
		conf.OutFile = filepath.Join(dir, "app"+defaultAppExt(conf))
		conf.BuildTrace = filepath.Join(dir, "trace"+marker+".json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: conf}); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(conf.BuildTrace)
		if err != nil {
			t.Fatal(err)
		}
		var events []buildTraceEvent
		if err := json.Unmarshal(raw, &events); err != nil {
			t.Fatal(err)
		}
		var bodies float64
		var depSSA, retries int
		for _, e := range events {
			if n, ok := e.Args["imported_inline_bodies"].(float64); ok {
				bodies += n
			}
			if e.Name == "ssa example.org/body/dep" {
				depSSA++
			}
			if e.Name == "retry" {
				retries++
			}
		}
		if expectImport && (bodies < 1 || depSSA != 0 || retries != 0) {
			t.Fatalf("bodies=%.0f, dependency SSA=%d, retries=%d", bodies, depSSA, retries)
		}
		got, err := exec.Command(conf.OutFile).CombinedOutput()
		if err != nil || strings.TrimSpace(string(got)) != strconv.Itoa(want) {
			t.Fatalf("unexpected output %q: %v", got, err)
		}
	}
	build(1, 42, false)
	build(2, 42, true)
	writeFile(t, filepath.Join(dep, "f.go"), "package dep\nfunc F() int {return 56}\n")
	build(3, 57, false)
	build(4, 57, true)
}

func TestExportAndReadLeafBodyEdgeCases(t *testing.T) {
	fset := token.NewFileSet()
	src := `package leaf
func Add(a, b int) int { return (a + b) * 2 }
func Div(a, b int) int { return a / b }
func Str(s string) string { return s }
func Mixed(a int, b int32) int { return a + int(b) }
func Branch(a int) int { if a > 0 { return a }; return 0 }
//go:nosplit
func Directed(a int) int { return a + 1 }
func Sub(a int) int { return -a }
`
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "leaf.go")
	writeFile(t, srcPath, src)
	file, err := parser.ParseFile(fset, srcPath, src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	conf := types.Config{}
	checked, err := conf.Check("example.org/leaf", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	prog := ssa.NewProgram(fset, ssaBuildMode)
	ssaPkg := prog.CreatePackage(checked, []*ast.File{file}, info, true)
	ssaPkg.Build()

	rawAdd := exportLeafBody(ssaPkg.Func("Add"))
	if rawAdd == "" {
		t.Fatal("expected Add to export as leaf body")
	}
	for _, reject := range []string{"Div", "Str", "Mixed", "Branch", "Directed", "Sub"} {
		if got := exportLeafBody(ssaPkg.Func(reject)); got != "" {
			t.Errorf("expected %s to be rejected by exportLeafBody, got %d bytes", reject, len(got))
		}
	}

	// Build a declaration-only SSA package to test importLeafBody & readLeafBody branches.
	fset2 := token.NewFileSet()
	prog2 := ssa.NewProgram(fset2, ssaBuildMode)
	declPkg := prog2.CreatePackage(checked, nil, nil, true)
	declAdd := declPkg.Func("Add")
	owner := &aPackage{
		Package: &packages.Package{
			ID:              "example.org/leaf",
			PkgPath:         "example.org/leaf",
			Name:            "leaf",
			Types:           checked,
			CompiledGoFiles: []string{srcPath},
		},
		SSA:            declPkg,
		frontendOpaque: &frontendExport{},
	}
	fc := &frontendCache{
		ctx: &context{
			progSSA:   prog2,
			buildConf: &Config{Overlay: map[string][]byte{}},
		},
		owners: map[*ssa.Package]Package{declPkg: owner},
		fnIDs:  map[*ssa.Function]string{declAdd: "example.org/leaf.Add"},
	}

	// Missing body entry returns false.
	if fc.importLeafBody(declAdd, map[string]string{}) {
		t.Fatal("expected false for missing body")
	}
	// Successful import + cached hit on second call.
	if !fc.importLeafBody(declAdd, map[string]string{"example.org/leaf.Add": rawAdd}) {
		t.Fatal("expected importLeafBody to succeed")
	}
	if !fc.importLeafBody(declAdd, map[string]string{"example.org/leaf.Add": rawAdd}) {
		t.Fatal("expected cached importLeafBody hit to return true")
	}

	// Overlay with //line directive must reject cached body.
	fcLine := &frontendCache{
		ctx: &context{
			progSSA:   prog2,
			buildConf: &Config{Overlay: map[string][]byte{srcPath: []byte("//line x.go:1\n" + src)}},
		},
		owners: map[*ssa.Package]Package{declPkg: owner},
		fnIDs:  map[*ssa.Function]string{declAdd: "example.org/leaf.Add"},
	}
	if fcLine.importLeafBody(declAdd, map[string]string{"example.org/leaf.Add": rawAdd}) {
		t.Fatal("expected //line directive file to skip leaf body import")
	}

	// Corrupt / truncated readLeafBody streams must return nil cleanly.
	tokFile := fset2.AddFile(srcPath, -1, len(src))
	tokFile.SetLinesForContent([]byte(src))
	r := &binReader{data: []byte(rawAdd)}
	if _, err := r.readStr(); err != nil {
		t.Fatal(err)
	}
	bodyTail := r.data[r.pos:]
	for n := 0; n < len(bodyTail); n++ {
		if fn := readLeafBody(declAdd, tokFile, &binReader{data: bodyTail[:n]}); fn != nil {
			t.Fatalf("expected nil for truncated leaf body length %d/%d", n, len(bodyTail))
		}
	}
	// Invalid operand index, bad constant literal, bad opcode, and trailing bytes.
	var badConst bytes.Buffer
	writeBinVarint(&badConst, -1) // fn pos
	writeBinVarint(&badConst, -1) // param 0 pos
	writeBinVarint(&badConst, -1) // param 1 pos
	badConst.WriteByte(byte(token.RETURN))
	writeBinVarint(&badConst, -1)
	writeBinVarint(&badConst, -1) // const marker
	writeBinStr(&badConst, "not_an_int")
	if fn := readLeafBody(declAdd, tokFile, &binReader{data: badConst.Bytes()}); fn != nil {
		t.Fatal("expected nil for invalid integer constant")
	}
	var badOp bytes.Buffer
	writeBinVarint(&badOp, -1)
	writeBinVarint(&badOp, -1)
	writeBinVarint(&badOp, -1)
	badOp.WriteByte(byte(token.QUO)) // unsupported op
	writeBinVarint(&badOp, -1)
	writeBinVarint(&badOp, 0)
	writeBinVarint(&badOp, 1)
	if fn := readLeafBody(declAdd, tokFile, &binReader{data: badOp.Bytes()}); fn != nil {
		t.Fatal("expected nil for unsupported leaf op")
	}
	var badRef bytes.Buffer
	writeBinVarint(&badRef, -1)
	writeBinVarint(&badRef, -1)
	writeBinVarint(&badRef, -1)
	badRef.WriteByte(byte(token.RETURN))
	writeBinVarint(&badRef, -1)
	writeBinVarint(&badRef, 99) // out-of-range value id
	if fn := readLeafBody(declAdd, tokFile, &binReader{data: badRef.Bytes()}); fn != nil {
		t.Fatal("expected nil for out-of-range value id")
	}
	// Path not in owner files must be rejected.
	var badPath bytes.Buffer
	writeBinStr(&badPath, "/unrelated/file.go")
	if fcLine.importLeafBody(declAdd, map[string]string{"example.org/leaf.Add": badPath.String()}) {
		t.Fatal("expected unrelated path to fail")
	}
}
