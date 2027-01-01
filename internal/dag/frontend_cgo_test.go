package dag

import (
	"context"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// A C struct adds a synthetic import of structs.HostLayout. It is absent from
// the source graph and must travel with the generated file to the frontend.
func TestFrontendGeneratedCGoInputs(t *testing.T) {
	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/cgoexample\n\ngo 1.24\n")
	writeUnitFile(t, dir, "main.go", `package main
/* typedef struct { int value; } Box; */
import "C"
func main() {
	b := C.Box{value: 42}
	println(b.value)
}
`)
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDriver(DriverConfig{Backend: &stubUnitBackend{}, CacheDir: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	// The self-contained typedef needs neither header probing nor a linker.
	cfg := build.Config{Dir: dir, Target: spec, Toolchain: &toolchain.Set{Native: &toolchain.NativeToolchain{}}}
	prep, err := d.prepareFrontendAndIPA(t.Context(), cfg, []string{"."}, d.diskCache, d.newSessionScheduler(1), new(BuildMetrics), nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := prep.l2ByPkg["main"]
	if entry == nil || entry.cgoMeta == nil || !entry.pkg.Func("main.main").IsDefined() {
		t.Fatal("expected a compiled entry with CGo metadata")
	}
}

func TestGeneratedImportsRetainGraphExports(t *testing.T) {
	g := &gorootSourceImporter{
		exports: map[string][]byte{"base": []byte("fallback"), "new": []byte("new"), "dep": []byte("dep"), "unrelated": []byte("other")},
		deps:    map[string][]string{"new": {"base", "dep"}},
	}
	req := &compiler.CompileRequest{DepExports: map[string][]byte{"base": []byte("overlay")}}
	if err := g.addGeneratedImports(req, "gen.go", []byte("package p\nimport (\"new\"; \"unsafe\")\n"), nil); err != nil {
		t.Fatal(err)
	}
	if len(req.DepExports) != 3 || string(req.DepExports["base"]) != "overlay" || string(req.DepExports["dep"]) != "dep" || string(req.DepExports["new"]) != "new" {
		t.Fatalf("wrong transitive exports: %q", req.DepExports)
	}
	if err := g.addGeneratedImports(req, "bad.go", []byte("package p\nimport \"missing\""), nil); err == nil {
		t.Fatal("accepted unavailable synthetic import")
	}
}

func TestFrontendCGoDirectiveDiagnostics(t *testing.T) {
	// Reject invalid directives before removing the C preamble or sending
	// the remaining files through the frontend for a second parse.
	req := &compiler.CompileRequest{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, PkgPath: "p",
		Files: []compiler.SourceFile{
			{Name: "c.go", Data: []byte("package p\n// #cgo\nimport \"C\"\n")},
			{Name: "p.go", Data: []byte("package p\n//go:norace\nvar x int\n")},
		},
	}
	cfg := build.Config{Toolchain: &toolchain.Set{Native: &toolchain.NativeToolchain{Clang: "unused"}}}
	_, ds, _, err := new(Driver).runStage15CGo(t.Context(), cfg, nil, nil, &packages.GraphNode{Name: "p"}, [32]byte{}, nil, nil, req, nil, 0)
	if err == nil || len(ds) != 2 || ds[0].Code != "LLGO0110" || ds[1].Code != "LLGO0102" {
		t.Fatalf("CGo directive diagnostics: %v (%v)", ds, err)
	}
}

func TestFrontendCGoRewrittenImports(t *testing.T) {
	pf, err := parser.ParseFile(token.NewFileSet(), "c.go", []byte("package p\nimport (\"C\"; \"old\")\n"), "linux", "amd64", directive.ScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	g := &gorootSourceImporter{exports: map[string][]byte{"new": []byte("added")}}
	req := new(compiler.CompileRequest)
	req.SetDepExportLookup([]string{"vendor/old"}, func(string) ([]byte, bool) {
		t.Fatal("eagerly read a source import")
		return nil, false
	})
	// A rewrite can add imports even without a separate generated file.
	res := &cgo.Result{RewrittenFiles: []cgo.GeneratedFile{
		{Filename: "c.go", Content: []byte("package p\nimport (\"old\"; \"new\"; \"unsafe\")\n")},
	}}
	if err := g.addCGoImports(req, []*parser.ParsedFile{pf}, res); err != nil {
		t.Fatal(err)
	}
	if len(req.DepExports) != 1 || string(req.DepExports["new"]) != "added" {
		t.Fatalf("wrong synthetic exports: %q", req.DepExports)
	}
}

func TestFrontendCGoEmptySource(t *testing.T) {
	dir := t.TempDir()
	writeUnitFile(t, dir, "p.go", "package p\n")
	req := &compiler.CompileRequest{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, PkgPath: "p",
		Files: []compiler.SourceFile{{Name: filepath.Join(dir, "p.go")}},
	}
	_, _, _, err := new(Driver).runStage15CGo(t.Context(), build.Config{}, nil, nil, &packages.GraphNode{}, [32]byte{}, nil, nil, req, nil, 0)
	if err == nil || !strings.Contains(err.Error(), "expected 'package'") {
		t.Fatalf("CGo should parse the empty request, got %v", err)
	}
}

type timedFrontend struct {
	compiler.Local
	start time.Time
}

func (c *timedFrontend) CompilePackage(ctx context.Context, req *compiler.CompileRequest) (*compiler.CompileResult, error) {
	out, err := c.Local.CompilePackage(ctx, req)
	if err == nil {
		out.Start = c.start
		out.ParseTypeTime = 2 * time.Millisecond
		out.GoIRTime = 3 * time.Millisecond
	}
	return out, err
}

func TestFrontendFlagOnlyAndTimings(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	node := &packages.GraphNode{PkgPath: "p", Name: "p", Dir: dir, GoFiles: []string{path}}
	cfg := build.Config{Toolchain: &toolchain.Set{Native: &toolchain.NativeToolchain{Clang: "unused"}}}
	for _, tc := range []struct {
		src      string
		wantMeta bool
	}{
		{"//go:cgo_ldflag\t\"-lm\"", true},
		{"const X = \"//go:cgo_ldflag\"\n// Not a directive: cgo_ldflag", false},
	} {
		src := "// Code generated by cmd/cgo; DO NOT EDIT.\npackage p\n" + tc.src + "\n"
		overlay := map[string][]byte{path: []byte(src)}
		trace := newTraceRecorder(true)
		drv := &Driver{compiler: &timedFrontend{start: trace.origin.Add(5 * time.Millisecond)}}
		_, l2, _, timing, err := drv.compileStage12Package(t.Context(), cfg, spec, nil, nil, nil, nil, overlay, newOverlayIndex(overlay), node, "p", [32]byte{}, [32]byte{}, int64(len(src)), depExportLookup{}, nil, trace, 0)
		if err != nil {
			t.Fatal(err)
		}
		if (l2.cgoMeta != nil) != tc.wantMeta || tc.wantMeta && !slices.Equal(l2.cgoMeta.ldFlags, []string{"-lm"}) {
			t.Fatalf("%s: wrong CGo metadata %+v", tc.src, l2.cgoMeta)
		}
		if timing.parseType != 2*time.Millisecond || timing.goir != 3*time.Millisecond {
			t.Fatalf("wrong frontend timings %+v", timing)
		}
		if len(trace.events) < 2 {
			t.Fatalf("missing trace events: %+v", trace.events)
		}
		spans := trace.events[len(trace.events)-2:]
		if spans[0].TS != 5000 || spans[0].Dur != 2000 || spans[1].TS != 7000 || spans[1].Dur != 3000 {
			t.Fatalf("wrong compiler spans: %+v", spans)
		}
	}
}
