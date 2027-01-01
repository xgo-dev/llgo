package toolchain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

type cachedToolStat struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	ModTimeNS int64  `json:"mtime_ns"`
	IsDir     bool   `json:"is_dir"`
}

type cachedNativeProbe struct {
	Version             int              `json:"v"`
	LLVMConfig          string           `json:"llvm_config"`
	LLVMVersion         string           `json:"llvm_version"`
	Clang               string           `json:"clang"`
	ClangXX             string           `json:"clangxx"`
	Linker              string           `json:"linker"`
	SDKPath             string           `json:"sdk_path"`
	EspClang            string           `json:"esp_clang"`
	LibLTO              string           `json:"lib_lto,omitempty"`
	BinDir              string           `json:"bin_dir,omitempty"`
	AnchorClangMajor    string           `json:"anchor_clang_major,omitempty"`
	AnchorIsApple       bool             `json:"anchor_is_apple,omitempty"`
	Stats               []cachedToolStat `json:"stats"`
	RejectedLLVMConfigs []cachedToolStat `json:"rejected_llvm_configs,omitempty"`
	RejectedClangXXs    []cachedToolStat `json:"rejected_clangxxs,omitempty"`
	RejectedLinkers     []cachedToolStat `json:"rejected_linkers,omitempty"`
}

const nativeProbeCacheVersion = 6

var supportedLLVMMajors = []string{"23", "22", "21", "20", "19"}

func versionedToolNames(name string) []string {
	out := make([]string, 0, len(supportedLLVMMajors)+1)
	for _, major := range supportedLLVMMajors {
		out = append(out, name+"-"+major)
	}
	return append(out, name)
}

func nativeProbeCachePath(opts NativeOptions) string {
	if strings.TrimSpace(opts.CacheDir) == "" {
		return ""
	}
	h := sha256.New()
	writeHashField(h, "tag", "llgo-native-probe-v1")
	writeHashField(h, "host_os", runtime.GOOS)
	writeHashField(h, "host_arch", runtime.GOARCH)
	writeHashField(h, "explicit_llvm_config", opts.LLVMConfig)
	writeHashField(h, "explicit_clang", opts.Clang)
	if opts.Target != nil {
		writeHashField(h, "goos", opts.Target.GOOS)
		writeHashField(h, "goarch", opts.Target.GOARCH)
		writeHashField(h, "triple", opts.Target.Triple)
		writeHashField(h, "linker", opts.Target.Linker)
		writeHashField(h, "caps", fmt.Sprintf("%x", uint64(opts.Target.Caps())))
	}
	for _, k := range []string{"LLGO_LLVM_CONFIG", "LLVM_CONFIG", "SDKROOT", "SYSROOT", "LLGO_ESP_CLANG", "PATH"} {
		writeHashField(h, "env_"+k, os.Getenv(k))
	}
	if runtime.GOOS == "windows" {
		for _, k := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramData", "USERPROFILE", "MSYS2_ROOT"} {
			writeHashField(h, "env_"+k, os.Getenv(k))
		}
	}
	if !probeWellKnownPaths {
		writeHashField(h, "well_known", "0")
	}
	sum := h.Sum(nil)
	return filepath.Join(filepath.Clean(opts.CacheDir), "toolchain", "native-"+hex.EncodeToString(sum[:12])+".json")
}

