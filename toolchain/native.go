package toolchain

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// ResolveNative discovers and fingerprints ONLY the native/cross LLVM, Clang,
// Linker, and platform SDK toolchain. It is never called by pure-Go frontend
// or IDE operations.
func ResolveNative(opts NativeOptions) (*NativeToolchain, error) {
	llvmConfig, err := findLLVMConfig(opts.LLVMConfig)
	if err != nil {
		return nil, err
	}

	llvmVersion, err := runTrimmed(llvmConfig, "--version")
	if err != nil {
		return nil, fmt.Errorf("toolchain: %s --version: %w", llvmConfig, err)
	}
	binDir, _ := runTrimmed(llvmConfig, "--bindir")
	if binDir == "" {
		binDir = filepath.Dir(llvmConfig)
	}

	clang := findNativeTool(binDir, "clang")
	if clang == "" {
		return nil, fmt.Errorf("toolchain: clang not found near %s or on PATH", binDir)
	}
	clangXX := findNativeTool(binDir, "clang++")
	linker := findLinker(binDir, opts.Target)
	if linker == "" {
		targetDesc := runtime.GOOS + "/" + runtime.GOARCH
		if opts.Target != nil && opts.Target.Name != "" {
			targetDesc = opts.Target.Name
		}
		return nil, fmt.Errorf("toolchain: linker not found for target %s near %s or on PATH", targetDesc, binDir)
	}
	sdkPath := findSDKPath(opts.Target)
	espClang := findEspClang(opts.Target)

	nt := &NativeToolchain{
		LLVMConfig:  llvmConfig,
		LLVMVersion: llvmVersion,
		Clang:       clang,
		ClangXX:     clangXX,
		Linker:      linker,
		SDKPath:     sdkPath,
		EspClang:    espClang,
	}
	nt.fingerprint = fingerprintNativeToolchain(nt, opts.Target)
	return nt, nil
}

func findLLVMConfig(explicit string) (string, error) {
	if explicit != "" {
		if p, ok := checkExecutable(explicit); ok {
			return p, nil
		}
		return "", fmt.Errorf("toolchain: explicit llvm-config %q not found", explicit)
	}
	for _, envKey := range []string{"LLGO_LLVM_CONFIG", "LLVM_CONFIG"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			if p, ok := checkExecutable(v); ok {
				return p, nil
			}
			return "", fmt.Errorf("toolchain: %s=%q not found", envKey, v)
		}
	}

	// Probe well-known versioned LLVM installation prefixes before PATH fallback.
	for _, cand := range wellKnownLLVMToolPaths("llvm-config") {
		if p, ok := checkExecutable(cand); ok {
			return p, nil
		}
	}
	for _, name := range []string{"llvm-config-22", "llvm-config-21", "llvm-config-20", "llvm-config-19", "llvm-config"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("toolchain: llvm-config not found (set NativeOptions.LLVMConfig, LLGO_LLVM_CONFIG, or add llvm-config to PATH)")
}

func findNativeTool(binDir, name string) string {
	exe := withExe(name)
	if binDir != "" {
		if p, ok := checkExecutable(filepath.Join(binDir, exe)); ok {
			return p
		}
	}
	for _, cand := range wellKnownLLVMToolPaths(name) {
		if p, ok := checkExecutable(cand); ok {
			return p
		}
	}
	for _, v := range []string{name + "-22", name + "-21", name + "-20", name + "-19", name} {
		if p, err := exec.LookPath(v); err == nil {
			return p
		}
	}
	return ""
}

