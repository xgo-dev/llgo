package packages

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/toolchain"
)

func TestLoadGraphModModeValidationAndModFile(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	t.Setenv("GOWORK", "off")

	root := t.TempDir()
	projDir := filepath.Join(root, "proj")
	depDir := filepath.Join(root, "dep")
	altDir := filepath.Join(root, "alt")
	for _, d := range []string{projDir, depDir, altDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Default go.mod lacks replace for example.com/extdep.
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte("module example.com/proj\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "main.go"), []byte("package main\n\nimport _ \"example.com/extdep\"\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "go.mod"), []byte("module example.com/extdep\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(depDir, "dep.go"), []byte("package extdep\n\nconst Answer = 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Alternate -modfile living in a separate directory points to depDir via relative replace.
	altModPath := filepath.Join(altDir, "custom.mod")
	altMod := "module example.com/proj\n\ngo 1.24\n\nrequire example.com/extdep v0.0.0\n\nreplace example.com/extdep => ../dep\n"
	if err := os.WriteFile(altModPath, []byte(altMod), 0o644); err != nil {
		t.Fatal(err)
	}

	// Invalid -mod must be rejected.
	if _, err := (&Config{Dir: projDir, GoToolchain: goTC, ModMode: "invalid"}).LoadGraph("."); err == nil || !strings.Contains(err.Error(), "invalid -mod") {
		t.Fatalf("expected invalid -mod error, got %v", err)
	}

	// -modfile resolves the alternate module definition while keeping projDir as module root.
	g, err := (&Config{
		Dir:         projDir,
		GoToolchain: goTC,
		ModMode:     "readonly",
		ModFile:     altModPath,
		ModCacheRW:  true,
	}).LoadGraph(".")
	if err != nil {
		t.Fatalf("LoadGraph(-modfile): %v", err)
	}
	if len(g.Roots) != 1 || g.Roots[0].PkgPath != "example.com/proj" {
		t.Fatalf("unexpected roots: %+v", g.Roots)
	}
	if dep := g.Node("example.com/extdep"); dep == nil || dep.Dir != depDir {
		t.Fatalf("expected extdep at %q, got %+v", depDir, dep)
	}
}
