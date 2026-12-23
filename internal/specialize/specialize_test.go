package specialize

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/importer"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func parseTestFiles(t *testing.T, sources map[string]string) (*token.FileSet, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	return fset, files
}

func formatASTFile(t *testing.T, fset *token.FileSet, f *ast.File) string {
	t.Helper()
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, f); err != nil {
		t.Fatalf("format AST: %v", err)
	}
	return buf.String()
}

type zeroImporter struct{}

func (zeroImporter) Import(path string) (*gotypes.Package, error) {
	return nil, fmt.Errorf("unexpected import %q in zero-import check", path)
}

func typeCheckFiles(t *testing.T, pkgPath string, fset *token.FileSet, files []*ast.File, allowStdlib bool) {
	t.Helper()
	var imp gotypes.Importer = zeroImporter{}
	if allowStdlib {
		imp = importer.Default()
	}
	cfg := gotypes.Config{Importer: imp}
	if _, err := cfg.Check(pkgPath, fset, files, nil); err != nil {
		var dump strings.Builder
		for i, f := range files {
			fmt.Fprintf(&dump, "=== file %d ===\n%s\n", i, formatASTFile(t, fset, f))
		}
		t.Fatalf("go/types.Check failed: %v\n%s", err, dump.String())
	}
}

func runGoProgram(t *testing.T, files map[string][]byte) string {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess go run unavailable under wasm")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/spectest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.Base(name))
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go run failed: %v\n%s", err, string(out))
	}
	return string(out)
}

func makeFmtStdGraph(entryImports []string) *packages.Graph {
	mainNode := &packages.GraphNode{
		ID:      "example.com/app",
		PkgPath: "example.com/app",
		Name:    "main",
		GoFiles: []string{"main.go"},
		Imports: slices.Clone(entryImports),
	}
	fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect", "strconv", "os", "io"}}
	reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect", Imports: []string{"strconv"}}
	strconvNode := &packages.GraphNode{ID: "strconv", PkgPath: "strconv"}
	osNode := &packages.GraphNode{ID: "os", PkgPath: "os", Imports: []string{"io"}}
	ioNode := &packages.GraphNode{ID: "io", PkgPath: "io"}
	runtimeNode := &packages.GraphNode{ID: "runtime", PkgPath: "runtime"}

	return &packages.Graph{
		Roots: []*packages.GraphNode{mainNode},
		Nodes: map[string]*packages.GraphNode{
			mainNode.ID:    mainNode,
			fmtNode.ID:     fmtNode,
			reflectNode.ID: reflectNode,
			strconvNode.ID: strconvNode,
			osNode.ID:      osNode,
			ioNode.ID:      ioNode,
			runtimeNode.ID: runtimeNode,
		},
	}
}

func makeCodecStdGraph(codecPkg string) *packages.Graph {
	mainNode := &packages.GraphNode{
		ID:      "example.com/app",
		PkgPath: "example.com/app",
		Name:    "main",
		GoFiles: []string{"main.go"},
		Imports: []string{codecPkg, "runtime"},
	}
	codecNode := &packages.GraphNode{ID: codecPkg, PkgPath: codecPkg, Imports: []string{"reflect"}}
	reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}
	runtimeNode := &packages.GraphNode{ID: "runtime", PkgPath: "runtime"}
	return &packages.Graph{
		Roots: []*packages.GraphNode{mainNode},
		Nodes: map[string]*packages.GraphNode{
			mainNode.ID:    mainNode,
			codecNode.ID:   codecNode,
			reflectNode.ID: reflectNode,
			runtimeNode.ID: runtimeNode,
		},
	}
}

