// Package linker plans and executes native, WebAssembly, and embedded links,
// computes canonical link configuration and input digests for cache keys, and
// inspects Unix archive members in pure Go.
package linker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// DefaultResponseFileThreshold is the default command-line byte threshold on
// Windows above which lld-link arguments are written to a staged @response file.
const DefaultResponseFileThreshold = 16384

// BuildMode selects the output artifact format produced by the linker.
type BuildMode uint8

const (
	BuildModeExe BuildMode = iota
	BuildModeCArchive
	BuildModeCShared
	BuildModePlugin
)

var buildModeNames = [...]string{"exe", "c-archive", "c-shared", "plugin"}

func (m BuildMode) String() string {
	if int(m) < len(buildModeNames) {
		return buildModeNames[m]
	}
	return fmt.Sprintf("BuildMode(%d)", uint8(m))
}

// LTOMode controls link-time optimization behavior.
type LTOMode uint8

const (
	LTOOff LTOMode = iota
	LTOThin
	LTOFull
)

var ltoModeNames = [...]string{"off", "thin", "full"}

func (m LTOMode) String() string {
	if int(m) < len(ltoModeNames) {
		return ltoModeNames[m]
	}
	return fmt.Sprintf("LTOMode(%d)", uint8(m))
}

// InputKind classifies a file passed to the linker.
type InputKind uint8

const (
	InputObject InputKind = iota
	InputBitcode
	InputArchive
	InputSharedLib
)

var inputKindNames = [...]string{"object", "bitcode", "archive", "shared"}

func (k InputKind) String() string {
	if int(k) < len(inputKindNames) {
		return inputKindNames[k]
	}
	return fmt.Sprintf("InputKind(%d)", uint8(k))
}

// Input identifies one file participating in a link in exact linker order.
type Input struct {
	Path string
	Kind InputKind
}

// Config configures a single link or archive invocation.
type Config struct {
	Target                *target.Spec
	Tools                 *toolchain.NativeToolchain
	Output                string
	WorkDir               string
	BuildMode             BuildMode
	LTOMode               LTOMode
	LTOCacheDir           string
	Inputs                []Input
	Frameworks            []string
	LibDirs               []string
	Libs                  []string
	ExtraFlags            []string
	LinkerScript          string
	Strip                 bool
	StripDebug            bool
	Race                  bool
	ASan                  bool
	PGOProfile            string
	KeepSymbols           []string
	ExportDynamic         bool
	RPaths                []string
	ResponseFileThreshold int
	Archiver              string // Optional explicit ar/llvm-ar override for BuildModeCArchive
}

// Plan describes a deterministic linker invocation before execution.
//
// When ResponseBody is non-empty (e.g. Windows lld-link exceeding
// ResponseFileThreshold), DirectArgs holds the full logical argument list and
// ResponseBody holds the formatted @response payload. PlanLink leaves
// ResponseFile empty and Args nil to avoid predictable shared file paths across
// concurrent links; Link materializes a private per-invocation response file
// inside its staging directory and executes with "@<staged-rsp>".
type Plan struct {
	Tool                 string
	Args                 []string
	ResponseFile         string
	ResponseBody         string
	DirectArgs           []string // Full logical argument list before @rsp packing
	ToolchainFingerprint [32]byte // NativeToolchain.Fingerprint() folded into ConfigDigest

	// outputArgPos records the 1-based index of the output argument inside
	// DirectArgs (0 when unset, e.g. on manually constructed Plan values).
	outputArgPos    int
	outputArgPrefix string
}

// Result summarizes a completed Link invocation.
type Result struct {
	Output       string
	Plan         *Plan
	OutputDigest [32]byte
	OutputSize   int64
}

type platformFamily uint8

const (
	platformLinux platformFamily = iota
	platformDarwin
	platformWindows
	platformWasm
	platformEmbedded
)

func (p platformFamily) String() string {
	switch p {
	case platformLinux:
		return "linux"
	case platformDarwin:
		return "darwin"
	case platformWindows:
		return "windows"
	case platformWasm:
		return "wasm"
	case platformEmbedded:
		return "embedded"
	default:
		return "unknown"
	}
}

// PlanLink deterministically builds a linker invocation Plan for cfg without
// probing the filesystem or executing external tools.
func PlanLink(cfg Config) (*Plan, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	var tools toolchain.NativeToolchain
	if cfg.Tools != nil {
		tools = *cfg.Tools
	}

	var (
		plan *Plan
		err  error
	)
	if cfg.BuildMode == BuildModeCArchive {
		plan, err = planArchive(cfg, tools)
	} else {
		switch classifyPlatform(cfg.Target) {
		case platformDarwin:
			plan = planDarwin(cfg, tools)
		case platformWindows:
			plan = planWindows(cfg, tools)
		case platformWasm:
			plan = planWasm(cfg, tools)
		case platformEmbedded:
			plan = planEmbedded(cfg, tools)
		default:
			plan = planLinux(cfg, tools)
		}
	}
	if err != nil {
		return nil, err
	}
	if cfg.Tools != nil {
		plan.ToolchainFingerprint = cfg.Tools.Fingerprint()
	}
	return plan, nil
}

