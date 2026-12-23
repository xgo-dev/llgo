package packages_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func hostGoToolchain(t *testing.T) *toolchain.GoToolchain {
	t.Helper()
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("filesystem package loader tests require native host")
	}
	tc, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	return tc
}

func TestLoadZeroSubprocessZeroLLVM(t *testing.T) {
	goTC := hostGoToolchain(t)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/zero\n\ngo 1.24\n",
		"main.go": `package main

import (
	"example.com/zero/dep"
)

func main() { _ = dep.Value }
`,
		"dep/dep.go": `package dep

const Value = 42
`,
	})

	// Clear PATH and poison LLVM env vars: proves LoadGraph and Load invoke
	// ZERO `go` subprocesses and perform ZERO LLVM/native probing.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GOWORK", "off")
	t.Setenv("LLGO_LLVM_CONFIG", "/nonexistent/llvm-config")
	t.Setenv("LLVM_CONFIG", "/nonexistent/llvm-config")

	cfg := &packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Mode:        packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedSyntax,
	}
	g, err := cfg.LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph on empty PATH failed: %v", err)
	}
	if len(g.Roots) != 1 || g.Roots[0].ID != "example.com/zero" {
		t.Fatalf("unexpected roots: %+v", g.Roots)
	}
	if !slices.Equal(g.Roots[0].Imports, []string{"example.com/zero/dep"}) {
		t.Fatalf("root imports = %v, want [example.com/zero/dep]", g.Roots[0].Imports)
	}

	order := g.TopologicalOrder()
	if len(order) != 2 || order[0].ID != "example.com/zero/dep" || order[1].ID != "example.com/zero" {
		t.Fatalf("TopologicalOrder = %v, want [dep, zero]", nodeIDs(order))
	}

	pkgs, err := cfg.Load(".")
	if err != nil {
		t.Fatalf("Load on empty PATH failed: %v", err)
	}
	if len(pkgs) != 1 || pkgs[0].Name != "main" || len(pkgs[0].Syntax) != 1 {
		t.Fatalf("unexpected Load result: %+v", pkgs)
	}
	if pkgs[0].Fset == nil || pkgs[0].Syntax[0].Name.Name != "main" {
		t.Fatalf("expected parsed AST for main package")
	}
}

func TestLoadGraphDifferentialAgainstGoList(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/diffapp\n\ngo 1.24\n\nreplace example.com/rep => ./repmod\n\nrequire example.com/rep v0.0.0\n",
		"main.go": `package main

import (
	_ "embed"
	"encoding/json"
	"fmt"

	"example.com/diffapp/internal/secret"
	"example.com/rep/helper"
)

//go:embed data/hello.txt
var hello string

func main() {
	b, _ := json.Marshal(hello)
	fmt.Println(string(b), secret.Code(), helper.Tag())
}
`,
		"data/hello.txt":            "hello\n",
		"internal/secret/secret.go": "package secret\nfunc Code() int { return 7 }\n",
		"repmod/go.mod":             "module example.com/rep\n\ngo 1.24\n",
		"repmod/helper/helper.go":   "package helper\nfunc Tag() string { return \"ok\" }\n",
		"ignored_plan9.go":          "package main\n// plan9-only file must be excluded on darwin/linux/windows\n",
		"tagged.go":                 "//go:build customtag\n\npackage main\nconst Custom = 1\n",
	})

	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{
		Dir:         dir,
		Target:      spec,
		GoToolchain: goTC,
		BuildTags:   []string{"customtag"},
	}
	g, err := cfg.LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph: %v", err)
	}

	// Run stock `go list -json -tags=customtag .` as the ground-truth oracle.
	cmd := exec.Command("go", "list", "-json", "-tags=customtag", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list failed: %v", err)
	}
	var want struct {
		ImportPath string
		Name       string
		GoFiles    []string
		Imports    []string
		EmbedFiles []string
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("decode go list: %v", err)
	}

	root := g.Node(want.ImportPath)
	if root == nil {
		t.Fatalf("missing root node %q", want.ImportPath)
	}
	if root.Name != want.Name {
		t.Errorf("Name = %q, want %q", root.Name, want.Name)
	}
	gotBaseFiles := make([]string, len(root.GoFiles))
	for i, f := range root.GoFiles {
		gotBaseFiles[i] = filepath.Base(f)
	}
	slices.Sort(want.GoFiles)
	if !slices.Equal(gotBaseFiles, want.GoFiles) {
		t.Errorf("GoFiles = %v, want %v", gotBaseFiles, want.GoFiles)
	}
	slices.Sort(want.Imports)
	if !slices.Equal(root.Imports, want.Imports) {
		t.Errorf("Imports = %v, want %v", root.Imports, want.Imports)
	}
	slices.Sort(want.EmbedFiles)
	if !slices.Equal(root.EmbedFiles, want.EmbedFiles) {
		t.Errorf("EmbedFiles = %v, want %v", root.EmbedFiles, want.EmbedFiles)
	}

	// Verify topological order puts every dependency before its importer.
	order := g.TopologicalOrder()
	pos := make(map[string]int, len(order))
	for i, n := range order {
		pos[n.ID] = i
	}
	if len(order) != len(g.Nodes) {
		t.Fatalf("TopologicalOrder returned %d nodes, want %d", len(order), len(g.Nodes))
	}
	for _, n := range order {
		for _, dep := range n.Imports {
			if pos[dep] >= pos[n.ID] {
				t.Errorf("topological violation: dep %q (%d) not before %q (%d)", dep, pos[dep], n.ID, pos[n.ID])
			}
		}
	}
}