func TestFmtLiteralAndPrimitiveSpecialization(t *testing.T) {
	const src = `package main

import "fmt"

const buildRev = 1

func main() {
	fmt.Println("hello")
	fmt.Printf("rev=%d\n", buildRev)
	fmt.Print("a", "b")
	fmt.Print("\n")
	fmt.Print(1, 2)
	fmt.Print("\n")

	var name string = "llgo"
	var neg int64 = -1 << 63
	var big uint64 = 1<<63 + 7
	ok := true
	s1 := fmt.Sprint("a", 1, true)
	s2 := fmt.Sprintf("ok=%t name=%s neg=%d big=%d 100%%", ok, name, neg, big)
	fmt.Println(s1, s2)
	fmt.Println(fmt.Sprintf("nested=%d", 2+3))
	n, err := fmt.Println("counted")
	if err != nil {
		panic("unexpected error")
	}
	fmt.Printf("bytes=%d\n", n)
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeFmtStdGraph([]string{"fmt", "runtime"})

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if !res.Changed() {
		t.Fatal("expected specialization changes")
	}
	if res.Stats.FmtCallsRewritten != 13 {
		t.Fatalf("FmtCallsRewritten = %d, want 13", res.Stats.FmtCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"fmt"}) {
		t.Fatalf("PrunedImports = %v, want [fmt]", res.PrunedImports)
	}
	if res.Stats.PackagesPruned != 5 {
		t.Fatalf("PackagesPruned = %d, want 5 (fmt, reflect, strconv, os, io)", res.Stats.PackagesPruned)
	}
	for _, dead := range []string{"fmt", "reflect", "strconv", "os", "io"} {
		if res.PrunedGraph.Node(dead) != nil {
			t.Errorf("PrunedGraph unexpectedly retained %q", dead)
		}
	}
	if res.PrunedGraph.Node("example.com/app") == nil || res.PrunedGraph.Node("runtime") == nil {
		t.Fatal("PrunedGraph dropped required entry or runtime node")
	}
	if strings.Contains(string(res.Overlays["main.go"]), `"fmt"`) {
		t.Fatalf("rewritten main.go still contains fmt import:\n%s", string(res.Overlays["main.go"]))
	}

	// Verify rewritten package type-checks with ZERO imports.
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, false)

	// Verify original and specialized programs produce identical output.
	wantOut := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut := runGoProgram(t, res.Overlays)
	if gotOut != wantOut {
		t.Fatalf("output mismatch:\n--- got ---\n%s\n--- want ---\n%s\n--- rewritten main.go ---\n%s",
			gotOut, wantOut, string(res.Overlays["main.go"]))
	}
}

func TestFmtNegativeSafety(t *testing.T) {
	tests := []struct {
		name            string
		src             string
		wantRewrites    int
		wantPruned      []string
		wantKeepFmtNode bool
	}{
		{
			name: "ShadowedLocal",
			src: `package main
import "fmt"
type myFmt struct{}
func (myFmt) Println(a ...any) {}
func main() {
	_ = fmt.Sprintf
	fmt := myFmt{}
	fmt.Println("shadowed")
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "ShadowedParam",
			src: `package main
import "fmt"
type myFmt struct{}
func (myFmt) Println(a ...any) {}
func call(fmt myFmt) { fmt.Println("shadowed") }
func main() {
	_ = fmt.Print
	call(myFmt{})
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "ShadowedBuiltinPrint",
			src: `package main
import "fmt"
func print(x int) {}
func main() {
	print(1)
	fmt.Println("hello")
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "ComplexVerbs",
			src: `package main
import "fmt"
func main() {
	x := 42
	_ = fmt.Sprintf("%v", x)
	_ = fmt.Sprintf("%+v", x)
	_ = fmt.Sprintf("%#v", x)
	_ = fmt.Sprintf("%T", x)
	_ = fmt.Sprintf("%p", &x)
	_ = fmt.Sprintf("%05d", x)
	_ = fmt.Sprintf("%.2f", 1.5)
	_ = fmt.Sprintf("%q", "hi")
	_ = fmt.Sprintf("%x", x)
	_ = fmt.Sprintf("bad%", x)
	_ = fmt.Sprintf("%d %d", x)
	_ = fmt.Sprintf("%d", "not-int")
	_ = fmt.Sprintf("%s", 123)
	_ = fmt.Sprintf("%t", 1)
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "NonConstFormatString",
			src: `package main
import "fmt"
func main() {
	f := "rev=%d\n"
	fmt.Printf(f, 1)
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "UnsupportedFmtFuncs",
			src: `package main
import "fmt"
func main() {
	_ = fmt.Errorf("err: %s", "boom")
	var n int
	_, _ = fmt.Sscan("1", &n)
	args := []any{"a"}
	fmt.Println(args...)
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "PotentialStringerAndInterface",
			src: `package main
import "fmt"
type MyInt int
func (MyInt) String() string { return "custom" }
func main() {
	var m MyInt = 7
	var v any = "hi"
	fmt.Println(m)
	fmt.Println(v)
	fmt.Printf("%d\n", m)
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "BlankImport",
			src: `package main
import _ "fmt"
import f "fmt"
func main() {
	f.Println("hello")
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "DotImport",
			src: `package main
import . "fmt"
func main() {
	Println("hello")
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "LinknameReference",
			src: `package main
import "fmt"
import _ "unsafe"
//go:linkname extPrint fmt.Println
func extPrint(a ...any) (int, error)
func main() {
	fmt.Println("hello")
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "DeferSprintNotRewritten",
			src: `package main
import "fmt"
func main() {
	defer fmt.Sprintf("hi %d", 1)
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "MixedSafeAndUnsupportedKeepsFmt",
			src: `package main
import "fmt"
func main() {
	fmt.Println("ok")
	x := struct{ A int }{A: 1}
	_ = fmt.Sprintf("%v", x)
}
`,
			wantRewrites:    1,
			wantPruned:      nil,
			wantKeepFmtNode: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset, files := parseTestFiles(t, map[string]string{"main.go": tc.src})
			g := makeFmtStdGraph([]string{"fmt", "runtime"})
			res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
			if err != nil {
				t.Fatalf("AnalyzeAndRewrite failed: %v", err)
			}
			if res.Stats.FmtCallsRewritten != tc.wantRewrites {
				t.Fatalf("FmtCallsRewritten = %d, want %d\nrewritten:\n%s",
					res.Stats.FmtCallsRewritten, tc.wantRewrites, string(res.Overlays["main.go"]))
			}
			if !slices.Equal(res.PrunedImports, tc.wantPruned) {
				t.Fatalf("PrunedImports = %v, want %v", res.PrunedImports, tc.wantPruned)
			}
			if tc.wantKeepFmtNode && res.PrunedGraph.Node("fmt") == nil {
				t.Fatal("PrunedGraph unexpectedly dropped fmt")
			}
			if tc.name != "LinknameReference" {
				typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, true)
			}
		})
	}
}

func TestFmtMultiFileMixedPreservesPackageImport(t *testing.T) {
	filesSrc := map[string]string{
		"a.go": `package main
import "fmt"
func printOK() {
	fmt.Println("ok")
}
`,
		"b.go": `package main
import "fmt"
func main() {
	printOK()
	x := struct{ N int }{N: 3}
	_ = fmt.Sprintf("%v", x)
}
`,
	}
	fset, files := parseTestFiles(t, filesSrc)
	g := makeFmtStdGraph([]string{"fmt", "runtime"})
	g.Node("example.com/app").GoFiles = []string{"a.go", "b.go"}

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.FmtCallsRewritten != 1 {
		t.Fatalf("FmtCallsRewritten = %d, want 1", res.Stats.FmtCallsRewritten)
	}
	if strings.Contains(string(res.Overlays["a.go"]), `"fmt"`) {
		t.Fatalf("a.go kept dead fmt import:\n%s", string(res.Overlays["a.go"]))
	}
	if !strings.Contains(string(res.Overlays["b.go"]), `"fmt"`) {
		t.Fatalf("b.go dropped live fmt import:\n%s", string(res.Overlays["b.go"]))
	}
	if len(res.PrunedImports) != 0 {
		t.Fatalf("PrunedImports = %v, want empty", res.PrunedImports)
	}
	if res.PrunedGraph.Node("fmt") == nil {
		t.Fatal("PrunedGraph dropped fmt despite surviving use in b.go")
	}
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, true)
}

func TestNonFmtAliasNotTouched(t *testing.T) {
	const src = `package main
import fmt "example.com/customfmt"
func main() {
	fmt.Println("hello")
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	mainNode := &packages.GraphNode{ID: "example.com/app", PkgPath: "example.com/app", Imports: []string{"example.com/customfmt"}}
	customNode := &packages.GraphNode{ID: "example.com/customfmt", PkgPath: "example.com/customfmt"}
	g := &packages.Graph{
		Roots: []*packages.GraphNode{mainNode},
		Nodes: map[string]*packages.GraphNode{mainNode.ID: mainNode, customNode.ID: customNode},
	}

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Changed() || len(res.PrunedImports) != 0 || res.PrunedGraph.Node("example.com/customfmt") == nil {
		t.Fatalf("unexpected rewrite of non-stdlib fmt alias: stats=%+v pruned=%v", res.Stats, res.PrunedImports)
	}
}

func TestBinaryFixedEndianSpecialization(t *testing.T) {
	const src = `package main

import (
	bin "encoding/binary"
)

var evalCount int

func nextBuf(b []byte) []byte {
	evalCount++
	return b
}

func testShortPanic() (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	_ = bin.LittleEndian.Uint32([]byte{1, 2})
	return false
}

func main() {
	var b2 [2]byte
	var b4 [4]byte
	var b8 [8]byte

	bin.LittleEndian.PutUint16(nextBuf(b2[:]), 0x1234)
	u16le := bin.LittleEndian.Uint16(nextBuf(b2[:]))

	bin.BigEndian.PutUint16(b2[:], 0x1234)
	u16be := bin.BigEndian.Uint16(b2[:])

	bin.LittleEndian.PutUint32(nextBuf(b4[:]), 0x89abcdef)
	u32le := bin.LittleEndian.Uint32(nextBuf(b4[:]))

	bin.BigEndian.PutUint32(b4[:], 0x89abcdef)
	u32be := bin.BigEndian.Uint32(b4[:])

	bin.LittleEndian.PutUint64(b8[:], 0x0102030405060708)
	u64le := bin.LittleEndian.Uint64(b8[:])

	bin.BigEndian.PutUint64(b8[:], 0x0102030405060708)
	u64be := bin.BigEndian.Uint64(b8[:])

	println(u16le, u16be, u32le, u32be, u64le, u64be, b8[0], b8[7], evalCount, testShortPanic())
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeCodecStdGraph("encoding/binary")

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.BinaryCallsRewritten != 13 {
		t.Fatalf("BinaryCallsRewritten = %d, want 13", res.Stats.BinaryCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/binary"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/binary]", res.PrunedImports)
	}
	if res.Stats.PackagesPruned != 2 {
		t.Fatalf("PackagesPruned = %d, want 2 (encoding/binary, reflect)", res.Stats.PackagesPruned)
	}
	if res.PrunedGraph.Node("encoding/binary") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/binary and reflect")
	}

	// Verify rewritten code type-checks with ZERO imports.
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, false)

	// Verify runtime behavior (including single-evaluation and short-slice panic) matches stdlib.
	wantOut := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut := runGoProgram(t, res.Overlays)
	if gotOut != wantOut {
		t.Fatalf("binary output mismatch:\n--- got ---\n%s\n--- want ---\n%s", gotOut, wantOut)
	}
}

