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
	"sync"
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

type allowlistImporter struct {
	allowed map[string]bool
	base    gotypes.Importer
}

func (a allowlistImporter) Import(path string) (*gotypes.Package, error) {
	if !a.allowed[path] {
		return nil, fmt.Errorf("unexpected import %q in restricted type-check", path)
	}
	if path == "unsafe" {
		return gotypes.Unsafe, nil
	}
	return a.base.Import(path)
}

func typeCheckFiles(t *testing.T, pkgPath string, fset *token.FileSet, files []*ast.File, allowedImports ...string) {
	t.Helper()
	var imp gotypes.Importer
	if len(allowedImports) == 1 && allowedImports[0] == "*" {
		imp = importer.Default()
	} else {
		allow := make(map[string]bool, len(allowedImports))
		for _, p := range allowedImports {
			allow[p] = true
		}
		imp = allowlistImporter{allowed: allow, base: importer.Default()}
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

func execGoProgram(dir string, files map[string][]byte) (stdout, stderr string, err error) {
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/spectest\n\ngo 1.24\n"), 0o644); err != nil {
		return "", "", fmt.Errorf("write go.mod: %w", err)
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.Base(name))
		if err := os.WriteFile(p, content, 0o644); err != nil {
			return "", "", fmt.Errorf("write %s: %w", p, err)
		}
	}
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return outBuf.String(), errBuf.String(), fmt.Errorf("go run failed: %w\n--- stdout ---\n%s\n--- stderr ---\n%s", err, outBuf.String(), errBuf.String())
	}
	return outBuf.String(), errBuf.String(), nil
}

func runGoProgramPair(t *testing.T, origFiles, specFiles map[string][]byte) (wantOut, wantErr, gotOut, gotErr string) {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess go run unavailable under wasm")
	}
	origDir := t.TempDir()
	specDir := t.TempDir()
	var errOrig, errSpec error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		wantOut, wantErr, errOrig = execGoProgram(origDir, origFiles)
	}()
	go func() {
		defer wg.Done()
		gotOut, gotErr, errSpec = execGoProgram(specDir, specFiles)
	}()
	wg.Wait()
	if errOrig != nil {
		t.Fatalf("orig %v", errOrig)
	}
	if errSpec != nil {
		t.Fatalf("spec %v", errSpec)
	}
	return wantOut, wantErr, gotOut, gotErr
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
		fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect", "os"}}
		reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}
		osNode := &packages.GraphNode{ID: "os", PkgPath: "os"}

		g := &packages.Graph{
			Roots: []*packages.GraphNode{mainNode},
			Nodes: map[string]*packages.GraphNode{
				mainNode.ID:    mainNode,
				sideNode.ID:    sideNode,
				fmtNode.ID:     fmtNode,
				reflectNode.ID: reflectNode,
				osNode.ID:      osNode,
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if res.PrunedGraph.Node("fmt") != nil || res.PrunedGraph.Node("reflect") != nil {
			t.Fatal("expected dead fmt and reflect to be pruned")
		}
		if res.PrunedGraph.Node("example.com/side") == nil || res.PrunedGraph.Node("os") == nil {
			t.Fatal("side-effect import or os was dropped")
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
		fmtNode := &packages.GraphNode{ID: "fmt", PkgPath: "fmt", Imports: []string{"reflect", "os"}}
		reflectNode := &packages.GraphNode{ID: "reflect", PkgPath: "reflect"}
		osNode := &packages.GraphNode{ID: "os", PkgPath: "os"}

		g := &packages.Graph{
			Roots: []*packages.GraphNode{appNode, testRoot},
			Nodes: map[string]*packages.GraphNode{
				appNode.ID:     appNode,
				testRoot.ID:    testRoot,
				sideNode.ID:    sideNode,
				fmtNode.ID:     fmtNode,
				reflectNode.ID: reflectNode,
				osNode.ID:      osNode,
			},
		}

		res, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("AnalyzeAndRewrite failed: %v", err)
		}
		if res.PrunedGraph.Node("fmt") == nil || res.PrunedGraph.Node("reflect") == nil || res.PrunedGraph.Node("os") == nil {
			t.Fatal("multi-root graph dropped fmt or its dependencies still imported by test root")
		}
		if res.Stats.PackagesPruned != 0 {
			t.Fatalf("PackagesPruned = %d, want 0", res.Stats.PackagesPruned)
		}
	})
}

