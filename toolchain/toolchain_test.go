package toolchain_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func makeFakeGOROOT(t *testing.T, version string, withCgo bool) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src", "runtime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if version != "" {
		if err := os.WriteFile(filepath.Join(root, "VERSION"), []byte(version+"\ntime 2026-01-01T00:00:00Z\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if withCgo {
		toolDir := filepath.Join(root, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH)
		if err := os.MkdirAll(toolDir, 0o755); err != nil {
			t.Fatal(err)
		}
		name := "cgo"
		if runtime.GOOS == "windows" {
			name = "cgo.exe"
		}
		if err := os.WriteFile(filepath.Join(toolDir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestResolveGoZeroLLVMZeroPATH(t *testing.T) {
	// Completely empty PATH and unset LLVM env vars prove ResolveGo never spawns
	// external commands or probes LLVM/Clang/LLD.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GOROOT", "")
	t.Setenv("GOTOOLCHAIN", "")
	t.Setenv("LLGO_LLVM_CONFIG", "/nonexistent/llvm-config")
	t.Setenv("LLVM_CONFIG", "/nonexistent/llvm-config")

	fakeRoot := makeFakeGOROOT(t, "go1.27.4", true)
	got, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot})
	if err != nil {
		t.Fatalf("ResolveGo failed on LLVM-free/PATH-empty host: %v", err)
	}
	if got.Version != "go1.27.4" || got.Minor != 27 {
		t.Fatalf("Version/Minor = %q/%d, want go1.27.4/27", got.Version, got.Minor)
	}
	if !got.HasCgoTool() {
		t.Fatal("expected HasCgoTool() == true")
	}
	if got.Fingerprint() == ([32]byte{}) {
		t.Fatal("expected non-zero fingerprint")
	}

	// Deterministic fingerprint across repeated calls.
	got2, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot})
	if err != nil {
		t.Fatalf("second ResolveGo failed: %v", err)
	}
	if got.Fingerprint() != got2.Fingerprint() {
		t.Fatal("expected identical fingerprints for identical Go toolchain")
	}

	// Different Go version yields different fingerprint.
	fakeRoot2 := makeFakeGOROOT(t, "go1.26.2", true)
	got3, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot2})
	if err != nil {
		t.Fatalf("ResolveGo go1.26.2 failed: %v", err)
	}
	if got.Fingerprint() == got3.Fingerprint() {
		t.Fatal("expected distinct fingerprints across Go versions")
	}
}

func TestResolveGoRejectsPre124(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "")
	fakeRoot := makeFakeGOROOT(t, "go1.23.9", false)
	if _, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot}); err == nil {
		t.Fatal("expected Go 1.23.9 to be rejected (minimum is go1.24)")
	}
}

func TestResolveGoSourceTreeVersionFallback(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "")
	fakeRoot := makeFakeGOROOT(t, "", false)
	govDir := filepath.Join(fakeRoot, "src", "internal", "goversion")
	if err := os.MkdirAll(govDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(govDir, "goversion.go"), []byte("package goversion\nconst Version = 25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot})
	if err != nil {
		t.Fatalf("ResolveGo source-tree fallback failed: %v", err)
	}
	if got.Version != "go1.25" || got.Minor != 25 || got.HasCgoTool() {
		t.Fatalf("unexpected source-tree toolchain: %+v", got)
	}
}

func TestResolveGoGOTOOLCHAINValidation(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "")
	fakeRoot := makeFakeGOROOT(t, "go1.27.4", false)

	for _, okVal := range []string{"", "local", "auto", "go1.27", "go1.27.4", "go1.26+auto"} {
		if _, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot, GOTOOLCHAIN: okVal}); err != nil {
			t.Errorf("GOTOOLCHAIN=%q unexpectedly rejected: %v", okVal, err)
		}
	}
	for _, badVal := range []string{"go1.26.0", "go1.23.0", "bogus"} {
		if _, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: fakeRoot, GOTOOLCHAIN: badVal}); err == nil {
			t.Errorf("GOTOOLCHAIN=%q unexpectedly accepted", badVal)
		}
	}
}

func TestResolveHostGoToolchain(t *testing.T) {
	if runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("host GOROOT discovery requires native host filesystem")
	}
	got, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo on host failed: %v", err)
	}
	if got.Minor < toolchain.MinGoMinor || !strings.HasPrefix(got.Version, "go1.") {
		t.Fatalf("unexpected host Go toolchain: %+v", got)
	}
}

