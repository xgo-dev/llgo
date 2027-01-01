package dag_test

import (
	"context"
	"crypto/sha256"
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

type capturingBackend struct {
	inner backend.Backend
	mu    sync.Mutex
	cgus  []*lir.CGU
}

func (b *capturingBackend) ID() string            { return b.inner.ID() }
func (b *capturingBackend) Fingerprint() [32]byte { return b.inner.Fingerprint() }
func (b *capturingBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	b.mu.Lock()
	b.cgus = append(b.cgus, cgu)
	b.mu.Unlock()
	return b.inner.CompileCGU(cgu, opts)
}
func (b *capturingBackend) Close() error { return b.inner.Close() }

func (b *capturingBackend) findCGU(id string) *lir.CGU {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.cgus) - 1; i >= 0; i-- {
		if b.cgus[i].ID == id {
			return b.cgus[i]
		}
	}
	return nil
}

func (b *capturingBackend) findCGUsForPkg(pkgID string) []*lir.CGU {
	b.mu.Lock()
	defer b.mu.Unlock()
	prefix := pkgID + "#"
	var out []*lir.CGU
	for _, c := range b.cgus {
		if c.ID == pkgID || strings.HasPrefix(c.ID, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func cguMainCallOrder(cgu *lir.CGU) []string {
	if cgu == nil {
		return nil
	}
	var calls []string
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.Spec.Sym != "main" {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && v.AuxSym != "" {
					calls = append(calls, v.AuxSym)
				}
			}
		}
	}
	return calls
}

// TestRegression_WarmL2CacheDoesNotCaptureStaleContext verifies that when Build 1
// populates the disk cache, Build 2 hits disk L1/L2 under a short-lived context
// ctx2 that is immediately canceled, and Build 3 (fresh ctx) triggers lazy GoIR
// materialization for the cached dependency (e.g. changing -ldflags -X on dep),
// Build 3 succeeds cleanly without ever observing ctx2's cancellation.
func TestRegression_WarmL2CacheDoesNotCaptureStaleContext(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	cacheDir := sharedE2ECache(t)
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
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)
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
		CacheDir:   filepath.Join(t.TempDir(), "cache"),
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
	ltoThin     bool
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
		ltoThin:     opts.LTOThin,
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
				CacheDir: filepath.Join(t.TempDir(), "cache"),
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
			wantThin := ltoMode == "thin"
			if calls[0].emitObject || !calls[0].emitBitcode || calls[0].ltoThin != wantThin {
				t.Fatalf("LTO=%s must set EmitObject=false EmitBitcode=true LTOThin=%v, got %+v", ltoMode, wantThin, calls[0])
			}
		})
	}
}

// TestRegression_DriverFlagsTestAndTrim verifies:
//   - DiskCache.Trim() is triggered automatically and writes trim.txt;
//   - Driver.Test reports [no test files] cleanly on a package without tests;
//   - Unsupported -cover and -pgo flags fail explicitly instead of being ignored.
func TestRegression_DriverFlagsTestAndTrim(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "cache")
	noTestDir := t.TempDir()
	writeTestFile(t, noTestDir, "go.mod", "module example.com/notests\n\ngo 1.24\n")
	writeTestFile(t, noTestDir, "lib.go", "package notests\n\nfunc Value() int { return 1 }\n")

	rec := &recordingLTOBackend{}
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:  rec,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	// Driver.Close waits for the non-blocking Trim goroutine to finish.
	tRes, err := drv.Test(context.Background(), build.Config{Dir: noTestDir}, ".")
	if err != nil {
		t.Fatalf("Driver.Test on package without tests failed: %v", err)
	}
	if len(tRes) != 1 || !tRes[0].Passed || !tRes[0].NoTestFiles || tRes[0].PkgPath != "example.com/notests" {
		t.Fatalf("unexpected Driver.Test result for no-test package: %+v", tRes)
	}
	if _, _, err := drv.BuildWithMetrics(context.Background(), build.Config{Cover: true, CoverMode: "bogus"}, "."); err == nil || !strings.Contains(err.Error(), "-cover") {
		t.Fatalf("expected explicit -covermode error, got %v", err)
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

// TestRegression_RelativeDirAndOutputPathHitsL4Cache verifies that resolveOutputPath
// normalizes relative cfg.Dir + relative cfg.OutputPath to an absolute path once
// so linker.Link does not double-join cfg.Dir and both cold and warm builds hit L4.
func TestRegression_RelativeDirAndOutputPathHitsL4Cache(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	rootDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	subDir := filepath.Join(rootDir, "submod")

	writeTestFile(t, subDir, "go.mod", "module example.com/relout\n\ngo 1.24\n")
	writeTestFile(t, subDir, "main.go", "package main\n\nfunc main() { println(\"rel-ok\") }\n")

	t.Chdir(rootDir)

	drv := newTestDriver(t, be, cacheDir)
	cfg := build.Config{
		Dir:        "submod",
		OutputPath: filepath.Join("bin", "app"),
		Target:     spec,
		OptLevel:   build.OptO2,
	}

	res1, m1, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("cold relative BuildWithMetrics failed: %v", err)
	}
	if !filepath.IsAbs(res1.OutputPath) {
		t.Fatalf("expected absolute OutputPath, got %q", res1.OutputPath)
	}
	wantAbs, err := filepath.Abs(filepath.Join("submod", "bin", "app"))
	if err != nil {
		t.Fatal(err)
	}
	if res1.OutputPath != wantAbs {
		t.Fatalf("OutputPath = %q, want %q", res1.OutputPath, wantAbs)
	}
	doubleJoined := filepath.Join(subDir, "submod", "bin", "app")
	if _, err := os.Stat(doubleJoined); err == nil {
		t.Fatalf("unexpected double-joined output binary at %q", doubleJoined)
	}
	if !m1.Relinked {
		t.Fatal("cold build expected Relinked=true")
	}
	if got := runNativeBinary(t, res1.OutputPath); got != "rel-ok" {
		t.Fatalf("cold binary output = %q, want rel-ok", got)
	}

	// Warm build must hit L4 link cache without relinking.
	res2, m2, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm relative BuildWithMetrics failed: %v", err)
	}
	if m2.Relinked || res2.OutputPath != res1.OutputPath {
		t.Fatalf("warm build expected L4 hit (Relinked=false, same path), got relinked=%v path=%q", m2.Relinked, res2.OutputPath)
	}

	// Removing the output binary must restore cleanly from L4 cache without relinking.
	if err := os.Remove(res1.OutputPath); err != nil {
		t.Fatalf("remove binary: %v", err)
	}
	res3, m3, err := drv.BuildWithMetrics(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("warm restore BuildWithMetrics failed: %v", err)
	}
	if m3.Relinked {
		t.Fatal("warm restore after deleting output binary expected L4 cache hit (Relinked=false)")
	}
	if got := runNativeBinary(t, res3.OutputPath); got != "rel-ok" {
		t.Fatalf("restored binary output = %q, want rel-ok", got)
	}
}