func TestLoadGraphStdlibNetHTTPWithGOROOTVendor(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")

	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &packages.Config{
		Dir:         t.TempDir(),
		Target:      spec,
		GoToolchain: goTC,
	}
	g, err := cfg.LoadGraph("net/http")
	if err != nil {
		t.Fatalf("LoadGraph(net/http) failed (must resolve GOROOT/src/vendor): %v", err)
	}
	httpNode := g.Node("net/http")
	if httpNode == nil || !httpNode.IsStd() {
		t.Fatalf("expected stdlib net/http node, got %+v", httpNode)
	}
	// Verify GOROOT/src/vendor packages were resolved cleanly.
	foundVendor := false
	for id := range g.Nodes {
		if strings.HasPrefix(id, "vendor/golang.org/x/net/") {
			foundVendor = true
			break
		}
	}
	if !foundVendor {
		t.Fatalf("expected GOROOT/src/vendor/golang.org/x/net/* in net/http graph (got %d nodes)", len(g.Nodes))
	}
	// Cross-check net/http direct imports against `go list -json net/http`.
	cmd := exec.Command("go", "list", "-json", "net/http")
	cmd.Dir = cfg.Dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list net/http: %v", err)
	}
	var want struct {
		Imports []string
	}
	if err := json.Unmarshal(out, &want); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want.Imports)
	if !slices.Equal(httpNode.Imports, want.Imports) {
		t.Errorf("net/http imports mismatch:\ngot:  %v\nwant: %v", httpNode.Imports, want.Imports)
	}
}

