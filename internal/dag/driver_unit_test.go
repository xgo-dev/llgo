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
	"testing/synctest"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/packages"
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

func TestDriverCloseWaitsForBackgroundCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &Driver{compiler: &compiler.Exec{}}
		if !d.beginBackgroundWork() {
			t.Fatal("open driver rejected work")
		}
		done := make(chan error, 1)
		go func() { done <- d.Close() }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Close returned before cleanup")
		default:
		}
		if _, err := d.emit(t.Context(), nil, "", backend.Options{}); err == nil || !strings.Contains(err.Error(), "driver is closed") {
			t.Fatalf("new emission during shutdown: %v", err)
		}
		d.pending.Done()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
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

	t.Run("marker_and_rejects_regular_file", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "llgo-cache")
		if IsDiskCacheDir(cacheDir) {
			t.Fatal("non-existent dir must not report IsDiskCacheDir=true")
		}
		dc, err := OpenDiskCache(cacheDir, DiskCacheOptions{})
		if err != nil {
			t.Fatalf("OpenDiskCache: %v", err)
		}
		if dc.Dir() != cacheDir || !IsDiskCacheDir(cacheDir) {
			t.Fatalf("expected IsDiskCacheDir(%q) == true after OpenDiskCache", cacheDir)
		}
		regFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(regFile, []byte("file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenDiskCache(regFile, DiskCacheOptions{}); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("expected OpenDiskCache on regular file to fail with not a directory, got %v", err)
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

func TestResolveOutputPathWindowsExeAndFallbackLinker(t *testing.T) {
	workDir := t.TempDir()
	entry := &packages.GraphNode{Dir: filepath.Join(workDir, "myapp")}
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

	gotWin, err := resolveOutputPath(build.Config{Dir: workDir}, winSpec, entry)
	if err != nil || gotWin != filepath.Join(workDir, "myapp.exe") {
		t.Fatalf("windows default output = (%q, %v), want myapp.exe", gotWin, err)
	}
	exeEntry := &packages.GraphNode{Dir: filepath.Join(workDir, "tool.exe")}
	gotNoDup, err := resolveOutputPath(build.Config{Dir: workDir}, winSpec, exeEntry)
	if err != nil || gotNoDup != filepath.Join(workDir, "tool.exe") {
		t.Fatalf("windows existing .exe output = (%q, %v), want tool.exe", gotNoDup, err)
	}
	gotLinux, err := resolveOutputPath(build.Config{Dir: workDir}, linuxSpec, entry)
	if err != nil || gotLinux != filepath.Join(workDir, "myapp") {
		t.Fatalf("linux default output = (%q, %v), want myapp", gotLinux, err)
	}

	wantSibling := `C:\Program Files\LLVM\bin\lld-link.exe`
	gotSib := findWindowsFallbackLinkerWith(
		`C:\Program Files\LLVM\bin\clang.exe`,
		func(p string) bool { return p == wantSibling },
		func(string) (string, error) { return "", os.ErrNotExist },
	)
	if gotSib != wantSibling {
		t.Fatalf("sibling lld-link.exe = %q, want %q", gotSib, wantSibling)
	}
	gotLook := findWindowsFallbackLinkerWith(
		`C:\custom\clang.exe`,
		func(string) bool { return false },
		func(name string) (string, error) {
			if name == "lld-link" {
				return `D:\llvm\bin\lld-link.exe`, nil
			}
			return "", os.ErrNotExist
		},
	)
	if gotLook != `D:\llvm\bin\lld-link.exe` {
		t.Fatalf("LookPath fallback = %q, want D:\\llvm\\bin\\lld-link.exe", gotLook)
	}

	// Well-known Windows LLVM candidates honor env vars and omit unauthenticated MSYS2 paths.
	env := map[string]string{
		"ProgramFiles":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`,
		"USERPROFILE":       `C:\Users\builder`,
		"ProgramData":       `C:\ProgramData`,
		"MSYS2_ROOT":        `D:\msys64`,
	}
	cands := toolchain.WellKnownWindowsLLVMPaths("clang", func(k string) string { return env[k] })
	for _, want := range []string{
		`C:\Program Files\LLVM\bin\clang.exe`,
		`C:\Users\builder\scoop\apps\llvm\current\bin\clang.exe`,
		`C:\ProgramData\chocolatey\bin\clang.exe`,
		`D:\msys64\clang64\bin\clang.exe`,
	} {
		if !slices.Contains(cands, want) {
			t.Errorf("WellKnownWindowsLLVMPaths missing %q; got %v", want, cands)
		}
	}
	empty := toolchain.WellKnownWindowsLLVMPaths("clang", func(string) string { return "" })
	for _, forbidden := range []string{`C:\msys64\clang64\bin\clang.exe`, `C:\msys64\clangarm64\bin\clang.exe`} {
		if slices.Contains(empty, forbidden) {
			t.Errorf("WellKnownWindowsLLVMPaths must not include unauthenticated %q without MSYS2_ROOT", forbidden)
		}
	}
}

func TestDriverGuardsOverlayCacheBudgetAndToolchainCache(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	drv, err := NewDriver(DriverConfig{
		Backend:  &stubUnitBackend{},
		CacheDir: filepath.Join(t.TempDir(), "cache"),
		Memory:   MemoryBudget{PackageCacheBytes: -1, PlanCacheBytes: -1},
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	// Disable sentinel (-1) turns off in-memory L1/L2/plan caches.
	if drv.l1Cache.MaxBytes() != 0 || drv.l2Cache.MaxBytes() != 0 ||
		drv.l1Cache.Put([32]byte{1}, &l1Entry{}, 16) ||
		drv.l2Cache.Put([32]byte{2}, &l2Entry{}, 16) ||
		drv.planCache.Put([32]byte{3}, ipa.Analyze(nil, ipa.PlanOptions{})) {
		t.Fatal("disabled memory budget caches must reject Put")
	}

	// effectiveOverlayMap propagates broken GOROOT errors instead of silently ignoring them.
	badTC := &toolchain.GoToolchain{GOROOT: t.TempDir(), Version: "go1.24.0", Minor: 24}
	if _, _, err := drv.effectiveOverlayMap(spec, badTC, nil); err == nil {
		t.Fatal("expected effectiveOverlayMap error for broken GOROOT")
	}

	// Degraded native toolchain fallback must never be cached, and distinct cacheDirs use distinct keys.
	t.Setenv("LLGO_LLVM_CONFIG", filepath.Join(t.TempDir(), "nonexistent-llvm-config"))
	hostSpec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = drv.resolveNativeToolchain(build.Config{}, hostSpec, t.TempDir())
	drv.tcMu.Lock()
	cachedCount := len(drv.nativeByID)
	drv.tcMu.Unlock()
	if cachedCount != 0 {
		t.Fatalf("degraded native toolchain fallback must never be cached, got %d entries", cachedCount)
	}
	cacheA, cacheB := filepath.Join(t.TempDir(), "cache-a"), filepath.Join(t.TempDir(), "cache-b")
	ntA, ntB := &toolchain.NativeToolchain{Clang: "/a/clang"}, &toolchain.NativeToolchain{Clang: "/b/clang"}
	drv.tcMu.Lock()
	drv.nativeByID[hostSpec.GOOS+"/"+hostSpec.GOARCH+"/"+hostSpec.Triple+"\x00"+filepath.Clean(cacheA)] = ntA
	drv.nativeByID[hostSpec.GOOS+"/"+hostSpec.GOARCH+"/"+hostSpec.Triple+"\x00"+filepath.Clean(cacheB)] = ntB
	drv.tcMu.Unlock()
	if gotA, err := drv.resolveNativeToolchain(build.Config{}, hostSpec, cacheA); err != nil || gotA != ntA {
		t.Fatalf("resolveNativeToolchain(cacheA) = (%v, %v), want %v", gotA, err, ntA)
	}
	if gotB, err := drv.resolveNativeToolchain(build.Config{}, hostSpec, cacheB); err != nil || gotB != ntB {
		t.Fatalf("resolveNativeToolchain(cacheB) = (%v, %v), want %v", gotB, err, ntB)
	}
}

func TestCompileReachableCGUsSingleDAGNoBarrier(t *testing.T) {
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
