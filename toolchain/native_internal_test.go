package toolchain

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestResolveNativeErrorsWhenClangOrLinkerMissing(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	origProbe := probeWellKnownPaths
	probeWellKnownPaths = false
	t.Cleanup(func() { probeWellKnownPaths = origProbe })

	binDir := t.TempDir()
	llvmCfg := filepath.Join(binDir, "llvm-config")
	body := "#!/bin/sh\ncase \"$1\" in\n  --version) echo \"22.1.8\" ;;\n  --bindir) echo \"" + binDir + "\" ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(llvmCfg, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Missing clang must return an actionable error.
	if _, err := ResolveNative(NativeOptions{Target: wasmSpec, LLVMConfig: llvmCfg}); err == nil || !strings.Contains(err.Error(), "clang") {
		t.Fatalf("expected missing clang error, got: %v", err)
	}

	// 2. With clang present but wasm-ld missing, ResolveNative must return a linker error.
	if err := os.WriteFile(filepath.Join(binDir, "clang"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveNative(NativeOptions{Target: wasmSpec, LLVMConfig: llvmCfg}); err == nil || !strings.Contains(err.Error(), "linker") {
		t.Fatalf("expected missing linker error, got: %v", err)
	}

	// 3. With both clang and wasm-ld present (EspClang optional/absent), ResolveNative succeeds.
	if err := os.WriteFile(filepath.Join(binDir, "wasm-ld"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nt, err := ResolveNative(NativeOptions{Target: wasmSpec, LLVMConfig: llvmCfg})
	if err != nil {
		t.Fatalf("ResolveNative with clang+wasm-ld failed: %v", err)
	}
	if nt.Clang == "" || nt.Linker == "" || nt.EspClang != "" {
		t.Fatalf("unexpected NativeToolchain: %+v", nt)
	}
}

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
	for _, tool := range []string{"clang", "clang++", "wasm-ld", "ld.lld"} {
		if err := os.WriteFile(filepath.Join(llvm18Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(llvm23Dir, tool), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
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
	//    instead of falling back to llvm-18 via stale PATH llvm-config.
	ntWasm, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(wasm, clang23): %v", err)
	}
	if ntWasm.Clang != clang23 || ntWasm.Linker != filepath.Join(llvm23Dir, "wasm-ld") {
		t.Fatalf("wasm toolchain = (clang=%q linker=%q), want llvm-23 pair", ntWasm.Clang, ntWasm.Linker)
	}
	if ntWasm.LLVMConfig != "" {
		t.Fatalf("wasm toolchain unexpectedly attached stale llvm-config %q", ntWasm.LLVMConfig)
	}
	if ntWasm.Fingerprint() == ([32]byte{}) {
		t.Fatal("clang-anchored NativeToolchain must compute non-zero fingerprint")
	}

	// Second call with the same CacheDir must hit disk cache with identical result.
	ntWasmCached, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(wasm, clang23 cached): %v", err)
	}
	if ntWasmCached.Linker != ntWasm.Linker || ntWasmCached.Fingerprint() != ntWasm.Fingerprint() {
		t.Fatalf("cached toolchain mismatch: got %+v, want %+v", ntWasmCached, ntWasm)
	}

	ntLinux, err := ResolveNative(NativeOptions{Target: linuxSpec, Clang: clang23, CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("ResolveNative(linux/arm64, clang23): %v", err)
	}
	if ntLinux.Linker != filepath.Join(llvm23Dir, "ld.lld") {
		t.Fatalf("linux/arm64 linker = %q, want %q", ntLinux.Linker, filepath.Join(llvm23Dir, "ld.lld"))
	}

	// 2. Explicit LLGO_LLVM_CONFIG override still takes precedence over Clang anchor.
	t.Setenv("LLGO_LLVM_CONFIG", llvm18Cfg)
	ntOverride, err := ResolveNative(NativeOptions{Target: wasmSpec, Clang: clang23})
	if err != nil {
		t.Fatalf("ResolveNative(explicit LLGO_LLVM_CONFIG): %v", err)
	}
	if ntOverride.LLVMConfig != llvm18Cfg || ntOverride.Linker != filepath.Join(llvm18Dir, "wasm-ld") {
		t.Fatalf("explicit LLGO_LLVM_CONFIG override failed: got %+v", ntOverride)
	}
}

func TestWellKnownLLVMToolPathsPerOS(t *testing.T) {
	winEnv := map[string]string{
		"ProgramFiles":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`,
		"USERPROFILE":       `C:\Users\runner`,
		"ProgramData":       `C:\ProgramData`,
		"MSYS2_ROOT":        `D:\msys64`,
	}
	winPaths := wellKnownLLVMToolPathsForOS("windows", "lld-link", func(k string) string { return winEnv[k] })
	for _, want := range []string{
		`C:\Program Files\LLVM\bin\lld-link.exe`,
		`C:\Program Files (x86)\LLVM\bin\lld-link.exe`,
		`C:\Users\runner\scoop\apps\llvm\current\bin\lld-link.exe`,
		`C:\Users\runner\scoop\shims\lld-link.exe`,
		`C:\ProgramData\chocolatey\bin\lld-link.exe`,
		`D:\msys64\clang64\bin\lld-link.exe`,
		`D:\msys64\clangarm64\bin\lld-link.exe`,
	} {
		if !slices.Contains(winPaths, want) {
			t.Errorf("windows wellKnownLLVMToolPathsForOS missing %q; got %v", want, winPaths)
		}
	}
	// Empty env falls back to C:\Program Files and must not probe unauthenticated C:\msys64.
	winDefault := wellKnownLLVMToolPathsForOS("windows", "clang", func(string) string { return "" })
	if len(winDefault) == 0 || winDefault[0] != `C:\Program Files\LLVM\bin\clang.exe` {
		t.Fatalf("windows default first candidate = %v, want C:\\Program Files\\LLVM\\bin\\clang.exe", winDefault)
	}
	for _, forbidden := range []string{`C:\msys64\clang64\bin\clang.exe`, `C:\msys64\clangarm64\bin\clang.exe`} {
		if slices.Contains(winDefault, forbidden) {
			t.Fatalf("windows wellKnownLLVMToolPathsForOS must not include unauthenticated %q without MSYS2_ROOT", forbidden)
		}
	}

	darwinPaths := wellKnownLLVMToolPathsForOS("darwin", "clang", func(string) string { return "" })
	for _, want := range []string{
		"/opt/homebrew/opt/llvm@23/bin/clang",
		"/opt/homebrew/opt/llvm@22/bin/clang",
		"/opt/homebrew/opt/llvm/bin/clang",
		"/usr/local/opt/llvm/bin/clang",
	} {
		if !slices.Contains(darwinPaths, want) {
			t.Errorf("darwin wellKnownLLVMToolPathsForOS missing %q; got %v", want, darwinPaths)
		}
	}

	linuxPaths := wellKnownLLVMToolPathsForOS("linux", "ld.lld", func(string) string { return "" })
	for _, want := range []string{
		"/usr/lib/llvm-23/bin/ld.lld",
		"/usr/lib/llvm-22/bin/ld.lld",
		"/usr/lib/llvm-19/bin/ld.lld",
	} {
		if !slices.Contains(linuxPaths, want) {
			t.Errorf("linux wellKnownLLVMToolPathsForOS missing %q; got %v", want, linuxPaths)
		}
	}
}

func TestWithExeForOSAndCheckExecutable(t *testing.T) {
	if got := withExeForOS("windows", "clang"); got != "clang.exe" {
		t.Fatalf("withExeForOS(windows, clang) = %q, want clang.exe", got)
	}
	if got := withExeForOS("windows", "CLANG.EXE"); got != "CLANG.EXE" {
		t.Fatalf("withExeForOS(windows, CLANG.EXE) = %q, want CLANG.EXE", got)
	}
	if got := withExeForOS("linux", "clang"); got != "clang" {
		t.Fatalf("withExeForOS(linux, clang) = %q, want clang", got)
	}

	dir := t.TempDir()
	// Directory must be rejected on all OSes.
	if _, ok := checkExecutableForOS("windows", dir); ok {
		t.Fatal("checkExecutableForOS must reject directories")
	}
	// Windows falls back from <path> to <path>.exe when only <path>.exe exists.
	exeFile := filepath.Join(dir, "lld-link.exe")
	if err := os.WriteFile(exeFile, []byte("mz"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, ok := checkExecutableForOS("windows", filepath.Join(dir, "lld-link"))
	if !ok || got != exeFile {
		t.Fatalf("checkExecutableForOS(windows, no-ext) = (%q, %v), want (%q, true)", got, ok, exeFile)
	}
	if _, ok := checkExecutableForOS("linux", filepath.Join(dir, "lld-link")); ok {
		t.Fatal("checkExecutableForOS(linux) must not probe .exe fallback")
	}
}
