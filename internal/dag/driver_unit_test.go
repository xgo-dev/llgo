package dag

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type stubUnitBackend struct {
	onCompile func(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error)
}

func (b *stubUnitBackend) ID() string { return "stub-unit" }
func (b *stubUnitBackend) Fingerprint() [32]byte {
	return sha256.Sum256([]byte("stub-unit-v1"))
}
func (b *stubUnitBackend) CompileCGU(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
	if b.onCompile != nil {
		return b.onCompile(cgu, opts)
	}
	return &backend.CompileOutput{Object: []byte("obj:" + cgu.ID)}, nil
}
func (b *stubUnitBackend) Close() error { return nil }

func writeUnitFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

func TestL2EntryConcurrentSnapshots(t *testing.T) {
	entry := &l2Entry{
		pkgPath: "example.com/snap",
		asmSigs: map[string]plan9asm.FuncSig{
			"f0": {ABI: plan9asm.ABI0},
		},
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			entry.pkgMu.Lock()
			entry.pkg = &goir.Package{}
			entry.asmSigs = map[string]plan9asm.FuncSig{
				fmt.Sprintf("f%d", i): {ABI: plan9asm.ABI0},
			}
			entry.pkgMu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_ = entry.pkgSnapshot()
			snap := entry.asmSigsSnapshot()
			if snap != nil {
				snap["mutated"] = plan9asm.FuncSig{}
			}
		}
	}()
	wg.Wait()

	final := entry.asmSigsSnapshot()
	if _, leaked := final["mutated"]; leaked {
		t.Fatal("mutating asmSigsSnapshot must not mutate underlying l2Entry.asmSigs")
	}
}

func TestDriverScheduleTrimCloseRaceStress(t *testing.T) {
	staleTS := fmt.Appendf(nil, "%d\n", time.Now().Add(-48*time.Hour).Unix())
	for iter := range 40 {
		base := t.TempDir()
		drv, err := NewDriver(DriverConfig{
			Backend:  &stubUnitBackend{},
			CacheDir: filepath.Join(base, "primary"),
		})
		if err != nil {
			t.Fatalf("iter %d NewDriver: %v", iter, err)
		}

		caches := make([]*DiskCache, 4)
		for j := range caches {
			dir := filepath.Join(base, fmt.Sprintf("extra-%d", j))
			dc, err := OpenDiskCache(dir, DiskCacheOptions{})
			if err != nil {
				t.Fatalf("OpenDiskCache: %v", err)
			}
			if j%2 == 0 {
				if err := os.WriteFile(filepath.Join(dir, "trim.txt"), staleTS, 0o644); err != nil {
					t.Fatalf("write stale trim.txt: %v", err)
				}
			}
			caches[j] = dc
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, dc := range caches {
			wg.Add(1)
			go func(c *DiskCache) {
				defer wg.Done()
				<-start
				drv.scheduleTrim(c)
			}(dc)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := drv.Close(); err != nil {
				t.Errorf("iter %d Close: %v", iter, err)
			}
		}()
		close(start)
		wg.Wait()

		// Calling Close a second time and scheduleTrim after Close must be safe no-ops.
		if err := drv.Close(); err != nil {
			t.Fatalf("iter %d second Close: %v", iter, err)
		}
		drv.scheduleTrim(caches[0])
	}
}

func TestEffectiveOverlayMapPropagatesError(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	brokenGOROOT := t.TempDir()
	badTC := &toolchain.GoToolchain{
		GOROOT:  brokenGOROOT,
		Version: "go1.24.0",
		Minor:   24,
	}
	if _, _, err := drv.effectiveOverlayMap(spec, badTC, nil); err == nil {
		t.Fatal("expected effectiveOverlayMap to propagate overlay.BuildOverlayMap error for broken GOROOT")
	}

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/badov\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "main.go", "package main\nfunc main() {}\n")
	_, _, err = drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		Toolchain: &toolchain.Set{Go: badTC},
	}, ".")
	if err == nil || !strings.Contains(err.Error(), "runtime overlay") {
		t.Fatalf("expected BuildWithMetrics to fail with runtime overlay error, got %v", err)
	}
}

