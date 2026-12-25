package llvm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

const (
	envFakeClangMode = "LLGO_TEST_FAKE_CLANG_MODE"
	envFakeClangLog  = "LLGO_TEST_FAKE_CLANG_LOG"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(envFakeClangMode); mode != "" {
		os.Exit(runFakeClangMain(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func appendFakeClangLog(entry string) {
	logPath := os.Getenv(envFakeClangLog)
	if logPath == "" {
		return
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(f, entry)
	_ = f.Close()
}

func runFakeClangMain(mode string, args []string) int {
	if slices.Contains(args, "--version") {
		appendFakeClangLog("version")
		switch mode {
		case "apple":
			fmt.Println("Apple clang version 17.0.0 (clang-1700.0.13.3)")
			return 0
		case "old15":
			fmt.Println("clang version 15.0.7")
			return 0
		case "empty_ver":
			return 0
		case "fail_ver":
			fmt.Fprintln(os.Stderr, "version failed")
			return 1
		default:
			fmt.Println("Homebrew clang version 22.1.8")
			fmt.Println("Target: x86_64-unknown-linux-gnu")
			return 0
		}
	}

	if slices.Contains(args, "-###") {
		appendFakeClangLog("probe")
		outArg := cc1OutSentinel
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-o" {
				outArg = args[i+1]
				break
			}
		}
		switch mode {
		case "probe_fail":
			fmt.Fprintln(os.Stderr, "probe failed")
			return 1
		case "probe_bad":
			fmt.Fprintln(os.Stderr, "not a quoted cc1 invocation")
			return 0
		case "probe_missing_exe":
			fmt.Fprintf(os.Stderr, "\"/nonexistent/llgo-missing-cc1\" \"-cc1\" \"-o\" %q \"-x\" \"ir\" \"-\"\n", outArg)
			return 0
		default:
			selfExe, err := os.Executable()
			if err != nil {
				selfExe = os.Args[0]
			}
			fmt.Fprintf(os.Stderr, "%q \"-cc1\" \"-triple\" \"x86_64-unknown-linux-gnu\" \"-fdebug-compilation-dir=/old/dir\" \"-fcoverage-compilation-dir=/old/dir\" \"-o\" %q \"-x\" \"ir\" \"-\"\n", selfExe, outArg)
			return 0
		}
	}

	isCC1 := len(args) > 0 && args[0] == "-cc1"
	if isCC1 {
		appendFakeClangLog("cc1")
		if mode == "cc1_fail" {
			fmt.Fprintln(os.Stderr, "fake cc1 failure")
			return 1
		}
		if mode == "cc1_fail_silent" {
			return 1
		}
	} else {
		appendFakeClangLog("driver")
		if mode == "driver_fail" {
			fmt.Fprintln(os.Stderr, "fake driver failure")
			return 1
		}
		if mode == "driver_fail_silent" {
			return 1
		}
	}

	inBytes, _ := io.ReadAll(os.Stdin)
	outPath := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-o" {
			outPath = args[i+1]
			break
		}
	}
	if outPath == "" {
		fmt.Fprintln(os.Stderr, "missing -o")
		return 1
	}
	tag := "DRV"
	if isCC1 {
		tag = "CC1"
	}
	payload := fmt.Sprintf("%s:%d", tag, len(inBytes))
	if err := os.WriteFile(outPath, []byte(payload), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write failed: %v\n", err)
		return 1
	}
	return 0
}

func makeFakeClangBinary(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dst := filepath.Join(dir, name)
	srcF, err := os.Open(selfExe)
	if err != nil {
		t.Fatalf("open self exe: %v", err)
	}
	defer srcF.Close()
	dstF, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create fake clang: %v", err)
	}
	if _, err := io.Copy(dstF, srcF); err != nil {
		_ = dstF.Close()
		t.Fatalf("copy fake clang: %v", err)
	}
	if err := dstF.Close(); err != nil {
		t.Fatalf("close fake clang: %v", err)
	}
	return dst
}

