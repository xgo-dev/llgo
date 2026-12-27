package specialize

import (
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/packages"
)

func TestFmtLiteralAndPrimitiveSpecialization(t *testing.T) {
	t.Parallel()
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
	if res.Stats.PackagesPruned != 3 {
		t.Fatalf("PackagesPruned = %d, want 3 (fmt, reflect, strconv)", res.Stats.PackagesPruned)
	}
	for _, dead := range []string{"fmt", "reflect", "strconv"} {
		if res.PrunedGraph.Node(dead) != nil {
			t.Errorf("PrunedGraph unexpectedly retained %q", dead)
		}
	}
	for _, kept := range []string{"example.com/app", "os", "io", "runtime"} {
		if res.PrunedGraph.Node(kept) == nil {
			t.Fatalf("PrunedGraph dropped required node %q", kept)
		}
	}
	if strings.Contains(string(res.Overlays["main.go"]), `"fmt"`) {
		t.Fatalf("rewritten main.go still contains fmt import:\n%s", string(res.Overlays["main.go"]))
	}

	// Verify rewritten package type-checks with ONLY "os" imported (no fmt/reflect/strconv).
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "os")

	// Verify original and specialized programs produce identical stdout and empty stderr.
	wantOut, wantErr, gotOut, gotErr := runGoProgramPair(t, map[string][]byte{"main.go": []byte(src)}, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr || gotErr != "" {
		t.Fatalf("stream mismatch:\n--- got stdout ---\n%s\n--- want stdout ---\n%s\n--- got stderr ---\n%s\n--- want stderr ---\n%s",
			gotOut, wantOut, gotErr, wantErr)
	}
}

