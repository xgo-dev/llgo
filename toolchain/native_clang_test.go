package toolchain

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestResolveNativeAnchorsOnClangOverStaleLLVMConfig(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	t.Setenv("LLGO_LLVM_CONFIG", "")
	t.Setenv("LLVM_CONFIG", "")

	// Simulate ubuntu-24.04-arm: a newer clang-23 + lld-23 directory without
	// llvm-config alongside an older preinstalled llvm-18 toolchain on PATH
	// that exposes /usr/bin/llvm-config -> llvm-18.
	llvm18Dir := filepath.Join(t.TempDir(), "llvm-18", "bin")
	llvm23Dir := filepath.Join(t.TempDir(), "llvm-23", "bin")
	if err := os.MkdirAll(llvm18Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(llvm23Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	llvm18Cfg := filepath.Join(llvm18Dir, "llvm-config")
	cfgBody := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"18.1.3\" ;;\n  --bindir) echo \"" + llvm18Dir + "\" ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(llvm18Cfg, []byte(cfgBody), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"clang++", "wasm-ld", "ld.lld"} {
		if err := os.WriteFile(filepath.Join(llvm18Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(llvm23Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	clang18Body := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 18.1.3\" ;;\n  -dumpversion) echo \"18.1.3\" ;;\nesac\n"
	clang23Body := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 23.1.8\" ;;\n  -dumpversion) echo \"23.1.8\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(llvm18Dir, "clang"), []byte(clang18Body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(llvm23Dir, "clang"), []byte(clang23Body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", llvm23Dir+string(os.PathListSeparator)+llvm18Dir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()
	clang23 := filepath.Join(llvm23Dir, "clang")

	// 1. Anchored on clang-23, ResolveNative must pick llvm-23 sibling linkers
	//    and reject the mismatched-major llvm-18 llvm-config on PATH while still
	//    recording clang's LLVM version in LLVMVersion and Fingerprint.
	ntWasm, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(wasm, clang23): %v", err)
	}
	if ntWasm.Clang != clang23 || ntWasm.Linker != filepath.Join(llvm23Dir, "wasm-ld") {
		t.Fatalf("wasm toolchain = (clang=%q linker=%q), want llvm-23 pair", ntWasm.Clang, ntWasm.Linker)
	}
	if ntWasm.LLVMConfig != "" {
		t.Fatalf("wasm toolchain unexpectedly attached mismatched llvm-config %q", ntWasm.LLVMConfig)
	}
	if ntWasm.LLVMVersion != "23.1.8" {
		t.Fatalf("wasm LLVMVersion = %q, want 23.1.8", ntWasm.LLVMVersion)
	}
	if ntWasm.Fingerprint() == ([32]byte{}) {
		t.Fatal("clang-anchored NativeToolchain must compute non-zero fingerprint")
	}

	// Second call with the same CacheDir must hit disk cache with identical result.
	ntWasmCached, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(wasm, clang23 cached): %v", err)
	}
	if ntWasmCached.Linker != ntWasm.Linker || ntWasmCached.LLVMVersion != ntWasm.LLVMVersion || ntWasmCached.Fingerprint() != ntWasm.Fingerprint() {
		t.Fatalf("cached toolchain mismatch: got %+v, want %+v", ntWasmCached, ntWasm)
	}

	ntLinux, err := ResolveNative(NativeOptions{Target: linuxSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(linux/arm64, clang23): %v", err)
	}
	if ntLinux.Linker != filepath.Join(llvm23Dir, "ld.lld") {
		t.Fatalf("linux/arm64 linker = %q, want %q", ntLinux.Linker, filepath.Join(llvm23Dir, "ld.lld"))
	}

	// 2. Installing a sibling llvm-config next to anchored clang must invalidate
	//    the cached empty-LLVMConfig probe record immediately.
	llvm23Cfg := filepath.Join(llvm23Dir, "llvm-config")
	cfg23Body := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"23.1.8\" ;;\n  --bindir) echo \"" + llvm23Dir + "\" ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(llvm23Cfg, []byte(cfg23Body), 0o755); err != nil {
		t.Fatal(err)
	}
	ntAfterInstall, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(wasm, sibling llvm-config added): %v", err)
	}
	if ntAfterInstall.LLVMConfig != llvm23Cfg || ntAfterInstall.LLVMVersion != "23.1.8" {
		t.Fatalf("expected cache invalidation on new sibling llvm-config; got %+v", ntAfterInstall)
	}
	if ntAfterInstall.Fingerprint() == ntWasm.Fingerprint() {
		t.Fatal("fingerprint must change after adopting sibling llvm-config")
	}

	// 3. Explicit LLGO_LLVM_CONFIG override still takes precedence over Clang anchor.
	t.Setenv("LLGO_LLVM_CONFIG", llvm18Cfg)
	ntOverride, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23})
	if err != nil {
		t.Fatalf("ResolveNative(explicit LLGO_LLVM_CONFIG): %v", err)
	}
	if ntOverride.LLVMConfig != llvm18Cfg || ntOverride.Linker != filepath.Join(llvm18Dir, "wasm-ld") {
		t.Fatalf("explicit LLGO_LLVM_CONFIG override failed: got %+v", ntOverride)
	}
}