func writeMockTool(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveNativeAndCombinedSet(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "wasip1" || runtime.GOOS == "js" {
		t.Skip("shell script mock tools require POSIX host")
	}
	binDir := t.TempDir()
	llvmCfg := writeMockTool(t, binDir, "llvm-config", `#!/bin/sh
case "$1" in
  --version) echo "22.1.8" ;;
  --bindir)  echo "`+binDir+`" ;;
  *) exit 1 ;;
esac
`)
	mockClang := writeMockTool(t, binDir, "clang", "#!/bin/sh\nexit 0\n")
	mockClangXX := writeMockTool(t, binDir, "clang++", "#!/bin/sh\nexit 0\n")
	mockLLD := writeMockTool(t, binDir, "ld.lld", "#!/bin/sh\nexit 0\n")
	mockWasmLD := writeMockTool(t, binDir, "wasm-ld", "#!/bin/sh\nexit 0\n")
	mockLLDLink := writeMockTool(t, binDir, "lld-link", "#!/bin/sh\nexit 0\n")

	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	ntLinux, err := toolchain.ResolveNative(toolchain.NativeOptions{
		Target:     linuxSpec,
		LLVMConfig: llvmCfg,
	})
	if err != nil {
		t.Fatalf("ResolveNative(linux/amd64): %v", err)
	}
	if ntLinux.LLVMVersion != "22.1.8" || ntLinux.Clang != mockClang || ntLinux.ClangXX != mockClangXX || ntLinux.Linker != mockLLD {
		t.Fatalf("unexpected linux native toolchain: %+v", ntLinux)
	}
	if ntLinux.Fingerprint() == ([32]byte{}) {
		t.Fatal("expected non-zero native fingerprint")
	}

	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	ntWasm, err := toolchain.ResolveNative(toolchain.NativeOptions{
		Target:     wasmSpec,
		LLVMConfig: llvmCfg,
	})
	if err != nil {
		t.Fatalf("ResolveNative(wasip1/wasm): %v", err)
	}
	if ntWasm.Linker != mockWasmLD {
		t.Fatalf("wasm linker = %q, want %q", ntWasm.Linker, mockWasmLD)
	}
	if ntWasm.Fingerprint() == ntLinux.Fingerprint() {
		t.Fatal("expected distinct native fingerprints for different targets/linkers")
	}

	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	ntWin, err := toolchain.ResolveNative(toolchain.NativeOptions{
		Target:     winSpec,
		LLVMConfig: llvmCfg,
	})
	if err != nil {
		t.Fatalf("ResolveNative(windows/amd64): %v", err)
	}
	if ntWin.Linker != mockLLDLink {
		t.Fatalf("windows linker = %q, want %q", ntWin.Linker, mockLLDLink)
	}

	// Combined Resolve() composes Go + Native fingerprints cleanly.
	fakeGOROOT := makeFakeGOROOT(t, "go1.27.4", true)
	set, err := toolchain.Resolve(toolchain.Options{
		Go:     toolchain.GoOptions{GOROOT: fakeGOROOT},
		Native: toolchain.NativeOptions{Target: linuxSpec, LLVMConfig: llvmCfg},
	})
	if err != nil {
		t.Fatalf("Resolve combined: %v", err)
	}
	if !set.HasNative() || set.GoVersion() != "go1.27.4" || set.Fingerprint() == ([32]byte{}) {
		t.Fatalf("unexpected combined Set: %+v", set)
	}
	if set.Fingerprint() == set.Go.Fingerprint() || set.Fingerprint() == set.Native.Fingerprint() {
		t.Fatal("Set fingerprint must combine both Go and Native toolchains")
	}
}

func TestResolveNativeDiskCacheHitAndInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOARCH == "wasm" {
		t.Skip("POSIX shell mock test")
	}
	binDir := t.TempDir()
	cacheDir := t.TempDir()
	countFile := filepath.Join(t.TempDir(), "invocations")

	writeExec := func(name, content string) string {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	writeExec("clang", "#!/bin/sh\nexit 0\n")
	writeExec("clang++", "#!/bin/sh\nexit 0\n")
	writeExec("ld.lld", "#!/bin/sh\nexit 0\n")
	llvmCfg := writeExec("llvm-config", `#!/bin/sh
echo x >> `+countFile+`
case "$1" in
  --version) echo "22.1.0" ;;
  --bindir) echo "`+binDir+`" ;;
esac
`)

	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	opts := toolchain.NativeOptions{
		Target:     linuxSpec,
		LLVMConfig: llvmCfg,
		CacheDir:   cacheDir,
	}

	nt1, err := toolchain.ResolveNative(opts)
	if err != nil {
		t.Fatalf("first ResolveNative: %v", err)
	}
	raw1, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read count file: %v", err)
	}
	if len(raw1) == 0 {
		t.Fatal("expected cold probe to invoke llvm-config")
	}

	// Second call with identical binary stats must hit disk cache with zero subprocess invocations.
	nt2, err := toolchain.ResolveNative(opts)
	if err != nil {
		t.Fatalf("second ResolveNative: %v", err)
	}
	raw2, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read count file after cached call: %v", err)
	}
	if len(raw2) != len(raw1) {
		t.Fatalf("expected disk cache hit without re-running llvm-config (invocations grew %d -> %d)", len(raw1), len(raw2))
	}
	if nt2.Fingerprint() != nt1.Fingerprint() || nt2.LLVMVersion != nt1.LLVMVersion || nt2.Clang != nt1.Clang || nt2.Linker != nt1.Linker {
		t.Fatalf("cached NativeToolchain mismatch:\ngot:  %+v\nwant: %+v", nt2, nt1)
	}

	// Modifying llvm-config binary size/content must invalidate the stat-verified cache and re-probe.
	writeExec("llvm-config", `#!/bin/sh
echo x >> `+countFile+`
# upgraded toolchain version
case "$1" in
  --version) echo "22.2.0" ;;
  --bindir) echo "`+binDir+`" ;;
esac
`)
	nt3, err := toolchain.ResolveNative(opts)
	if err != nil {
		t.Fatalf("third ResolveNative after binary change: %v", err)
	}
	if nt3.LLVMVersion != "22.2.0" {
		t.Fatalf("expected invalidated probe to read 22.2.0, got %q", nt3.LLVMVersion)
	}
	if nt3.Fingerprint() == nt1.Fingerprint() {
		t.Fatal("expected fingerprint to change after toolchain upgrade")
	}
}

