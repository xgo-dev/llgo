package target_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestResolveNativeTargets(t *testing.T) {
	cases := []struct {
		goos, goarch string
		wantPtr      int64
		wantWord     int64
		wantCap      target.Caps
	}{
		{"darwin", "arm64", 8, 8, target.CapDarwin | target.CapMachO | target.CapAArch64 | target.CapDwarfEH},
		{"linux", "amd64", 8, 8, target.CapLinux | target.CapELF | target.CapX86_64 | target.CapSysVAmd64 | target.CapDwarfEH},
		{"linux", "386", 4, 4, target.CapLinux | target.CapELF | target.CapX86_32},
		{"windows", "386", 4, 4, target.CapWindows | target.CapCOFF | target.CapX86_32},
		{"windows", "amd64", 8, 8, target.CapWindows | target.CapCOFF | target.CapX86_64},
		{"wasip1", "wasm", 4, 8, target.CapWasm},
	}
	for _, tc := range cases {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("Resolve(%s, %s): %v", tc.goos, tc.goarch, err)
		}
		if spec.PtrSize() != tc.wantPtr || spec.WordSize() != tc.wantWord {
			t.Errorf("Resolve(%s, %s): ptr/word = %d/%d, want %d/%d",
				tc.goos, tc.goarch, spec.PtrSize(), spec.WordSize(), tc.wantPtr, tc.wantWord)
		}
		if spec.Caps()&tc.wantCap != tc.wantCap {
			t.Errorf("Resolve(%s, %s): caps = %#x, missing %#x", tc.goos, tc.goarch, spec.Caps(), tc.wantCap)
		}
	}
}

func TestResolveNamedTargetsFromRepo(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")

	wasi, err := target.ResolveWithTargetsDir("", "", "wasi", targetsDir)
	if err != nil {
		t.Fatalf("Resolve wasi: %v", err)
	}
	if !wasi.IsWasm() || wasi.PtrSize() != 4 || wasi.WordSize() != 8 || wasi.WasmProvider != "wasi" {
		t.Fatalf("wasi spec mismatch: %+v info=%+v", wasi, wasi.Info())
	}

	j64, err := target.ResolveWithTargetsDir("", "", "emscripten-memory64", targetsDir)
	if err != nil {
		t.Fatalf("Resolve emscripten-memory64: %v", err)
	}
	if !j64.IsWasm() || j64.PtrSize() != 8 || j64.WordSize() != 8 || j64.WasmProfile != "j64" {
		t.Fatalf("j64 spec mismatch: %+v info=%+v", j64, j64.Info())
	}

	m5, err := target.ResolveWithTargetsDir("", "", "m5stamp-c3", targetsDir)
	if err != nil {
		t.Fatalf("Resolve m5stamp-c3: %v", err)
	}
	if !m5.IsEmbedded() || m5.PtrSize() != 4 || m5.WordSize() != 4 {
		t.Fatalf("m5stamp-c3 spec mismatch: embedded=%v ptr=%d word=%d", m5.IsEmbedded(), m5.PtrSize(), m5.WordSize())
	}
	if !slices.Contains(m5.SerialPort, "303a:1001") || !slices.Contains(m5.SerialPort, "1a86:55d4") {
		t.Fatalf("m5stamp-c3 lost inherited serial ports: %v", m5.SerialPort)
	}
}

func TestResolveAllCheckedInBoardJSONs(t *testing.T) {
	targetsDir := filepath.Join("..", "targets")
	files, err := filepath.Glob(filepath.Join(targetsDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("expected checked-in targets/*.json files")
	}
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		spec, err := target.ResolveWithTargetsDir("", "", name, targetsDir)
		if err != nil {
			t.Errorf("Resolve(%s): %v", name, err)
			continue
		}
		if spec.PtrSize() == 0 || spec.WordSize() == 0 {
			t.Errorf("Resolve(%s): invalid ABI info %+v", name, spec.Info())
		}
	}
}

