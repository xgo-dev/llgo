package dag

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/target"
)

func TestToolCompileRelativeAndRootImportCycles(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	// 1. Relative cycle: a -> ./b -> ../a
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	aFile := filepath.Join(dirA, "a.go")
	bFile := filepath.Join(dirB, "b.go")
	if err := os.WriteFile(aFile, []byte("package a\nimport _ \"../b\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bFile, []byte("package b\nimport _ \"../a\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir:      dirA,
		Files:    []string{aFile},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("unexpected fatal error on relative cycle: %v", err)
	}
	if !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "import cycle not allowed") {
		t.Fatalf("expected import cycle diagnostic, got res=%+v", res)
	}

	// 2. Subpackage importing back into root package via module path and "..".
	ws := filepath.Join(root, "ws")
	sub := filepath.Join(ws, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/cyc\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootFile := filepath.Join(ws, "root.go")
	if err := os.WriteFile(rootFile, []byte("package root\nimport _ \"example.com/cyc/sub\"\nconst RootVal = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "sub.go"), []byte("package sub\nimport _ \"example.com/cyc\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir:      ws,
		Files:    []string{rootFile},
		PkgPath:  "example.com/cyc",
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("unexpected fatal error on root module cycle: %v", err)
	}
	if !res2.Failed || !strings.Contains(joinDiagMessages(res2.Diagnostics), "import cycle not allowed") {
		t.Fatalf("expected root import cycle diagnostic, got res=%+v", res2)
	}
}

func TestToolCompileLocalImportDirPrecedence(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	srcDir := filepath.Join(root, "src")
	altDir := filepath.Join(root, "alt")
	if err := os.MkdirAll(filepath.Join(srcDir, "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(altDir, "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	// src/dep defines FromSrc; alt/dep defines FromAlt.
	if err := os.WriteFile(filepath.Join(srcDir, "dep", "dep.go"), []byte("package dep\nconst FromSrc = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(altDir, "dep", "dep.go"), []byte("package dep\nconst FromAlt = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainFile := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainFile, []byte("package main\nimport \"./dep\"\nvar _ = dep.FromAlt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir:            srcDir,
		LocalImportDir: altDir,
		Files:          []string{mainFile},
		CacheDir:       cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected -D (%s) to win over srcDir (%s), got res=%+v err=%v", altDir, srcDir, res, err)
	}
}

func TestToolCompileArchMaxWidthAndDAGTypeMemoization(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	writeSrc := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// [1<<49]byte is valid on amd64 (MaxWidth = 1<<50), [1<<50]byte is too large.
	ok49 := writeSrc("ok49.go", "package p\ntype A [1 << 49]byte\n")
	res, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{ok49}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected [1<<49]byte to succeed on amd64, got res=%+v err=%v", res, err)
	}

	bad50 := writeSrc("bad50.go", "package p\ntype A [1 << 50]byte\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{bad50}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "larger than address space") {
		t.Fatalf("expected [1<<50]byte to fail on amd64, got res=%+v err=%v", res, err)
	}

	// Verify archMaxWidth matches gc's per-architecture MaxWidth table.
	if got := archMaxWidth(&target.Spec{GOARCH: "amd64"}); got != 1<<50 {
		t.Fatalf("amd64 archMaxWidth = %d, want %d", got, int64(1<<50))
	}
	if got := archMaxWidth(&target.Spec{GOARCH: "wasm"}); got != 1<<50 {
		t.Fatalf("wasm archMaxWidth = %d, want %d", got, int64(1<<50))
	}
	if got := archMaxWidth(&target.Spec{GOARCH: "386"}); got != (1<<32)-1 {
		t.Fatalf("386 archMaxWidth = %d, want %d", got, int64((1<<32)-1))
	}
	if got := archMaxWidth(&target.Spec{GOARCH: "mips"}); got != (1<<31)-1 {
		t.Fatalf("mips archMaxWidth = %d, want %d", got, int64((1<<31)-1))
	}
	if got := archMaxWidth(nil); got != 1<<50 {
		t.Fatalf("nil spec archMaxWidth = %d, want %d", got, int64(1<<50))
	}

	// [1<<30][2]byte (= 2 GiB) is valid on 386 (MaxWidth = 1<<32 - 1),
	// whereas [1<<30][4]byte (= 4 GiB) exceeds 386's address space.
	ok2GiB := writeSrc("ok2gib.go", "package p\ntype A [1 << 30][2]byte\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{ok2GiB}, GOOS: "linux", GOARCH: "386", CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected [1<<30][2]byte to succeed on 386, got res=%+v err=%v", res, err)
	}
	bad4GiB := writeSrc("bad4gib.go", "package p\ntype A [1 << 30][4]byte\n")
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{bad4GiB}, GOOS: "linux", GOARCH: "386", CacheDir: cacheDir,
	})
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "larger than address space") {
		t.Fatalf("expected [1<<30][4]byte to fail on 386, got res=%+v err=%v", res, err)
	}

	// DAG-shaped exponential struct hierarchy T0..T40 (2^40 bytes) must complete
	// quickly without exponential blowup in either targetSizes or memoTypeSize.
	var dagSrc strings.Builder
	dagSrc.WriteString("package p\ntype T0 = struct { x byte }\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&dagSrc, "type T%d = struct { a, b T%d }\n", i, i-1)
	}
	dagSrc.WriteString("var c chan T40\n")
	dagFile := writeSrc("dag40.go", dagSrc.String())
	start := time.Now()
	res, err = ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{dagFile}, GOOS: "linux", GOARCH: "amd64", CacheDir: cacheDir,
	})
	elapsed := time.Since(start)
	if err != nil || !res.Failed || !strings.Contains(joinDiagMessages(res.Diagnostics), "channel element type too large") {
		t.Fatalf("expected chan T40 too large, got res=%+v err=%v", res, err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DAG type size check took too long (%v), missing memoization", elapsed)
	}
}

