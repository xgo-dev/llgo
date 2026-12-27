package crosscompile

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// MacOSSDK describes a validated macOS SDK installation.
type MacOSSDK struct {
	Path    string
	Version string
	parts   []int
}

// LLVM 23 supports SDK 27, including its arm64e.x1 text stubs.
const maxMacOSSDKMajor = 27

func readMacOSSDK(path string) (MacOSSDK, error) {
	sdk := MacOSSDK{}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return sdk, err
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return sdk, err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return sdk, err
	}
	if !info.IsDir() {
		return sdk, fmt.Errorf("not a directory")
	}
	var settings struct{ Version string }
	data, err := os.ReadFile(filepath.Join(canonical, "SDKSettings.json"))
	if err == nil {
		if err := json.Unmarshal(data, &settings); err != nil {
			return sdk, fmt.Errorf("read SDK version: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return sdk, err
	}
	version := settings.Version
	if version == "" {
		name := filepath.Base(canonical)
		if strings.HasPrefix(name, "MacOSX") && strings.HasSuffix(name, ".sdk") {
			version = strings.TrimSuffix(strings.TrimPrefix(name, "MacOSX"), ".sdk")
		}
	}
	var parts []int
	for _, part := range strings.Split(version, ".") {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return sdk, fmt.Errorf("cannot determine numeric macOS SDK version from %q", version)
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return sdk, fmt.Errorf("invalid macOS SDK version %q", version)
		}
		parts = append(parts, n)
	}
	if parts[0] < 1 {
		return sdk, fmt.Errorf("invalid macOS SDK version %s", version)
	}
	if parts[0] > maxMacOSSDKMajor {
		return sdk, fmt.Errorf("macOS SDK %s is unsupported; LLGo with LLVM 23 supports SDKs through %d.x", version, maxMacOSSDKMajor)
	}
	// Make numeric comparisons treat 27, 27.0 and 27.0.0 as equal.
	for len(parts) > 1 && parts[len(parts)-1] == 0 {
		parts = parts[:len(parts)-1]
	}
	return MacOSSDK{Path: canonical, Version: version, parts: parts}, nil
}

// Honor SDKROOT first, then the active Xcode SDK. Search other installations
// only when the active SDK is missing or unsupported.
func selectMacOSSDK(explicit, preferred string, discover func() []string) (MacOSSDK, error) {
	if explicit != "" {
		sdk, err := readMacOSSDK(explicit)
		if err != nil {
			return sdk, fmt.Errorf("SDKROOT %q: %w", explicit, err)
		}
		return sdk, nil
	}
	if preferred != "" {
		if sdk, err := readMacOSSDK(preferred); err == nil {
			return sdk, nil
		}
	}
	var best MacOSSDK
	for _, path := range discover() {
		sdk, err := readMacOSSDK(path)
		if err != nil {
			continue
		}
		order := slices.Compare(sdk.parts, best.parts)
		if order > 0 || (order == 0 && sdk.Path < best.Path) {
			best = sdk
		}
	}
	if best.Path != "" {
		return best, nil
	}
	return MacOSSDK{}, fmt.Errorf("no supported macOS SDK found (active SDK: %q); install a macOS SDK at version %d.x or earlier with Xcode or Command Line Tools, or set SDKROOT to an installed supported SDK", preferred, maxMacOSSDKMajor)
}

func installedMacOSSDKs(preferred, developer, home string) []string {
	var patterns []string
	if preferred != "" {
		patterns = append(patterns, filepath.Join(filepath.Dir(preferred), "MacOSX*.sdk"))
	}
	if strings.HasSuffix(developer, ".app") {
		developer = filepath.Join(developer, "Contents", "Developer")
	}
	if developer != "" {
		patterns = append(patterns,
			filepath.Join(developer, "SDKs", "MacOSX*.sdk"),
			filepath.Join(developer, "Platforms", "MacOSX.platform", "Developer", "SDKs", "MacOSX*.sdk"))
	}
	patterns = append(patterns,
		"/Library/Developer/CommandLineTools/SDKs/MacOSX*.sdk",
		"/Applications/*.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX*.sdk")
	if home != "" {
		patterns = append(patterns, filepath.Join(home, "Applications", "*.app", "Contents", "Developer", "Platforms", "MacOSX.platform", "Developer", "SDKs", "MacOSX*.sdk"))
	}
	var paths []string
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		paths = append(paths, matches...)
	}
	return paths
}

// ResolveMacOSSDK locates and validates a supported macOS SDK using cfg.
func ResolveMacOSSDK(cfg EnvConfig) (MacOSSDK, error) {
	return macOSSDKFromEnvironment(cfg, installedMacOSSDKs)
}

func getMacOSSDK() (MacOSSDK, error) {
	return ResolveMacOSSDK(EnvConfig{})
}

func macOSSDKFromEnvironment(cfg EnvConfig, installed func(preferred, developer, home string) []string) (MacOSSDK, error) {
	if explicit := cfg.LookupEnv("SDKROOT"); explicit != "" {
		return selectMacOSSDK(explicit, "", nil)
	}
	output, _ := exec.Command("xcrun", "--sdk", "macosx", "--show-sdk-path").Output()
	preferred := strings.TrimSpace(string(output))
	return selectMacOSSDK("", preferred, func() []string {
		developer := cfg.LookupEnv("DEVELOPER_DIR")
		if developer == "" {
			out, _ := exec.Command("xcode-select", "-p").Output()
			developer = strings.TrimSpace(string(out))
		}
		return installed(preferred, developer, cfg.LookupEnv("HOME"))
	})
}