func TestEdgeCasesPrecedenceShadowingNestingAnd32Bit(t *testing.T) {
	t.Parallel()
	t.Run("PrecedenceSelfShadowAndNestedBinaryFmt", func(t *testing.T) {
		t.Parallel()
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
		if res.Stats.PackagesPruned != 3 {
			t.Fatalf("PackagesPruned = %d, want 3 (encoding/binary, fmt, reflect)", res.Stats.PackagesPruned)
		}
		if res.PrunedGraph.Node("os") == nil {
			t.Fatal("expected os node preserved for fmt.Print* stdout writes")
		}
		typeCheckFiles(t, "example.com/app", res.FileSet, res.Files, "os")

		wantOut, wantErr, gotOut, gotErr := runGoProgramPair(t, map[string][]byte{"main.go": []byte(src)}, res.Overlays)
		if gotOut != wantOut || gotErr != wantErr {
			t.Fatalf("output mismatch:\ngot stdout=%q stderr=%q\nwant stdout=%q stderr=%q", gotOut, gotErr, wantOut, wantErr)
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

	t.Run("NoOpFastPathAndDisabledOptions", func(t *testing.T) {
		resEmpty, err := AnalyzeAndRewrite(nil, nil, "example.com/empty", nil, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("empty AnalyzeAndRewrite failed: %v", err)
		}
		if resEmpty.Changed() || resEmpty.PrunedGraph != nil {
			t.Fatalf("unexpected non-empty result: %+v", resEmpty)
		}

		// No enabled target package imported -> zero-clone fast path.
		fsetNoTarget, filesNoTarget := parseTestFiles(t, map[string]string{
			"main.go": "package main\nimport \"strings\"\nfunc main() { _ = strings.TrimSpace(\" hi \") }\n",
		})
		gNoTarget := &packages.Graph{
			Roots: []*packages.GraphNode{{ID: "example.com/app", PkgPath: "example.com/app", Imports: []string{"strings"}}},
			Nodes: map[string]*packages.GraphNode{
				"example.com/app": {ID: "example.com/app", PkgPath: "example.com/app", Imports: []string{"strings"}},
				"strings":         {ID: "strings", PkgPath: "strings"},
			},
		}
		resFast, err := AnalyzeAndRewrite(fsetNoTarget, gNoTarget, "example.com/app", filesNoTarget, DefaultOptions(nil))
		if err != nil {
			t.Fatalf("fast-path AnalyzeAndRewrite failed: %v", err)
		}
		if resFast.Changed() || resFast.PrunedGraph != gNoTarget || len(resFast.Overlays) != 0 {
			t.Fatalf("expected untouched fast-path result, got changed=%v overlays=%d", resFast.Changed(), len(resFast.Overlays))
		}
		if len(resFast.Files) != 1 || resFast.Files[0] != filesNoTarget[0] {
			t.Fatal("expected no-op fast path to avoid unnecessary clone/reparse")
		}

		fset, files := parseTestFiles(t, map[string]string{"main.go": "package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"hi\") }\n"})
		g := makeFmtStdGraph([]string{"fmt"})
		resOff, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, Options{})
		if err != nil {
			t.Fatalf("disabled AnalyzeAndRewrite failed: %v", err)
		}
		if resOff.Changed() || resOff.PrunedGraph != g || len(resOff.Overlays) != 0 {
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

	// Changing options (Target or DirectStdout) must change SpecHash.
	altOpts := DefaultOptions(&target.Spec{Name: "darwin-arm64", GOOS: "darwin", GOARCH: "arm64"})
	alt, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, altOpts)
	if err != nil {
		t.Fatalf("alt AnalyzeAndRewrite failed: %v", err)
	}
	if alt.SpecHash == first.SpecHash {
		t.Fatal("SpecHash did not change when Target changed")
	}
	directOpts := opts
	directOpts.DirectStdout = true
	directRes, err := AnalyzeAndRewrite(fset, g, "example.com/app", files, directOpts)
	if err != nil {
		t.Fatalf("directOpts AnalyzeAndRewrite failed: %v", err)
	}
	if directRes.SpecHash == first.SpecHash {
		t.Fatal("SpecHash did not change when DirectStdout changed")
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
	typeCheckFiles(t, "example.com/app", capped.FileSet, capped.Files, "*")
}
