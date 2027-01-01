package dag

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/testrun"
	"github.com/xgo-dev/llgo/target"
)

func installParseCounter(t *testing.T, drv *Driver) func() map[string]int {
	t.Helper()
	var mu sync.Mutex
	counts := make(map[string]int)
	hook := func(filename string) {
		mu.Lock()
		counts[filepath.Clean(filename)]++
		mu.Unlock()
	}
	drv.parseHook.Store(&hook)
	t.Cleanup(func() {
		drv.parseHook.Store(nil)
	})
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		cp := make(map[string]int, len(counts))
		for k, v := range counts {
			cp[k] = v
		}
		return cp
	}
}

func runBuiltBinary(t *testing.T, ctx context.Context, binPath string) []byte {
	t.Helper()
	var out []byte
	err := testrun.RunWithETXTBSYRetry(ctx, func() error {
		var runErr error
		out, runErr = exec.CommandContext(ctx, binPath).CombinedOutput()
		return runErr
	})
	if err != nil {
		t.Fatalf("exec %s: %v\n%s", binPath, err, out)
	}
	return out
}

func requireNativeLLVMBackend(t *testing.T) *llvm.Backend {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("native execution skipped under wasm")
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows native PE runtime linking is not yet enabled")
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Skipf("LLVM backend unavailable: %v", err)
	}
	if be.ClangPath() == "" {
		_ = be.Close()
		t.Skip("clang not available on PATH")
	}
	return be
}

func TestEntrySingleParseNoRewriteReusesAST(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/singleparse\n\ngo 1.24\n")
	// Dynamic format string and interface argument keep fmt non-specializable
	// while still entering the specialization check.
	mainPath := writeUnitFile(t, modDir, "main.go", `package main

import "fmt"

var dynFmt = "%v:%d\n"

func main() {
	var v any = helperLabel()
	_, _ = fmt.Printf(dynFmt, v, helperValue())
}
`)
	helperPath := writeUnitFile(t, modDir, "helper.go", `package main

//go:noinline
func helperLabel() string { return "single-parse" }

//go:noinline
func helperValue() int { return 42 }
`)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	snapshotCounts := installParseCounter(t, drv)

	ctx := context.Background()
	cfg := build.Config{
		Dir:      modDir,
		Target:   spec,
		CacheDir: cacheDir,
		OptLevel: build.OptO0,
	}
	diskCache, err := drv.effectiveDiskCache(cfg.CacheDir)
	if err != nil {
		t.Fatalf("effectiveDiskCache: %v", err)
	}
	sched := drv.newSessionScheduler(1)
	metrics := &BuildMetrics{}
	prep, err := drv.prepareFrontendAndIPA(ctx, cfg, []string{"."}, diskCache, sched, metrics, newTraceRecorder(false))
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA: %v", err)
	}

	if metrics.SpecializeRewrites != 0 {
		t.Fatalf("SpecializeRewrites = %d, want 0", metrics.SpecializeRewrites)
	}
	if metrics.SpecializePackagesPruned != 0 {
		t.Fatalf("SpecializePackagesPruned = %d, want 0", metrics.SpecializePackagesPruned)
	}

	counts := snapshotCounts()
	if got := counts[filepath.Clean(mainPath)]; got != 1 {
		t.Fatalf("main.go parse count = %d, want 1 (counts=%v)", got, counts)
	}
	if got := counts[filepath.Clean(helperPath)]; got != 1 {
		t.Fatalf("helper.go parse count = %d, want 1 (counts=%v)", got, counts)
	}

	// Verify bit-identical compilation output against a fresh non-reused parse
	// of the exact same entry node.
	entryL1 := prep.l1ByPkg[prep.entryPkgPath]
	entryL2 := prep.l2ByPkg[prep.entryPkgPath]
	if entryL1 == nil || entryL2 == nil {
		t.Fatalf("missing entry L1/L2 entries for %q", prep.entryPkgPath)
	}
	freshL1, freshL2, freshDiags, _, err := drv.compileStage12Package(
		ctx, cfg, prep.spec, prep.goTC, prep.pgoProfile, nil, nil, prep.effectiveOverlay, prep.overlayIndex,
		prep.entryNode, prep.entryPkgPath, entryL2.srcDigest, entryL2.l2Key, entryL2.srcBytes,
		prep.depExportLookupFor(prep.entryPkgPath), nil, nil, 0,
	)
	if err != nil {
		t.Fatalf("fresh compileStage12Package: %v", err)
	}
	if entryL1.exportHash != freshL1.exportHash || !bytes.Equal(entryL1.exportData, freshL1.exportData) {
		t.Fatalf("reused AST export data diverged from fresh parse")
	}
	if entryL2.summaryDigest != freshL2.summaryDigest {
		t.Fatalf("reused AST summary digest = %x, want %x", entryL2.summaryDigest, freshL2.summaryDigest)
	}
	if len(freshDiags) != 0 {
		t.Fatalf("unexpected diagnostics: %v", freshDiags)
	}

	t.Run("native_build", func(t *testing.T) {
		be := requireNativeLLVMBackend(t)
		nativeCache := filepath.Join(t.TempDir(), "native-cache")
		nativeDrv, err := NewDriver(DriverConfig{
			Backend:   be,
			CacheDir:  nativeCache,
			ClangPath: be.ClangPath(),
		})
		if err != nil {
			_ = be.Close()
			t.Fatalf("NewDriver(llvm): %v", err)
		}
		defer nativeDrv.Close()

		nativeCounts := installParseCounter(t, nativeDrv)
		binPath := filepath.Join(t.TempDir(), "singleparse-app")
		buildCfg := build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			CacheDir:   nativeCache,
			OptLevel:   build.OptO0,
		}
		_, nativeMetrics, err := nativeDrv.BuildWithMetrics(ctx, buildCfg, ".")
		if err != nil {
			t.Fatalf("BuildWithMetrics: %v", err)
		}
		if nativeMetrics.SpecializeRewrites != 0 {
			t.Fatalf("native SpecializeRewrites = %d, want 0", nativeMetrics.SpecializeRewrites)
		}
		nc := nativeCounts()
		if got := nc[filepath.Clean(mainPath)]; got != 1 {
			t.Fatalf("native main.go parse count = %d, want 1", got)
		}
		if got := nc[filepath.Clean(helperPath)]; got != 1 {
			t.Fatalf("native helper.go parse count = %d, want 1", got)
		}
		out := runBuiltBinary(t, ctx, binPath)
		if got := strings.TrimSpace(string(out)); got != "single-parse:42" {
			t.Fatalf("binary output = %q, want %q", got, "single-parse:42")
		}
	})
}