func TestDriverMemoryBudgetDefaultsAndDisableSentinel(t *testing.T) {
	drvDefault, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver(default): %v", err)
	}
	defer drvDefault.Close()
	if drvDefault.memory.WorkBytes != DefaultWorkBytes {
		t.Fatalf("WorkBytes = %d, want %d", drvDefault.memory.WorkBytes, DefaultWorkBytes)
	}
	if drvDefault.l1Cache.MaxBytes() != DefaultPackageCacheBytes/2 || drvDefault.l2Cache.MaxBytes() != DefaultPackageCacheBytes {
		t.Fatalf("default L1/L2 caps = (%d, %d), want (%d, %d)",
			drvDefault.l1Cache.MaxBytes(), drvDefault.l2Cache.MaxBytes(),
			DefaultPackageCacheBytes/2, DefaultPackageCacheBytes)
	}

	drvDisabled, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
		Memory: MemoryBudget{
			PackageCacheBytes: -1,
			PlanCacheBytes:    -1,
		},
	})
	if err != nil {
		t.Fatalf("NewDriver(disabled): %v", err)
	}
	defer drvDisabled.Close()
	if drvDisabled.memory.WorkBytes != DefaultWorkBytes {
		t.Fatalf("disabled driver WorkBytes = %d, want %d", drvDisabled.memory.WorkBytes, DefaultWorkBytes)
	}
	if drvDisabled.l1Cache.MaxBytes() != 0 || drvDisabled.l2Cache.MaxBytes() != 0 {
		t.Fatalf("expected disabled L1/L2 caches to have MaxBytes=0, got (%d, %d)",
			drvDisabled.l1Cache.MaxBytes(), drvDisabled.l2Cache.MaxBytes())
	}
	if drvDisabled.l1Cache.Put([32]byte{1}, &l1Entry{}, 16) {
		t.Fatal("disabled l1Cache must reject Put")
	}
	if drvDisabled.l2Cache.Put([32]byte{2}, &l2Entry{}, 16) {
		t.Fatal("disabled l2Cache must reject Put")
	}
	facts := ipa.Analyze(nil, ipa.PlanOptions{})
	if drvDisabled.planCache.Put([32]byte{3}, facts) {
		t.Fatal("disabled planCache must reject Put")
	}
}

func TestOpenDiskCacheSecurityAndDefaultCacheDir(t *testing.T) {
	t.Run("missing_user_cache_dir_returns_error", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("LOCALAPPDATA", "")
		t.Setenv("APPDATA", "")
		if dir, err := DefaultCacheDir(); err == nil {
			t.Fatalf("expected DefaultCacheDir to fail when user cache env is unset, got %q", dir)
		}
		if _, err := NewDriver(DriverConfig{Backend: &stubUnitBackend{}}); err == nil {
			t.Fatal("expected NewDriver with empty CacheDir and unset user cache dir to fail instead of using os.TempDir")
		}
	})

	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		return
	}

	t.Run("created_with_0700", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "fresh-cache")
		if _, err := OpenDiskCache(dir, DiskCacheOptions{}); err != nil {
			t.Fatalf("OpenDiskCache(fresh): %v", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("fresh cache dir perm = %04o, want 0700", perm)
		}
	})

	t.Run("rejects_symlink", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real")
		if err := os.Mkdir(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		symDir := filepath.Join(t.TempDir(), "sym-cache")
		if err := os.Symlink(realDir, symDir); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenDiskCache(symDir, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected OpenDiskCache to reject symlink, got %v", err)
		}
	})

	t.Run("rejects_group_or_world_writable", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o777, 0o775, 0o702} {
			dir := filepath.Join(t.TempDir(), fmt.Sprintf("mode-%04o", mode))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenDiskCache(dir, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "insecure permissions") {
				t.Fatalf("expected OpenDiskCache to reject mode %04o dir, got %v", mode, err)
			}
		}
	})
}