func TestBinaryNegativeSafety(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		wantRewrites int
	}{
		{
			name: "BinaryReadBlocksPruning",
			src: `package main
import (
	"bytes"
	"encoding/binary"
)
func main() {
	var v uint32
	_ = binary.Read(bytes.NewReader([]byte{1, 2, 3, 4}), binary.LittleEndian, &v)
	_ = binary.LittleEndian.Uint32([]byte{1, 2, 3, 4})
}
`,
			wantRewrites: 0,
		},
		{
			name: "BinaryWriteBlocksPruning",
			src: `package main
import (
	"bytes"
	"encoding/binary"
)
func main() {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint16(7))
	_ = binary.BigEndian.Uint16([]byte{0, 7})
}
`,
			wantRewrites: 0,
		},
		{
			name: "ByteOrderValueBlocksPruning",
			src: `package main
import "encoding/binary"
func main() {
	var order binary.ByteOrder = binary.LittleEndian
	_ = order.Uint16([]byte{1, 0})
}
`,
			wantRewrites: 0,
		},
		{
			name: "ShadowedBinary",
			src: `package main
import "encoding/binary"
type fakeOrder struct{}
func (fakeOrder) Uint32(b []byte) uint32 { return 0 }
type fakeBin struct{ LittleEndian fakeOrder }
func main() {
	_ = binary.BigEndian
	binary := fakeBin{}
	_ = binary.LittleEndian.Uint32([]byte{1, 2, 3, 4})
}
`,
			wantRewrites: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset, files := parseTestFiles(t, map[string]string{"main.go": tc.src})
			g := makeCodecStdGraph("encoding/binary")
			res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
			if err != nil {
				t.Fatalf("AnalyzeAndRewrite failed: %v", err)
			}
			if res.Stats.BinaryCallsRewritten != tc.wantRewrites {
				t.Fatalf("BinaryCallsRewritten = %d, want %d", res.Stats.BinaryCallsRewritten, tc.wantRewrites)
			}
			if len(res.PrunedImports) != 0 {
				t.Fatalf("PrunedImports = %v, want empty", res.PrunedImports)
			}
			if res.PrunedGraph.Node("encoding/binary") == nil || res.PrunedGraph.Node("reflect") == nil {
				t.Fatal("encoding/binary or reflect was unexpectedly pruned")
			}
		})
	}
}