func TestEntrySingleParseRewrittenReparsesAndPrunes(t *testing.T) {
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/specprune\n\ngo 1.24\n")
	mainPath := writeUnitFile(t, modDir, "main.go", `package main

import "fmt"

func main() {
	fmt.Println("hi")
}
`)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	snapshotCounts := installParseCounter(t, drv)
	ctx := context.Background()
	cfg := build.Config{
		Dir:      modDir,
		Target:   spec,
		CacheDir: cacheDir,
		OptLevel: build.OptO0,
	}
	diskCache, err := drv.effectiveDiskCache(cfg.CacheDir)
	if err != nil {
		t.Fatalf("effectiveDiskCache: %v", err)
	}
	sched := drv.newSessionScheduler(1)
	metrics := &BuildMetrics{}
	prep, err := drv.prepareFrontendAndIPA(ctx, cfg, []string{"."}, diskCache, sched, metrics, newTraceRecorder(false))
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA: %v", err)
	}

	if metrics.SpecializeRewrites == 0 {
		t.Fatalf("expected specialization rewrites for fmt.Println(\"hi\"), got 0")
	}
	if metrics.SpecializePackagesPruned == 0 {
		t.Fatalf("expected pruned packages for fmt.Println(\"hi\"), got 0")
	}
	if _, hasFmt := prep.nodeByPkg["fmt"]; hasFmt {
		t.Fatalf("expected fmt to be pruned from package graph")
	}

	// When specialization rewrites source, stale pre-rewrite ASTs must NOT be
	// reused: main.go is parsed once before rewriting and once after rewriting.
	counts := snapshotCounts()
	if got := counts[filepath.Clean(mainPath)]; got != 2 {
		t.Fatalf("rewritten main.go parse count = %d, want 2 (counts=%v)", got, counts)
	}

	t.Run("native_build", func(t *testing.T) {
		be := requireNativeLLVMBackend(t)
		nativeCache := filepath.Join(t.TempDir(), "native-cache")
		nativeDrv, err := NewDriver(DriverConfig{
			Backend:   be,
			CacheDir:  nativeCache,
			ClangPath: be.ClangPath(),
		})
		if err != nil {
			_ = be.Close()
			t.Fatalf("NewDriver(llvm): %v", err)
		}
		defer nativeDrv.Close()

		binPath := filepath.Join(t.TempDir(), "specprune-app")
		_, nativeMetrics, err := nativeDrv.BuildWithMetrics(ctx, build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			CacheDir:   nativeCache,
			OptLevel:   build.OptO2,
		}, ".")
		if err != nil {
			t.Fatalf("BuildWithMetrics: %v", err)
		}
		if nativeMetrics.SpecializeRewrites == 0 || nativeMetrics.SpecializePackagesPruned == 0 {
			t.Fatalf("expected native specialization rewrites & pruning, got rewrites=%d pruned=%d",
				nativeMetrics.SpecializeRewrites, nativeMetrics.SpecializePackagesPruned)
		}
		out := runBuiltBinary(t, ctx, binPath)
		if got := string(out); got != "hi\n" {
			t.Fatalf("binary output = %q, want %q", got, "hi\n")
		}
	})
}