func TestLoadGraphGoWorkAndVendorAndModCacheMVS(t *testing.T) {
	goTC := hostGoToolchain(t)

	t.Run("go.work", func(t *testing.T) {
		wsDir := t.TempDir()
		writeFiles(t, wsDir, map[string]string{
			"go.work":          "go 1.24\n\nuse (\n\t./app\n\t./lib\n)\n",
			"app/go.mod":       "module example.com/app\n\ngo 1.24\n",
			"app/main.go":      "package main\nimport \"example.com/lib/util\"\nfunc main() { _ = util.X }\n",
			"lib/go.mod":       "module example.com/lib\n\ngo 1.24\n",
			"lib/util/util.go": "package util\nconst X = 1\n",
		})
		t.Setenv("GOWORK", filepath.Join(wsDir, "go.work"))
		g, err := (&packages.Config{Dir: filepath.Join(wsDir, "app"), GoToolchain: goTC}).LoadGraph(".")
		if err != nil {
			t.Fatalf("LoadGraph with go.work failed: %v", err)
		}
		if g.Node("example.com/lib/util") == nil {
			t.Fatalf("expected go.work sibling module package in graph, got %v", nodeIDs(g.TopologicalOrder()))
		}
	})

	t.Run("vendor", func(t *testing.T) {
		t.Setenv("GOWORK", "off")
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"go.mod":  "module example.com/vapp\n\ngo 1.24\n\nrequire example.com/ext v1.0.0\n",
			"main.go": "package main\nimport \"example.com/ext/pkg\"\nfunc main() { _ = pkg.V }\n",
			"vendor/modules.txt": `# example.com/ext v1.0.0
## explicit; go 1.24
example.com/ext/pkg
`,
			"vendor/example.com/ext/pkg/pkg.go": "package pkg\nconst V = 9\n",
		})
		g, err := (&packages.Config{
			Dir:         dir,
			GoToolchain: goTC,
			ModMode:     "vendor",
		}).LoadGraph(".")
		if err != nil {
			t.Fatalf("LoadGraph -mod=vendor failed: %v", err)
		}
		ext := g.Node("example.com/ext/pkg")
		if ext == nil || !strings.Contains(ext.Dir, string(filepath.Separator)+"vendor"+string(filepath.Separator)) {
			t.Fatalf("expected vendored package, got %+v", ext)
		}
	})

	t.Run("GOMODCACHE_MVS_and_case_escape", func(t *testing.T) {
		t.Setenv("GOWORK", "off")
		modCache := t.TempDir()
		t.Setenv("GOMODCACHE", modCache)
		// Module path with uppercase letters exercises !a case escaping in GOMODCACHE.
		writeFiles(t, modCache, map[string]string{
			"example.com/!org/!mod!a@v1.2.0/go.mod": "module example.com/Org/ModA\n\ngo 1.24\n\nrequire example.com/modb v1.1.0\n",
			"example.com/!org/!mod!a@v1.2.0/a.go":   "package moda\nimport \"example.com/modb\"\nvar A = modb.V\n",
			"example.com/modb@v1.0.0/go.mod":        "module example.com/modb\n\ngo 1.24\n",
			"example.com/modb@v1.0.0/b.go":          "package modb\nconst V = 100\n",
			"example.com/modb@v1.1.0/go.mod":        "module example.com/modb\n\ngo 1.24\n",
			"example.com/modb@v1.1.0/b.go":          "package modb\nconst V = 110\n",
		})
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"go.mod":  "module example.com/consumer\n\ngo 1.24\n\nrequire (\n\texample.com/Org/ModA v1.2.0\n\texample.com/modb v1.0.0\n)\n",
			"main.go": "package main\nimport \"example.com/Org/ModA\"\nfunc main() { _ = moda.A }\n",
		})
		g, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph(".")
		if err != nil {
			t.Fatalf("LoadGraph GOMODCACHE MVS failed: %v", err)
		}
		modB := g.Node("example.com/modb")
		if modB == nil || !strings.HasSuffix(modB.Dir, "modb@v1.1.0") {
			t.Fatalf("expected MVS to select modb@v1.1.0, got %+v", modB)
		}
	})
}