func TestCanSpecializeJSONStruct(t *testing.T) {
	const src = `package demo

type FlatOK struct {
	Name   string ` + "`json:\"name\"`" + `
	Count  int64  ` + "`json:\"count\"`" + `
	Flags  uint32 ` + "`json:\"flags\"`" + `
	Active bool   ` + "`json:\"active\"`" + `
	Dash   string ` + "`json:\"-,\"`" + `
	Skip   string ` + "`json:\"-\"`" + `
	DefaultName uint8
	hidden any
}

type CustomVal struct {
	Name string
}
func (CustomVal) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

type CustomPtr struct {
	Name string
}
func (*CustomPtr) MarshalJSON() ([]byte, error) { return []byte("{}"), nil }

type CustomText struct {
	Name string
}
func (CustomText) MarshalText() ([]byte, error) { return []byte("x"), nil }

type WithPtr struct {
	Name *string
}

type WithAny struct {
	Extra any
}

type WithEmptyIface struct {
	Extra interface{}
}

type Base struct {
	ID int
}

type WithEmbedded struct {
	Base
	Name string
}

type WithOmitEmpty struct {
	Name string ` + "`json:\"name,omitempty\"`" + `
}

type WithOmitZero struct {
	Count int ` + "`json:\"count,omitzero\"`" + `
}

type WithStringOpt struct {
	Count int ` + "`json:\"count,string\"`" + `
}

type WithFloat struct {
	Score float64
}

type WithSlice struct {
	Items []string
}

type MyStr string
type WithNamedPrim struct {
	Name MyStr
}

type WithDupJSONKey struct {
	A string ` + "`json:\"k\"`" + `
	B string ` + "`json:\"k\"`" + `
}

type Generic[T any] struct {
	V string
}
`
	_, files := parseTestFiles(t, map[string]string{"demo.go": src})

	spec, ok := CanSpecializeJSONStruct(files, "FlatOK")
	if !ok || spec == nil {
		t.Fatal("expected FlatOK to be eligible for JSON specialization")
	}
	wantFields := []JSONFieldSpec{
		{GoName: "Name", JSONName: "name", Kind: JSONPrimString},
		{GoName: "Count", JSONName: "count", Kind: JSONPrimInt},
		{GoName: "Flags", JSONName: "flags", Kind: JSONPrimUint},
		{GoName: "Active", JSONName: "active", Kind: JSONPrimBool},
		{GoName: "Dash", JSONName: "-", Kind: JSONPrimString},
		{GoName: "DefaultName", JSONName: "DefaultName", Kind: JSONPrimUint},
	}
	if !slices.Equal(spec.Fields, wantFields) {
		t.Fatalf("FlatOK fields = %+v, want %+v", spec.Fields, wantFields)
	}

	rejected := []string{
		"CustomVal",
		"CustomPtr",
		"CustomText",
		"WithPtr",
		"WithAny",
		"WithEmptyIface",
		"WithEmbedded",
		"WithOmitEmpty",
		"WithOmitZero",
		"WithStringOpt",
		"WithFloat",
		"WithSlice",
		"WithNamedPrim",
		"WithDupJSONKey",
		"Generic",
		"DoesNotExist",
	}
	for _, name := range rejected {
		if sp, ok := CanSpecializeJSONStruct(files, name); ok || sp != nil {
			t.Errorf("CanSpecializeJSONStruct(%q) = (%+v, %v), want (nil, false)", name, sp, ok)
		}
	}
}