func TestFmtSprintOnlyPrunesOS(t *testing.T) {
	const src = `package main

import "fmt"

func formatMsg(name string, n int, ok bool) string {
	return fmt.Sprintf("name=%s n=%d ok=%t", name, n, ok) + "|" + fmt.Sprint("x", 1, true)
}

func main() {
	_ = formatMsg("llgo", 7, true)
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeFmtStdGraph([]string{"fmt", "runtime"})

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if res.Stats.FmtCallsRewritten != 2 {
		t.Fatalf("FmtCallsRewritten = %d, want 2", res.Stats.FmtCallsRewritten)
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
	// Sprint-only specialization needs zero imports (not even os).
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files)
}

func TestFmtStdoutReassignAndWriteErrorParity(t *testing.T) {
	t.Parallel()
	const src = `package main

import (
	"fmt"
	"io"
	"os"
)

func main() {
	// 1. Default stdout write.
	fmt.Println("direct-stdout")

	// 2. Reassigned os.Stdout must capture specialized fmt.Print* output.
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	os.Stdout = w
	n1, err1 := fmt.Println("redirected")
	n2, err2 := fmt.Printf("rev=%d\n", 7)
	_ = w.Close()
	captured, readErr := io.ReadAll(r)
	_ = r.Close()
	os.Stdout = orig
	if readErr != nil || err1 != nil || err2 != nil {
		panic("unexpected pipe error")
	}
	fmt.Printf("captured=%s n1=%d n2=%d\n", string(captured), n1, n2)

	// 3. Closed os.Stdout must return a non-nil write error and 0 bytes.
	r2, w2, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	_ = r2.Close()
	_ = w2.Close()
	os.Stdout = w2
	n3, err3 := fmt.Println("must-fail")
	os.Stdout = orig
	fmt.Printf("closed n=%d hasErr=%t\n", n3, err3 != nil)
}
`
	fset, files := parseTestFiles(t, map[string]string{"main.go": src})
	g := makeFmtStdGraph([]string{"fmt", "io", "os", "runtime"})

	res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
	if err != nil {
		t.Fatalf("AnalyzeAndRewrite failed: %v", err)
	}
	if !slices.Equal(res.PrunedImports, []string{"fmt"}) {
		t.Fatalf("PrunedImports = %v, want [fmt]", res.PrunedImports)
	}
	if res.PrunedGraph.Node("fmt") != nil || res.PrunedGraph.Node("reflect") != nil || res.PrunedGraph.Node("strconv") != nil {
		t.Fatal("expected fmt, reflect, and strconv to be pruned")
	}
	if res.PrunedGraph.Node("os") == nil {
		t.Fatal("expected os to be preserved")
	}
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "io", "os")

	wantOut, wantErr, gotOut, gotErr := runGoProgramPair(t, map[string][]byte{"main.go": []byte(src)}, res.Overlays)
	if gotOut != wantOut || gotErr != wantErr || gotErr != "" {
		t.Fatalf("stdout/error parity mismatch:\n--- got stdout ---\n%s\n--- want stdout ---\n%s\n--- got stderr ---\n%s\n--- want stderr ---\n%s",
			gotOut, wantOut, gotErr, wantErr)
	}
	if !strings.Contains(gotOut, "captured=redirected\nrev=7\n n1=11 n2=6\n") || !strings.Contains(gotOut, "closed n=0 hasErr=true\n") {
		t.Fatalf("unexpected stdout content:\n%s", gotOut)
	}
}

func TestFmtDirectStdoutOptIn(t *testing.T) {
	t.Run("DiscardedCallsNoOSPrunesAll", func(t *testing.T) {
		const src = `package main

import "fmt"

func main() {
	fmt.Println("hello")
	fmt.Printf("rev=%d\n", 1)
	defer fmt.Println("done")
}
`
		fset, files := parseTestFiles(t, map[string]string{"main.go": src})
		g := makeFmtStdGraph([]string{"fmt", "runtime"})
		opts := DefaultOptions(nil)
		opts.DirectStdout = true

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, opts)
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if res.Stats.FmtCallsRewritten != 3 {
			t.Fatalf("FmtCallsRewritten = %d, want 3", res.Stats.FmtCallsRewritten)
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
		helperSrc := string(res.Overlays["zz_llgo_specialize_gen.go"])
		if !strings.Contains(helperSrc, "//go:linkname __llgo_spec_stdout_write runtime.writeStdout") {
			t.Fatalf("expected runtime.writeStdout linkname in helper:\n%s", helperSrc)
		}
		if strings.Contains(helperSrc, `"os"`) {
			t.Fatalf("DirectStdout helper unexpectedly imported os:\n%s", helperSrc)
		}
		// Only _ "unsafe" (for //go:linkname) remains; no fmt/os/reflect/strconv.
		typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "unsafe")
	})

	t.Run("ValueReturnFallsBackToOS", func(t *testing.T) {
		const src = `package main

import "fmt"

func main() {
	n, err := fmt.Println("counted")
	_, _ = n, err
}
`
		fset, files := parseTestFiles(t, map[string]string{"main.go": src})
		g := makeFmtStdGraph([]string{"fmt", "runtime"})
		opts := DefaultOptions(nil)
		opts.DirectStdout = true

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, opts)
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		helperSrc := string(res.Overlays["zz_llgo_specialize_gen.go"])
		if strings.Contains(helperSrc, "runtime.writeStdout") {
			t.Fatalf("value-returning fmt.Println must not use runtime.writeStdout:\n%s", helperSrc)
		}
		if !strings.Contains(helperSrc, "__llgo_spec_os.Stdout.WriteString") {
			t.Fatalf("expected os.Stdout.WriteString fallback:\n%s", helperSrc)
		}
		if res.PrunedGraph.Node("os") == nil {
			t.Fatal("expected os node to remain in PrunedGraph")
		}
		typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "os")
	})

	t.Run("NonFmtImportsOSBlocksDirectStdout", func(t *testing.T) {
		const src = `package main

import "fmt"

func main() {
	fmt.Println("hello")
}
`
		fset, files := parseTestFiles(t, map[string]string{"main.go": src})
		g := makeFmtStdGraph([]string{"example.com/dep", "fmt", "runtime"})
		dep := &packages.GraphNode{ID: "example.com/dep", PkgPath: "example.com/dep", Imports: []string{"os"}}
		g.Nodes[dep.ID] = dep
		opts := DefaultOptions(nil)
		opts.DirectStdout = true

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, opts)
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		helperSrc := string(res.Overlays["zz_llgo_specialize_gen.go"])
		if strings.Contains(helperSrc, "runtime.writeStdout") {
			t.Fatalf("non-fmt os importer must block runtime.writeStdout:\n%s", helperSrc)
		}
		if !strings.Contains(helperSrc, "__llgo_spec_os.Stdout.WriteString") {
			t.Fatalf("expected os.Stdout.WriteString fallback:\n%s", helperSrc)
		}
		typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "os")
	})

	t.Run("DefaultModeWithoutOSInGraphFallsBack", func(t *testing.T) {
		const src = `package main

import "fmt"

func main() {
	fmt.Println("hello")
}
`
		fset, files := parseTestFiles(t, map[string]string{"main.go": src})
		mainNode := &packages.GraphNode{ID: "example.com/app", PkgPath: "example.com/app", GoFiles: []string{"main.go"}, Imports: []string{"fmt"}}
		fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect"}}
		reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}
		g := &packages.Graph{
			Roots: []*packages.GraphNode{mainNode},
			Nodes: map[string]*packages.GraphNode{
				mainNode.ID:    mainNode,
				fmtNode.ID:     fmtNode,
				reflectNode.ID: reflectNode,
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if res.Stats.FmtCallsRewritten != 0 || res.Changed() {
			t.Fatalf("expected fallback when os is absent from graph, got stats=%+v", res.Stats)
		}
		if res.PrunedGraph != g {
			t.Fatal("expected original graph on fallback")
		}
	})
}

func TestFmtNegativeSafety(t *testing.T) {
	t.Parallel()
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
			name: "ShadowedBuiltinError",
			src: `package main
import "fmt"
type error int
func main() {
	var _ error = 1
	fmt.Println("hello")
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "ShadowedBuiltinLenBlocksIntUintHelpers",
			src: `package main
import "fmt"
func len(x int) int { return x }
func main() {
	n := 42
	u := uint64(99)
	_ = len(n)
	fmt.Printf("%d\n", n)
	fmt.Printf("%d\n", u)
	_ = fmt.Sprintf("%d", n)
	_ = fmt.Sprintf("%d", u)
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
			name: "DiscardedSprintExprStmtNotRewritten",
			src: `package main
import "fmt"
func main() {
	fmt.Sprintf("x = %d", 1)
	fmt.Sprint("a", 1)
	fmt.Sprintln("b", 2)
}
`,
			wantRewrites:    0,
			wantKeepFmtNode: true,
		},
		{
			name: "MixedDiscardedSprintAndPrintlnCompiles",
			src: `package main
import "fmt"
func main() {
	fmt.Sprintf("x = %d", 1)
	fmt.Println("ok")
}
`,
			wantRewrites:    1,
			wantPruned:      nil,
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
			t.Parallel()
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
				typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "*")
			}
			if tc.name == "DiscardedSprintExprStmtNotRewritten" || tc.name == "MixedDiscardedSprintAndPrintlnCompiles" || tc.name == "ShadowedBuiltinLenBlocksIntUintHelpers" {
				wantOut, wantErr, gotOut, gotErr := runGoProgramPair(t, map[string][]byte{"main.go": []byte(tc.src)}, res.Overlays)
				if gotOut != wantOut || gotErr != wantErr {
					t.Fatalf("runtime mismatch:\ngot stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
				}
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
	typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "*")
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
