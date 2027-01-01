package crosscompile

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/xgo-dev/llgo/target"
)

// Share all executable payload pins with release packaging and tests.
// The x86 development SDK has separate repository, version and checksum pins.
//
//go:embed espressif.json
var espJSON []byte

type espToolchainPins struct {
	Repository  string                     `json:"repository"`
	Release     string                     `json:"release"`
	LLVMVersion string                     `json:"llvm_version"`
	Payloads    map[string]espClangPayload `json:"payloads"`
}

type espClangPayload struct {
	Asset  string `json:"asset"`
	SHA256 string `json:"sha256"`
}

var (
	espPins         = mustParseESPPins(espJSON)
	espClangBaseUrl = "https://github.com/" + espPins.Repository + "/releases/download"
	espClangVersion = espPins.Release
	espClangSHA256  = espClangChecksums()
)

func mustParseESPPins(data []byte) (pins espToolchainPins) {
	if err := json.Unmarshal(data, &pins); err != nil {
		panic(err)
	}
	return
}

func espClangChecksums() map[string]string {
	checksums := make(map[string]string, len(espPins.Payloads))
	for platform, pin := range espPins.Payloads {
		checksums[platform] = pin.SHA256
	}
	return checksums
}

// ESPClangPolicy controls whether a build acquires and uses the pinned
// Espressif LLVM toolchain (esp-clang). It models the -force-esp-clang
// (alias -force-espclang) CLI policy cleanly without global flag state.
type ESPClangPolicy struct {
	ForceEspClang bool // Explicit -force-esp-clang override
	NamedTarget   bool // True when a named embedded target (-target) is active
}

// ShouldUseESPClang reports whether a build targeting spec should acquire and
// use esp-clang under policy.
//
// Hosted WebAssembly targets never use esp-clang (they use WASI SDK or
// Emscripten). Non-Wasm builds use esp-clang when:
//   - policy.ForceEspClang is true (-force-esp-clang),
//   - spec targets Xtensa (ESP32),
//   - spec targets a bare-metal embedded MCU, or
//   - policy.NamedTarget is true for a non-Wasm named target.
func ShouldUseESPClang(spec *target.Spec, policy ESPClangPolicy) bool {
	if spec != nil && spec.IsWasm() {
		return false
	}
	if policy.ForceEspClang {
		return true
	}
	if spec != nil && (spec.Caps().Has(target.CapXtensa) || spec.IsBareMetal()) {
		return true
	}
	return policy.NamedTarget
}

// ResolveESPClang resolves the ESP Clang root directory using explicit
// EnvConfig and ESPClangPolicy.
func ResolveESPClang(cfg EnvConfig, spec *target.Spec, policy ESPClangPolicy) (string, error) {
	if spec != nil && spec.IsWasm() {
		return "", nil
	}
	return ResolveESPClangRoot(cfg, ShouldUseESPClang(spec, policy))
}

// ResolveESPClangRoot returns the ESP Clang root directory using cfg, checking
// <LLGORoot>/crosscompile/clang first, then installing a bundled archive or
// downloading the pinned release into <CacheDir>/crosscompile when
// forceEspClang is true.
func ResolveESPClangRoot(cfg EnvConfig, forceEspClang bool) (string, error) {
	return resolveESPClangRootForHost(cfg, forceEspClang, runtime.GOOS, runtime.GOARCH)
}

func getESPClangRoot(forceEspClang bool) (string, error) {
	return ResolveESPClangRoot(EnvConfig{}, forceEspClang)
}