func TestToolCompileUintptrKeepAliveRules(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	src := `package p

// Bodyless extern func: gc allows //go:uintptrkeepalive without //go:nosplit.
//go:uintptrkeepalive
func externKeepAlive(uintptr)

// //go:uintptrescapes exempts //go:uintptrkeepalive from requiring //go:nosplit.
//go:uintptrkeepalive
//go:uintptrescapes
func escapesKeepAlive(uintptr) {}

// Detached comment separated by blank line is ignored by directive attachment.
//go:uintptrkeepalive

func detachedKeepAlive(uintptr) {}

// //go:nosplit satisfies //go:uintptrkeepalive.
//go:uintptrkeepalive
//go:nosplit
func nosplitKeepAlive(uintptr) {}
`
	okFile := filepath.Join(dir, "ok.go")
	if err := os.WriteFile(okFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir: dir, Files: []string{okFile}, Std: true, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("expected valid uintptrkeepalive cases to pass, got res=%+v err=%v", res, err)
	}
}

func TestToolCompileCacheKeyAndHardening(t *testing.T) {
	root := t.TempDir()

	// 1. Symlinked cache directory must be rejected by DiskCache hardening.
	if runtime.GOOS != "windows" {
		realDir := filepath.Join(root, "real-cache")
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(root, "link-cache")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		srcFile := filepath.Join(root, "a.go")
		if err := os.WriteFile(srcFile, []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ToolCompile(context.Background(), ToolCompileOptions{
			Dir: root, Files: []string{srcFile}, CacheDir: linkDir,
		}); err == nil {
			t.Fatal("expected symlinked CacheDir to be rejected")
		}
	}

	// 2. Cache dir is created with 0700 and cache key separates PtrSize, build tags, and file content.
	cacheDir := filepath.Join(root, "hardened-cache")
	srcFile := filepath.Join(root, "use.go")
	if err := os.WriteFile(srcFile, []byte("package p\nimport \"errors\"\nvar _ = errors.New(\"x\")\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ToolCompile(context.Background(), ToolCompileOptions{
		Dir: root, Files: []string{srcFile}, CacheDir: cacheDir,
	})
	if err != nil || res.Failed {
		t.Fatalf("compile with hardened cache failed: res=%+v err=%v", res, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("cacheDir perm = %o, want 0700", perm)
		}
	}

	// Cache key must change when PtrSize, build tags, or file contents differ.
	k1 := computeGorootL1ActionID("errors", 1, 8, 8, 8, "linux", "amd64", "", false, nil, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v1")})
	k2 := computeGorootL1ActionID("errors", 1, 4, 8, 8, "linux", "amd64", "", false, nil, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v1")})
	k3 := computeGorootL1ActionID("errors", 1, 8, 8, 8, "linux", "amd64", "", false, []string{"goexperiment.foo"}, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v1")})
	k4 := computeGorootL1ActionID("errors", 1, 8, 8, 8, "linux", "amd64", "", false, nil, []string{"go1.27"}, []string{"a.go"}, [][]byte{[]byte("v2")})
	if k1 == k2 || k1 == k3 || k1 == k4 {
		t.Fatalf("expected distinct cache keys across PtrSize/tags/content: k1=%x k2=%x k3=%x k4=%x", k1, k2, k3, k4)
	}
}