func TestJSONFlatStructSpecializationAndParity(t *testing.T) {
	const src = `package main

import encjson "encoding/json"

type Event struct {
	Msg    string ` + "`json:\"msg\"`" + `
	Neg    int64  ` + "`json:\"neg\"`" + `
	MaxU   uint64 ` + "`json:\"max_u\"`" + `
	Zero   int    ` + "`json:\"zero\"`" + `
	OK     bool   ` + "`json:\"ok\"`" + `
	Dash   string ` + "`json:\"-,\"`" + `
	Secret string ` + "`json:\"-\"`" + `
	plain  int
}

type Empty struct {
	hidden string
}

func main() {
	ev := Event{
		Msg:    "hello \"world\"\n\r\t\b\f\\<tag>&\x00\x1f\u2028\u2029\ufffd你好",
		Neg:    -1 << 63,
		MaxU:   ^uint64(0),
		Zero:   0,
		OK:     true,
		Dash:   "lit",
		Secret: "must-not-appear",
		plain:  99,
	}
	b1, err1 := encjson.Marshal(ev)
	if err1 != nil {
		panic(err1)
	}
	b2, err2 := encjson.Marshal(Empty{hidden: "x"})
	if err2 != nil {
		panic(err2)
	}
	b3, err3 := encjson.Marshal(Event{OK: false})
	if err3 != nil {
		panic(err3)
	}
	println(string(b1))
	println(string(b2))
	println(string(b3))
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeCodecStdGraph("encoding/json")

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.JSONCallsRewritten != 3 {
		t.Fatalf("JSONCallsRewritten = %d, want 3", res.Stats.JSONCallsRewritten)
	}
	if !slices.Equal(res.PrunedImports, []string{"encoding/json"}) {
		t.Fatalf("PrunedImports = %v, want [encoding/json]", res.PrunedImports)
	}
	if res.Stats.PackagesPruned != 2 {
		t.Fatalf("PackagesPruned = %d, want 2 (encoding/json, reflect)", res.Stats.PackagesPruned)
	}
	if res.PrunedGraph.Node("encoding/json") != nil || res.PrunedGraph.Node("reflect") != nil {
		t.Fatal("PrunedGraph failed to prune encoding/json and reflect")
	}

	// Verify rewritten code type-checks with ZERO imports.
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, false)

	// Verify byte-for-byte JSON parity against stdlib encoding/json.Marshal.
	wantOut := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
	gotOut := runGoProgram(t, res.Overlays)
	if gotOut != wantOut {
		t.Fatalf("JSON output mismatch:\n--- got ---\n%s\n--- want ---\n%s", gotOut, wantOut)
	}

	// Verify invalid UTF-8 is escaped to valid JSON (\ufffd) cleanly.
	if got := escapeJSONString("a\xff\xc2b"); got != `"a\ufffd\ufffdb"` {
		t.Fatalf("escapeJSONString invalid UTF-8 = %s, want %s", got, `"a\ufffd\ufffdb"`)
	}
}

func TestJSONNegativeSafety(t *testing.T) {
	tests := []struct {
		name         string
		src          string
		wantRewrites int
	}{
		{
			name: "CustomMarshalJSON",
			src: `package main
import "encoding/json"
type Custom struct{ Name string }
func (Custom) MarshalJSON() ([]byte, error) { return []byte(` + "`\"custom\"`" + `), nil }
func main() {
	_, _ = json.Marshal(Custom{Name: "a"})
}
`,
			wantRewrites: 0,
		},
		{
			name: "InterfaceField",
			src: `package main
import "encoding/json"
type Dynamic struct{ Val any }
func main() {
	_, _ = json.Marshal(Dynamic{Val: 1})
}
`,
			wantRewrites: 0,
		},
		{
			name: "OmitEmptyTag",
			src: `package main
import "encoding/json"
type Optional struct{ Name string ` + "`json:\"name,omitempty\"`" + ` }
func main() {
	_, _ = json.Marshal(Optional{})
}
`,
			wantRewrites: 0,
		},
		{
			name: "PointerArg",
			src: `package main
import "encoding/json"
type User struct{ Name string }
func main() {
	u := User{Name: "a"}
	_, _ = json.Marshal(&u)
}
`,
			wantRewrites: 0,
		},
		{
			name: "MixedWithUnmarshalKeepsJSON",
			src: `package main
import "encoding/json"
type User struct{ Name string }
func main() {
	u := User{Name: "a"}
	b, _ := json.Marshal(u)
	_ = json.Unmarshal(b, &u)
}
`,
			wantRewrites: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset, files := parseTestFiles(t, map[string]string{"main.go": tc.src})
			g := makeCodecStdGraph("encoding/json")
			res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
			if err != nil {
				t.Fatalf("AnalyzeAndRewrite failed: %v", err)
			}
			if res.Stats.JSONCallsRewritten != tc.wantRewrites {
				t.Fatalf("JSONCallsRewritten = %d, want %d", res.Stats.JSONCallsRewritten, tc.wantRewrites)
			}
			if len(res.PrunedImports) != 0 {
				t.Fatalf("PrunedImports = %v, want empty", res.PrunedImports)
			}
			if res.PrunedGraph.Node("encoding/json") == nil || res.PrunedGraph.Node("reflect") == nil {
				t.Fatal("encoding/json or reflect was unexpectedly pruned")
			}
			typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, true)
		})
	}
}

