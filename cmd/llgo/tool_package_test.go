package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/goir"
)

func TestToolCompileEmitPackage(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LLGO_CACHE", filepath.Join(root, "cache"))
	write := func(name, src string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(want int, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := runToolCompile("", args, &out, &stderr); code != want {
			t.Fatalf("compile %q exited %d, want %d: %s", args, code, want, stderr.String())
		}
		return stderr.String()
	}

	// Plain -o must remain an L1 export. The package action can consume it
	// with no access to the dependency's source or a workspace.
	dep := write("dep.go", "package dep\nconst Value = 41\n")
	exp := filepath.Join(root, "dep.exp")
	run(0, "-p", "example.com/dep", "-o", exp, dep)
	child := filepath.Join(root, "llgo.exe")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", child, ".").CombinedOutput(); err != nil {
		t.Fatalf("build llgo: %v: %s", err, out)
	}
	compare := func(reference string, args ...string) {
		t.Helper()
		alt := reference + ".exec"
		args = append([]string{"-C", root, "tool", "compile", "-compiler-mode=exec", "-o", alt}, args...)
		if out, err := exec.CommandContext(t.Context(), child, args...).CombinedOutput(); err != nil {
			t.Fatalf("child: %v: %s", err, out)
		}
		want, err := os.ReadFile(reference)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(alt); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("different artifact for %v: %v", args, err)
		}
	}
	compare(exp, "-emit=export", "-p", "example.com/dep", dep)
	if err := os.Remove(dep); err != nil {
		t.Fatal(err)
	}
	cfg := write("imports.cfg", "packagefile example.com/dep="+exp+"\n")
	a := write("a.go", "package p\nimport \"example.com/dep\"\nvar Base = dep.Value\n")
	b := write("b.go", "package p\nfunc Value() int { return add(Base) }\nfunc add(x int) int { return x + 1 }\n")
	path := filepath.Join(root, "output", "p.llpkg")
	args := []string{"-emit=package", "-p", "example.com/p", "-o", path, "-importcfg", cfg, a, b}
	write("relative.cfg", "packagefile example.com/dep=dep.exp\n")
	rel := []string{"-emit=package", "-p", "example.com/p", "-importcfg", "relative.cfg", "-trimpath", root + "=>example.com/p", "a.go", "b.go"}
	var stderr bytes.Buffer
	cmd := append([]string{"-C", root, "tool", "compile", "-o", filepath.Join("output", "p.llpkg")}, rel...)
	if code := runCLI(cmd, nil, nil, &stderr); code != 0 {
		t.Fatalf("compile with -C: %d: %s", code, stderr.String())
	}
	compare(path, rel...)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := goir.DecodePackage(data)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.PkgPath() != "example.com/p" || !pkg.IsFrozen() || pkg.Summary() == nil || pkg.NumGlobals() == 0 ||
		!pkg.Func("example.com/p.Value").IsDefined() || !pkg.Func("example.com/p.add").IsDefined() {
		t.Fatalf("incomplete Stage 2 package %q", pkg.PkgPath())
	}
	f := pkg.Func("example.com/p.Value")
	if file, _, _ := f.ResolveLoc(f.Loc()); file != "example.com/p/b.go" {
		t.Fatalf("untrimmed source path %q", file)
	}
	write("b.go", "package p\nvar Broken int = false\n")
	if stderr := run(2, args...); !strings.Contains(stderr, "b.go:2:") || !strings.Contains(stderr, "cannot use") {
		t.Fatalf("missing positioned diagnostic: %s", stderr)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(data, after) {
		t.Fatalf("failed compile replaced previous package, read error %v", err)
	}
	if stderr := run(2, "-emit=package", "-p", "example.com/p", "-o", path, a); !strings.Contains(stderr, "example.com/dep") {
		t.Fatalf("missing export error: %s", stderr)
	}
}