func TestLoadGraphOverlayAndTestsAndMetadata(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/meta\n\ngo 1.24\n",
		"a.go": `package meta

import "C"

//go:cgo_import_dynamic _x509_fn _x509_fn "/System/Library/Frameworks/Security.framework/Versions/A/Security"
func A() int { return 1 }
`,
		"a_test.go":     "package meta\nimport \"testing\"\nfunc TestInternal(t *testing.T) {}\n",
		"a_ext_test.go": "package meta_test\nimport (\n\t\"testing\"\n\t\"example.com/meta\"\n)\nfunc TestExternal(t *testing.T) { _ = meta.A() }\n",
		"asm_amd64.s":   "GLOBL ·table(SB), $8\n",
		"asm_arm64.s":   "GLOBL ·table(SB), $8\n",
		"helper.c":      "int add(int a, int b) { return a + b; }\n",
		"helper.h":      "int add(int a, int b);\n",
		"extra.go":      "package meta\nfunc Extra() {}\n",
	})

	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Overlay adds a virtual file virtual.go importing subpkg and deletes extra.go.
	overlay := map[string][]byte{
		filepath.Join(dir, "extra.go"):    nil,
		filepath.Join(dir, "virtual.go"):  []byte("package meta\nimport \"example.com/meta/sub\"\nfunc V() int { return sub.X }\n"),
		filepath.Join(dir, "sub", "s.go"): []byte("package sub\nconst X = 5\n"),
	}

	cfg := &packages.Config{
		Dir:         dir,
		Target:      spec,
		GoToolchain: goTC,
		Overlay:     overlay,
		Tests:       true,
		Mode:        packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedSyntax,
	}
	g, err := cfg.LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph with overlay+tests: %v", err)
	}
	if len(g.Roots) != 2 {
		t.Fatalf("expected 2 test roots (internal + external), got %d: %v", len(g.Roots), nodeIDs(g.Roots))
	}

	base := g.Node("example.com/meta")
	if base == nil {
		t.Fatal("expected base non-test node example.com/meta")
	}
	if !base.HasImportC() {
		t.Error("expected HasImportC() == true")
	}
	if !base.HasPlan9Asm() || len(base.AsmFiles) != 1 || filepath.Base(base.AsmFiles[0]) != "asm_arm64.s" {
		t.Errorf("unexpected AsmFiles: %v", base.AsmFiles)
	}
	if !slices.Equal(base.AsmGlobalDefs, []string{"table"}) {
		t.Errorf("AsmGlobalDefs = %v, want [table]", base.AsmGlobalDefs)
	}
	if !base.HasNativeSources() || len(base.NativeFiles) != 1 || filepath.Base(base.NativeFiles[0]) != "helper.c" {
		t.Errorf("unexpected NativeFiles: %v", base.NativeFiles)
	}
	if len(base.HeaderFiles) != 1 || filepath.Base(base.HeaderFiles[0]) != "helper.h" {
		t.Errorf("unexpected HeaderFiles: %v", base.HeaderFiles)
	}
	if !slices.Equal(base.DarwinFramework, []string{"Security"}) {
		t.Errorf("DarwinFramework = %v, want [Security]", base.DarwinFramework)
	}
	if base.Scope() != directive.ScopeUser {
		t.Errorf("Scope = %v, want ScopeUser", base.Scope())
	}

	// Verify overlay added virtual.go, resolved virtual subpkg, and hid deleted extra.go.
	var bases []string
	for _, f := range base.GoFiles {
		bases = append(bases, filepath.Base(f))
	}
	if !slices.Contains(bases, "virtual.go") || slices.Contains(bases, "extra.go") {
		t.Errorf("overlay GoFiles mismatch: %v", bases)
	}
	if g.Node("example.com/meta/sub") == nil {
		t.Error("expected virtual overlay-only subpackage example.com/meta/sub")
	}

	// Verify Config.Load parses overlaid virtual.go cleanly.
	pkgs, err := cfg.Load(".")
	if err != nil {
		t.Fatalf("Load with overlay+tests: %v", err)
	}
	if len(pkgs) != 2 {
		t.Fatalf("expected 2 loaded test packages, got %d", len(pkgs))
	}
}

func TestLoadGraphRejectsIllegalInternalImport(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":               "module example.com/vis\n\ngo 1.24\n",
		"a/internal/priv/p.go": "package priv\nconst Secret = 1\n",
		"b/b.go":               "package b\nimport \"example.com/vis/a/internal/priv\"\nvar X = priv.Secret\n",
	})
	_, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph("./b")
	if err == nil || !strings.Contains(err.Error(), "internal package") {
		t.Fatalf("expected internal visibility error, got %v", err)
	}
}

