package crosscompile

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// CrosscompileClangRelPath is the relative path under LLGO_ROOT for a bundled
// cross-compilation Clang installation.
const CrosscompileClangRelPath = "crosscompile/clang"

// EnvConfig specifies explicit cache/root paths and environment lookup for
// cross-compilation toolchain, SDK, and sysroot resolution. Zero-valued fields
// fall back to process defaults (os.UserCacheDir()/llgo, target.ResolveLLGORoot,
// and os.Getenv / os.Environ).
type EnvConfig struct {
	CacheDir   string              // Base LLGo cache directory; crosscompile artifacts live under <CacheDir>/crosscompile
	LLGORoot   string              // Explicit LLGo root containing targets/, LICENSES/, optional crosscompile/
	TargetsDir string              // Explicit targets/ directory (defaults to <LLGORoot>/targets)
	Getenv     func(string) string // Optional environment lookup (defaults to os.Getenv)
	Environ    []string            // Optional explicit environment slice (defaults to os.Environ() when nil)
}

// LookupEnv returns the value of key using EnvConfig.Getenv, EnvConfig.Environ,
// or os.Getenv.
func (c EnvConfig) LookupEnv(key string) string {
	if c.Getenv != nil {
		return c.Getenv(key)
	}
	if c.Environ != nil {
		return lookupEnvSlice(c.Environ, key)
	}
	return os.Getenv(key)
}

// EnvList returns EnvConfig.Environ when explicitly set, or os.Environ().
func (c EnvConfig) EnvList() []string {
	if c.Environ != nil {
		return c.Environ
	}
	return os.Environ()
}

// ResolveCacheDir returns the base LLGo cache directory.
func (c EnvConfig) ResolveCacheDir() string {
	if dir := strings.TrimSpace(c.CacheDir); dir != "" {
		return filepath.Clean(dir)
	}
	return cacheRoot()
}

// CrosscompileCacheDir returns the crosscompile cache directory (<CacheDir>/crosscompile).
func (c EnvConfig) CrosscompileCacheDir() string {
	return filepath.Join(c.ResolveCacheDir(), "crosscompile")
}

// ResolveLLGORoot returns the configured LLGo root directory, falling back to
// LLGO_ROOT in the configured environment and then target.ResolveLLGORoot().
func (c EnvConfig) ResolveLLGORoot() string {
	if root := strings.TrimSpace(c.LLGORoot); root != "" {
		return filepath.Clean(root)
	}
	if c.Getenv != nil || c.Environ != nil {
		if root := strings.TrimSpace(c.LookupEnv("LLGO_ROOT")); target.IsValidLLGORoot(root) {
			return filepath.Clean(root)
		}
	}
	return target.ResolveLLGORoot()
}

// ResolveTargetsDir returns the configured targets directory, or
// <LLGORoot>/targets when a root is available.
func (c EnvConfig) ResolveTargetsDir() string {
	if dir := strings.TrimSpace(c.TargetsDir); dir != "" {
		return filepath.Clean(dir)
	}
	if root := c.ResolveLLGORoot(); root != "" {
		return filepath.Join(root, "targets")
	}
	return ""
}

func defaultCacheRoot() string {
	userCacheDir, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "llgo-cache")
	}
	return filepath.Join(userCacheDir, "llgo")
}

// cacheRoot can be overridden in tests when testing default EnvConfig behavior.
var cacheRoot = defaultCacheRoot

func cacheDir() string {
	return filepath.Join(cacheRoot(), "crosscompile")
}

func lookupEnvSlice(environ []string, name string) string {
	for i := len(environ) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(environ[i], "=")
		if !ok {
			continue
		}
		if runtime.GOOS == "windows" {
			if strings.EqualFold(k, name) {
				return v
			}
		} else if k == name {
			return v
		}
	}
	return ""
}

// OptLevel mirrors standard LLVM optimization levels for crosscompile flag generation.
type OptLevel uint8

const (
	OptUnset OptLevel = iota
	OptO0
	OptO1
	OptO2
	OptO3
	OptOs
	OptOz
)

const (
	OptDefault       = OptOs
	OptTargetDefault = OptOz
)

// ParseOptLevel parses an optimization flag or short name (0, 1, 2, 3, s, z, O2, -Oz).
func ParseOptLevel(level string) (OptLevel, error) {
	normalized := strings.TrimSpace(strings.ToLower(level))
	normalized = strings.TrimPrefix(normalized, "-")
	normalized = strings.TrimPrefix(normalized, "o")
	switch normalized {
	case "0":
		return OptO0, nil
	case "1":
		return OptO1, nil
	case "2":
		return OptO2, nil
	case "3":
		return OptO3, nil
	case "s":
		return OptOs, nil
	case "z":
		return OptOz, nil
	default:
		return OptUnset, fmt.Errorf("invalid optimization level %q, must be one of: 0, 1, 2, 3, s, z", level)
	}
}

