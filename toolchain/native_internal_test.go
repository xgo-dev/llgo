package toolchain

import (
	"os"
	"path/filepath"
	"runtime"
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