func validateConfig(cfg Config) error {
	if cfg.Target == nil {
		return errors.New("linker: target spec is required")
	}
	if effectiveTriple(cfg.Target) == "" {
		return fmt.Errorf("linker: target spec has neither Triple nor resolvable GOOS/GOARCH (%q/%q)", cfg.Target.GOOS, cfg.Target.GOARCH)
	}
	if strings.TrimSpace(cfg.Output) == "" {
		return errors.New("linker: output path is required")
	}
	if len(cfg.Inputs) == 0 {
		return errors.New("linker: at least one input is required")
	}
	if cfg.BuildMode > BuildModePlugin {
		return fmt.Errorf("linker: unsupported build mode %s", cfg.BuildMode)
	}
	if cfg.LTOMode > LTOFull {
		return fmt.Errorf("linker: unsupported LTO mode %s", cfg.LTOMode)
	}
	if feat := instrumentationDesc(cfg); feat != "" {
		if cfg.BuildMode == BuildModeCArchive {
			return fmt.Errorf("linker: %s not supported in %s mode", feat, cfg.BuildMode)
		}
		switch plat := classifyPlatform(cfg.Target); plat {
		case platformDarwin, platformLinux:
		default:
			return fmt.Errorf("linker: %s not supported on %s targets", feat, plat)
		}
	}
	for i, in := range cfg.Inputs {
		if strings.TrimSpace(in.Path) == "" {
			return fmt.Errorf("linker: input %d has empty path", i)
		}
		if in.Kind > InputSharedLib {
			return fmt.Errorf("linker: input %d has unsupported kind %s", i, in.Kind)
		}
	}
	return nil
}

func instrumentationDesc(cfg Config) string {
	var parts []string
	if cfg.Race {
		parts = append(parts, "Race")
	}
	if cfg.ASan {
		parts = append(parts, "ASan")
	}
	if cfg.PGOProfile != "" {
		parts = append(parts, "PGOProfile")
	}
	return strings.Join(parts, "/")
}

func classifyPlatform(spec *target.Spec) platformFamily {
	goos, goarch, triple := strings.ToLower(spec.GOOS), strings.ToLower(spec.GOARCH), strings.ToLower(spec.Triple)
	caps := spec.Caps()

	if spec.IsWasm() || goos == "wasip1" || goos == "js" || goos == "wasm" ||
		goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" ||
		strings.HasPrefix(triple, "wasm") || spec.WasmProfile != "" || spec.WasmProvider != "" {
		return platformWasm
	}
	if spec.IsEmbedded() || goos == "none" || goos == "baremetal" ||
		slices.Contains(spec.BuildTags, "baremetal") || caps.Has(target.CapThumb|target.CapXtensa) ||
		goarch == "avr" || goarch == "xtensa" || goarch == "thumb" || goarch == "msp430" ||
		strings.Contains(triple, "-none-") ||
		strings.HasPrefix(triple, "thumb") || strings.HasPrefix(triple, "avr") ||
		strings.HasPrefix(triple, "xtensa") || strings.HasPrefix(triple, "msp430") ||
		(strings.HasPrefix(triple, "riscv32") && strings.Contains(triple, "-elf")) {
		return platformEmbedded
	}
	if spec.IsDarwin() || caps.Has(target.CapMachO) || goos == "darwin" || goos == "ios" ||
		strings.Contains(triple, "apple-darwin") || strings.Contains(triple, "apple-macos") || strings.Contains(triple, "apple-ios") {
		return platformDarwin
	}
	if spec.IsWindows() || caps.Has(target.CapCOFF) || goos == "windows" ||
		strings.Contains(triple, "windows") || strings.Contains(triple, "mingw") {
		return platformWindows
	}
	if spec.LinkerScript != "" && !spec.IsLinux() && goos != "linux" {
		return platformEmbedded
	}
	return platformLinux
}

func effectiveTriple(spec *target.Spec) string {
	if spec.Triple != "" {
		return spec.Triple
	}
	goos, goarch := strings.ToLower(spec.GOOS), strings.ToLower(spec.GOARCH)
	switch goos {
	case "linux":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-linux-gnu"
		case "arm64", "aarch64":
			return "aarch64-unknown-linux-gnu"
		case "386", "x86":
			return "i386-unknown-linux-gnu"
		case "arm":
			return "armv7-unknown-linux-gnueabihf"
		case "riscv64":
			return "riscv64-unknown-linux-gnu"
		case "riscv32":
			return "riscv32-unknown-linux-gnu"
		}
	case "darwin":
		switch goarch {
		case "arm64", "aarch64":
			return "arm64-apple-macosx11.0.0"
		case "amd64", "x86_64":
			return "x86_64-apple-macosx11.0.0"
		}
	case "ios":
		switch goarch {
		case "arm64", "aarch64":
			return "arm64-apple-ios15.0.0"
		case "amd64", "x86_64":
			return "x86_64-apple-ios15.0.0-simulator"
		}
	case "windows":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-pc-windows-msvc"
		case "arm64", "aarch64":
			return "aarch64-pc-windows-msvc"
		case "386", "x86":
			return "i386-pc-windows-msvc"
		}
	case "wasip1":
		if goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
			if isWasm64(spec) {
				return "wasm64-unknown-wasip1"
			}
			return "wasm32-unknown-wasip1"
		}
	case "js", "wasm":
		if goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
			arch := "wasm32"
			if isWasm64(spec) {
				arch = "wasm64"
			}
			if strings.EqualFold(spec.WasmProvider, "emscripten") {
				return arch + "-unknown-emscripten"
			}
			return arch + "-unknown-unknown"
		}
	case "freebsd":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-freebsd"
		case "arm64", "aarch64":
			return "aarch64-unknown-freebsd"
		case "386":
			return "i386-unknown-freebsd"
		}
	case "netbsd", "openbsd":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-" + goos
		case "arm64", "aarch64":
			return "aarch64-unknown-" + goos
		}
	case "android":
		switch goarch {
		case "arm64", "aarch64":
			return "aarch64-linux-android"
		case "amd64", "x86_64":
			return "x86_64-linux-android"
		case "arm":
			return "armv7a-linux-androideabi"
		case "386":
			return "i686-linux-android"
		}
	case "none", "baremetal":
		switch goarch {
		case "arm":
			return "arm-none-eabi"
		case "thumb":
			return "thumbv7em-none-eabihf"
		case "riscv32":
			return "riscv32-unknown-none-elf"
		case "riscv64":
			return "riscv64-unknown-none-elf"
		case "avr":
			return "avr-unknown-unknown"
		case "xtensa":
			return "xtensa-esp32-elf"
		}
	}
	return ""
}