func TestResolveNativeClangAnchorMajorMatchedLLVMConfigFallback(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	t.Setenv("LLGO_LLVM_CONFIG", "")
	t.Setenv("LLVM_CONFIG", "")

	// Distro clang in distroDir without sibling llvm-config or wasm-ld,
	// alongside a stale llvm-18 and a matching llvm-23 toolchain on PATH.
	distroDir := filepath.Join(t.TempDir(), "usr-bin")
	llvm18Dir := filepath.Join(t.TempDir(), "llvm-18", "bin")
	llvm23Dir := filepath.Join(t.TempDir(), "llvm-23", "bin")
	for _, dir := range []string{distroDir, llvm18Dir, llvm23Dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	distroClang := filepath.Join(distroDir, "clang")
	if err := os.WriteFile(distroClang, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Debian clang version 23.1.7\" ;;\n  -dumpversion) echo \"23.1.7\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	llvm18Cfg := filepath.Join(llvm18Dir, "llvm-config")
	if err := os.WriteFile(llvm18Cfg, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"18.1.3\" ;;\n  --bindir) echo \""+llvm18Dir+"\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	llvm23Cfg := filepath.Join(llvm23Dir, "llvm-config-23")
	if err := os.WriteFile(llvm23Cfg, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"23.1.7\" ;;\n  --bindir) echo \""+llvm23Dir+"\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"wasm-ld", "clang++"} {
		if err := os.WriteFile(filepath.Join(llvm18Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(llvm23Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Put llvm-18 ahead of llvm-23 on PATH to prove major-matching skips 18 and selects 23.
	t.Setenv("PATH", distroDir+string(os.PathListSeparator)+llvm18Dir+string(os.PathListSeparator)+llvm23Dir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	nt, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: distroClang})
	if err != nil {
		t.Fatalf("ResolveNative(major-matched fallback): %v", err)
	}
	if nt.Clang != distroClang || nt.LLVMConfig != llvm23Cfg || nt.LLVMVersion != "23.1.7" {
		t.Fatalf("major-matched fallback = %+v, want clang=%q llvmConfig=%q version=23.1.7", nt, distroClang, llvm23Cfg)
	}
	if nt.Linker != filepath.Join(llvm23Dir, "wasm-ld") {
		t.Fatalf("major-matched fallback linker = %q, want %q", nt.Linker, filepath.Join(llvm23Dir, "wasm-ld"))
	}

	// Apple clang must never match an upstream llvm-config with the same numeric major.
	appleDir := filepath.Join(t.TempDir(), "apple-bin")
	if err := os.MkdirAll(appleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	appleClang := filepath.Join(appleDir, "clang")
	if err := os.WriteFile(appleClang, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Apple clang version 23.0.0 (clang-2300.0.1)\" ;;\n  -dumpversion) echo \"23.0.0\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appleDir, "wasm-ld"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ntApple, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: appleClang})
	if err != nil {
		t.Fatalf("ResolveNative(apple clang): %v", err)
	}
	if ntApple.LLVMConfig != "" || ntApple.LLVMVersion != "" {
		t.Fatalf("Apple clang must not adopt upstream llvm-config; got %+v", ntApple)
	}

	// If anchorDir has clang + clang++ (without linker), clang++ must stay
	// paired with anchorDir even when linker discovery falls back to
	// llvm-config --bindir (which also has its own clang++).
	distroClangXX := filepath.Join(distroDir, "clang++")
	if err := os.WriteFile(distroClangXX, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ntPairedCXX, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: distroClang})
	if err != nil {
		t.Fatalf("ResolveNative(paired clang++): %v", err)
	}
	if ntPairedCXX.ClangXX != distroClangXX {
		t.Fatalf("ClangXX = %q, want anchor sibling %q", ntPairedCXX.ClangXX, distroClangXX)
	}
	if ntPairedCXX.Linker != filepath.Join(llvm23Dir, "wasm-ld") {
		t.Fatalf("Linker = %q, want fallback bindir %q", ntPairedCXX.Linker, filepath.Join(llvm23Dir, "wasm-ld"))
	}
}

func TestResolveNativeAnchoredCacheRejectedHitAndBarePathInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	t.Setenv("LLGO_LLVM_CONFIG", "")
	t.Setenv("LLVM_CONFIG", "")

	anchorDir := filepath.Join(t.TempDir(), "llvm-23", "bin")
	pathDir := filepath.Join(t.TempDir(), "path-bin")
	for _, dir := range []string{anchorDir, pathDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	probeLog := filepath.Join(t.TempDir(), "probes.log")
	clang23 := filepath.Join(anchorDir, "clang")
	clangBody := "#!/bin/sh\necho clang >> \"" + probeLog + "\"\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 23.1.8\" ;;\n  -dumpversion) echo \"23.1.8\" ;;\nesac\n"
	if err := os.WriteFile(clang23, []byte(clangBody), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(anchorDir, "wasm-ld"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Install a broken sibling llvm-config (exits 1) so it exists but is rejected.
	brokenSibling := filepath.Join(anchorDir, "llvm-config")
	brokenBody := "#!/bin/sh\necho sibling >> \"" + probeLog + "\"\nexit 1\n"
	if err := os.WriteFile(brokenSibling, []byte(brokenBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", anchorDir+string(os.PathListSeparator)+pathDir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()

	// 1. Cold probe rejects the broken sibling llvm-config and caches its stat snapshot.
	nt1, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("cold ResolveNative: %v", err)
	}
	if nt1.LLVMConfig != "" || nt1.LLVMVersion != "23.1.8" {
		t.Fatalf("cold result = %+v, want empty LLVMConfig and LLVMVersion 23.1.8", nt1)
	}
	probesAfterCold, err := os.ReadFile(probeLog)
	if err != nil || len(probesAfterCold) == 0 {
		t.Fatalf("expected cold probe to execute mock tools, log=%q err=%v", string(probesAfterCold), err)
	}

	// 2. Warm probe with the unchanged broken sibling MUST hit cache with zero subprocesses.
	nt2, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("warm ResolveNative: %v", err)
	}
	if nt2.Fingerprint() != nt1.Fingerprint() || nt2.LLVMConfig != "" {
		t.Fatalf("warm result mismatch: got %+v, want %+v", nt2, nt1)
	}
	probesAfterWarm, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(probesAfterWarm) != string(probesAfterCold) {
		t.Fatalf("warm cache hit spawned unexpected subprocesses: before=%q after=%q",
			string(probesAfterCold), string(probesAfterWarm))
	}

	// 3. Remove broken sibling so no llvm-config candidates exist, cache that
	//    empty-candidate result, then install a bare `llvm-config` (matching
	//    major 23) on PATH without changing PATH -> must invalidate and adopt it.
	if err := os.Remove(brokenSibling); err != nil {
		t.Fatal(err)
	}
	ntNoCands, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative with no llvm-config candidates: %v", err)
	}
	if ntNoCands.LLVMConfig != "" || ntNoCands.LLVMVersion != "23.1.8" {
		t.Fatalf("no-candidates result = %+v, want empty LLVMConfig and LLVMVersion 23.1.8", ntNoCands)
	}
	barePathCfg := filepath.Join(pathDir, "llvm-config")
	cfg23Body := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"23.1.8\" ;;\n  --bindir) echo \"" + pathDir + "\" ;;\nesac\n"
	if err := os.WriteFile(barePathCfg, []byte(cfg23Body), 0o755); err != nil {
		t.Fatal(err)
	}
	nt3, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative after bare PATH llvm-config added: %v", err)
	}
	if nt3.LLVMConfig != barePathCfg || nt3.LLVMVersion != "23.1.8" {
		t.Fatalf("expected bare PATH llvm-config %q to be adopted, got %+v", barePathCfg, nt3)
	}
	if nt3.Linker != filepath.Join(anchorDir, "wasm-ld") {
		t.Fatalf("linker = %q, want anchor sibling %q", nt3.Linker, filepath.Join(anchorDir, "wasm-ld"))
	}

	// 4. With barePathCfg cached as fallback, installing a higher-priority sibling
	//    llvm-config in anchorDir must invalidate the fallback cache and promote it.
	siblingCfg := filepath.Join(anchorDir, "llvm-config")
	siblingBody := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"23.1.8\" ;;\n  --bindir) echo \"" + anchorDir + "\" ;;\nesac\n"
	if err := os.WriteFile(siblingCfg, []byte(siblingBody), 0o755); err != nil {
		t.Fatal(err)
	}
	nt4, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative after sibling llvm-config added over fallback: %v", err)
	}
	if nt4.LLVMConfig != siblingCfg {
		t.Fatalf("expected sibling llvm-config %q to preempt cached fallback %q, got %+v", siblingCfg, barePathCfg, nt4)
	}
}

func TestResolveNativeAnchoredClangXXMajorFilterAndCacheInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	t.Setenv("LLGO_LLVM_CONFIG", "")
	t.Setenv("LLVM_CONFIG", "")

	// Anchored clang-19 has wasm-ld but NO clang++, while PATH exposes clang++-23
	// and bare clang++ (reporting 23.1.8).
	llvm19Dir := filepath.Join(t.TempDir(), "llvm-19", "bin")
	llvm23Dir := filepath.Join(t.TempDir(), "llvm-23", "bin")
	for _, dir := range []string{llvm19Dir, llvm23Dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	clang19 := filepath.Join(llvm19Dir, "clang")
	if err := os.WriteFile(clang19, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 19.1.7\" ;;\n  -dumpversion) echo \"19.1.7\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(llvm19Dir, "wasm-ld"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cxx23Body := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 23.1.8\" ;;\n  -dumpversion) echo \"23.1.8\" ;;\nesac\n"
	for _, name := range []string{"clang++-23", "clang++"} {
		if err := os.WriteFile(filepath.Join(llvm23Dir, name), []byte(cxx23Body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", llvm19Dir+string(os.PathListSeparator)+llvm23Dir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()

	// 1. Anchored clang-19 must NOT pair with clang++-23 or mismatched bare clang++.
	nt1, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang19, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(clang19 without clang++): %v", err)
	}
	if nt1.ClangXX != "" {
		t.Fatalf("anchored clang-19 unexpectedly paired with mismatched clang++ %q", nt1.ClangXX)
	}

	// 2. Installing clang++ into anchorDir must invalidate the cache and adopt it.
	anchorCXX := filepath.Join(llvm19Dir, "clang++")
	if err := os.WriteFile(anchorCXX, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nt2, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang19, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(clang19 after anchor clang++ added): %v", err)
	}
	if nt2.ClangXX != anchorCXX {
		t.Fatalf("expected anchor clang++ %q after cache invalidation, got %q", anchorCXX, nt2.ClangXX)
	}
}

func TestResolveNativeAnchoredLinkerMajorFilterAndCacheInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	t.Setenv("LLGO_LLVM_CONFIG", "")
	t.Setenv("LLVM_CONFIG", "")

	llvm19Dir := filepath.Join(t.TempDir(), "llvm-19", "bin")
	pathDir := filepath.Join(t.TempDir(), "path-bin")
	for _, dir := range []string{llvm19Dir, pathDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	clang19 := filepath.Join(llvm19Dir, "clang")
	if err := os.WriteFile(clang19, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 19.1.7\" ;;\n  -dumpversion) echo \"19.1.7\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	lld23Body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"Homebrew LLD 23.1.4\"; fi\n"
	for _, name := range []string{"wasm-ld-23", "wasm-ld"} {
		if err := os.WriteFile(filepath.Join(pathDir, name), []byte(lld23Body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", llvm19Dir+string(os.PathListSeparator)+pathDir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()

	// 1. Anchored clang-19 must NOT pair with mismatched wasm-ld-23 or bare wasm-ld (LLD 23).
	if nt, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang19, CacheDir: cacheDir}); err == nil {
		t.Fatalf("expected linker mismatch rejection for clang-19, got %+v", nt)
	}

	// 2. Adding a major-matched wasm-ld-19 on PATH succeeds and caches the fallback.
	wasmLD19 := filepath.Join(pathDir, "wasm-ld-19")
	lld19Body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"Ubuntu LLD 19.1.7 (compatible with GNU linkers)\"; fi\n"
	if err := os.WriteFile(wasmLD19, []byte(lld19Body), 0o755); err != nil {
		t.Fatal(err)
	}
	nt1, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang19, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(clang19 + wasm-ld-19): %v", err)
	}
	if nt1.Linker != wasmLD19 {
		t.Fatalf("linker = %q, want major-matched %q", nt1.Linker, wasmLD19)
	}

	// 3. Installing a sibling wasm-ld in anchorDir must invalidate the cache and promote it.
	anchorWasmLD := filepath.Join(llvm19Dir, "wasm-ld")
	if err := os.WriteFile(anchorWasmLD, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nt2, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang19, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(clang19 after anchor wasm-ld added): %v", err)
	}
	if nt2.Linker != anchorWasmLD {
		t.Fatalf("expected anchor wasm-ld %q after cache invalidation, got %q", anchorWasmLD, nt2.Linker)
	}
}

func TestResolveNativeAppleClangPathFallbacksAndCrossELFGuard(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	t.Setenv("LLGO_LLVM_CONFIG", "")
	t.Setenv("LLVM_CONFIG", "")

	appleDir := filepath.Join(t.TempDir(), "apple-bin")
	pathDir := filepath.Join(t.TempDir(), "brew-bin")
	for _, dir := range []string{appleDir, pathDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	probeLog := filepath.Join(t.TempDir(), "apple-probes.log")
	appleClang := filepath.Join(appleDir, "clang")
	appleBody := "#!/bin/sh\necho apple-clang >> \"" + probeLog + "\"\ncase \"$1\" in\n  --version) echo \"Apple clang version 21.0.0 (clang-2100.3.34.2)\" ;;\n  -dumpversion) echo \"21.0.0\" ;;\nesac\n"
	if err := os.WriteFile(appleClang, []byte(appleBody), 0o755); err != nil {
		t.Fatal(err)
	}
	// Put wasm-ld, ld.lld, clang++ ONLY on PATH (not next to Apple clang).
	for _, tool := range []string{"wasm-ld", "ld.lld", "clang++"} {
		if err := os.WriteFile(filepath.Join(pathDir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", appleDir+string(os.PathListSeparator)+pathDir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cacheDir := t.TempDir()

	// 1. Apple clang anchor with wasm-ld/clang++ only on PATH must succeed cold & warm.
	ntWasm1, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: appleClang, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(apple clang + PATH wasm-ld): %v", err)
	}
	if ntWasm1.Linker != filepath.Join(pathDir, "wasm-ld") || ntWasm1.ClangXX != filepath.Join(pathDir, "clang++") {
		t.Fatalf("apple wasm toolchain = %+v, want PATH wasm-ld and clang++", ntWasm1)
	}
	if ntWasm1.LLVMConfig != "" || ntWasm1.LLVMVersion != "" {
		t.Fatalf("apple clang must not adopt llvm-config; got %+v", ntWasm1)
	}
	probesAfterCold, err := os.ReadFile(probeLog)
	if err != nil || len(probesAfterCold) == 0 {
		t.Fatalf("expected cold probe to run apple clang, log=%q err=%v", string(probesAfterCold), err)
	}
	ntWasm2, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: appleClang, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(apple clang warm): %v", err)
	}
	if ntWasm2.Fingerprint() != ntWasm1.Fingerprint() || ntWasm2.Linker != ntWasm1.Linker {
		t.Fatalf("apple warm cache mismatch: got %+v, want %+v", ntWasm2, ntWasm1)
	}
	probesAfterWarm, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(probesAfterWarm) != string(probesAfterCold) {
		t.Fatalf("apple warm hit spawned subprocesses: before=%q after=%q", string(probesAfterCold), string(probesAfterWarm))
	}

	// Cross-ELF with ld.lld on PATH succeeds cleanly too.
	ntELF, err := ResolveNative(NativeOptions{Target: linuxSpec, Clang: appleClang, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(apple clang + PATH ld.lld): %v", err)
	}
	if ntELF.Linker != filepath.Join(pathDir, "ld.lld") {
		t.Fatalf("apple cross-ELF linker = %q, want %q", ntELF.Linker, filepath.Join(pathDir, "ld.lld"))
	}

	// 2. Non-ELF hosts (darwin/windows) must NEVER fall back to host `ld` for ELF targets.
	if _, _, allow := anchoredLinkerToolNamesForHost("darwin", linuxSpec); allow {
		t.Fatal("darwin host must not allow system ld fallback for ELF targets")
	}
	if _, _, allow := anchoredLinkerToolNamesForHost("windows", linuxSpec); allow {
		t.Fatal("windows host must not allow system ld fallback for ELF targets")
	}
	if _, _, allow := anchoredLinkerToolNamesForHost("linux", linuxSpec); !allow {
		t.Fatal("linux host should allow system ld fallback for ELF targets")
	}
	ldOnlyDir := filepath.Join(t.TempDir(), "ld-only")
	if err := os.MkdirAll(ldOnlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ldOnlyDir, "ld"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", appleDir+string(os.PathListSeparator)+ldOnlyDir)
	if got, _ := resolveAnchoredLinkerForHost("darwin", appleDir, appleDir, "", linuxSpec); got != "" {
		t.Fatalf("darwin host cross-ELF unexpectedly selected host ld: %q", got)
	}

	// 3. When anchorDir has a linker but NO clang++, a matched llvm-config bindir
	//    must still supply clang++ while keeping anchorDir's linker.
	anchorHasLD := filepath.Join(t.TempDir(), "anchor-ld")
	llvm23Dir := filepath.Join(t.TempDir(), "llvm23-bin")
	for _, dir := range []string{anchorHasLD, llvm23Dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	clang23 := filepath.Join(anchorHasLD, "clang")
	if err := os.WriteFile(clang23, []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"Ubuntu clang version 23.1.8\" ;;\n  -dumpversion) echo \"23.1.8\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(anchorHasLD, "wasm-ld"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(llvm23Dir, "llvm-config-23"), []byte("#!/bin/sh\ncase \"$1\" in\n  --version) echo \"23.1.8\" ;;\n  --bindir) echo \""+llvm23Dir+"\" ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"clang++", "wasm-ld"} {
		if err := os.WriteFile(filepath.Join(llvm23Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", anchorHasLD+string(os.PathListSeparator)+llvm23Dir)
	ntMixed, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23})
	if err != nil {
		t.Fatalf("ResolveNative(anchor linker + bindir clang++): %v", err)
	}
	if ntMixed.Linker != filepath.Join(anchorHasLD, "wasm-ld") || ntMixed.ClangXX != filepath.Join(llvm23Dir, "clang++") {
		t.Fatalf("mixed anchor/bindir = (linker=%q clang++=%q), want anchor wasm-ld + bindir clang++", ntMixed.Linker, ntMixed.ClangXX)
	}
}