func TestLoadGraphRejectsImportCycle(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/cyc\n\ngo 1.24\n",
		"a/a.go": "package a\nimport \"example.com/cyc/b\"\nvar X = b.Y\n",
		"b/b.go": "package b\nimport \"example.com/cyc/a\"\nvar Y = a.X\n",
	})
	_, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph("./a")
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected import cycle error, got %v", err)
	}
}

func TestLoadGraphRecursivePatternSkipsNestedModule(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":         "module example.com/root\n\ngo 1.24\n",
		"p1/p1.go":       "package p1\n",
		"nested/go.mod":  "module example.com/nested\n\ngo 1.24\n",
		"nested/n.go":    "package nested\n",
		"_ignored/x.go":  "package ignored\n",
		"testdata/td.go": "package td\n",
	})
	g, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph("./...")
	if err != nil {
		t.Fatalf("LoadGraph(./...): %v", err)
	}
	if len(g.Roots) != 1 || g.Roots[0].ID != "example.com/root/p1" {
		t.Fatalf("expected only [example.com/root/p1], got %v", nodeIDs(g.Roots))
	}
}

func TestLoadReturnsClearErrorForUnsupportedModes(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":  "module example.com/m\n\ngo 1.24\n",
		"main.go": "package main\nfunc main() {}\n",
	})
	for _, mode := range []packages.LoadMode{packages.NeedDirectives, packages.NeedTypes} {
		_, err := (&packages.Config{Dir: dir, GoToolchain: goTC, Mode: mode}).Load(".")
		if err == nil {
			t.Errorf("expected error for unsupported mode %v in PR-01", mode)
		}
	}
}

func TestLoadGraphRuntimeAndStdPatchScope(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	fmtFile := filepath.Join(goTC.GOROOT, "src", "fmt", "patch_virtual.go")
	g, err := (&packages.Config{
		Dir:         t.TempDir(),
		GoToolchain: goTC,
		Overlay: map[string][]byte{
			fmtFile: []byte("package fmt\nconst patchedMarker = 1\n"),
		},
	}).LoadGraph("fmt")
	if err != nil {
		t.Fatalf("LoadGraph(fmt) with stdlib overlay: %v", err)
	}
	if got := g.Node("fmt").Scope(); got != directive.ScopeStdPatch {
		t.Errorf("overlaid fmt Scope = %v, want ScopeStdPatch", got)
	}
	if rt := g.Node("runtime"); rt != nil && rt.Scope() != directive.ScopeRuntime {
		t.Errorf("runtime Scope = %v, want ScopeRuntime", rt.Scope())
	}
	// Ensure overlaid fmt node actually included patch_virtual.go without touching GOROOT on disk.
	var buf bytes.Buffer
	for _, f := range g.Node("fmt").GoFiles {
		buf.WriteString(filepath.Base(f) + "\n")
	}
	if !strings.Contains(buf.String(), "patch_virtual.go") {
		t.Errorf("expected patch_virtual.go in fmt GoFiles")
	}
}

func nodeIDs(nodes []*packages.GraphNode) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.ID
	}
	return out
}

func TestLoadGraphCrossTargetLinuxAMD64Differential(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	t.Setenv("CGO_ENABLED", "0")

	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	g, err := (&packages.Config{
		Dir:         workDir,
		Target:      spec,
		GoToolchain: goTC,
	}).LoadGraph("net/http")
	if err != nil {
		t.Fatalf("cross-target LoadGraph(linux/amd64, net/http): %v", err)
	}

	cmd := exec.Command("go", "list", "-json", "net/http")
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list linux/amd64 net/http: %v", err)
	}
	var want struct {
		Imports []string
	}
	if err := json.Unmarshal(out, &want); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want.Imports)
	got := g.Node("net/http").Imports
	if !slices.Equal(got, want.Imports) {
		t.Errorf("cross-target linux/amd64 net/http imports mismatch:\ngot:  %v\nwant: %v", got, want.Imports)
	}
}