func TestResolveNativeToolchainCacheKeyAndNoDegradedCaching(t *testing.T) {
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	// Force toolchain.ResolveNative to fail cleanly.
	t.Setenv("LLGO_LLVM_CONFIG", filepath.Join(t.TempDir(), "nonexistent-llvm-config"))

	crossOS, crossArch := "linux", "amd64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		crossOS, crossArch = "darwin", "arm64"
	}
	crossSpec, err := target.Resolve(crossOS, crossArch, "")
	if err != nil {
		t.Fatalf("target.Resolve cross: %v", err)
	}
	if _, err := drv.resolveNativeToolchain(build.Config{}, crossSpec, t.TempDir()); err == nil {
		t.Fatal("expected resolveNativeToolchain to return ResolveNative error for cross target")
	}

	hostSpec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve host: %v", err)
	}
	// Even if clang-only fallback is returned for host builds, it MUST NOT be cached.
	_, _ = drv.resolveNativeToolchain(build.Config{}, hostSpec, t.TempDir())

	drv.tcMu.Lock()
	cachedCount := len(drv.nativeByID)
	drv.tcMu.Unlock()
	if cachedCount != 0 {
		t.Fatalf("degraded native toolchain fallback must never be cached, got %d entries", cachedCount)
	}

	// Verify distinct cacheDirs map to distinct cache keys when ResolveNative succeeds.
	cacheA := filepath.Join(t.TempDir(), "cache-a")
	cacheB := filepath.Join(t.TempDir(), "cache-b")
	ntA := &toolchain.NativeToolchain{Clang: "/a/clang"}
	ntB := &toolchain.NativeToolchain{Clang: "/b/clang"}
	keyA := hostSpec.GOOS + "/" + hostSpec.GOARCH + "/" + hostSpec.Triple + "\x00" + filepath.Clean(cacheA)
	keyB := hostSpec.GOOS + "/" + hostSpec.GOARCH + "/" + hostSpec.Triple + "\x00" + filepath.Clean(cacheB)
	if keyA == keyB {
		t.Fatalf("expected distinct nativeByID keys for distinct cache dirs, both %q", keyA)
	}
	drv.tcMu.Lock()
	drv.nativeByID[keyA] = ntA
	drv.nativeByID[keyB] = ntB
	drv.tcMu.Unlock()

	gotA, err := drv.resolveNativeToolchain(build.Config{}, hostSpec, cacheA)
	if err != nil || gotA != ntA {
		t.Fatalf("resolveNativeToolchain(cacheA) = (%v, %v), want %v", gotA, err, ntA)
	}
	gotB, err := drv.resolveNativeToolchain(build.Config{}, hostSpec, cacheB)
	if err != nil || gotB != ntB {
		t.Fatalf("resolveNativeToolchain(cacheB) = (%v, %v), want %v", gotB, err, ntB)
	}
}