func planArchive(cfg Config, tools toolchain.NativeToolchain) (*Plan, error) {
	for i, in := range cfg.Inputs {
		if in.Kind == InputSharedLib {
			return nil, fmt.Errorf("linker: shared library input %d (%q) cannot be archived in c-archive mode", i, in.Path)
		}
	}
	tool := cfg.Archiver
	switch {
	case tool != "":
	case isArchiverTool(tools.Linker):
		tool = tools.Linker
	case cfg.LTOMode != LTOOff || slices.ContainsFunc(cfg.Inputs, func(in Input) bool { return in.Kind == InputBitcode }):
		tool = "llvm-ar"
	case classifyPlatform(cfg.Target) == platformWindows || classifyPlatform(cfg.Target) == platformWasm || classifyPlatform(cfg.Target) == platformEmbedded:
		tool = "llvm-ar"
	default:
		tool = "ar"
	}

	args := make([]string, 0, 2+len(cfg.ExtraFlags)+len(cfg.Inputs))
	args = append(args, cfg.ExtraFlags...)
	args = append(args, "rcs")
	outIdx := len(args)
	args = append(args, cfg.Output)
	for _, in := range cfg.Inputs {
		args = append(args, in.Path)
	}
	return newDirectPlan(tool, args, outIdx, ""), nil
}

func planDarwin(cfg Config, tools toolchain.NativeToolchain) *Plan {
	directLD := tools.SDKPath != "" && !cfg.Race && !cfg.ASan && cfg.PGOProfile == ""
	platform, minVer := darwinPlatformVersion(cfg.Target)
	args := make([]string, 0, 24+len(cfg.Inputs)+len(cfg.Libs)+len(cfg.Frameworks)*2)

	var tool string
	if !directLD {
		tool = cmp.Or(tools.Clang, "clang")
		if platform != "macos" {
			args = append(args, "--target="+effectiveTriple(cfg.Target))
		}
	}
	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output)
	if arch := darwinArch(cfg.Target); arch != "" {
		args = append(args, "-arch", arch)
	}

	if directLD {
		tool = normalizeDirectLinker(cmp.Or(tools.Linker, "/usr/bin/ld"), platformDarwin)
		args = append(args, "-platform_version", platform, minVer, minVer, "-syslibroot", tools.SDKPath)
		if isSharedMode(cfg.BuildMode) {
			args = append(args, "-dylib", "-install_name", "@rpath/"+filepath.Base(cfg.Output))
		}
		args = append(args, "-dead_strip")
		args = appendStripFlags(args, cfg, "-S", "-x", true)
		if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
			args = append(args, "-cache_path_lto", cfg.LTOCacheDir)
		}
	} else {
		if tools.SDKPath != "" {
			args = append(args, "-isysroot", tools.SDKPath)
		}
		if isSharedMode(cfg.BuildMode) {
			args = append(args, "-dynamiclib", "-Wl,-install_name,@rpath/"+filepath.Base(cfg.Output))
		}
		args = append(args, "-Wl,-dead_strip")
		args = appendStripFlags(args, cfg, "-Wl,-S", "-Wl,-x", true)
		args = appendClangLTO(args, cfg, "-Wl,-cache_path_lto,")
		args = appendSanitizersAndPGO(args, cfg)
	}

	args = appendLinkerKeyValues(args, directLD, "-u", cfg.KeepSymbols)
	args = appendLinkerKeyValues(args, directLD, "-rpath", cfg.RPaths)
	args = appendUnixInputsAndLibs(args, cfg, directLD)
	for _, fw := range dedupeStrings(cfg.Frameworks) {
		args = append(args, "-framework", fw)
	}
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, directLD, false)
	args = append(args, cfg.ExtraFlags...)
	return newDirectPlan(tool, args, outIdx, "")
}