func findLinker(binDir string, spec *target.Spec) string {
	// Explicit target linker preference.
	if spec != nil && spec.Linker != "" {
		if p := findNativeTool(binDir, spec.Linker); p != "" {
			return p
		}
		if p, err := exec.LookPath(spec.Linker); err == nil {
			return p
		}
	}

	// Wasm targets always link with wasm-ld.
	if spec != nil && spec.IsWasm() {
		return findNativeTool(binDir, "wasm-ld")
	}

	// Windows targets prefer lld-link.
	if (spec != nil && spec.IsWindows()) || (spec == nil && runtime.GOOS == "windows") {
		if p := findNativeTool(binDir, "lld-link"); p != "" {
			return p
		}
		return findNativeTool(binDir, "ld.lld")
	}

	// Darwin targets: native ld64 on macOS host, ld64.lld when cross-linking.
	if (spec != nil && spec.IsDarwin()) || (spec == nil && runtime.GOOS == "darwin") {
		if runtime.GOOS == "darwin" {
			if out, err := runTrimmed("xcrun", "-find", "ld"); err == nil && out != "" {
				return out
			}
			if p, ok := checkExecutable("/usr/bin/ld"); ok {
				return p
			}
		}
		if p := findNativeTool(binDir, "ld64.lld"); p != "" {
			return p
		}
		return findNativeTool(binDir, "ld.lld")
	}

	// Linux / ELF / Embedded default to ld.lld.
	if p := findNativeTool(binDir, "ld.lld"); p != "" {
		return p
	}
	if p, err := exec.LookPath("ld"); err == nil {
		return p
	}
	return ""
}

func findSDKPath(spec *target.Spec) string {
	if (spec != nil && spec.IsDarwin()) || (spec == nil && runtime.GOOS == "darwin") {
		if sdk := strings.TrimSpace(os.Getenv("SDKROOT")); sdk != "" {
			return sdk
		}
		if runtime.GOOS == "darwin" {
			if out, err := runTrimmed("xcrun", "--show-sdk-path"); err == nil && out != "" {
				return out
			}
		}
		return ""
	}
	if sysroot := strings.TrimSpace(os.Getenv("SYSROOT")); sysroot != "" {
		return sysroot
	}
	return ""
}

func findEspClang(spec *target.Spec) string {
	if spec == nil || !spec.Caps().Has(target.CapXtensa) {
		return ""
	}
	if p := strings.TrimSpace(os.Getenv("LLGO_ESP_CLANG")); p != "" {
		if valid, ok := checkExecutable(p); ok {
			return valid
		}
	}
	for _, name := range []string{"xtensa-esp-elf-clang", "esp-clang"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

var probeWellKnownPaths = true

func wellKnownLLVMToolPaths(name string) []string {
	if !probeWellKnownPaths {
		return nil
	}
	exe := withExe(name)
	var out []string
	for _, ver := range []string{"22", "21", "20", "19"} {
		out = append(out,
			filepath.Join("/opt/homebrew/opt/llvm@"+ver, "bin", exe),
			filepath.Join("/opt/homebrew/opt/lld@"+ver, "bin", exe),
			filepath.Join("/usr/local/opt/llvm@"+ver, "bin", exe),
			filepath.Join("/usr/lib/llvm-"+ver, "bin", exe),
		)
	}
	out = append(out,
		filepath.Join("/opt/homebrew/opt/llvm/bin", exe),
		filepath.Join("/opt/homebrew/opt/lld/bin", exe),
		filepath.Join("/usr/local/opt/llvm/bin", exe),
	)
	return out
}

func checkExecutable(path string) (string, bool) {
	if path == "" {
		return "", false
	}
	if !filepath.IsAbs(path) && !strings.ContainsRune(path, filepath.Separator) {
		p, err := exec.LookPath(path)
		if err != nil {
			return "", false
		}
		return p, true
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() {
		return "", false
	}
	return abs, true
}

func withExe(name string) string {
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		return name + ".exe"
	}
	return name
}

func runTrimmed(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func fingerprintNativeToolchain(nt *NativeToolchain, spec *target.Spec) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-native-toolchain-v1\x00"))
	writeHashField(h, "llvm_config", nt.LLVMConfig)
	writeHashField(h, "llvm_version", nt.LLVMVersion)
	writeHashField(h, "clang", nt.Clang)
	writeHashField(h, "clangxx", nt.ClangXX)
	writeHashField(h, "linker", nt.Linker)
	writeHashField(h, "sdk", nt.SDKPath)
	writeHashField(h, "esp_clang", nt.EspClang)
	if spec != nil {
		writeHashField(h, "target_triple", spec.Triple)
		writeHashField(h, "target_goos", spec.GOOS)
		writeHashField(h, "target_goarch", spec.GOARCH)
	}
	var fp [32]byte
	h.Sum(fp[:0])
	return fp
}