func TestMakeBodyReaderPropagatesMaterializeError(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/brerr\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "dep/dep.go", "package dep\n\nfunc Helper(x int) int { return x + 1 }\n")
	writeUnitFile(t, modDir, "main.go", "package main\n\nimport \"example.com/brerr/dep\"\n\nfunc main() { println(dep.Helper(41)) }\n")

	cfg := build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO2,
	}
	sched := drv.newSessionScheduler(2)
	metrics := &BuildMetrics{}
	prep, err := drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, drv.diskCache, sched, metrics, nil)
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA: %v", err)
	}

	// Simulate an evicted dependency GoIR whose lazy materialization fails.
	depPath := "example.com/brerr/dep"
	depL2 := prep.l2ByPkg[depPath]
	if depL2 == nil {
		t.Fatalf("missing l2Entry for %s", depPath)
	}
	depL2.pkgMu.Lock()
	depL2.pkg = nil
	depL2.exportPkg = nil
	depL2.pkgMu.Unlock()
	delete(prep.nodeByPkg, depPath)

	emptyCache, err := OpenDiskCache(filepath.Join(t.TempDir(), "empty-cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	br := drv.makeBodyReader(context.Background(), cfg, prep, emptyCache)
	_, _, _, err = drv.lowerPackageToCGU(
		context.Background(), cfg, prep, "main", emptyCache, coro.ModeStackless, gc.ProfilePrecise, br, 1, nil,
	)
	if err == nil || !strings.Contains(err.Error(), "materialize body") || !strings.Contains(err.Error(), "missing graph node") {
		t.Fatalf("expected lowerPackageToCGU to propagate materializeGoIR error from bodyReader, got %v", err)
	}
}

func TestDriverSharedGorootSourceImporter(t *testing.T) {
	specA, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(A): %v", err)
	}
	specB, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatalf("target.Resolve(B): %v", err)
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Skipf("Go toolchain unavailable: %v", err)
	}

	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	ov, ovDigest, err := drv.effectiveOverlayMap(specA, goTC, nil)
	if err != nil {
		t.Fatalf("effectiveOverlayMap: %v", err)
	}
	imp1 := drv.getGorootSourceImporter(specA, goTC, ov, ovDigest)
	imp2 := drv.getGorootSourceImporter(specA, goTC, ov, ovDigest)
	if imp1 != imp2 {
		t.Fatal("expected identical (target, GOROOT, overlay) to share one gorootSourceImporter")
	}
	if impDiffTarget := drv.getGorootSourceImporter(specB, goTC, ov, ovDigest); impDiffTarget == imp1 {
		t.Fatal("expected different target triple to use a distinct gorootSourceImporter")
	}
	if impDiffOv := drv.getGorootSourceImporter(specA, goTC, ov, sha256.Sum256([]byte("other-overlay"))); impDiffOv == imp1 {
		t.Fatal("expected different overlay digest to use a distinct gorootSourceImporter")
	}

	const workers = 8
	var wg sync.WaitGroup
	pkgs := make([]string, workers)
	errs := make([]error, workers)
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			p, ierr := imp1.newSessionImporter().Import("structs")
			if ierr != nil {
				errs[idx] = ierr
				return
			}
			pkgs[idx] = p.Name()
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("worker %d Import(structs) failed: %v", i, e)
		}
		if pkgs[i] != "structs" {
			t.Fatalf("worker %d pkg name = %q, want structs", i, pkgs[i])
		}
	}
	if loads := imp1.loadCount.Load(); loads != 1 {
		t.Fatalf("expected GOROOT LoadGraph to execute strictly once across %d concurrent cgo imports, got %d", workers, loads)
	}
}