func planLinux(cfg Config, tools toolchain.NativeToolchain) *Plan {
	directLLD := cfg.Tools != nil && tools.Clang == "" && isLLDLinker(tools.Linker) &&
		!cfg.Race && !cfg.ASan && cfg.PGOProfile == ""
	args := make([]string, 0, 24+len(cfg.Inputs)+len(cfg.Libs))

	var tool string
	usesLLD := true
	if directLLD {
		tool = normalizeDirectLinker(tools.Linker, platformLinux)
		if emul := elfEmulation(cfg.Target); emul != "" && !hasEmulationFlag(cfg.Target.LDFlags) && !hasEmulationFlag(cfg.ExtraFlags) {
			args = append(args, "-m", emul)
		}
	} else {
		tool = cmp.Or(tools.Clang, "clang")
		if triple := effectiveTriple(cfg.Target); triple != "" {
			args = append(args, "--target="+triple)
		}
	}
	if tools.SDKPath != "" {
		args = append(args, "--sysroot="+tools.SDKPath)
	}
	if !directLLD {
		switch {
		case tools.Linker == "" || tools.Linker == "lld" || tools.Linker == "ld.lld":
			args = append(args, "-fuse-ld=lld")
		case isLLDLinker(tools.Linker):
			args = append(args, "-fuse-ld="+normalizeDirectLinker(tools.Linker, platformLinux))
		default:
			usesLLD = false
			args = append(args, "-fuse-ld="+tools.Linker)
		}
	}

	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output)
	if isSharedMode(cfg.BuildMode) {
		args = append(args, "-shared")
		args = appendLinkerKeyValues(args, directLLD, "-soname", []string{filepath.Base(cfg.Output)})
	}

	ldFlag := func(f string) string {
		if directLLD {
			return f
		}
		return "-Wl," + f
	}
	args = append(args, ldFlag("--gc-sections"))
	if usesLLD {
		args = append(args, ldFlag("--icf=safe"))
		if directLLD {
			args = append(args, "-z", "pack-relative-relocs")
		} else {
			args = append(args, "-Wl,-z,pack-relative-relocs")
		}
	}
	if directLLD {
		if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
			args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
		}
	} else {
		args = appendClangLTO(args, cfg, "-Wl,--thinlto-cache-dir=")
		args = appendSanitizersAndPGO(args, cfg)
	}
	if cfg.ExportDynamic {
		args = append(args, ldFlag("--export-dynamic"))
	}
	args = appendStripFlags(args, cfg, ldFlag("-S"), ldFlag("-s"), false)
	if script := cmp.Or(cfg.LinkerScript, cfg.Target.LinkerScript); script != "" {
		args = appendLinkerKeyValues(args, directLLD, "-T", []string{script})
	}
	args = appendLinkerKeyValues(args, directLLD, "-u", cfg.KeepSymbols)
	args = appendLinkerKeyValues(args, directLLD, "-rpath", cfg.RPaths)
	args = appendUnixInputsAndLibs(args, cfg, false)
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, directLLD, true)
	args = append(args, cfg.ExtraFlags...)
	return newDirectPlan(tool, args, outIdx, "")
}

func planWindows(cfg Config, tools toolchain.NativeToolchain) *Plan {
	tool := normalizeDirectLinker(cmp.Or(tools.Linker, "lld-link"), platformWindows)
	direct := make([]string, 0, 16+len(cfg.Inputs)+len(cfg.Libs)+len(cfg.LibDirs))
	direct = append(direct, "/OUT:"+cfg.Output)
	if machine := windowsMachine(cfg.Target); machine != "" {
		direct = append(direct, "/MACHINE:"+machine)
	}
	if isSharedMode(cfg.BuildMode) {
		direct = append(direct, "/DLL")
	}
	direct = append(direct, "/OPT:REF", "/OPT:ICF")
	if cfg.Strip || cfg.StripDebug {
		direct = append(direct, "/DEBUG:NONE")
	}
	if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
		direct = append(direct, "/lldltocache:"+cfg.LTOCacheDir)
	}
	direct = appendPrefixed(direct, "/INCLUDE:", cfg.KeepSymbols)

	libDirs := cfg.LibDirs
	if tools.SDKPath != "" {
		libDirs = append(slices.Clone(libDirs), tools.SDKPath)
	}
	direct = appendPrefixed(direct, "/LIBPATH:", libDirs)
	for _, in := range cfg.Inputs {
		direct = append(direct, in.Path)
	}
	for _, lib := range cfg.Libs {
		if flag := formatWindowsLib(lib); flag != "" {
			direct = append(direct, flag)
		}
	}
	direct = append(direct, cfg.Target.LDFlags...)
	direct = append(direct, cfg.ExtraFlags...)

	threshold := cfg.ResponseFileThreshold
	if threshold <= 0 {
		threshold = DefaultResponseFileThreshold
	}
	plan := newDirectPlan(tool, direct, 0, "/OUT:")
	if estimateWindowsCommandLen(tool, direct) > threshold {
		plan.ResponseBody = formatWindowsResponseFile(direct)
		plan.ResponseFile = ""
		plan.Args = nil
	}
	return plan
}

func planWasm(cfg Config, tools toolchain.NativeToolchain) *Plan {
	tool := normalizeDirectLinker(cmp.Or(tools.Linker, "wasm-ld"), platformWasm)
	args := make([]string, 0, 16+len(cfg.Inputs)+len(cfg.Libs))
	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output)
	if isWasm64(cfg.Target) {
		args = append(args, "-mwasm64")
	}
	args = append(args, "--gc-sections")
	if isSharedMode(cfg.BuildMode) {
		args = append(args, "--no-entry")
	}
	args = appendStripFlags(args, cfg, "--strip-debug", "--strip-all", false)
	if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
		args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
	}
	if cfg.ExportDynamic {
		args = append(args, "--export-dynamic")
	}
	args = appendPrefixed(args, "--export=", cfg.KeepSymbols)
	if cfg.Target.WasmInitialMemory > 0 {
		args = append(args, "--initial-memory="+strconv.FormatUint(cfg.Target.WasmInitialMemory, 10))
	}
	if cfg.Target.WasmMaxMemory > 0 {
		args = append(args, "--max-memory="+strconv.FormatUint(cfg.Target.WasmMaxMemory, 10))
	}
	if cfg.Target.WasmStackSize > 0 {
		args = append(args, "-z", "stack-size="+strconv.FormatUint(cfg.Target.WasmStackSize, 10))
	}
	args = appendUnixInputsAndLibs(args, cfg, false)
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, true, true)
	args = append(args, cfg.ExtraFlags...)
	return newDirectPlan(tool, args, outIdx, "")
}