func loadCachedNativeProbe(path string, useClangAnchor bool, spec *target.Spec) (*NativeToolchain, bool) {
	if path == "" {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var rec cachedNativeProbe
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Version != nativeProbeCacheVersion {
		return nil, false
	}
	if (!useClangAnchor && rec.LLVMConfig == "") || rec.Clang == "" || rec.Linker == "" || len(rec.Stats) == 0 {
		return nil, false
	}
	if useClangAnchor {
		anchorDir := anchorDirForClang(rec.Clang)
		major := rec.AnchorClangMajor
		isApple := rec.AnchorIsApple
		binDir := rec.BinDir
		if binDir == "" {
			binDir = anchorDir
		}
		// Fast-path sibling checks avoid well-known directory scans and PATH
		// LookPath calls when the cached tool is already the highest-priority
		// sibling with an empty rejected prefix. Otherwise revalidate the full
		// ordered prefix against the recorded stat snapshots.
		if !anchoredLLVMConfigPrefixValid(anchorDir, major, rec.LLVMConfig, rec.RejectedLLVMConfigs) {
			return nil, false
		}
		if !anchoredClangXXPrefixValid(anchorDir, binDir, major, isApple, rec.ClangXX, rec.RejectedClangXXs) {
			return nil, false
		}
		if !usesNativeDarwinLD64(spec) && !anchoredLinkerPrefixValid(anchorDir, binDir, major, isApple, spec, rec.Linker, rec.RejectedLinkers) {
			return nil, false
		}
	}
	for _, st := range rec.Stats {
		if !cachedToolStatMatches(st) {
			return nil, false
		}
	}
	nt := &NativeToolchain{
		LLVMConfig:  rec.LLVMConfig,
		LLVMVersion: rec.LLVMVersion,
		Clang:       rec.Clang,
		ClangXX:     rec.ClangXX,
		Linker:      rec.Linker,
		SDKPath:     rec.SDKPath,
		EspClang:    rec.EspClang,
		LibLTO:      rec.LibLTO,
	}
	nt.fingerprint = fingerprintNativeToolchain(nt, spec)
	return nt, true
}

func saveCachedNativeProbe(path string, nt *NativeToolchain, binDir, anchorClangMajor string, anchorIsApple bool, rejectedLLVMConfigs, rejectedClangXXs, rejectedLinkers []string) {
	if path == "" || nt == nil {
		return
	}
	var stats []cachedToolStat
	for _, p := range []string{nt.LLVMConfig, nt.Clang, nt.ClangXX, nt.Linker, nt.SDKPath, nt.EspClang, nt.LibLTO} {
		if p == "" {
			continue
		}
		st, ok := statToolPath(p)
		if !ok {
			return
		}
		stats = append(stats, st)
	}
	rejectedStats, ok := statToolPaths(rejectedLLVMConfigs)
	if !ok {
		return
	}
	rejectedCXXStats, ok := statToolPaths(rejectedClangXXs)
	if !ok {
		return
	}
	rejectedLinkerStats, ok := statToolPaths(rejectedLinkers)
	if !ok {
		return
	}
	rec := cachedNativeProbe{
		Version:             nativeProbeCacheVersion,
		LLVMConfig:          nt.LLVMConfig,
		LLVMVersion:         nt.LLVMVersion,
		Clang:               nt.Clang,
		ClangXX:             nt.ClangXX,
		Linker:              nt.Linker,
		SDKPath:             nt.SDKPath,
		EspClang:            nt.EspClang,
		LibLTO:              nt.LibLTO,
		BinDir:              binDir,
		AnchorClangMajor:    anchorClangMajor,
		AnchorIsApple:       anchorIsApple,
		Stats:               stats,
		RejectedLLVMConfigs: rejectedStats,
		RejectedClangXXs:    rejectedCXXStats,
		RejectedLinkers:     rejectedLinkerStats,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".native-probe-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
	}
}

// ResolveNative discovers and fingerprints ONLY the native/cross LLVM, Clang,
// Linker, and platform SDK toolchain. It is never called by pure-Go frontend
// or IDE operations.
//
// Resolution precedence:
//  1. Explicit opts.LLVMConfig, then LLGO_LLVM_CONFIG / LLVM_CONFIG env vars.
//  2. When none of those are set and opts.Clang is non-empty, anchor discovery
//     on the dereferenced clang bin directory (probing clang's upstream LLVM
//     major and Apple-clang identity): select that clang binary, accept
//     anchorDir siblings directly (including a sibling llvm-config on --version
//     success without a major check, plus clang++ and linkers in anchorDir or
//     the adopted llvm-config's bindir), accept non-LLD custom Target.Linker
//     names, native macOS ld64, and ELF-host system ld directly, and
//     major-filter broader well-known/PATH fallbacks (llvm-config, clang++, and
//     LLD-named linkers including ld.lld/lld-link/wasm-ld/ld64.lld even when
//     named via Target.Linker) whenever clang reports an upstream LLVM major.
//     Positively detected Apple clang skips llvm-config fallback while allowing
//     unfiltered clang++/LLD fallbacks (recording "apple-clang-<ver> (<build>)"
//     in LLVMVersion for fingerprinting). Failed/unparseable clang probes stay
//     sibling-only for auto-discovered llvm-config/clang++/LLD fallbacks;
//     explicit non-LLD Target.Linker, native macOS ld64, and ELF-host system
//     ld still apply, and non-ELF hosts never fall back to host ld for ELF
//     targets.
//  3. Well-known LLVM prefixes (/usr/lib/llvm-*, Homebrew, Windows LLVM) and PATH.
//
// When opts.CacheDir is set, discovered tool paths and versions are cached on
// disk and validated via os.Stat on every tool path (plus higher-priority
// llvm-config, clang++, and linker candidate prefix revalidation in
// clang-anchored mode) so repeated CLI invocations avoid spawning
// clang/llvm-config/linker/xcrun subprocesses.
func ResolveNative(opts NativeOptions) (*NativeToolchain, error) {
	explicitLLVMConfig := strings.TrimSpace(opts.LLVMConfig)
	hasEnvLLVMConfig := strings.TrimSpace(os.Getenv("LLGO_LLVM_CONFIG")) != "" ||
		strings.TrimSpace(os.Getenv("LLVM_CONFIG")) != ""
	explicitClang := strings.TrimSpace(opts.Clang)
	useClangAnchor := explicitLLVMConfig == "" && !hasEnvLLVMConfig && explicitClang != ""

	cachePath := nativeProbeCachePath(opts)
	if nt, ok := loadCachedNativeProbe(cachePath, useClangAnchor, opts.Target); ok {
		return nt, nil
	}

	var (
		llvmConfig          string
		llvmVersion         string
		anchorDir           string
		anchorClangMajor    string
		anchorIsApple       bool
		binDir              string
		clang               string
		clangXX             string
		linker              string
		rejectedLLVMConfigs []string
		rejectedClangXXs    []string
		rejectedLinkers     []string
		err                 error
	)
	if useClangAnchor {
		resolvedClang, ok := checkExecutable(explicitClang)
		if !ok {
			return nil, fmt.Errorf("toolchain: explicit clang %q not found", opts.Clang)
		}
		clang = resolvedClang
		anchorDir = anchorDirForClang(resolvedClang)
		binDir = anchorDir
		clangVer, clangMajor, isApple := probeClangLLVMVersion(resolvedClang)
		anchorClangMajor = clangMajor
		anchorIsApple = isApple
		siblingCfg, hasSibling := checkExecutable(filepath.Join(anchorDir, withExe("llvm-config")))
		if hasSibling {
			if ver, verErr := runTrimmed(siblingCfg, "--version"); verErr == nil && ver != "" {
				llvmConfig = siblingCfg
				llvmVersion = ver
				if bd, bdErr := runTrimmed(siblingCfg, "--bindir"); bdErr == nil && bd != "" {
					binDir = bd
				}
			}
		}
		if llvmConfig == "" {
			if clangVer != "" {
				llvmVersion = clangVer
			}
			cands := anchoredLLVMConfigCandidates(anchorDir, clangMajor)
			if clangMajor != "" {
				for i, cand := range cands {
					if hasSibling && cand == siblingCfg {
						continue
					}
					if ver, verErr := runTrimmed(cand, "--version"); verErr == nil && versionMajor(ver) == clangMajor {
						llvmConfig = cand
						llvmVersion = ver
						rejectedLLVMConfigs = cands[:i]
						if bd, bdErr := runTrimmed(cand, "--bindir"); bdErr == nil && bd != "" {
							binDir = bd
						}
						break
					}
				}
			}
			if llvmConfig == "" {
				rejectedLLVMConfigs = cands
			}
		}
		clangXX, rejectedClangXXs = resolveAnchoredClangXX(anchorDir, binDir, anchorClangMajor, anchorIsApple)
		linker, rejectedLinkers = resolveAnchoredLinker(anchorDir, binDir, anchorClangMajor, anchorIsApple, opts.Target)
	} else {
		llvmConfig, err = findLLVMConfig(opts.LLVMConfig)
		if err != nil {
			return nil, err
		}

		llvmVersion, err = runTrimmed(llvmConfig, "--version")
		if err != nil {
			return nil, fmt.Errorf("toolchain: %s --version: %w", llvmConfig, err)
		}
		binDir, _ = runTrimmed(llvmConfig, "--bindir")
		if binDir == "" {
			binDir = filepath.Dir(llvmConfig)
		}

		clang = findNativeTool(binDir, "clang")
		if clang == "" {
			return nil, fmt.Errorf("toolchain: clang not found near %s or on PATH", binDir)
		}
		clangXX = findNativeTool(binDir, "clang++")
		linker = findLinker(binDir, opts.Target)
	}
	if linker == "" {
		targetDesc := runtime.GOOS + "/" + runtime.GOARCH
		if opts.Target != nil && opts.Target.Name != "" {
			targetDesc = opts.Target.Name
		}
		return nil, fmt.Errorf("toolchain: linker not found for target %s near %s or on PATH", targetDesc, binDir)
	}
	sdkPath := findSDKPath(opts.Target)
	espClang := findEspClang(opts.Target)
	libLTO := findDarwinLibLTO(binDir, clang, opts.Target)

	nt := &NativeToolchain{
		LLVMConfig:  llvmConfig,
		LLVMVersion: llvmVersion,
		Clang:       clang,
		ClangXX:     clangXX,
		Linker:      linker,
		SDKPath:     sdkPath,
		EspClang:    espClang,
		LibLTO:      libLTO,
	}
	nt.fingerprint = fingerprintNativeToolchain(nt, opts.Target)
	saveCachedNativeProbe(cachePath, nt, binDir, anchorClangMajor, anchorIsApple, rejectedLLVMConfigs, rejectedClangXXs, rejectedLinkers)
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
	for _, name := range versionedToolNames("llvm-config") {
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
	for _, v := range versionedToolNames(name) {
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

func findDarwinLibLTO(binDir, clang string, spec *target.Spec) string {
	if (spec != nil && !spec.IsDarwin()) || (spec == nil && runtime.GOOS != "darwin") {
		return ""
	}
	var dirs []string
	addDir := func(d string) {
		if d == "" {
			return
		}
		for _, existing := range dirs {
			if existing == d {
				return
			}
		}
		dirs = append(dirs, d)
	}
	if binDir != "" {
		addDir(binDir)
	}
	if clang != "" {
		addDir(filepath.Dir(clang))
		if resolved, err := filepath.EvalSymlinks(clang); err == nil && resolved != "" {
			addDir(filepath.Dir(resolved))
		}
	}
	for _, d := range dirs {
		cand := filepath.Join(filepath.Dir(d), "lib", "libLTO.dylib")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return ""
}

var probeWellKnownPaths = true

func wellKnownLLVMToolPaths(name string) []string {
	if !probeWellKnownPaths {
		return nil
	}
	return wellKnownLLVMToolPathsForOS(runtime.GOOS, name, os.Getenv)
}

// WellKnownWindowsLLVMPaths returns safe, well-known Windows installation paths
// for an LLVM tool executable (e.g. "clang", "lld-link") using getenv.
// Hardcoded root-level MSYS2 paths (C:\msys64) are intentionally excluded unless
// MSYS2_ROOT is explicitly set to avoid binary-planting on default Windows setups.
func WellKnownWindowsLLVMPaths(name string, getenv func(string) string) []string {
	return wellKnownLLVMToolPathsForOS("windows", name, getenv)
}

func wellKnownLLVMToolPathsForOS(goos, name string, getenv func(string) string) []string {
	exe := withExeForOS(goos, name)
	if getenv == nil {
		getenv = os.Getenv
	}
	var out []string
	addUnique := func(p string) {
		if p == "" {
			return
		}
		for _, existing := range out {
			if existing == p {
				return
			}
		}
		out = append(out, p)
	}

	switch goos {
	case "windows":
		progFiles := strings.TrimSpace(getenv("ProgramFiles"))
		if progFiles == "" {
			progFiles = `C:\Program Files`
		}
		addUnique(joinOSPath(goos, progFiles, "LLVM", "bin", exe))
		if pf86 := strings.TrimSpace(getenv("ProgramFiles(x86)")); pf86 != "" {
			addUnique(joinOSPath(goos, pf86, "LLVM", "bin", exe))
		}
		if home := strings.TrimSpace(getenv("USERPROFILE")); home != "" {
			addUnique(joinOSPath(goos, home, "scoop", "apps", "llvm", "current", "bin", exe))
			addUnique(joinOSPath(goos, home, "scoop", "shims", exe))
		}
		if progData := strings.TrimSpace(getenv("ProgramData")); progData != "" {
			addUnique(joinOSPath(goos, progData, "chocolatey", "bin", exe))
		}
		if msys := strings.TrimSpace(getenv("MSYS2_ROOT")); msys != "" {
			addUnique(joinOSPath(goos, msys, "clang64", "bin", exe))
			addUnique(joinOSPath(goos, msys, "clangarm64", "bin", exe))
		}

	case "darwin":
		for _, ver := range supportedLLVMMajors {
			addUnique(joinOSPath(goos, "/opt/homebrew/opt/llvm@"+ver, "bin", exe))
			addUnique(joinOSPath(goos, "/opt/homebrew/opt/lld@"+ver, "bin", exe))
			addUnique(joinOSPath(goos, "/usr/local/opt/llvm@"+ver, "bin", exe))
			addUnique(joinOSPath(goos, "/usr/local/opt/lld@"+ver, "bin", exe))
		}
		addUnique(joinOSPath(goos, "/opt/homebrew/opt/llvm", "bin", exe))
		addUnique(joinOSPath(goos, "/opt/homebrew/opt/lld", "bin", exe))
		addUnique(joinOSPath(goos, "/usr/local/opt/llvm", "bin", exe))
		addUnique(joinOSPath(goos, "/usr/local/opt/lld", "bin", exe))

	default:
		for _, ver := range supportedLLVMMajors {
			addUnique(joinOSPath(goos, "/usr/lib/llvm-"+ver, "bin", exe))
			addUnique(joinOSPath(goos, "/usr/local/opt/llvm@"+ver, "bin", exe))
		}
		addUnique(joinOSPath(goos, "/usr/local/opt/llvm", "bin", exe))
	}
	return out
}

func joinOSPath(goos string, elems ...string) string {
	if goos == "windows" {
		parts := make([]string, 0, len(elems))
		for i, e := range elems {
			e = strings.ReplaceAll(e, "/", `\`)
			if i == 0 {
				e = strings.TrimRight(e, `\`)
			} else {
				e = strings.Trim(e, `\`)
			}
			if e != "" {
				parts = append(parts, e)
			}
		}
		return strings.Join(parts, `\`)
	}
	return path.Join(elems...)
}

func checkExecutable(path string) (string, bool) {
	return checkExecutableForOS(runtime.GOOS, path)
}

func checkExecutableForOS(goos, path string) (string, bool) {
	if path == "" {
		return "", false
	}
	if !filepath.IsAbs(path) && !strings.ContainsAny(path, `/\`) {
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
	if st, err := os.Stat(abs); err == nil && !st.IsDir() {
		return abs, true
	}
	if goos == "windows" {
		if withExt := withExeForOS(goos, abs); withExt != abs {
			if st, err := os.Stat(withExt); err == nil && !st.IsDir() {
				return withExt, true
			}
		}
	}
	return "", false
}

func withExe(name string) string {
	return withExeForOS(runtime.GOOS, name)
}

func withExeForOS(goos, name string) string {
	if goos == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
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
	if nt.LibLTO != "" {
		writeHashField(h, "lib_lto", nt.LibLTO)
	}
	if spec != nil {
		writeHashField(h, "target_triple", spec.Triple)
		writeHashField(h, "target_goos", spec.GOOS)
		writeHashField(h, "target_goarch", spec.GOARCH)
	}
	var fp [32]byte
	h.Sum(fp[:0])
	return fp
}