func TestLoadGraphLargePrefixSplitImports(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	// Place first import before the 8 KiB fast-prefix boundary and second import
	// cleanly after byte 8192 so a naive prefix cutoff would miss the second import.
	pad := "// " + strings.Repeat("x", 8150) + "\n"
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/bigprefix\n\ngo 1.24\n",
		"main.go": "package main\n\nimport \"example.com/bigprefix/a\"\n" +
			pad +
			"import \"example.com/bigprefix/b\"\n\nfunc main() { _ = a.X + b.Y }\n",
		"a/a.go": "package a\nconst X = 1\n",
		"b/b.go": "package b\nconst Y = 2\n",
	})
	g, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph large-prefix split imports: %v", err)
	}
	want := []string{"example.com/bigprefix/a", "example.com/bigprefix/b"}
	if got := g.Node("example.com/bigprefix").Imports; !slices.Equal(got, want) {
		t.Fatalf("Imports = %v, want %v", got, want)
	}
}

func TestLoadGraphOverlayEmbedAndSourceOverlay(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":          "module example.com/ovembed\n\ngo 1.24\n",
		"assets/disk.txt": "disk",
		"assets/drop.txt": "drop",
	})

	virtMain := filepath.Join(dir, "main.go")
	virtAsset := filepath.Join(dir, "assets", "virtual.txt")
	virtSub := filepath.Join(dir, "vdir", "only.txt")
	dropAsset := filepath.Join(dir, "assets", "drop.txt")

	mainSrc := []byte(`package main
import "embed"
//go:embed assets/*.txt vdir
var fs embed.FS
func main() { _ = fs }
`)
	g, err := (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Overlay: map[string][]byte{
			virtMain:  mainSrc,
			virtAsset: []byte("from-overlay"),
			virtSub:   []byte("virtual-dir-file"),
			dropAsset: nil, // deleted via overlay!
		},
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph with overlay embed failed: %v", err)
	}
	n := g.Node("example.com/ovembed")
	if n == nil {
		t.Fatal("missing root node")
	}
	wantEmbeds := []string{"assets/disk.txt", "assets/virtual.txt", "vdir/only.txt"}
	if !slices.Equal(n.EmbedFiles, wantEmbeds) {
		t.Fatalf("EmbedFiles = %v, want %v (overlay-deleted drop.txt must be absent)", n.EmbedFiles, wantEmbeds)
	}
	if got := n.SourceOverlay[virtMain]; string(got) != string(mainSrc) {
		t.Fatalf("GraphNode.SourceOverlay missing virtual main.go: %v", n.SourceOverlay)
	}
	if got := n.SourceOverlay[virtAsset]; string(got) != "from-overlay" {
		t.Fatalf("GraphNode.SourceOverlay missing virtual embed asset: %q", string(got))
	}

	// Deleting the only matched embed file via overlay must return a no-matching-files error.
	_, err = (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Overlay: map[string][]byte{
			virtMain:  []byte("package main\nimport _ \"embed\"\n//go:embed assets/drop.txt\nvar s string\n"),
			dropAsset: nil,
		},
	}).LoadGraph(".")
	if err == nil || !strings.Contains(err.Error(), "no matching files") {
		t.Fatalf("expected no matching files error for overlay-deleted embed, got: %v", err)
	}
}

