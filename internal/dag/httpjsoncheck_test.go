package dag_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestHTTPJSONCheckFixture verifies the executable Phase 0 warm-edit + recover
// baseline fixture under stock Go: rewriting `main.go` in place inside a single
// temporary module (`const buildRev = 1` -> `2`) must produce distinct serialized
// JSON Rev outputs from the invoked handler, exercise panic/recover end-to-end,
// and remain isolated from any ambient GOWORK workspace.
func TestHTTPJSONCheckFixture(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess go run unavailable under wasm")
	}

	srcBytes, err := os.ReadFile(filepath.Join("testdata", "httpjsoncheck", "main.go"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	src1 := string(srcBytes)
	if !strings.Contains(src1, "const buildRev = 1") {
		t.Fatal("fixture missing expected `const buildRev = 1` anchor")
	}
	src2 := strings.Replace(src1, "const buildRev = 1", "const buildRev = 2", 1)

	// Create ONE temporary module directory and overwrite main.go in place.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/httpjsoncheck\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	mainPath := filepath.Join(dir, "main.go")

	// Simulate an ambient GOWORK pointing to a workspace containing this repo
	// to verify the test driver isolates the fixture subprocess with GOWORK=off.
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	workFile := filepath.Join(t.TempDir(), "go.work")
	if err := os.WriteFile(workFile, []byte(fmt.Sprintf("go 1.24\n\nuse %q\n", filepath.ToSlash(repoRoot))), 0o644); err != nil {
		t.Fatalf("write ambient go.work: %v", err)
	}
	t.Setenv("GOWORK", workFile)

	runInPlace := func(src string) string {
		t.Helper()
		if err := os.WriteFile(mainPath, []byte(src), 0o644); err != nil {
			t.Fatalf("write main.go: %v", err)
		}
		cmd := exec.Command("go", "run", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go run fixture failed: %v\n%s", err, out)
		}
		return strings.ReplaceAll(strings.TrimSpace(string(out)), "\r\n", "\n")
	}

	out1 := runInPlace(src1)
	want1 := "200 {\"ok\":true,\"path\":\"/health\",\"rev\":1}\n500 {\"ok\":false,\"recovered\":\"boom\",\"rev\":1}"
	if out1 != want1 {
		t.Fatalf("Rev=1 output mismatch:\ngot:\n%s\nwant:\n%s", out1, want1)
	}

	out2 := runInPlace(src2)
	want2 := "200 {\"ok\":true,\"path\":\"/health\",\"rev\":2}\n500 {\"ok\":false,\"recovered\":\"boom\",\"rev\":2}"
	if out2 != want2 {
		t.Fatalf("Rev=2 output mismatch:\ngot:\n%s\nwant:\n%s", out2, want2)
	}
}

// TestLDFlagsXStockGoBaseline verifies stock Go's observable A -> B -> A
// `-ldflags -X` behavior on a 2-package module (`main` -> `dep.Version`) using
// a shared build cache (`GOCACHE`) and `GOWORK=off`, serving as the executable
// Go-parity ground truth for Phase 0 NewGen's L2-share / L3-override contract.
func TestLDFlagsXStockGoBaseline(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess go build unavailable under wasm")
	}

	dir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/xcheck\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "dep"), 0o755); err != nil {
		t.Fatalf("mkdir dep: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dep", "version.go"), []byte("package dep\n\nvar Version = \"default\"\n"), 0o644); err != nil {
		t.Fatalf("write dep/version.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/xcheck/dep\"\n)\n\nfunc main() { fmt.Println(dep.Version) }\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	buildAndRun := func(val string) string {
		t.Helper()
		binPath := filepath.Join(t.TempDir(), "xcheck")
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		buildCmd := exec.Command("go", "build", "-ldflags", "-X example.com/xcheck/dep.Version="+val, "-o", binPath, ".")
		buildCmd.Dir = dir
		buildCmd.Env = append(os.Environ(), "GOWORK=off", "GOCACHE="+cacheDir)
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build -X=%s failed: %v\n%s", val, err, out)
		}
		runOut, err := exec.Command(binPath).CombinedOutput()
		if err != nil {
			t.Fatalf("run binary (%s) failed: %v\n%s", val, err, runOut)
		}
		return strings.ReplaceAll(strings.TrimSpace(string(runOut)), "\r\n", "\n")
	}

	for _, want := range []string{"A", "B", "A"} {
		if got := buildAndRun(want); got != want {
			t.Fatalf("-ldflags -X sequence got %q, want %q", got, want)
		}
	}
}