func TestResolveNativeDarwinLibLTO(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOARCH == "wasm" {
		t.Skip("POSIX shell mock test")
	}
	prefix := t.TempDir()
	binDir := filepath.Join(prefix, "bin")
	libDir := filepath.Join(prefix, "lib")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	libLTO := filepath.Join(libDir, "libLTO.dylib")
	if err := os.WriteFile(libLTO, []byte("mock-lto"), 0o644); err != nil {
		t.Fatal(err)
	}
	llvmCfg := writeMockTool(t, binDir, "llvm-config", `#!/bin/sh
case "$1" in
  --version) echo "23.1.7" ;;
  --bindir)  echo "`+binDir+`" ;;
  *) exit 1 ;;
esac
`)
	writeMockTool(t, binDir, "clang", "#!/bin/sh\nexit 0\n")
	writeMockTool(t, binDir, "clang++", "#!/bin/sh\nexit 0\n")
	writeMockTool(t, binDir, "ld64.lld", "#!/bin/sh\nexit 0\n")
	writeMockTool(t, binDir, "ld.lld", "#!/bin/sh\nexit 0\n")

	darwinSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	ntDarwin, err := toolchain.ResolveNative(toolchain.NativeOptions{
		Target:     darwinSpec,
		LLVMConfig: llvmCfg,
		CacheDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ResolveNative(darwin/arm64): %v", err)
	}
	if ntDarwin.LibLTO != libLTO {
		t.Fatalf("darwin LibLTO = %q, want %q", ntDarwin.LibLTO, libLTO)
	}

	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	ntLinux, err := toolchain.ResolveNative(toolchain.NativeOptions{
		Target:     linuxSpec,
		LLVMConfig: llvmCfg,
	})
	if err != nil {
		t.Fatalf("ResolveNative(linux/amd64): %v", err)
	}
	if ntLinux.LibLTO != "" {
		t.Fatalf("linux LibLTO = %q, want empty", ntLinux.LibLTO)
	}
}