func minimalProbeTestCGU() *lir.CGU {
	cgu := lir.NewCGU("example.com/probe", 8)
	i64 := cgu.AddType(lir.PhysI64, 8, 8)
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "example.com/probe.Id",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i64}}, Results: []lir.TypeID{i64}},
	})
	blk := fn.AddBlock()
	p0 := fn.AddValue(blk, lir.OpParam, i64, 0, "")
	fn.SetBlock(blk, lir.BlockRet, []ssa.ValueID{p0}, nil)
	return cgu
}

func resetMemClangProbes() {
	memClangProbeMu.Lock()
	clear(memClangProbes)
	memClangProbeMu.Unlock()
}

func TestFakeClangProbeCacheAndDirectCC1Lifecycle(t *testing.T) {
	binDir := t.TempDir()
	fakeClang := makeFakeClangBinary(t, binDir, "fake-clang")
	cacheDir := t.TempDir()
	tmpDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "clang.log")

	t.Setenv("LLGO_CACHE", cacheDir)
	t.Setenv(envFakeClangMode, "llvm22")
	t.Setenv(envFakeClangLog, logPath)
	resetMemClangProbes()
	defer resetMemClangProbes()

	// 1. Cold Backend creation probes version once and persists clang-probe-v1.json.
	b1, err := New(Config{ClangPath: fakeClang, TempDir: tmpDir})
	if err != nil {
		t.Fatalf("New(b1): %v", err)
	}
	if b1.ClangPath() != fakeClang || b1.ClangMajorVersion() != 22 || b1.useLegacyNoCapture() {
		t.Fatalf("unexpected b1 info: path=%q ver=%q major=%d legacy=%v", b1.ClangPath(), b1.ClangVersion(), b1.ClangMajorVersion(), b1.useLegacyNoCapture())
	}

	// Second Backend with same stat identity hits in-memory probe cache (no extra --version).
	bMem, err := New(Config{ClangPath: fakeClang, TempDir: tmpDir})
	if err != nil {
		t.Fatalf("New(bMem): %v", err)
	}
	_ = bMem.Close()

	// Verify CompileCGU (obj + bc) and CompileIR with async -cc1 probe + subsequent -cc1 fast path.
	cgu := minimalProbeTestCGU()
	opts := backend.Options{
		Target:      &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		OptLevel:    backend.OptO2,
		DebugInfo:   true,
		EmitIR:      true,
		EmitObject:  true,
		EmitBitcode: true,
	}
	out1, err := b1.CompileCGU(cgu, opts)
	if err != nil {
		t.Fatalf("b1.CompileCGU(1): %v", err)
	}
	if len(out1.Object) == 0 || len(out1.Bitcode) == 0 || out1.IR == "" {
		t.Fatalf("expected non-empty obj/bc/ir outputs")
	}

	// Wait for background async -cc1 probe goroutines to finish and save disk cache.
	b1.probeWG.Wait()

	// Second call on b1 must hit the cached -cc1 template on Unix.
	out2, err := b1.CompileIR(out1.IR, opts)
	if err != nil {
		t.Fatalf("b1.CompileIR(2): %v", err)
	}
	if runtime.GOOS != "windows" {
		if !bytes.HasPrefix(out2.Object, []byte("CC1:")) || !bytes.HasPrefix(out2.Bitcode, []byte("CC1:")) {
			t.Fatalf("expected direct -cc1 fast path on second call, got obj=%q bc=%q", out2.Object, out2.Bitcode)
		}
	}
	if err := b1.Close(); err != nil {
		t.Fatalf("b1.Close: %v", err)
	}
	if _, err := b1.CompileIR(out1.IR, opts); err == nil {
		t.Fatal("expected CompileIR on closed Backend to fail")
	}

	// Clear in-memory cache: b2 must load version + -cc1 templates from LLGO_CACHE disk file!
	resetMemClangProbes()
	b2, err := New(Config{ClangPath: fakeClang, TempDir: tmpDir})
	if err != nil {
		t.Fatalf("New(b2): %v", err)
	}
	defer b2.Close()
	if b2.ClangVersion() != b1.ClangVersion() {
		t.Fatalf("disk cached version %q != %q", b2.ClangVersion(), b1.ClangVersion())
	}
	if runtime.GOOS != "windows" && len(b2.cc1Cache) == 0 {
		t.Fatal("expected disk-cached -cc1 templates on b2")
	}

	// Verify only 1 --version invocation happened across b1, bMem, and b2!
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if got := strings.Count(string(logData), "version\n"); got != 1 {
		t.Fatalf("expected exactly 1 --version probe across mem+disk cache hits, got %d (log=%q)", got, string(logData))
	}

	// Touching mtime invalidates disk cache and triggers a fresh --version probe.
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(fakeClang, future, future); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	resetMemClangProbes()
	b3, err := New(Config{ClangPath: fakeClang, TempDir: tmpDir})
	if err != nil {
		t.Fatalf("New(b3): %v", err)
	}
	_ = b3.Close()
	logData, _ = os.ReadFile(logPath)
	if got := strings.Count(string(logData), "version\n"); got != 2 {
		t.Fatalf("expected mtime change to re-probe --version (count=2), got %d", got)
	}
}