func planEmbedded(cfg Config, tools toolchain.NativeToolchain) *Plan {
	tool, useClang := resolveEmbeddedTool(cfg, tools)
	direct := !useClang
	ldFlag := func(f string) string {
		if direct {
			return f
		}
		return "-Wl," + f
	}

	args := make([]string, 0, 16+len(cfg.Inputs)+len(cfg.Libs))
	if useClang {
		if triple := effectiveTriple(cfg.Target); triple != "" {
			args = append(args, "--target="+triple)
		}
	}
	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output, "-nostdlib", ldFlag("--gc-sections"))
	if script := cmp.Or(cfg.LinkerScript, cfg.Target.LinkerScript); script != "" {
		args = append(args, "-T", script)
	}
	args = appendStripFlags(args, cfg, ldFlag("-S"), ldFlag("-s"), false)
	if useClang {
		args = appendClangLTO(args, cfg, "-Wl,--thinlto-cache-dir=")
	} else if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
		args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
	}
	args = appendLinkerKeyValues(args, direct, "-u", cfg.KeepSymbols)
	args = appendUnixInputsAndLibs(args, cfg, false)
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, direct, true)
	args = append(args, cfg.ExtraFlags...)
	return newDirectPlan(tool, args, outIdx, "")
}

func resolveEmbeddedTool(cfg Config, tools toolchain.NativeToolchain) (string, bool) {
	isXtensa := cfg.Target.Caps().Has(target.CapXtensa) ||
		strings.EqualFold(cfg.Target.GOARCH, "xtensa") ||
		strings.HasPrefix(strings.ToLower(cfg.Target.Triple), "xtensa")
	switch {
	case isXtensa && tools.EspClang != "":
		return tools.EspClang, true
	case tools.Linker != "":
		if isClangDriver(tools.Linker) {
			return tools.Linker, true
		}
		return normalizeDirectLinker(tools.Linker, platformEmbedded), false
	case cfg.Target.Linker != "":
		if isClangDriver(cfg.Target.Linker) {
			return cfg.Target.Linker, true
		}
		return normalizeDirectLinker(cfg.Target.Linker, platformEmbedded), false
	case tools.Clang != "":
		return tools.Clang, true
	default:
		return "ld.lld", false
	}
}

// ConfigDigest computes a canonical SHA-256 digest over the toolchain
// fingerprint, linker tool identity, and ordered logical argument list
// (DirectArgs, falling back to Args when DirectArgs is empty).
//
// Contract: the transient output file path (-o <out>, /OUT:<out>, or ar rcs
// <out>) is replaced by a canonical placeholder so identical link actions
// targeting different output destinations or atomic temporary paths share the
// same cache key, while changes to toolchain fingerprint, tool identity, flags,
// shared library install_name/soname, libraries, frameworks, or input ordering
// always change the digest.
func ConfigDigest(plan *Plan) [32]byte {
	if plan == nil {
		return [32]byte{}
	}
	args := plan.DirectArgs
	if len(args) == 0 {
		args = plan.Args
	}
	canonical := canonicalizeArgs(plan, args)

	h := sha256.New()
	h.Write([]byte("llgo-linker-config-v1\x00"))
	h.Write(plan.ToolchainFingerprint[:])
	writeHashString(h, plan.Tool)
	var nbuf [8]byte
	binary.LittleEndian.PutUint64(nbuf[:], uint64(len(canonical)))
	h.Write(nbuf[:])
	for _, arg := range canonical {
		writeHashString(h, arg)
	}
	return [32]byte(h.Sum(nil))
}

func canonicalizeArgs(plan *Plan, args []string) []string {
	out := slices.Clone(args)
	if plan.outputArgPos > 0 && plan.outputArgPos <= len(out) {
		out[plan.outputArgPos-1] = plan.outputArgPrefix + "\x00output"
		return out
	}
	if isArchiverTool(plan.Tool) {
		for i := range len(out) - 1 {
			if out[i] == "rcs" {
				out[i+1] = "\x00output"
				return out
			}
		}
		return out
	}
	for i := 0; i < len(out); i++ {
		if out[i] == "-o" && i+1 < len(out) {
			out[i+1] = "\x00output"
			i++
		} else if len(out[i]) >= 5 && strings.EqualFold(out[i][:5], "/OUT:") {
			out[i] = "/OUT:\x00output"
		}
	}
	return out
}

// InputDigests computes the ordered SHA-256 content digest of every input file
// in inputs for direct handoff to dag.LinkKey.
func InputDigests(inputs []Input) ([][32]byte, error) {
	digests := make([][32]byte, len(inputs))
	for i, in := range inputs {
		if strings.TrimSpace(in.Path) == "" {
			return nil, fmt.Errorf("linker: input %d has empty path", i)
		}
		sum, _, err := hashFile(in.Path)
		if err != nil {
			return nil, fmt.Errorf("linker: digest input %d (%s): %w", i, in.Path, err)
		}
		digests[i] = sum
	}
	return digests, nil
}