// TestRegression_SynthesizedRuntimeInitCalledByEntryMain verifies that when
// "runtime" is not in reachableOrder and the synthesized pure-Go runtime unit
// defines runtime.init, entry main prepends "runtime.init" before user package
// inits on both cold and warm-runtime-cache builds.
func TestRegression_SynthesizedRuntimeInitCalledByEntryMain(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/synthrtinit\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

var msg string

func init() {
	msg = "user-init-ran"
}

func main() {
	println(msg)
}
`)

	cap1 := &capturingBackend{inner: be}
	drv1, err := dag.NewDriver(dag.DriverConfig{
		Backend:   cap1,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver(1): %v", err)
	}

	bin1 := filepath.Join(t.TempDir(), "synth1")
	res1, _, err := drv1.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin1,
		Target:     spec,
		OptLevel:   build.OptO2,
	}, ".")
	if err != nil {
		t.Fatalf("cold build failed: %v", err)
	}
	if got := runNativeBinary(t, res1.OutputPath); got != "user-init-ran" {
		t.Fatalf("cold binary output = %q, want user-init-ran", got)
	}

	rtCGUs := cap1.findCGUsForPkg("runtime")
	if len(rtCGUs) == 0 {
		t.Fatal("expected synthesized runtime CGU (or shards) to be compiled on cold build")
	}
	rtHasInit := false
	for _, rtCGU := range rtCGUs {
		for _, fn := range rtCGU.Funcs {
			if fn != nil && fn.Spec.Sym == "runtime.init" && fn.NumBlocks() > 0 {
				rtHasInit = true
				break
			}
		}
	}
	if !rtHasInit {
		t.Fatal("expected synthesized pure-Go runtime unit to define runtime.init")
	}
	calls1 := cguMainCallOrder(cap1.findCGU("llgo.entry.main"))
	wantCalls1 := []string{"runtime.init", "main.$registerGCRoots", "main.init", "main.main"}
	if strings.Join(calls1, ",") != strings.Join(wantCalls1, ",") {
		t.Fatalf("cold entry main call order = %v, want %v", calls1, wantCalls1)
	}

	// Build 2 on a fresh driver sharing cacheDir: synthesized runtime hits DiskCache
	// (testing cached runtime.init metadata), while adding a dep package forces a
	// new llgo.entry.main CGU to be synthesized.
	writeTestFile(t, modDir, "dep/dep.go", "package dep\n\nvar Tag string\nfunc init() { Tag = \"dep\" }\n")
	writeTestFile(t, modDir, "main.go", `package main

import "example.com/synthrtinit/dep"

var msg string

func init() {
	msg = dep.Tag + "->main"
}

func main() {
	println(msg)
}
`)
	cap2 := &capturingBackend{inner: be}
	drv2, err := dag.NewDriver(dag.DriverConfig{
		Backend:   cap2,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver(2): %v", err)
	}
	bin2 := filepath.Join(t.TempDir(), "synth2")
	res2, _, err := drv2.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		OutputPath: bin2,
		Target:     spec,
		OptLevel:   build.OptO2,
	}, ".")
	if err != nil {
		t.Fatalf("warm-runtime build failed: %v", err)
	}
	if got := runNativeBinary(t, res2.OutputPath); got != "dep->main" {
		t.Fatalf("warm-runtime binary output = %q, want dep->main", got)
	}
	if len(cap2.findCGUsForPkg("runtime")) != 0 {
		t.Fatal("expected synthesized runtime unit to hit DiskCache on build 2")
	}
	calls2 := cguMainCallOrder(cap2.findCGU("llgo.entry.main"))
	wantCalls2 := []string{
		"runtime.init",
		"example.com/synthrtinit/dep.$registerGCRoots",
		"main.$registerGCRoots",
		"example.com/synthrtinit/dep.init",
		"runtime.ehCheckUncaught",
		"main.init",
		"runtime.ehCheckUncaught",
		"main.main",
		"runtime.ehCheckUncaught",
	}
	if strings.Join(calls2, ",") != strings.Join(wantCalls2, ",") {
		t.Fatalf("warm-runtime entry main call order = %v, want %v", calls2, wantCalls2)
	}
}