func TestGraphMultiPathAndSideEffectPreservation(t *testing.T) {
	const mainSrc = `package main

import (
	"fmt"
	_ "example.com/side"
)

func main() {
	fmt.Println("hello")
}
`
	t.Run("DepStillImportsFmt", func(t *testing.T) {
		fset, files := parseTestFiles(t, map[string]string{"main.go": mainSrc})
		mainNode := &packages.GraphNode{
			ID:      "example.com/app",
			PkgPath: "example.com/app",
			GoFiles: []string{"main.go"},
			Imports: []string{"example.com/dep", "example.com/side", "fmt"},
		}
		depNode := &packages.GraphNode{ID: "example.com/dep", PkgPath: "example.com/dep", Imports: []string{"fmt"}}
		sideNode := &packages.GraphNode{ID: "example.com/side", PkgPath: "example.com/side"}
		fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect", "os", "strconv"}}
		reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}
		osNode := &packages.GraphNode{ID: "os", PkgPath: "os"}
		strconvNode := &packages.GraphNode{ID: "strconv", PkgPath: "strconv"}

		g := &packages.Graph{
			Roots: []*packages.GraphNode{mainNode},
			Nodes: map[string]*packages.GraphNode{
				mainNode.ID:    mainNode,
				depNode.ID:     depNode,
				sideNode.ID:    sideNode,
				fmtNode.ID:     fmtNode,
				reflectNode.ID: reflectNode,
				osNode.ID:      osNode,
				strconvNode.ID: strconvNode,
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if !slices.Equal(res.PrunedImports, []string{"fmt"}) {
			t.Fatalf("PrunedImports = %v, want [fmt]", res.PrunedImports)
		}
		if slices.Contains(res.PrunedGraph.Node("example.com/app").Imports, "fmt") {
			t.Fatal("entry node still lists fmt in Imports")
		}
		// Multi-path preservation: dep still imports fmt, so fmt and its closure MUST remain!
		for _, kept := range []string{"example.com/dep", "example.com/side", "fmt", "reflect", "os", "strconv"} {
			if res.PrunedGraph.Node(kept) == nil {
				t.Errorf("PrunedGraph dropped %q despite alternate reachability path", kept)
			}
		}
		if res.Stats.PackagesPruned != 0 {
			t.Fatalf("PackagesPruned = %d, want 0", res.Stats.PackagesPruned)
		}
	})

	t.Run("SideEffectPreservedWhenFmtDead", func(t *testing.T) {
		fset, files := parseTestFiles(t, map[string]string{"main.go": mainSrc})
		mainNode := &packages.GraphNode{
			ID:      "example.com/app",
			PkgPath: "example.com/app",
			GoFiles: []string{"main.go"},
			Imports: []string{"example.com/side", "fmt"},
		}
		sideNode := &packages.GraphNode{ID: "example.com/side", PkgPath: "example.com/side"}
		fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect"}}
		reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}

		g := &packages.Graph{
			Roots: []*packages.GraphNode{mainNode},
			Nodes: map[string]*packages.GraphNode{
				mainNode.ID:    mainNode,
				sideNode.ID:    sideNode,
				fmtNode.ID:     fmtNode,
				reflectNode.ID: reflectNode,
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if res.PrunedGraph.Node("fmt") != nil || res.PrunedGraph.Node("reflect") != nil {
			t.Fatal("expected dead fmt and reflect to be pruned")
		}
		if res.PrunedGraph.Node("example.com/side") == nil {
			t.Fatal("side-effect import was dropped")
		}
		if !strings.Contains(string(res.Overlays["main.go"]), `_ "example.com/side"`) {
			t.Fatalf("rewritten source dropped blank side-effect import:\n%s", string(res.Overlays["main.go"]))
		}
		if res.Stats.PackagesPruned != 2 {
			t.Fatalf("PackagesPruned = %d, want 2", res.Stats.PackagesPruned)
		}
	})

	t.Run("MultiRootGraphPreservesFmt", func(t *testing.T) {
		fset, files := parseTestFiles(t, map[string]string{"main.go": mainSrc})
		appNode := &packages.GraphNode{
			ID:      "example.com/app",
			PkgPath: "example.com/app",
			GoFiles: []string{"main.go"},
			Imports: []string{"example.com/side", "fmt"},
		}
		testRoot := &packages.GraphNode{
			ID:      "example.com/app [example.com/app.test]",
			PkgPath: "example.com/app",
			Imports: []string{"fmt"},
		}
		sideNode := &packages.GraphNode{ID: "example.com/side", PkgPath: "example.com/side"}
		fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect"}}
		reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}

		g := &packages.Graph{
			Roots: []*packages.GraphNode{appNode, testRoot},
			Nodes: map[string]*packages.GraphNode{
				appNode.ID:     appNode,
				testRoot.ID:    testRoot,
				sideNode.ID:    sideNode,
				fmtNode.ID:     fmtNode,
				reflectNode.ID: reflectNode,
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if res.PrunedGraph.Node("fmt") == nil || res.PrunedGraph.Node("reflect") == nil {
			t.Fatal("multi-root graph dropped fmt still imported by test root")
		}
		if res.Stats.PackagesPruned != 0 {
			t.Fatalf("PackagesPruned = %d, want 0", res.Stats.PackagesPruned)
		}
	})
}

func TestEdgeCasesPrecedenceShadowingNestingAnd32Bit(t *testing.T) {
	t.Run("PrecedenceSelfShadowAndNestedBinaryFmt", func(t *testing.T) {
		const src = `package main

import (
	"encoding/binary"
	"fmt"
)

type localFmt struct{}
func (localFmt) Println(s string) { println("local:" + s) }

func main() {
	x := 42
	ch := fmt.Sprintf("a=%d", x)[0]
	buf := []byte{1, 2, 0, 0}
	fmt.Printf("ch=%d u32=%d\n", ch, binary.LittleEndian.Uint32(buf))

	{
		fmt := fmt.Sprintf("self=%d", x)
		println(fmt)
	}
	{
		fmt.Println("before")
		fmt := localFmt{}
		fmt.Println("after")
	}
}
`
		fset, files := parseTestFiles(t, map[string]string{"main.go": src})
		mainNode := &packages.GraphNode{
			ID:      "example.com/app",
			PkgPath: "example.com/app",
			GoFiles: []string{"main.go"},
			Imports: []string{"encoding/binary", "fmt"},
		}
		g := &packages.Graph{
			Roots: []*packages.GraphNode{mainNode},
			Nodes: map[string]*packages.GraphNode{
				mainNode.ID:       mainNode,
				"encoding/binary": {ID: "encoding/binary", PkgPath: "encoding/binary", Imports: []string{"reflect"}},
				"fmt":             {ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect", "os"}},
				"reflect":         {ID: "reflect", PkgPath: "reflect"},
				"os":              {ID: "os", PkgPath: "os"},
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if !slices.Equal(res.PrunedImports, []string{"encoding/binary", "fmt"}) {
			t.Fatalf("PrunedImports = %v, want [encoding/binary fmt]", res.PrunedImports)
		}
		if res.Stats.PackagesPruned != 4 {
			t.Fatalf("PackagesPruned = %d, want 4", res.Stats.PackagesPruned)
		}
		typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, false)

		wantOut := runGoProgram(t, map[string][]byte{"main.go": []byte(src)})
		gotOut := runGoProgram(t, res.Overlays)
		if gotOut != wantOut {
			t.Fatalf("output mismatch:\n--- got ---\n%s\n--- want ---\n%s", gotOut, wantOut)
		}
	})

	t.Run("Target32BitUntypedIntRangeGuard", func(t *testing.T) {
		const src = `package main
import "fmt"
const huge = 1 << 40
func main() {
	fmt.Printf("%d\n", huge)
}
`
		spec32, err := target.Resolve("linux", "386", "")
		if err != nil {
			t.Fatalf("target.Resolve 386: %v", err)
		}
		spec64, err := target.Resolve("linux", "amd64", "")
		if err != nil {
			t.Fatalf("target.Resolve amd64: %v", err)
		}

		fset32, files32 := parseTestFiles(t, map[string]string{"main.go": src})
		res32, err := AnalyzeAndRewrite(fset32, nil, "example.com/app", files32, DefaultOptions(spec32))
		if err != nil {
			t.Fatalf("32-bit AnalyzeAndRewrite failed: %v", err)
		}
		if res32.Stats.FmtCallsRewritten != 0 {
			t.Fatalf("expected 32-bit target to refuse untyped int > int32, got %d rewrites", res32.Stats.FmtCallsRewritten)
		}

		fset64, files64 := parseTestFiles(t, map[string]string{"main.go": src})
		res64, err := AnalyzeAndRewrite(fset64, nil, "example.com/app", files64, DefaultOptions(spec64))
		if err != nil {
			t.Fatalf("64-bit AnalyzeAndRewrite failed: %v", err)
		}
		if res64.Stats.FmtCallsRewritten != 1 {
			t.Fatalf("expected 64-bit target to rewrite untyped int fitting int64, got %d rewrites", res64.Stats.FmtCallsRewritten)
		}
	})

	t.Run("DisabledOptionsAndEmptyFiles", func(t *testing.T) {
		resEmpty, err := AnalyzeAndRewrite(nil, nil, "example.com/empty", nil, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("empty AnalyzeAndRewrite failed: %v", err)
		}
		if resEmpty.Changed() || resEmpty.PrunedGraph != nil {
			t.Fatalf("unexpected non-empty result: %+v", resEmpty)
		}

		fset, files := parseTestFiles(t, map[string]string{"main.go": "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n"})
		g := makeFmtStdGraph([]string{"fmt"})
		resOff, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, Options{})
		if err != nil {
			t.Fatalf("disabled AnalyzeAndRewrite failed: %v", err)
		}
		if resOff.Changed() || resOff.PrunedGraph != g {
			t.Fatal("expected Options{} to preserve original graph with zero changes")
		}
	})
}

func TestDeterminismImmutabilityAndMaxRewrites(t *testing.T) {
	const src = `package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

type Point struct {
	X int ` + "`json:\"x\"`" + `
	Y int ` + "`json:\"y\"`" + `
}

func main() {
	fmt.Println("hello")
	fmt.Printf("rev=%d\n", 1)
	b := []byte{1, 0, 0, 0}
	v := binary.LittleEndian.Uint32(b)
	data, _ := json.Marshal(Point{X: 1, Y: 2})
	println(v, len(data))
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	origFormatted := formatASTFile(t, fset, files[0])
	origImportCount := len(files[0].Imports)

	mainNode := &packages.GraphNode{
		ID:      "example.com/app",
		PkgPath: "example.com/app",
		GoFiles: []string{"main.go"},
		Imports: []string{"encoding/binary", "encoding/json", "fmt"},
	}
	g := &packages.Graph{
		Roots: []*packages.GraphNode{mainNode},
		Nodes: map[string]*packages.GraphNode{
			mainNode.ID:       mainNode,
			"encoding/binary": {ID: "encoding/binary", PkgPath: "encoding/binary", Imports: []string{"reflect"}},
			"encoding/json":   {ID: "encoding/json", PkgPath: "encoding/json", Imports: []string{"reflect"}},
			"fmt":             {ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect", "os"}},
			"reflect":         {ID: "reflect", PkgPath: "reflect"},
			"os":              {ID: "os", PkgPath: "os"},
		},
	}

	opts := DefaultOptions(&target.Spec{Name: "linux-amd64", GOOS: "linux", GOARCH: "amd64"})
	first, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, opts)
	if err != nil {
		t.Fatalf("first AnalyzeAndRewrite failed: %v", err)
	}

	// Immutability check: caller AST and Graph must remain completely unchanged.
	if got := formatASTFile(t, fset, files[0]); got != origFormatted {
		t.Fatalf("caller AST was mutated:\n--- got ---\n%s\n--- want ---\n%s", got, origFormatted)
	}
	if len(files[0].Imports) != origImportCount {
		t.Fatalf("caller file Imports mutated: got %d, want %d", len(files[0].Imports), origImportCount)
	}
	if !slices.Equal(g.Node("example.com/app").Imports, []string{"encoding/binary", "encoding/json", "fmt"}) {
		t.Fatalf("caller Graph imports mutated: %v", g.Node("example.com/app").Imports)
	}
	if g.Node("example.com/app").SourceOverlay != nil {
		t.Fatal("caller Graph SourceOverlay mutated")
	}

	// Determinism check: repeated runs yield bit-for-bit identical SpecHash and overlays.
	for run := 0; run < 5; run++ {
		next, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, opts)
		if err != nil {
			t.Fatalf("run %d AnalyzeAndRewrite failed: %v", run, err)
		}
		if next.SpecHash != first.SpecHash {
			t.Fatalf("run %d SpecHash mismatch: %x != %x", run, next.SpecHash, first.SpecHash)
		}
		if next.Stats != first.Stats {
			t.Fatalf("run %d Stats mismatch: %+v != %+v", run, next.Stats, first.Stats)
		}
		if !slices.Equal(next.PrunedImports, first.PrunedImports) {
			t.Fatalf("run %d PrunedImports mismatch: %v != %v", run, next.PrunedImports, first.PrunedImports)
		}
		for k, v := range first.Overlays {
			if !bytes.Equal(next.Overlays[k], v) {
				t.Fatalf("run %d overlay %q differed", run, k)
			}
		}
	}

	// Changing options must change SpecHash.
	altOpts := DefaultOptions(&target.Spec{Name: "darwin-arm64", GOOS: "darwin", GOARCH: "arm64"})
	alt, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, altOpts)
	if err != nil {
		t.Fatalf("alt AnalyzeAndRewrite failed: %v", err)
	}
	if alt.SpecHash == first.SpecHash {
		t.Fatal("SpecHash did not change when Target changed")
	}

	// MaxRewrites cap: rewriting only 1 of 2 fmt calls must keep fmt unpruned.
	cappedOpts := Options{EnableFmt: true, MaxRewrites: 1}
	capped, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, cappedOpts)
	if err != nil {
		t.Fatalf("capped AnalyzeAndRewrite failed: %v", err)
	}
	if capped.Stats.TotalRewrites() != 1 || capped.Stats.FmtCallsRewritten != 1 {
		t.Fatalf("capped Stats = %+v, want 1 fmt rewrite", capped.Stats)
	}
	if len(capped.PrunedImports) != 0 {
		t.Fatalf("capped PrunedImports = %v, want empty (second fmt call remains)", capped.PrunedImports)
	}
	if capped.PrunedGraph.Node("fmt") == nil {
		t.Fatal("capped PrunedGraph unexpectedly dropped fmt")
	}
	typeCheckFiles(t, "example.com/app", capped.FileSet, capped.Files, true)
}