// Link plans and executes cfg, writing the artifact (and any temporary @rsp
// file) inside a private staging directory in filepath.Dir(cfg.Output) and
// publishing the artifact via atomic rename so concurrent readers never observe
// partial binaries or ETXTBSY.
func Link(ctx context.Context, cfg Config) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := PlanLink(cfg)
	if err != nil {
		return nil, err
	}

	outPath := cfg.Output
	if !filepath.IsAbs(outPath) {
		if cfg.WorkDir != "" {
			outPath = filepath.Join(cfg.WorkDir, outPath)
		}
		if outPath, err = filepath.Abs(outPath); err != nil {
			return nil, fmt.Errorf("linker: resolve output path %s: %w", cfg.Output, err)
		}
	}

	outDir := filepath.Dir(outPath)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("linker: create output directory %s: %w", outDir, err)
	}
	tmpDir, err := os.MkdirTemp(outDir, ".llgo-link-*")
	if err != nil {
		return nil, fmt.Errorf("linker: create temp directory in %s: %w", outDir, err)
	}
	defer os.RemoveAll(tmpDir)

	tmpOut := filepath.Join(tmpDir, filepath.Base(outPath))
	execDirect := slices.Clone(plan.DirectArgs)
	if plan.outputArgPos > 0 && plan.outputArgPos <= len(execDirect) {
		execDirect[plan.outputArgPos-1] = plan.outputArgPrefix + tmpOut
	}
	execArgs := execDirect
	if plan.ResponseBody != "" {
		tmpRsp := filepath.Join(tmpDir, "link.rsp")
		if err := os.WriteFile(tmpRsp, []byte(formatWindowsResponseFile(execDirect)), 0o600); err != nil {
			return nil, fmt.Errorf("linker: write response file %s: %w", tmpRsp, err)
		}
		execArgs = []string{"@" + tmpRsp}
	}

	usedTool, err := runLinkWithFallback(ctx, cfg, plan.Tool, execArgs)
	if err != nil {
		return nil, err
	}

	digest, size, err := hashFile(tmpOut)
	if err != nil {
		return nil, fmt.Errorf("linker: hash linked output %s: %w", tmpOut, err)
	}
	if err := os.Rename(tmpOut, outPath); err != nil {
		return nil, fmt.Errorf("linker: atomic rename to %s: %w", outPath, err)
	}

	resPlan := *plan
	resPlan.Tool = usedTool
	resPlan.ResponseFile = ""
	resPlan.DirectArgs = slices.Clone(plan.DirectArgs)
	if plan.ResponseBody == "" {
		resPlan.Args = slices.Clone(plan.DirectArgs)
	} else {
		resPlan.Args = nil
	}
	return &Result{Output: cfg.Output, Plan: &resPlan, OutputDigest: digest, OutputSize: size}, nil
}

func runLinkWithFallback(ctx context.Context, cfg Config, tool string, args []string) (string, error) {
	err := runLinkCommand(ctx, tool, args, cfg.WorkDir)
	if err == nil || cfg.BuildMode != BuildModeCArchive || cfg.Archiver != "" || !errors.Is(err, exec.ErrNotFound) {
		return tool, err
	}
	fb := map[string]string{"llvm-ar": "ar", "ar": "llvm-ar"}[tool]
	if fb == "" {
		return tool, err
	}
	fbErr := runLinkCommand(ctx, fb, args, cfg.WorkDir)
	if fbErr == nil {
		return fb, nil
	}
	if errors.Is(fbErr, exec.ErrNotFound) {
		return tool, fmt.Errorf("%w (fallback %s also failed: %v)", err, fb, fbErr)
	}
	return fb, fbErr
}

func runLinkCommand(ctx context.Context, tool string, args []string, workDir string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = workDir
	var combined bytes.Buffer
	cmd.Stdout, cmd.Stderr = &combined, &combined
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(combined.String()); msg != "" {
			return fmt.Errorf("linker: %s failed: %w\n%s", tool, err, msg)
		}
		return fmt.Errorf("linker: %s failed: %w", tool, err)
	}
	return nil
}

func newDirectPlan(tool string, args []string, outIdx int, outPrefix string) *Plan {
	return &Plan{
		Tool:            tool,
		Args:            slices.Clone(args),
		DirectArgs:      args,
		outputArgPos:    outIdx + 1,
		outputArgPrefix: outPrefix,
	}
}

func hashFile(path string) ([32]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return [32]byte{}, 0, err
	}
	return [32]byte(h.Sum(nil)), n, nil
}

func writeHashString(w io.Writer, s string) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = w.Write(buf[:])
	_, _ = io.WriteString(w, s)
}

func estimateWindowsCommandLen(tool string, args []string) int {
	total := len(quoteWindowsResponseArg(tool))
	for _, arg := range args {
		total += 1 + len(quoteWindowsResponseArg(arg))
	}
	return total
}

func formatWindowsResponseFile(args []string) string {
	var b strings.Builder
	for _, arg := range args {
		b.WriteString(quoteWindowsResponseArg(arg))
		b.WriteByte('\n')
	}
	return b.String()
}