func (l OptLevel) IsValid() bool {
	return l >= OptO0 && l <= OptOz
}

func (l OptLevel) String() string {
	if !l.IsValid() {
		return "unset"
	}
	return l.Name()
}

func (l OptLevel) Name() string {
	switch l {
	case OptO0:
		return "O0"
	case OptO1:
		return "O1"
	case OptO2:
		return "O2"
	case OptO3:
		return "O3"
	case OptOs:
		return "Os"
	case OptOz:
		return "Oz"
	default:
		return ""
	}
}

func (l OptLevel) Flag() string {
	if !l.IsValid() {
		return ""
	}
	return "-" + l.Name()
}

// LTOMode controls link-time optimization flag generation.
type LTOMode uint8

const (
	LTOOff LTOMode = iota
	LTOThin
	LTOFull
)

// ParseLTOMode parses an LTO mode string ("off", "thin", "full").
func ParseLTOMode(value string) (LTOMode, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "off":
		return LTOOff, nil
	case "thin":
		return LTOThin, nil
	case "full":
		return LTOFull, nil
	default:
		return LTOOff, fmt.Errorf("invalid LTO mode %q, want off, thin, or full", value)
	}
}

func (m LTOMode) String() string {
	switch m {
	case LTOOff:
		return "off"
	case LTOThin:
		return "thin"
	case LTOFull:
		return "full"
	default:
		return fmt.Sprintf("LTOMode(%d)", m)
	}
}

func (m LTOMode) Enabled() bool {
	return m == LTOThin || m == LTOFull
}

func (m LTOMode) ClangFlag() string {
	switch m {
	case LTOThin:
		return "-flto=thin"
	case LTOFull:
		return "-flto=full"
	default:
		return ""
	}
}

// DeviceConfig contains flashing and debugging metadata extracted from a target Spec.
type DeviceConfig struct {
	Serial     string
	SerialPort []string
	Flash      FlashConfig
	MSD        MSDConfig
	OpenOCD    OpenOCDConfig
}

type FlashConfig struct {
	Method            string
	Command           string
	Flash1200BpsReset bool
}

type MSDConfig struct {
	VolumeName   []string
	FirmwareName string
}

type OpenOCDConfig struct {
	Interface string
	Transport string
	Target    string
}

// BuildEnvMap creates the template variable map for target flag/emulator expansion.
func BuildEnvMap(llgoRoot string) map[string]string {
	return map[string]string{
		"root":   llgoRoot,
		"tmpDir": os.TempDir(),
	}
}

// ExpandTemplate expands {var} placeholders and optional {} default value.
func ExpandTemplate(tmpl string, envs map[string]string, defaultValue ...string) string {
	if tmpl == "" {
		return ""
	}
	result := tmpl
	if strings.Contains(result, "{}") {
		defaultVal := ""
		if len(defaultValue) > 0 && defaultValue[0] != "" {
			defaultVal = defaultValue[0]
		}
		result = strings.ReplaceAll(result, "{}", defaultVal)
	}
	for key, value := range envs {
		if key != "" {
			result = strings.ReplaceAll(result, "{"+key+"}", value)
		}
	}
	return result
}

// ExpandTemplateSlice expands template placeholders across a slice of strings.
func ExpandTemplateSlice(templates []string, envs map[string]string, defaultValue ...string) []string {
	if len(templates) == 0 {
		return templates
	}
	result := make([]string, len(templates))
	for i, tmpl := range templates {
		result[i] = ExpandTemplate(tmpl, envs, defaultValue...)
	}
	return result
}

// TargetTripleWithGOARM returns the canonical LLVM target triple for a Go
// GOOS/GOARCH/GOARM tuple, aligning with dev's target.Spec.EffectiveTriple().
func TargetTripleWithGOARM(goos, goarch, goarm string) string {
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	if goarch == "arm" && goos == "linux" && strings.TrimSpace(goarm) != "" {
		return armLinuxTriple(goarm)
	}
	spec := &target.Spec{GOOS: goos, GOARCH: goarch}
	if triple := spec.EffectiveTriple(); triple != "" {
		return triple
	}
	return goarch + "-unknown-" + goos
}

func armLinuxTriple(goarm string) string {
	version := "7"
	softFloat := false
	for _, tok := range strings.Split(strings.TrimSpace(goarm), ",") {
		switch strings.ToLower(strings.TrimSpace(tok)) {
		case "5":
			version = "5"
		case "6":
			version = "6"
		case "7":
			version = "7"
		case "softfloat":
			softFloat = true
		case "hardfloat":
			softFloat = false
		}
	}
	env := "gnueabihf"
	if softFloat {
		env = "gnueabi"
	}
	return "armv" + version + "-unknown-linux-" + env
}