func TestCompileReachableCGUsSingleDAGNoPhaseBarrier(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	fastPkg := "example.com/nobarrier/fast"
	slowPkg := "example.com/nobarrier/slow"
	fastCodegenStarted := make(chan struct{})
	var closeOnce sync.Once

	be := &stubUnitBackend{
		onCompile: func(cgu *lir.CGU, opts backend.Options) (*backend.CompileOutput, error) {
			if cgu.ID == fastPkg {
				closeOnce.Do(func() { close(fastCodegenStarted) })
			}
			return &backend.CompileOutput{Object: []byte("obj:" + cgu.ID)}, nil
		},
	}

	drv, err := NewDriver(DriverConfig{
		Backend:  be,
		CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	modDir := t.TempDir()
	writeUnitFile(t, modDir, "go.mod", "module example.com/nobarrier\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "fast/fast.go", "package fast\n\nfunc A() int { return 1 }\n")
	writeUnitFile(t, modDir, "slow/slow.go", "package slow\n\nfunc B() int { return 2 }\n")
	writeUnitFile(t, modDir, "main.go", "package main\n\nimport (\n\t\"example.com/nobarrier/fast\"\n\t\"example.com/nobarrier/slow\"\n)\n\nfunc main() { println(fast.A() + slow.B()) }\n")

	cfg := build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO2,
		Jobs:     4,
	}
	sched := drv.newSessionScheduler(4)
	metrics := &BuildMetrics{}
	prep, err := drv.prepareFrontendAndIPA(context.Background(), cfg, []string{"."}, drv.diskCache, sched, metrics, nil)
	if err != nil {
		t.Fatalf("prepareFrontendAndIPA: %v", err)
	}

	baseCfg := computeCodegenConfigDigest(spec, cfg, "precise", coro.ModeStackless)
	backendOpts := makeBackendOptions(spec, cfg, false, false, true)
	var counters codegenCounters
	actions, _ := drv.buildReachableCodegenActions(
		cfg, prep, drv.diskCache, 4, nil, gc.ProfilePrecise, coro.ModeStackless, baseCfg, backendOpts, &counters, nil,
	)

	// Verify single DAG: codegen:<fast> depends ONLY on midend:<fast>, not midend:<slow>.
	foundFastCG := false
	wrappedSlowMid := false
	for i := range actions {
		if actions[i].ID == "codegen:"+fastPkg {
			foundFastCG = true
			if !slices.Equal(actions[i].Deps, []string{"midend:" + fastPkg}) {
				t.Fatalf("codegen:%s deps = %v, want [midend:%s]", fastPkg, actions[i].Deps, fastPkg)
			}
		}
		if actions[i].ID == "midend:"+slowPkg {
			wrappedSlowMid = true
			origRun := actions[i].Run
			actions[i].Run = func(runCtx context.Context) error {
				select {
				case <-fastCodegenStarted:
				case <-time.After(10 * time.Second):
					return errors.New("deadlock: fast codegen did not start while slow midend was still running")
				case <-runCtx.Done():
					return runCtx.Err()
				}
				return origRun(runCtx)
			}
		}
	}
	if !foundFastCG || !wrappedSlowMid {
		t.Fatalf("expected both codegen:%s and midend:%s actions, found (%v, %v)", fastPkg, slowPkg, foundFastCG, wrappedSlowMid)
	}

	if _, err := sched.Run(context.Background(), actions); err != nil {
		t.Fatalf("single-DAG midend+codegen run failed: %v", err)
	}
	if counters.rebuiltCnt.Load() != 3 {
		t.Fatalf("expected 3 rebuilt packages, got %d", counters.rebuiltCnt.Load())
	}
}

func TestRunBoundedTasksConcurrencyAndCancel(t *testing.T) {
	var inFlight, peak atomic.Int32
	tasks := make([]func(context.Context) error, 8)
	for i := range tasks {
		tasks[i] = func(ctx context.Context) error {
			cur := inFlight.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			return nil
		}
	}
	if err := runBoundedTasks(context.Background(), 2, tasks); err != nil {
		t.Fatalf("runBoundedTasks failed: %v", err)
	}
	if got := peak.Load(); got > 2 || got < 1 {
		t.Fatalf("peak concurrency = %d, want in [1, 2]", got)
	}

	wantErr := errors.New("shard boom")
	errTasks := []func(context.Context) error{
		func(ctx context.Context) error { return wantErr },
		func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
	}
	if err := runBoundedTasks(context.Background(), 2, errTasks); !errors.Is(err, wantErr) {
		t.Fatalf("runBoundedTasks err = %v, want %v", err, wantErr)
	}
}

func TestLoadDiskL1RejectsMalformedVerLen(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	for _, badLen := range []uint32{0x7fffffff, 0xffffffff, 64} {
		l1Key := sha256.Sum256([]byte(fmt.Sprintf("bad-l1-%x", badLen)))
		raw := make([]byte, 4+32+4+4)
		copy(raw[0:4], diskL1BinMagic[:])
		binary.LittleEndian.PutUint32(raw[36:40], badLen)
		if _, err := dc.PutBytes(deriveDiskKey("llgo-disk-l1-v3", l1Key), raw); err != nil {
			t.Fatalf("PutBytes: %v", err)
		}
		if entry, ok := loadDiskL1(dc, l1Key); ok || entry != nil {
			t.Fatalf("loadDiskL1(verLen=0x%x) = (%v, %v), want (nil, false)", badLen, entry, ok)
		}
	}
}

func TestSaveDiskL2ExportIRSkipsWarmRewrite(t *testing.T) {
	dc, err := OpenDiskCache(filepath.Join(t.TempDir(), "cache"), DiskCacheOptions{})
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	l2Key := sha256.Sum256([]byte("warm-expir"))
	expKey := deriveDiskKey("llgo-disk-l2exp-v1", l2Key)
	sentinel := []byte("preexisting-cached-export-ir")
	if _, err := dc.PutBytes(expKey, sentinel); err != nil {
		t.Fatalf("PutBytes: %v", err)
	}

	p := goir.NewPackage("example.com/warm", 8, 8)
	p.Freeze()
	saveDiskL2ExportIR(dc, l2Key, p)

	ref, hit, err := dc.Get(expKey)
	if err != nil || !hit {
		t.Fatalf("Get(%x) = (%v, %v), want hit", expKey, hit, err)
	}
	got, err := os.ReadFile(ref.Path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != string(sentinel) {
		t.Fatalf("saveDiskL2ExportIR overwrote cached entry: got %q, want %q", got, sentinel)
	}
}
