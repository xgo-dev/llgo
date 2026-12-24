package dag_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/target"
)

// TestRegression_WarmL2CacheDoesNotCaptureStaleContext verifies that when Build 1
// populates the disk cache, Build 2 hits disk L1/L2 under a short-lived context
// ctx2 that is immediately canceled, and Build 3 (fresh ctx) triggers lazy GoIR
// materialization for the cached dependency (e.g. changing -ldflags -X on dep),
// Build 3 succeeds cleanly without ever observing ctx2's cancellation.
func TestRegression_WarmL2CacheDoesNotCaptureStaleContext(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	cacheDir := t.TempDir()
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/stalectx\n\ngo 1.24\n")
	writeTestFile(t, modDir, "dep/dep.go", "package dep\n\nvar Tag = \"v0\"\n\nfunc Value() string { return \"dep:\" + Tag }\n")
	writeTestFile(t, modDir, "main.go", "package main\n\nimport \"example.com/stalectx/dep\"\n\nfunc main() {\n\tprintln(dep.Value())\n}\n")

	// Build 1 (separate driver): populate on-disk L1/L2/Plan/L3/L4 caches.
	drv1, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver(1): %v", err)
	}
	bin1 := filepath.Join(t.TempDir(), "b1")
	if _, _, err := drv1.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin1,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    []string{"-X", "example.com/stalectx/dep.Tag=v1"},
	}, "."); err != nil {
		t.Fatalf("Build 1 failed: %v", err)
	}

	// Build 2 (fresh driver with empty in-memory l2Cache, warm disk cache):
	// populates lazy l2Entry from disk L1/L2 index under ctx2, then cancels ctx2.
	drv2, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver(2): %v", err)
	}
	// Do not Close() be via drv2 before drv2 finishes, since be is shared in this test.
	ctx2, cancel2 := context.WithCancel(context.Background())
	bin2 := filepath.Join(t.TempDir(), "b2")
	if _, m2, err := drv2.BuildWithMetrics(ctx2, build.Config{
		Dir:        modDir,
		OutputPath: bin2,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    []string{"-X", "example.com/stalectx/dep.Tag=v1"},
	}, "."); err != nil {
		cancel2()
		t.Fatalf("Build 2 failed: %v", err)
	} else if m2.PackagesCompiledStage2 != 0 {
		cancel2()
		t.Fatalf("Build 2 expected disk L1/L2 hit (PackagesCompiledStage2=0), got %d", m2.PackagesCompiledStage2)
	}
	cancel2() // Cancel Build 2's context immediately!

	// Build 3 on drv2 with a fresh context and a NEW -ldflags -X on dep:
	// dep hits drv2's warm in-memory l2Cache (pkg==nil), L3 misses due to new -X,
	// forcing lazy GoIR materialization of dep under Build 3's fresh context.
	bin3 := filepath.Join(t.TempDir(), "b3")
	res3, m3, err := drv2.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin3,
		Target:     spec,
		OptLevel:   build.OptO2,
		LDFlags:    []string{"-X", "example.com/stalectx/dep.Tag=v2"},
	}, ".")
	if err != nil {
		t.Fatalf("Build 3 failed (stale ctx leaked into l2Cache?): %v", err)
	}
	if got := runNativeBinary(t, res3.OutputPath); got != "dep:v2" {
		t.Fatalf("Build 3 output = %q, want %q", got, "dep:v2")
	}
	if m3.CGUsRebuilt != 1 {
		t.Fatalf("Build 3 expected only dep CGU rebuilt (1), got %d", m3.CGUsRebuilt)
	}
}

// TestRegression_SiblingHeaderEditInvalidatesSourceDigest verifies that editing
// a sibling .h header in a package directory invalidates computeNodeSourceDigest
// and forces CGo + Stage 2 + L3 recompilation with the updated header constant.
func TestRegression_SiblingHeaderEditInvalidatesSourceDigest(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, t.TempDir())
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/hdrtest\n\ngo 1.24\n")
	hdrPath := writeTestFile(t, modDir, "vals.h", "#define MAGIC_VAL 101\n")
	writeTestFile(t, modDir, "main.go", `package main

/*
#include "vals.h"
static int get_magic(void) { return MAGIC_VAL; }
*/
import "C"

func main() {
	println("magic:", C.get_magic(), C.MAGIC_VAL)
}
`)

	binPath := filepath.Join(t.TempDir(), "hdrtest")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
	}

	res1, _, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build 1 failed: %v", err)
	}
	if got := runNativeBinary(t, res1.OutputPath); got != "magic: 101 101" {
		t.Fatalf("Build 1 output = %q, want %q", got, "magic: 101 101")
	}

	// Edit ONLY vals.h (main.go is completely untouched!).
	if err := os.WriteFile(hdrPath, []byte("#define MAGIC_VAL 202\n"), 0o644); err != nil {
		t.Fatalf("update vals.h: %v", err)
	}
	res2, m2, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build 2 after .h edit failed: %v", err)
	}
	if m2.PackagesCompiledStage2 != 1 || m2.CGUsRebuilt != 1 || !m2.Relinked {
		t.Fatalf("expected sibling .h edit to invalidate Stage 2, L3, and link, got s2=%d rebuilt=%d relinked=%v",
			m2.PackagesCompiledStage2, m2.CGUsRebuilt, m2.Relinked)
	}
	if got := runNativeBinary(t, res2.OutputPath); got != "magic: 202 202" {
		t.Fatalf("Build 2 output = %q, want %q", got, "magic: 202 202")
	}
}