func resolveESPClangRootForHost(cfg EnvConfig, forceEspClang bool, goos, goarch string) (string, error) {
	llgoRoot := cfg.ResolveLLGORoot()

	// First check if clang exists directly in LLGORoot.
	espClangRoot := ""
	if llgoRoot != "" {
		espClangRoot = filepath.Join(llgoRoot, filepath.FromSlash(CrosscompileClangRelPath))
		if _, err := os.Stat(espClangRoot); err == nil {
			return espClangRoot, nil
		}
	}

	if !forceEspClang {
		return "", nil
	}

	// Install bundled ESP Clang archive, or download it for source checkouts.
	platformSuffix := getESPClangPlatform(goos, goarch)
	if platformSuffix == "" {
		return "", fmt.Errorf("ESP Clang not found in LLGO_ROOT and platform %s/%s is not supported for download", goos, goarch)
	}

	version := espClangVersion
	checksum, ok := espClangSHA256[platformSuffix]
	if !ok {
		return "", fmt.Errorf("missing ESP Clang checksum for %s", platformSuffix)
	}
	pin := espPins.Payloads[platformSuffix]
	if pin.Asset == "" {
		return "", fmt.Errorf("missing ESP Clang asset for %s", platformSuffix)
	}

	cacheClangDir := espClangCacheDirIn(cfg.CrosscompileCacheDir(), platformSuffix)
	usable, statErr := espClangUsable(cacheClangDir, goos)
	if statErr != nil {
		return "", statErr
	}
	if !usable {
		var err error
		var bundleErr error
		bundle := ""
		if espClangRoot != "" {
			bundle = filepath.Join(filepath.Dir(espClangRoot), pin.Asset)
			_, bundleErr = os.Stat(bundle)
		} else {
			bundleErr = fs.ErrNotExist
		}
		switch {
		case bundleErr == nil:
			fmt.Fprintln(os.Stderr, "Using bundled ESP Clang archive:", bundle)
			err = checkInstallESPClangArchiveWithConfig(cfg, bundle, checksum, cacheClangDir, goos)
		case errors.Is(bundleErr, fs.ErrNotExist):
			fmt.Fprintln(os.Stderr, "ESP Clang not found in LLGO_ROOT or cache, will download.")
			err = checkDownloadAndExtractESPClangWithConfig(cfg, espClangBaseUrl+"/"+version, pin.Asset, checksum, cacheClangDir, goos)
		default:
			return "", bundleErr
		}
		if err != nil {
			return "", err
		}
	}
	return cacheClangDir, nil
}

// espClangUsable reports whether root holds an intact ESP Clang installation
// with a resolvable clang executable (detecting hollow cache directories or
// dangling bin/clang symlinks). Non-ErrNotExist stat errors on root itself are
// surfaced directly.
func espClangUsable(root, goos string) (bool, error) {
	info, err := os.Stat(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		return false, nil
	}
	candidates := []string{"clang"}
	if goos == "windows" {
		candidates = []string{"clang.exe", "clang"}
	}
	for _, name := range candidates {
		if fi, err := os.Stat(filepath.Join(root, "bin", name)); err == nil && !fi.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

// ESPClangCacheDir returns the per-host cache directory for the pinned ESP
// Clang toolchain under baseCacheDir.
func ESPClangCacheDir(baseCacheDir, platform string) string {
	return espClangCacheDirIn(filepath.Join(filepath.Clean(baseCacheDir), "crosscompile"), platform)
}

// Include the tool host in the cache key: x64 and ARM64 LLGo installations
// can share a Windows user cache, but cannot share a native ESP payload.
func espClangCacheDir(platform string) string {
	return espClangCacheDirIn(cacheDir(), platform)
}

func espClangCacheDirIn(ccCacheDir, platform string) string {
	return filepath.Join(ccCacheDir, "esp-clang-"+espClangVersion+"-"+platform)
}

// GetESPClangPlatform returns the Espressif release platform suffix for goos/goarch.
func GetESPClangPlatform(goos, goarch string) string {
	return getESPClangPlatform(goos, goarch)
}

func getESPClangPlatform(goos, goarch string) string {
	switch goos {
	case "darwin":
		switch goarch {
		case "amd64":
			return "x86_64-apple-darwin"
		case "arm64":
			return "aarch64-apple-darwin"
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "x86_64-linux-gnu"
		case "arm64":
			return "aarch64-linux-gnu"
		}
	case "windows":
		switch goarch {
		case "386":
			return "i686-w64-mingw32"
		case "amd64":
			return "x86_64-w64-mingw32"
		case "arm64":
			return "aarch64-w64-mingw32"
		}
	}
	return ""
}
