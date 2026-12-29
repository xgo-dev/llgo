package packages_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

func TestLoadGraphUnmodifiedStdlibScopeAndCgoDirectives(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")

	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.com/stdscope\n\ngo 1.24\n",
		"main.go": `package main

import _ "syscall"

func main() {}
`,
	})

	g, err := (&packages.Config{
		Dir:         dir,
		Target:      spec,
		GoToolchain: goTC,
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph failed: %v", err)
	}

	userNode := g.Node("example.com/stdscope")
	if userNode == nil || userNode.Scope() != directive.ScopeUser {
		t.Fatalf("user package scope = %v, want ScopeUser", userNode)
	}

	// Unmodified GOROOT stdlib packages MUST receive ScopeStdPatch (or ScopeRuntime for runtime/*).
	sysNode := g.Node("syscall")
	if sysNode == nil {
		t.Fatal("missing syscall node in graph")
	}
	if sysNode.Scope() != directive.ScopeStdPatch {
		t.Fatalf("unmodified GOROOT syscall Scope() = %v, want ScopeStdPatch", sysNode.Scope())
	}
	if rt := g.Node("runtime"); rt != nil && rt.Scope() != directive.ScopeRuntime {
		t.Fatalf("runtime Scope() = %v, want ScopeRuntime", rt.Scope())
	}
	for id, node := range g.Nodes {
		if !node.IsStd() {
			continue
		}
		if id == "runtime" || id == "internal/runtime" ||
			len(id) > len("internal/runtime/") && id[:len("internal/runtime/")] == "internal/runtime/" ||
			len(id) > len("runtime/internal/") && id[:len("runtime/internal/")] == "runtime/internal/" {
			if node.Scope() != directive.ScopeRuntime {
				t.Errorf("stdlib runtime pkg %q Scope() = %v, want ScopeRuntime", id, node.Scope())
			}
			continue
		}
		if node.Scope() != directive.ScopeStdPatch {
			t.Errorf("unmodified stdlib pkg %q Scope() = %v, want ScopeStdPatch", id, node.Scope())
		}
	}

	// Parse actual unmodified GOROOT syscall Go files using syscall's GraphNode.Scope():
	// every file (including Darwin //go:cgo_import_dynamic files) must parse with 0 diagnostics.
	fset := token.NewFileSet()
	for _, goFile := range sysNode.GoFiles {
		src, err := os.ReadFile(goFile)
		if err != nil {
			t.Fatalf("read %s: %v", goFile, err)
		}
		af, err := parser.ParseFile(fset, goFile, src, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", goFile, err)
		}
		fd := directive.ParseFile(fset, af, spec.GOOS, spec.GOARCH, sysNode.Scope())
		if diags := fd.Diagnostics(); len(diags) != 0 {
			t.Errorf("unmodified GOROOT file %s produced diagnostics with scope %v: %v", filepath.Base(goFile), sysNode.Scope(), diags)
		}
	}

	// Verify 3-arg //go:cgo_import_dynamic with a validated library parses cleanly
	// in both stdlib and ScopeUser (matching cmd/compile for golang.org/x/sys/unix),
	// while 2-arg //go:cgo_import_dynamic, //go:cgo_import_static, and //go:cgo_ldflag
	// parse with 0 diagnostics under stdlib scope and emit LLGO0103 under ScopeUser.
	cgoStdSrc := `package syscall

//go:cgo_import_dynamic libc_open open "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_close close
//go:cgo_import_static _cgo_stub
//go:cgo_ldflag "-lm"
func stub()
`
	af, err := parser.ParseFile(fset, "cgo_std.go", cgoStdSrc, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	if diags := directive.ParseFile(fset, af, "darwin", "arm64", sysNode.Scope()).Diagnostics(); len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics for //go:cgo_* under unmodified stdlib scope, got: %v", diags)
	}
	if diags := directive.ParseFile(fset, af, "darwin", "arm64", userNode.Scope()).Diagnostics(); len(diags) != 3 {
		t.Fatalf("expected 3 LLGO0103 diagnostics for restricted //go:cgo_* under ScopeUser, got: %v", diags)
	}
}

func TestLoadGraphEmbedTabAndBuildConstraints(t *testing.T) {
	goTC := hostGoToolchain(t)
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":         "module example.com/embedtab\n\ngo 1.24\n",
		"data/hello.txt": "hi\n",
		"main.go":        "/*\nblock comment header\n*/\n//go:build !ignoreme\n\npackage main\n\nimport _ \"embed\"\n\n//go:embed\tdata/hello.txt\nvar msg string\n\nfunc main() { _ = msg }\n",
		"skipped.go":     "//go:build ignoreme\n\npackage main\n\nfunc nope() {}\n",
	})

	g, err := (&packages.Config{
		Dir:         dir,
		GoToolchain: goTC,
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph failed: %v", err)
	}
	n := g.Node("example.com/embedtab")
	if n == nil {
		t.Fatal("missing node example.com/embedtab")
	}
	if !slices.Equal(n.EmbedFiles, []string{"data/hello.txt"}) {
		t.Fatalf("EmbedFiles = %v, want [data/hello.txt]", n.EmbedFiles)
	}
	if len(n.GoFiles) != 1 || filepath.Base(n.GoFiles[0]) != "main.go" {
		t.Fatalf("GoFiles = %v, want [main.go]", n.GoFiles)
	}
}