func TestLoadGraphRejectsPathTraversalImportsAndBadVendor(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")

	// 1. Path traversal in import statement must be rejected before disk join.
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":  "module example.com/safe\n\ngo 1.24\n",
		"main.go": "package main\nimport _ \"example.com/safe/../../etc\"\nfunc main() {}\n",
	})
	if _, err := (&packages.Config{Dir: dir, GoToolchain: goTC}).LoadGraph("."); err == nil || !strings.Contains(err.Error(), "invalid import path") {
		t.Fatalf("expected invalid import path error for traversal import, got: %v", err)
	}

	// 2. Path traversal inside vendor/modules.txt must be rejected.
	vdir := t.TempDir()
	writeFiles(t, vdir, map[string]string{
		"go.mod":             "module example.com/vbad\n\ngo 1.24\n",
		"main.go":            "package main\nfunc main() {}\n",
		"vendor/modules.txt": "# example.com/dep v1.0.0\n## explicit; go 1.24\n../escape\n",
	})
	if _, err := (&packages.Config{Dir: vdir, GoToolchain: goTC, ModMode: "vendor"}).LoadGraph("."); err == nil || !strings.Contains(err.Error(), "invalid vendor/modules.txt") {
		t.Fatalf("expected vendor/modules.txt validation error, got: %v", err)
	}
}

func TestLoadGraphMVSFollowsLocalReplaceRequirements(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	base := t.TempDir()
	modCache := filepath.Join(base, "gomodcache")
	t.Setenv("GOMODCACHE", modCache)

	// Shared module has v1.0.0 and v1.2.0 in GOMODCACHE.
	// Main module requires shared v1.0.0 AND locally replaces rep -> ../rep.
	// Local replacement ../rep requires shared v1.2.0 (which has extra file/pkg v12).
	writeFiles(t, modCache, map[string]string{
		"example.com/shared@v1.0.0/go.mod":     "module example.com/shared\n\ngo 1.24\n",
		"example.com/shared@v1.0.0/s.go":       "package shared\nconst Ver = 10\n",
		"example.com/shared@v1.2.0/go.mod":     "module example.com/shared\n\ngo 1.24\n",
		"example.com/shared@v1.2.0/s.go":       "package shared\nconst Ver = 12\n",
		"example.com/shared@v1.2.0/v12/v12.go": "package v12\nconst OK = true\n",
	})
	writeFiles(t, base, map[string]string{
		"rep/go.mod":  "module example.com/rep\n\ngo 1.24\n\nrequire example.com/shared v1.2.0\n",
		"rep/rep.go":  "package rep\nimport _ \"example.com/shared/v12\"\nconst R = 1\n",
		"app/go.mod":  "module example.com/app\n\ngo 1.24\n\nrequire (\n\texample.com/rep v0.0.0\n\texample.com/shared v1.0.0\n)\n\nreplace example.com/rep => ../rep\n",
		"app/main.go": "package main\nimport (\n\t_ \"example.com/rep\"\n\t_ \"example.com/shared\"\n)\nfunc main() {}\n",
	})

	g, err := (&packages.Config{
		Dir:         filepath.Join(base, "app"),
		GoToolchain: goTC,
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph with local-replace MVS upgrade failed: %v", err)
	}
	sharedNode := g.Node("example.com/shared")
	if sharedNode == nil || !strings.Contains(sharedNode.Dir, "v1.2.0") {
		t.Fatalf("expected MVS to select shared v1.2.0 via local replace, got: %+v", sharedNode)
	}
	if g.Node("example.com/shared/v12") == nil {
		t.Fatal("expected example.com/shared/v12 from upgraded v1.2.0")
	}
}

func TestLoadRejectsNeedEmbed(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":  "module example.com/needembed\n\ngo 1.24\n",
		"main.go": "package main\nfunc main() {}\n",
	})
	if _, err := (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
		Mode:        packages.NeedName | packages.NeedEmbed,
	}).Load("."); err == nil || !strings.Contains(err.Error(), "NeedEmbed") {
		t.Fatalf("expected Load to reject unsupported NeedEmbed, got: %v", err)
	}
}

func BenchmarkLoadGraphNetHTTP(b *testing.B) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		b.Skip("requires native filesystem")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		b.Fatal(err)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		b.Fatal(err)
	}
	dir := b.TempDir()
	cfg := &packages.Config{Dir: dir, Target: spec, GoToolchain: goTC}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		g, err := cfg.LoadGraph("net/http")
		if err != nil {
			b.Fatal(err)
		}
		if len(g.Nodes) == 0 {
			b.Fatal("empty graph")
		}
	}
}