func TestResolveRejectsCyclicInheritance(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{"inherits": ["b"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.json"), []byte(`{"inherits": ["a"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := target.ResolveWithTargetsDir("", "", "a", dir); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected cyclic inheritance error, got %v", err)
	}
}

func TestResolveDiamondInheritanceDeduplicatesParentAndSlashPaths(t *testing.T) {
	dir := t.TempDir()
	// Diamond: leaf -> [left, right], both -> base.
	// Base slices (build-tags, cflags, ldflags, serial-port) must appear ONCE.
	files := map[string]string{
		"base.json":  `{"llvm-target": "riscv32-unknown-elf", "build-tags": ["base"], "cflags": ["-DBASE"], "ldflags": ["-Lbase"], "serial-port": ["1111:2222"]}`,
		"left.json":  `{"inherits": ["base"], "build-tags": ["left"], "cflags": ["-DLEFT"]}`,
		"right.json": `{"inherits": ["base"], "build-tags": ["right"], "ldflags": ["-Lright"]}`,
		"leaf.json":  `{"inherits": ["left", "right"], "build-tags": ["leaf"], "serial-port": ["3333:4444"]}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	spec, err := target.ResolveWithTargetsDir("", "", "leaf", dir)
	if err != nil {
		t.Fatalf("Resolve diamond failed: %v", err)
	}
	count := func(s []string, want string) int {
		n := 0
		for _, v := range s {
			if v == want {
				n++
			}
		}
		return n
	}
	if count(spec.BuildTags, "base") != 1 || count(spec.CFlags, "-DBASE") != 1 ||
		count(spec.LDFlags, "-Lbase") != 1 || count(spec.SerialPort, "1111:2222") != 1 {
		t.Fatalf("diamond ancestor applied more than once: tags=%v cflags=%v ldflags=%v serial=%v",
			spec.BuildTags, spec.CFlags, spec.LDFlags, spec.SerialPort)
	}

	// Slash-separated relative path without ".json" suffix should resolve via path detection.
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "custom.json"), []byte(`{"inherits": ["base"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	spec2, err := target.ResolveWithTargetsDir("", "", "sub/custom.json", dir)
	if err != nil {
		t.Fatalf("Resolve slash-separated path failed: %v", err)
	}
	if !slices.Contains(spec2.BuildTags, "base") {
		t.Fatalf("slash-separated path lost inherited base tags: %v", spec2.BuildTags)
	}
}

func TestEffectiveTripleAndFreeBSDCaps(t *testing.T) {
	cases := []struct {
		spec target.Spec
		want string
	}{
		{target.Spec{GOOS: "darwin", GOARCH: "arm64"}, "aarch64-apple-macosx"},
		{target.Spec{GOOS: "linux", GOARCH: "386"}, "i686-unknown-linux-gnu"},
		{target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, "wasm32-unknown-wasip1"},
		{target.Spec{GOOS: "js", GOARCH: "wasm", WasmProfile: "j64", WasmProvider: "emscripten"}, "wasm64-unknown-emscripten"},
		{target.Spec{GOOS: "js", GOARCH: "wasm"}, "wasm32-unknown-unknown"},
		{target.Spec{GOOS: "freebsd", GOARCH: "amd64"}, "x86_64-unknown-freebsd"},
		{target.Spec{Triple: "thumbv7em-none-eabihf"}, "thumbv7em-none-eabihf"},
	}
	for _, tc := range cases {
		if got := tc.spec.EffectiveTriple(); got != tc.want {
			t.Errorf("EffectiveTriple(%+v) = %q, want %q", tc.spec, got, tc.want)
		}
	}
	fb, err := target.Resolve("freebsd", "amd64", "")
	if err != nil {
		t.Fatalf("Resolve(freebsd/amd64): %v", err)
	}
	wantCaps := target.CapELF | target.CapDwarfEH | target.CapNativeGoGC | target.CapX86_64
	if !fb.Caps().Has(wantCaps) {
		t.Fatalf("freebsd/amd64 caps = %v, want %v", fb.Caps(), wantCaps)
	}
}

func TestFindTargetsDirResolution(t *testing.T) {
	writeTargetsDir := func(root string, extra map[string]string) string {
		t.Helper()
		dir := filepath.Join(root, "targets")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(
			filepath.Join(dir, "wasi.json"),
			[]byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1","wasm-provider":"wasi"}`),
			0o644,
		); err != nil {
			t.Fatal(err)
		}
		for name, body := range extra {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	// 1. Explicit LLGO_ROOT override has highest priority.
	t.Run("env_override", func(t *testing.T) {
		envRoot := filepath.Join(t.TempDir(), "env-root")
		wantDir := writeTargetsDir(envRoot, map[string]string{
			"envboard.json": `{"llvm-target":"riscv32-unknown-elf","build-tags":["baremetal","envboard"]}`,
		})
		exeRoot := filepath.Join(t.TempDir(), "exe-root")
		writeTargetsDir(exeRoot, nil)

		t.Setenv("LLGO_ROOT", envRoot)
		restore := target.SetExecutablePathForTest(func() (string, error) {
			return filepath.Join(exeRoot, "bin", "llgo"), nil
		})
		defer restore()

		got, err := target.FindTargetsDirForTest()
		if err != nil {
			t.Fatalf("FindTargetsDir failed: %v", err)
		}
		if got != wantDir {
			t.Fatalf("FindTargetsDir = %q, want %q", got, wantDir)
		}
		spec, err := target.Resolve("", "", "envboard")
		if err != nil {
			t.Fatalf("Resolve(envboard) failed: %v", err)
		}
		if !slices.Contains(spec.BuildTags, "envboard") {
			t.Fatalf("Resolve(envboard) tags = %v, missing envboard", spec.BuildTags)
		}
	})

	// 2. Direct install layout (<root>/bin/llgo and <root>/llgo) without LLGO_ROOT.
	t.Run("executable_direct_layouts", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())

		// <root>/bin/llgo -> <root>/targets
		rootA := filepath.Join(t.TempDir(), "layout-bin")
		wantA := writeTargetsDir(rootA, nil)
		binA := filepath.Join(rootA, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(binA), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binA, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		restore := target.SetExecutablePathForTest(func() (string, error) { return binA, nil })
		gotA, err := target.FindTargetsDirForTest()
		restore()
		if err != nil || gotA != wantA {
			t.Fatalf("bin/llgo layout: got (%q, %v), want (%q, nil)", gotA, err, wantA)
		}

		// <root>/llgo -> <root>/targets
		rootB := filepath.Join(t.TempDir(), "layout-flat")
		wantB := writeTargetsDir(rootB, nil)
		binB := filepath.Join(rootB, "llgo")
		if err := os.WriteFile(binB, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		restore = target.SetExecutablePathForTest(func() (string, error) { return binB, nil })
		gotB, err := target.FindTargetsDirForTest()
		restore()
		if err != nil || gotB != wantB {
			t.Fatalf("flat layout: got (%q, %v), want (%q, nil)", gotB, err, wantB)
		}
	})

	// 3. Symlinked install layouts (~/.llgo/bin/llgo and /usr/bin/llgo -> /usr/lib/llgo/bin/llgo).
	t.Run("executable_symlink_layouts", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())

		// Layout A: ~/.llgo/bin/llgo -> ../versions/v0.1.0/darwin-arm64/bin/llgo
		home := t.TempDir()
		verRoot := filepath.Join(home, "versions", "v0.1.0", "darwin-arm64")
		wantTargets := writeTargetsDir(verRoot, nil)
		realBin := filepath.Join(verRoot, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(realBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(realBin, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		linkBin := filepath.Join(home, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(linkBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", "versions", "v0.1.0", "darwin-arm64", "bin", "llgo"), linkBin); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		wantResolved, err := filepath.EvalSymlinks(wantTargets)
		if err != nil {
			t.Fatal(err)
		}
		restore := target.SetExecutablePathForTest(func() (string, error) { return linkBin, nil })
		got, err := target.FindTargetsDirForTest()
		wasi, werr := target.Resolve("", "", "wasi")
		restore()
		if err != nil || got != wantResolved {
			t.Fatalf("install.sh symlink layout: got (%q, %v), want (%q, nil)", got, err, wantResolved)
		}
		if werr != nil || !wasi.IsWasm() {
			t.Fatalf("Resolve(wasi) via symlink layout failed: (%+v, %v)", wasi, werr)
		}

		// Layout B: /usr/bin/llgo -> /usr/lib/llgo/bin/llgo
		sys := t.TempDir()
		libRoot := filepath.Join(sys, "usr", "lib", "llgo")
		libTargets := writeTargetsDir(libRoot, nil)
		libBin := filepath.Join(libRoot, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(libBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(libBin, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		usrBin := filepath.Join(sys, "usr", "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(usrBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(libBin, usrBin); err != nil {
			t.Fatal(err)
		}
		wantLibTargets, err := filepath.EvalSymlinks(libTargets)
		if err != nil {
			t.Fatal(err)
		}
		restore = target.SetExecutablePathForTest(func() (string, error) { return usrBin, nil })
		gotLib, err := target.FindTargetsDirForTest()
		restore()
		if err != nil || gotLib != wantLibTargets {
			t.Fatalf("/usr/bin symlink layout: got (%q, %v), want (%q, nil)", gotLib, err, wantLibTargets)
		}
	})

	// 4. Current working directory upward walk fallback.
	t.Run("cwd_fallback", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		repoRoot := filepath.Join(t.TempDir(), "repo")
		wantDir := writeTargetsDir(repoRoot, nil)
		nested := filepath.Join(repoRoot, "pkg", "sub")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(nested)
		restore := target.SetExecutablePathForTest(func() (string, error) {
			return filepath.Join(t.TempDir(), "llgo"), nil
		})
		defer restore()

		got, err := target.FindTargetsDirForTest()
		if err != nil {
			t.Fatalf("cwd fallback FindTargetsDir failed: %v", err)
		}
		gotResolved, _ := filepath.EvalSymlinks(got)
		wantResolved, _ := filepath.EvalSymlinks(wantDir)
		if gotResolved != wantResolved {
			t.Fatalf("cwd fallback = %q (resolved %q), want %q", got, gotResolved, wantResolved)
		}
	})

	// 5. Invalid LLGO_ROOT env values (empty dir, missing wasi.json, or wasi.json as a dir)
	//    are ignored consistently by IsValidLLGORoot, ResolveLLGORoot, and FindTargetsDir.
	t.Run("invalid_env_falls_back_consistently", func(t *testing.T) {
		t.Chdir(t.TempDir())
		exeRoot := filepath.Join(t.TempDir(), "exe-fallback")
		wantTargets := writeTargetsDir(exeRoot, nil)
		binPath := filepath.Join(exeRoot, "bin", "llgo")
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
		restore := target.SetExecutablePathForTest(func() (string, error) { return binPath, nil })
		defer restore()

		emptyRoot := t.TempDir()
		noMarkerRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(noMarkerRoot, "targets"), 0o755); err != nil {
			t.Fatal(err)
		}
		dirMarkerRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dirMarkerRoot, "targets", "wasi.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, badRoot := range []string{"", "   ", emptyRoot, noMarkerRoot, dirMarkerRoot} {
			if target.IsValidLLGORoot(badRoot) {
				t.Fatalf("IsValidLLGORoot(%q) = true, want false", badRoot)
			}
			t.Setenv("LLGO_ROOT", badRoot)
			if gotRoot := target.ResolveLLGORoot(); gotRoot != exeRoot {
				t.Fatalf("ResolveLLGORoot() with LLGO_ROOT=%q = %q, want %q", badRoot, gotRoot, exeRoot)
			}
			gotDir, err := target.FindTargetsDirForTest()
			if err != nil || gotDir != wantTargets {
				t.Fatalf("FindTargetsDir with LLGO_ROOT=%q = (%q, %v), want (%q, nil)", badRoot, gotDir, err, wantTargets)
			}
		}
		// Nil exePath callback in ResolveLLGORootWith defaults cleanly to os.Executable.
		t.Setenv("LLGO_ROOT", exeRoot)
		if got := target.ResolveLLGORootWith(nil); got != exeRoot {
			t.Fatalf("ResolveLLGORootWith(nil) with valid LLGO_ROOT = %q, want %q", got, exeRoot)
		}
		t.Setenv("LLGO_ROOT", "")
		_ = target.ResolveLLGORootWith(nil)
	})

	// 6. Embedded targets/ fallback when no on-disk root exists anywhere.
	t.Run("embedded_fallback", func(t *testing.T) {
		cacheDir := filepath.Join(t.TempDir(), "cache")
		t.Setenv("LLGO_ROOT", "")
		t.Setenv("LLGO_CACHE", cacheDir)
		t.Chdir(t.TempDir())
		restore := target.SetExecutablePathForTest(func() (string, error) {
			return "", os.ErrNotExist
		})
		defer restore()

		root := target.ResolveLLGORoot()
		if !target.IsValidLLGORoot(root) {
			t.Fatalf("ResolveLLGORoot() = %q, want valid materialized embedded root", root)
		}
		if !strings.HasPrefix(root, filepath.Join(cacheDir, "targets")+string(filepath.Separator)) {
			t.Fatalf("ResolveLLGORoot() = %q, want path under %q", root, filepath.Join(cacheDir, "targets"))
		}
		gotDir, err := target.FindTargetsDirForTest()
		if err != nil || gotDir != filepath.Join(root, "targets") {
			t.Fatalf("FindTargetsDir = (%q, %v), want (%q, nil)", gotDir, err, filepath.Join(root, "targets"))
		}
		for _, name := range []string{"cortex-m-mps2", "riscv-qemu", "wasi"} {
			spec, rerr := target.Resolve("", "", name)
			if rerr != nil {
				t.Fatalf("Resolve(%q) via embedded fallback failed: %v", name, rerr)
			}
			if spec.IsEmpty() {
				t.Fatalf("Resolve(%q) via embedded fallback returned empty spec", name)
			}
		}
	})

	// 7. Clear error message when neither on-disk targets/ nor embedded fallback is available.
	t.Run("not_found_error", func(t *testing.T) {
		t.Setenv("LLGO_ROOT", "")
		t.Chdir(t.TempDir())
		restoreExe := target.SetExecutablePathForTest(func() (string, error) {
			return "", os.ErrNotExist
		})
		defer restoreExe()
		restoreEmb := target.SetEmbeddedTargetsFallbackForTest(func(string) (string, error) {
			return "", os.ErrNotExist
		})
		defer restoreEmb()

		if got := target.ResolveLLGORoot(); got != "" {
			t.Fatalf("ResolveLLGORoot() = %q, want empty", got)
		}
		_, err := target.FindTargetsDirForTest()
		if err == nil || !strings.Contains(err.Error(), "could not locate targets/ directory") || !strings.Contains(err.Error(), "LLGO_ROOT") {
			t.Fatalf("unexpected error = %v", err)
		}
	})
}

func TestFinalizeDerivesBDWGCBuildTag(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	if spec.GC != "precise" || slices.Contains(spec.BuildTags, "llgo_bdwgc") {
		t.Fatalf("default native target GC=%q tags=%v, want precise without llgo_bdwgc", spec.GC, spec.BuildTags)
	}
	spec.GC = "bdwgc"
	spec.Finalize()
	if !slices.Contains(spec.BuildTags, "llgo_bdwgc") {
		t.Fatalf("bdwgc target tags=%v missing llgo_bdwgc", spec.BuildTags)
	}
	// Finalize must not duplicate llgo_bdwgc on repeated calls.
	spec.Finalize()
	bdwCount := 0
	for _, tag := range spec.BuildTags {
		if tag == "llgo_bdwgc" {
			bdwCount++
		}
	}
	if bdwCount != 1 {
		t.Fatalf("llgo_bdwgc duplicated in BuildTags: %v", spec.BuildTags)
	}
}