// quoteWindowsResponseArg quotes an argument using Windows CommandLineToArgvW /
// LLVM TokenizeWindowsCommandLine escaping rules for @response files.
func quoteWindowsResponseArg(arg string) string {
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\n\r\"") {
		return arg
	}
	var b strings.Builder
	b.Grow(len(arg) + 4)
	b.WriteByte('"')
	bs := 0
	for i := range len(arg) {
		switch c := arg[i]; c {
		case '\\':
			bs++
		case '"':
			for range bs*2 + 1 {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			bs = 0
		default:
			for range bs {
				b.WriteByte('\\')
			}
			bs = 0
			b.WriteByte(c)
		}
	}
	for range bs * 2 {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

func appendStripFlags(args []string, cfg Config, debugFlag, allFlag string, stripNeedsBoth bool) []string {
	if cfg.Strip {
		if stripNeedsBoth {
			return append(args, debugFlag, allFlag)
		}
		return append(args, allFlag)
	}
	if cfg.StripDebug {
		return append(args, debugFlag)
	}
	return args
}

func appendClangLTO(args []string, cfg Config, cacheFlagPrefix string) []string {
	switch cfg.LTOMode {
	case LTOThin:
		args = append(args, "-flto=thin")
		if cfg.LTOCacheDir != "" {
			args = append(args, cacheFlagPrefix+cfg.LTOCacheDir)
		}
	case LTOFull:
		args = append(args, "-flto=full")
	}
	return args
}

func appendSanitizersAndPGO(args []string, cfg Config) []string {
	if cfg.Race {
		args = append(args, "-fsanitize=thread")
	}
	if cfg.ASan {
		args = append(args, "-fsanitize=address")
	}
	if cfg.PGOProfile == "generate" {
		args = append(args, "-fprofile-instr-generate")
	} else if cfg.PGOProfile != "" {
		args = append(args, "-fprofile-instr-use="+cfg.PGOProfile)
	}
	return args
}

func appendLinkerKeyValues(args []string, direct bool, flag string, items []string) []string {
	for _, item := range dedupeStrings(items) {
		if direct {
			args = append(args, flag, item)
		} else {
			args = append(args, "-Wl,"+flag+","+item)
		}
	}
	return args
}

func appendUnixInputsAndLibs(args []string, cfg Config, ensureSystem bool) []string {
	args = appendPrefixed(args, "-L", cfg.LibDirs)
	for _, in := range cfg.Inputs {
		args = append(args, in.Path)
	}
	hasSystem := false
	for _, lib := range cfg.Libs {
		if flag := formatUnixLib(lib); flag != "" {
			hasSystem = hasSystem || flag == "-lSystem"
			args = append(args, flag)
		}
	}
	if ensureSystem && !hasSystem {
		args = append(args, "-lSystem")
	}
	return args
}

func appendPrefixed(args []string, prefix string, items []string) []string {
	for _, item := range dedupeStrings(items) {
		args = append(args, prefix+item)
	}
	return args
}

// appendTargetLDFlags appends Target.LDFlags, deduplicating --gc-sections when
// already emitted and wrapping bare linker flags with -Wl, when driving clang.
func appendTargetLDFlags(args, flags []string, direct, hasGCSections bool) []string {
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if f == "" {
			continue
		}
		if hasGCSections && (f == "--gc-sections" || f == "-Wl,--gc-sections") {
			continue
		}
		if direct {
			args = append(args, f)
			continue
		}
		switch f {
		case "-T", "-framework":
			args = append(args, f)
			if i+1 < len(flags) {
				i++
				args = append(args, flags[i])
			}
		case "-z", "-u", "-Map", "-rpath", "-soname", "-m":
			if i+1 < len(flags) {
				i++
				args = append(args, "-Wl,"+f+","+flags[i])
			} else {
				args = append(args, "-Wl,"+f)
			}
		default:
			if isClangDriverFlag(f) {
				args = append(args, f)
			} else {
				args = append(args, "-Wl,"+f)
			}
		}
	}
	return args
}

func isClangDriverFlag(f string) bool {
	if !strings.HasPrefix(f, "-") {
		return true
	}
	switch f {
	case "-nostdlib", "-nodefaultlibs", "-nostartfiles", "-static", "-shared",
		"-pie", "-no-pie", "-rdynamic", "-pthread", "-dynamiclib", "-isysroot":
		return true
	}
	if strings.HasPrefix(f, "-m") && !strings.HasPrefix(f, "-melf") {
		return true
	}
	for _, prefix := range []string{"-Wl,", "-L", "-l", "-T", "-fuse-ld=", "--target=", "--sysroot=", "-fsanitize=", "-flto"} {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func normalizeDirectLinker(name string, plat platformFamily) string {
	hasDir := strings.ContainsAny(name, `/\`)
	ext := ""
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".exe") {
		ext = name[len(name)-4:]
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")

	if base == "ld64" && !hasDir {
		return "/usr/bin/ld"
	}
	if base == "lld" {
		var flavor string
		switch plat {
		case platformDarwin:
			flavor = "ld64.lld"
		case platformWindows:
			flavor = "lld-link"
		case platformWasm:
			flavor = "wasm-ld"
		default:
			flavor = "ld.lld"
		}
		if hasDir {
			return filepath.Join(filepath.Dir(name), flavor+ext)
		}
		return flavor + ext
	}
	return name
}

func darwinArch(spec *target.Spec) string {
	triple := strings.ToLower(effectiveTriple(spec))
	switch {
	case spec.Caps().Has(target.CapAArch64) || strings.EqualFold(spec.GOARCH, "arm64") || strings.EqualFold(spec.GOARCH, "aarch64") ||
		strings.HasPrefix(triple, "arm64") || strings.HasPrefix(triple, "aarch64"):
		return "arm64"
	case spec.Caps().Has(target.CapX86_64) || strings.EqualFold(spec.GOARCH, "amd64") || strings.EqualFold(spec.GOARCH, "x86_64") ||
		strings.HasPrefix(triple, "x86_64"):
		return "x86_64"
	default:
		return spec.GOARCH
	}
}

func darwinPlatformVersion(spec *target.Spec) (platform, minVer string) {
	goos := strings.ToLower(spec.GOOS)
	triple := strings.ToLower(effectiveTriple(spec))

	if strings.Contains(triple, "ios") && strings.Contains(triple, "simulator") {
		platform = "ios-simulator"
		if _, after, ok := strings.Cut(triple, "ios"); ok {
			if v := normalizeTripleVersion(parseNumericPrefix(after)); v != "" {
				return platform, v
			}
		}
		return platform, "15.0.0"
	}
	if goos == "ios" || strings.Contains(triple, "apple-ios") || strings.Contains(triple, "-ios") {
		platform = "ios"
		if _, after, ok := strings.Cut(triple, "ios"); ok {
			if v := normalizeTripleVersion(parseNumericPrefix(after)); v != "" {
				return platform, v
			}
		}
		return platform, "15.0.0"
	}
	if _, after, ok := strings.Cut(triple, "macosx"); ok {
		if v := normalizeTripleVersion(parseNumericPrefix(after)); v != "" {
			return "macos", v
		}
	}
	if _, after, ok := strings.Cut(triple, "darwin"); ok {
		if v := parseNumericPrefix(after); v != "" {
			majorStr, _, _ := strings.Cut(v, ".")
			if major, err := strconv.Atoi(majorStr); err == nil && major >= 20 {
				return "macos", fmt.Sprintf("%d.0.0", major-9)
			}
		}
	}
	return "macos", "11.0.0"
}

func normalizeTripleVersion(v string) string {
	if v == "" {
		return ""
	}
	switch parts := strings.Split(v, "."); len(parts) {
	case 1:
		return parts[0] + ".0.0"
	case 2:
		return parts[0] + "." + parts[1] + ".0"
	default:
		return v
	}
}

func parseNumericPrefix(s string) string {
	end := 0
	for end < len(s) && ((s[end] >= '0' && s[end] <= '9') || s[end] == '.') {
		end++
	}
	return strings.Trim(s[:end], ".")
}

func elfEmulation(spec *target.Spec) string {
	arch, triple := strings.ToLower(spec.GOARCH), strings.ToLower(effectiveTriple(spec))
	switch {
	case spec.Caps().Has(target.CapX86_64) || arch == "amd64" || arch == "x86_64" || strings.HasPrefix(triple, "x86_64"):
		return "elf_x86_64"
	case spec.Caps().Has(target.CapAArch64) || arch == "arm64" || arch == "aarch64" || strings.HasPrefix(triple, "aarch64") || strings.HasPrefix(triple, "arm64"):
		return "aarch64linux"
	case spec.Caps().Has(target.CapX86_32) || arch == "386" || arch == "x86" || strings.HasPrefix(triple, "i386") || strings.HasPrefix(triple, "i686"):
		return "elf_i386"
	case arch == "riscv64" || strings.HasPrefix(triple, "riscv64"):
		return "elf64lriscv"
	case spec.Caps().Has(target.CapRISCV32) || arch == "riscv32" || strings.HasPrefix(triple, "riscv32"):
		return "elf32lriscv"
	case arch == "arm" || strings.HasPrefix(triple, "arm"):
		return "armelf_linux_eabi"
	default:
		return ""
	}
}

func hasEmulationFlag(flags []string) bool {
	for _, f := range flags {
		if f == "-m" || strings.HasPrefix(f, "-melf") || strings.HasPrefix(f, "-maarch64") {
			return true
		}
	}
	return false
}

func windowsMachine(spec *target.Spec) string {
	arch, triple := strings.ToLower(spec.GOARCH), strings.ToLower(effectiveTriple(spec))
	switch {
	case spec.Caps().Has(target.CapX86_64) || arch == "amd64" || arch == "x86_64" || strings.HasPrefix(triple, "x86_64"):
		return "X64"
	case spec.Caps().Has(target.CapAArch64) || arch == "arm64" || arch == "aarch64" || strings.HasPrefix(triple, "aarch64") || strings.HasPrefix(triple, "arm64"):
		return "ARM64"
	case spec.Caps().Has(target.CapX86_32) || arch == "386" || arch == "x86" || strings.HasPrefix(triple, "i386") || strings.HasPrefix(triple, "i686"):
		return "X86"
	default:
		return ""
	}
}

func isWasm64(spec *target.Spec) bool {
	p := strings.ToLower(spec.WasmProfile)
	return spec.PtrSize() == 8 || p == "j64" || p == "w64" ||
		strings.EqualFold(spec.GOARCH, "wasm64") || strings.HasPrefix(strings.ToLower(spec.Triple), "wasm64")
}

func isSharedMode(m BuildMode) bool { return m == BuildModeCShared || m == BuildModePlugin }

func isLLDLinker(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
	return base == "lld" || base == "ld.lld" || strings.HasPrefix(base, "ld.lld-")
}

func isClangDriver(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
	return base == "clang" || base == "clang++" ||
		strings.HasPrefix(base, "clang-") || strings.HasPrefix(base, "esp-clang") || strings.HasSuffix(base, "-clang")
}

func isArchiverTool(name string) bool {
	if name == "" {
		return false
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
	return base == "ar" || base == "llvm-ar" || strings.HasPrefix(base, "llvm-ar-") || strings.HasSuffix(base, "-ar")
}

func formatUnixLib(lib string) string {
	if lib == "" || strings.HasPrefix(lib, "-") || strings.ContainsAny(lib, `/\`) {
		return lib
	}
	return "-l" + lib
}

func formatWindowsLib(lib string) string {
	if lib == "" || strings.HasPrefix(lib, "/") || strings.HasPrefix(lib, "-") || strings.HasSuffix(strings.ToLower(lib), ".lib") {
		return lib
	}
	return lib + ".lib"
}

func dedupeStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}