type recordingLTOBackend struct {
	mu    sync.Mutex
	calls []recordedCall
}

type recordedCall struct {
	cguID       string
	emitObject  bool
	emitBitcode bool
	emitIR      bool
}

func (b *recordingLTOBackend) ID() string { return "mock-lto" }
func (b *recordingLTOBackend) Fingerprint() [32]byte {
	return sha256.Sum256([]byte("mock-lto-v1"))
}
func (b *recordingLTOBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	if err := cgu.Verify(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.calls = append(b.calls, recordedCall{
		cguID:       cgu.ID,
		emitObject:  opts.EmitObject,
		emitBitcode: opts.EmitBitcode,
		emitIR:      opts.EmitIR,
	})
	b.mu.Unlock()

	out := &backend.CompileOutput{}
	if opts.EmitIR {
		ir, err := llvm.EmitIR(cgu, opts)
		if err != nil {
			return nil, err
		}
		out.IR = ir
	}
	if opts.EmitObject {
		out.Object = []byte("fake-obj:" + cgu.ID)
	}
	if opts.EmitBitcode {
		out.Bitcode = []byte("BC\xc0\xde:" + cgu.ID)
	}
	return out, nil
}
func (b *recordingLTOBackend) Close() error { return nil }

// TestRegression_LTOEmitsBitcodeOnceWithoutDoubleCompile verifies that when LTO
// is enabled ("thin" or "full"), the driver requests EmitBitcode=true and
// EmitObject=false (compiling each CGU once instead of emitting both .o and .bc
// and discarding .bc).
func TestRegression_LTOEmitsBitcodeOnceWithoutDoubleCompile(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ltotest\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", "package main\n\nfunc main() { println(42) }\n")

	for _, ltoMode := range []string{"thin", "full"} {
		t.Run(ltoMode, func(t *testing.T) {
			rec := &recordingLTOBackend{}
			drv, err := dag.NewDriver(dag.DriverConfig{
				Backend:  rec,
				CacheDir: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("NewDriver: %v", err)
			}
			defer drv.Close()

			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:      modDir,
				Target:   spec,
				OptLevel: build.OptO2,
				LTO:      ltoMode,
			}, true, ".")
			if err != nil {
				t.Fatalf("InspectPackages(lto=%s): %v", ltoMode, err)
			}
			art := arts["main"]
			if art == nil || len(art.Bitcode) == 0 || len(art.Object) != 0 {
				t.Fatalf("expected non-empty Bitcode and empty Object for LTO=%s, got bc=%d obj=%d",
					ltoMode, len(art.Bitcode), len(art.Object))
			}

			rec.mu.Lock()
			calls := append([]recordedCall(nil), rec.calls...)
			rec.mu.Unlock()
			if len(calls) != 1 {
				t.Fatalf("expected exactly 1 CompileCGU call for main, got %d: %+v", len(calls), calls)
			}
			if calls[0].emitObject || !calls[0].emitBitcode {
				t.Fatalf("LTO=%s must set EmitObject=false EmitBitcode=true, got %+v", ltoMode, calls[0])
			}
		})
	}
}

// TestRegression_DriverFlagsTestAndTrim verifies:
//   - DiskCache.Trim() is triggered automatically and writes trim.txt;
//   - Driver.Test returns ErrTestNotImplemented cleanly;
//   - Unsupported -cover and -pgo flags fail explicitly instead of being ignored.
func TestRegression_DriverFlagsTestAndTrim(t *testing.T) {
	cacheDir := t.TempDir()
	rec := &recordingLTOBackend{}
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:  rec,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	// Driver.Close waits for the non-blocking Trim goroutine to finish.
	if _, err := drv.Test(context.Background(), build.Config{}, "."); !errors.Is(err, dag.ErrTestNotImplemented) {
		t.Fatalf("Driver.Test error = %v, want ErrTestNotImplemented", err)
	}
	if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{Cover: true}, "."); err == nil || !strings.Contains(err.Error(), "-cover") {
		t.Fatalf("expected explicit -cover error, got %v", err)
	}
	if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{PGOProfile: "cpu.prof"}, "."); err == nil || !strings.Contains(err.Error(), "-pgo") {
		t.Fatalf("expected explicit -pgo error, got %v", err)
	}
	if err := drv.Close(); err != nil {
		t.Fatalf("Driver.Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "trim.txt")); err != nil {
		t.Fatalf("expected DiskCache.Trim to write trim.txt in %s: %v", cacheDir, err)
	}
}