func TestFakeClangSymlinkCachePathAndInvalidCacheFiles(t *testing.T) {
	binDir := t.TempDir()
	fakeClang := makeFakeClangBinary(t, binDir, "real-clang")

	// Symlink identity captures LinkModNano when platform supports symlinks.
	if runtime.GOOS != "windows" {
		linkPath := filepath.Join(binDir, "clang-link")
		if err := os.Symlink(fakeClang, linkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		id, ok := statClangIdentity(linkPath)
		if !ok || id.LinkModNano == 0 || id.RealPath == linkPath {
			t.Fatalf("expected symlink identity with LinkModNano, got ok=%v id=%+v", ok, id)
		}
	}

	// Nonexistent LLGO_CACHE returns empty probe cache path cleanly.
	t.Setenv("LLGO_CACHE", filepath.Join(t.TempDir(), "does-not-exist"))
	if p := clangProbeCachePath(); p != "" {
		t.Fatalf("expected empty cache path for missing LLGO_CACHE, got %q", p)
	}
	if _, hit := loadDiskClangProbe(clangStatIdentity{}); hit {
		t.Fatal("expected loadDiskClangProbe to miss when cache path empty")
	}
	saveDiskClangProbe(clangProbeRecord{Version: "clang version 22.0.0"}) // no-op

	// Corrupt JSON, missing file, or unknown version in clang-probe-v1.json must be rejected cleanly.
	cacheDir := t.TempDir()
	t.Setenv("LLGO_CACHE", cacheDir)
	id, ok := statClangIdentity(fakeClang)
	if !ok {
		t.Fatal("expected fakeClang to be stat-cacheable")
	}
	if _, hit := loadDiskClangProbe(id); hit {
		t.Fatal("expected missing probe file to miss")
	}
	probeFile := filepath.Join(cacheDir, clangProbeCacheName)
	if err := os.WriteFile(probeFile, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, hit := loadDiskClangProbe(id); hit {
		t.Fatal("expected corrupt JSON probe file to miss")
	}
	badRec, _ := json.Marshal(clangProbeRecord{Identity: id, Version: "unknown"})
	if err := os.WriteFile(probeFile, badRec, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, hit := loadDiskClangProbe(id); hit {
		t.Fatal("expected unknown version probe record to miss")
	}

	// saveDiskClangProbe cleans up temp file if destination cannot be renamed over a directory.
	renameFailDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(renameFailDir, clangProbeCacheName, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_CACHE", renameFailDir)
	saveDiskClangProbe(clangProbeRecord{Identity: id, Version: "clang version 22.0.0"})

	// LLGO_CACHE="" falls back to os.UserCacheDir()/llgo-newgen-cache only if it exists.
	t.Setenv("LLGO_CACHE", "")
	switch runtime.GOOS {
	case "linux":
		xdg := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", xdg)
		if p := clangProbeCachePath(); p != "" {
			t.Fatalf("expected empty cache path when llgo-newgen-cache absent, got %q", p)
		}
		if err := os.MkdirAll(filepath.Join(xdg, "llgo-newgen-cache"), 0o755); err != nil {
			t.Fatal(err)
		}
		if p := clangProbeCachePath(); p != filepath.Join(xdg, "llgo-newgen-cache", clangProbeCacheName) {
			t.Fatalf("unexpected fallback cache path %q", p)
		}
	case "darwin":
		home := t.TempDir()
		t.Setenv("HOME", home)
		if p := clangProbeCachePath(); p != "" {
			t.Fatalf("expected empty cache path when llgo-newgen-cache absent, got %q", p)
		}
		if err := os.MkdirAll(filepath.Join(home, "Library", "Caches", "llgo-newgen-cache"), 0o755); err != nil {
			t.Fatal(err)
		}
		if p := clangProbeCachePath(); p != filepath.Join(home, "Library", "Caches", "llgo-newgen-cache", clangProbeCacheName) {
			t.Fatalf("unexpected fallback cache path %q", p)
		}
	}

	// Broken symlink exercises EvalSymlinks error fallback in statClangIdentity.
	if runtime.GOOS != "windows" {
		broken := filepath.Join(t.TempDir(), "broken-clang-link")
		if err := os.Symlink("/nonexistent/target/clang", broken); err != nil {
			t.Fatal(err)
		}
		if _, ok := statClangIdentity(broken); ok {
			t.Fatal("expected broken symlink to fail statClangIdentity")
		}
	}

	// Small (< 64 KiB) wrapper script bypasses statClangIdentity and hits direct probe fallback.
	smallPath := filepath.Join(t.TempDir(), "small-clang")
	if err := os.WriteFile(smallPath, []byte("small"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := statClangIdentity(smallPath); ok {
		t.Fatal("expected small binary to bypass statClangIdentity")
	}
	if _, _, valid, _ := resolveClangProbeInfo(smallPath); valid {
		t.Fatal("expected small binary resolveClangProbeInfo to report valid=false")
	}
	if _, ok := statClangIdentity(filepath.Join(t.TempDir(), "missing")); ok {
		t.Fatal("expected missing binary to fail statClangIdentity")
	}
}

func TestFakeClangAppleOldVersionAndErrorFallbacks(t *testing.T) {
	binDir := t.TempDir()
	fakeClang := makeFakeClangBinary(t, binDir, "fake-clang-modes")
	t.Setenv("LLGO_CACHE", t.TempDir())
	cgu := minimalProbeTestCGU()
	opts := backend.Options{
		Target:     &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		OptLevel:   backend.OptO2,
		EmitObject: true,
	}

	// Apple clang synchronous probe + useLegacyNoCapture().
	t.Run("apple_sync_probe", func(t *testing.T) {
		resetMemClangProbes()
		t.Setenv("LLGO_CACHE", t.TempDir())
		t.Setenv(envFakeClangMode, "apple")
		b, err := New(Config{ClangPath: fakeClang})
		if err != nil {
			t.Fatalf("New(apple): %v", err)
		}
		defer b.Close()
		if !b.useLegacyNoCapture() || b.ClangMajorVersion() != 17 {
			t.Fatalf("expected Apple clang major=17 legacy=true, got major=%d legacy=%v", b.ClangMajorVersion(), b.useLegacyNoCapture())
		}
		out, err := b.CompileCGU(cgu, opts)
		if err != nil {
			t.Fatalf("CompileCGU(apple): %v", err)
		}
		if runtime.GOOS != "windows" && !bytes.HasPrefix(out.Object, []byte("CC1:")) {
			t.Fatalf("expected synchronous -cc1 on Apple clang, got %q", out.Object)
		}
	})

	// Unsupported old clang major version (< 16) is rejected cleanly.
	t.Run("old_clang_rejected", func(t *testing.T) {
		resetMemClangProbes()
		t.Setenv("LLGO_CACHE", t.TempDir())
		t.Setenv(envFakeClangMode, "old15")
		b, err := New(Config{ClangPath: fakeClang})
		if err != nil {
			t.Fatalf("New(old15): %v", err)
		}
		defer b.Close()
		if _, err := b.CompileCGU(cgu, opts); err == nil || !strings.Contains(err.Error(), "unsupported clang major") {
			t.Fatalf("expected unsupported clang major error, got %v", err)
		}
	})

	// Empty or failing --version yields "unknown" cleanly.
	for _, mode := range []string{"empty_ver", "fail_ver"} {
		t.Run(mode, func(t *testing.T) {
			resetMemClangProbes()
			t.Setenv(envFakeClangMode, mode)
			if got := probeClangVersion(fakeClang); got != "unknown" {
				t.Fatalf("probeClangVersion(%s) = %q, want unknown", mode, got)
			}
		})
	}

	// Probe failures (-### error, unparseable output, missing exe) fall back cleanly.
	for _, mode := range []string{"probe_fail", "probe_bad", "probe_missing_exe"} {
		t.Run(mode, func(t *testing.T) {
			resetMemClangProbes()
			t.Setenv(envFakeClangMode, mode)
			b := &Backend{clangPath: fakeClang, clangIsApple: true}
			defer b.Close()
			if tmpl := b.probeCC1Template([]string{"-x", "ir", "-O2"}, false); tmpl.Valid {
				t.Fatalf("expected invalid template for %s, got %+v", mode, tmpl)
			}
		})
	}

	// Stale -cc1 executable falls back to driver; non-ErrNotExist -cc1 errors propagate.
	if runtime.GOOS != "windows" {
		t.Run("cc1_stale_fallback_and_errors", func(t *testing.T) {
			resetMemClangProbes()
			t.Setenv("LLGO_CACHE", t.TempDir())
			t.Setenv(envFakeClangMode, "llvm22")
			b, err := New(Config{ClangPath: fakeClang})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer b.Close()

			rt, err := resolveTarget(opts.Target, 8)
			if err != nil {
				t.Fatal(err)
			}
			baseArgs, err := b.buildClangBaseArgs(rt, opts)
			if err != nil {
				t.Fatal(err)
			}
			key := cc1CacheKey(baseArgs, false)

			// Stale missing exe triggers invalidateCC1 and falls back to driver.
			b.storeCC1Template(key, cc1Template{
				Exe:         filepath.Join(t.TempDir(), "deleted-cc1"),
				Args:        []string{"-cc1", "-o", cc1OutSentinel, "-x", "ir", "-"},
				OutIdx:      2,
				DebugDirIdx: -1,
				CovDirIdx:   -1,
				Valid:       true,
			})
			out, err := b.CompileCGU(cgu, opts)
			if err != nil || !bytes.HasPrefix(out.Object, []byte("DRV:")) {
				t.Fatalf("expected driver fallback on missing cc1 exe, got out=%q err=%v", out.Object, err)
			}

			// Real -cc1 failure (with and without stderr) propagates without swallowing error.
			validTmpl := cc1Template{
				Exe:         fakeClang,
				Args:        []string{"-cc1", "-o", cc1OutSentinel, "-x", "ir", "-"},
				OutIdx:      2,
				DebugDirIdx: -1,
				CovDirIdx:   -1,
				Valid:       true,
			}
			b.storeCC1Template(key, validTmpl)
			t.Setenv(envFakeClangMode, "cc1_fail")
			if _, err := b.CompileCGU(cgu, opts); err == nil || !strings.Contains(err.Error(), "fake cc1 failure") {
				t.Fatalf("expected cc1 stderr error, got %v", err)
			}
			t.Setenv(envFakeClangMode, "cc1_fail_silent")
			if _, err := b.CompileCGU(cgu, opts); err == nil || !strings.Contains(err.Error(), "clang failed") {
				t.Fatalf("expected silent cc1 error, got %v", err)
			}

			// Concurrent probing guard returns (empty, false).
			b.cc1Mu.Lock()
			delete(b.cc1Cache, key)
			b.cc1Probing = map[string]bool{key: true}
			b.cc1Mu.Unlock()
			if tmpl, ok := b.lookupOrProbeCC1(baseArgs, false); ok || tmpl.Valid {
				t.Fatalf("expected in-flight probe guard to return false, got ok=%v tmpl=%+v", ok, tmpl)
			}
		})
	}

	// buildClangBaseArgs & canUseDirectCC1 cover all flags (O0..Oz, Race, ASan, PGO, PIC/static, codeModel, embedded, ABI, extraArgs).
	t.Run("args_and_eligibility", func(t *testing.T) {
		b := &Backend{clangPath: fakeClang, extraArgs: []string{"-v"}}
		if b.canUseDirectCC1(backend.Options{}) {
			t.Fatal("extraArgs must disable direct -cc1")
		}
		bNoExtra := &Backend{clangPath: fakeClang}
		for _, tc := range []backend.Options{
			{Race: true},
			{ASan: true},
			{LLVMPGO: "generate"},
			{LLVMPGO: "/tmp/prof.data"},
		} {
			if bNoExtra.canUseDirectCC1(tc) {
				t.Fatalf("expected canUseDirectCC1=false for %+v", tc)
			}
		}
		for _, lvl := range []backend.OptLevel{backend.OptO0, backend.OptO1, backend.OptO2, backend.OptO3, backend.OptOs, backend.OptOz} {
			args, err := b.buildClangBaseArgs(resolvedTarget{
				triple:     "riscv64-unknown-none-elf",
				relocModel: "static",
				codeModel:  "medium",
				isEmbedded: true,
				targetABI:  "lp64d",
			}, backend.Options{OptLevel: lvl, DebugInfo: true, Race: true, ASan: true, LLVMPGO: "generate"})
			if err != nil || !slices.Contains(args, "-fno-PIC") || !slices.Contains(args, "-mcmodel=medium") || !slices.Contains(args, "-mabi=lp64d") || !slices.Contains(args, "-fprofile-generate") {
				t.Fatalf("unexpected args for lvl=%v: %v (err=%v)", lvl, args, err)
			}
		}
		argsPGO, err := bNoExtra.buildClangBaseArgs(resolvedTarget{
			triple:     "x86_64-unknown-linux-gnu",
			isELF:      true,
			relocModel: "pic",
		}, backend.Options{OptLevel: backend.OptO2, LLVMPGO: "/tmp/p.profdata"})
		if err != nil || !slices.Contains(argsPGO, "-fPIC") || !slices.Contains(argsPGO, "-fprofile-use=/tmp/p.profdata") {
			t.Fatalf("unexpected PGO/PIC args: %v (err=%v)", argsPGO, err)
		}
		if _, err := bNoExtra.buildClangBaseArgs(resolvedTarget{triple: "x86_64-unknown-linux-gnu"}, backend.Options{OptLevel: backend.OptLevel(99)}); err == nil {
			t.Fatal("expected error on unknown OptLevel")
		}
	})

	// splitQuotedCommandLine edge cases (escaped quote, trailing backslash, tabs).
	t.Run("split_quoted_edges", func(t *testing.T) {
		args, ok := splitQuotedCommandLine("\"/bin/clang\"\t\"-DFOO=\\\"bar\\\"\" \"-x\" \"ir\"")
		if !ok || len(args) != 4 || args[1] != `-DFOO="bar"` {
			t.Fatalf("unexpected splitQuotedCommandLine result: ok=%v args=%q", ok, args)
		}
		if _, ok := splitQuotedCommandLine(`"/bin/clang" \`); ok {
			t.Fatal("expected trailing backslash to fail")
		}
	})

	// LLGO_CLANG env override resolves fakeClang and rejects missing path.
	t.Run("env_llgo_clang", func(t *testing.T) {
		resetMemClangProbes()
		t.Setenv("LLGO_CACHE", t.TempDir())
		t.Setenv(envFakeClangMode, "llvm22")
		t.Setenv("LLGO_CLANG", fakeClang)
		b, err := New(Config{})
		if err != nil || b.ClangPath() != fakeClang {
			t.Fatalf("New via LLGO_CLANG failed: path=%q err=%v", b.ClangPath(), err)
		}
		_ = b.Close()

		t.Setenv("LLGO_CLANG", filepath.Join(t.TempDir(), "missing-clang"))
		if _, err := New(Config{}); err == nil {
			t.Fatal("expected error for missing LLGO_CLANG")
		}
	})
}
