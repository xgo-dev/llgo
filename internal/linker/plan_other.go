package linker

import (
	"cmp"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func planWindows(cfg Config, tools toolchain.NativeToolchain, crt CRTMode, winCRT WindowsCRT) *Plan {
	tool := normalizeDirectLinker(cmp.Or(tools.Linker, "lld-link"), platformWindows)
	direct := make([]string, 0, 16+len(cfg.Inputs)+len(cfg.Libs)+len(cfg.LibDirs))
	direct = append(direct, "/OUT:"+cfg.Output)
	if machine := windowsMachine(cfg.Target); machine != "" {
		direct = append(direct, "/MACHINE:"+machine)
	}
	if isSharedMode(cfg.BuildMode) {
		direct = append(direct, "/DLL")
	} else if cfg.BuildMode == BuildModeExe && crt == CRTNone && !hasWindowsEntryFlag(cfg) {
		// Windows CRTNone omits MSVC CRT startup (mainCRTStartup), so lld-link
		// requires an explicit entry point. Default to /ENTRY:main unless the
		// target or user already supplied a custom /ENTRY: symbol.
		direct = append(direct, "/ENTRY:main")
	}
	if cfg.FastLink {
		direct = append(direct, "/OPT:REF", "/OPT:NOICF")
	} else {
		direct = append(direct, "/OPT:REF", "/OPT:ICF")
	}
	if (cfg.Strip || cfg.StripDebug) && !cfg.PreserveDebug {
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
	seenLibs := make(map[string]struct{}, len(cfg.Libs)+2)
	for _, lib := range cfg.Libs {
		if flag := formatWindowsLib(lib); flag != "" {
			direct = append(direct, flag)
			seenLibs[strings.ToLower(path.Base(strings.ReplaceAll(flag, `\`, "/")))] = struct{}{}
		}
	}
	// Pure-Go runtime/os_windows.go resolves Win32 APIs from kernel32 and bcrypt,
	// while entry mainCRTStartup, _fltused, and LLVM memset/memmove intrinsics
	// resolve from the selected MSVC CRT (/MT static libcmt/libvcruntime/libucrt
	// or /MD dynamic msvcrt/vcruntime/ucrt). Gate only the MSVC CRT libraries on
	// crt != CRTNone so desktop Windows CRTNone keeps Win32 OS import libraries
	// unless freestanding opt-outs (NoDefaultLibs, /NODEFAULTLIB, freestanding
	// tag, Libc=="none", or non-MSVC triples) disable all default libraries.
	if needsWindowsMSVCDefaultLibs(cfg) {
		var defaultLibs []string
		if crt != CRTNone {
			staticLibs, dynamicLibs := classifyWindowsCRTLibs(cfg)
			switch winCRT {
			case WindowsCRTDynamic:
				defaultLibs = append(defaultLibs, "msvcrt.lib", "vcruntime.lib", "ucrt.lib")
			case WindowsCRTStatic:
				defaultLibs = append(defaultLibs, "libcmt.lib", "libvcruntime.lib", "libucrt.lib")
			default:
				if len(staticLibs) == 0 && len(dynamicLibs) == 0 {
					defaultLibs = append(defaultLibs, "libcmt.lib", "libvcruntime.lib", "libucrt.lib")
				}
			}
		}
		defaultLibs = append(defaultLibs, "kernel32.lib", "bcrypt.lib")
		for _, sysLib := range defaultLibs {
			if _, ok := seenLibs[sysLib]; !ok {
				direct = append(direct, sysLib)
			}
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

func planWasm(cfg Config, tools toolchain.NativeToolchain, crt CRTMode) *Plan {
	tool := normalizeDirectLinker(cmp.Or(tools.Linker, "wasm-ld"), platformWasm)
	args := make([]string, 0, 20+len(cfg.Inputs)+len(cfg.Libs))
	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output)
	if isWasm64(cfg.Target) {
		args = append(args, "-mwasm64")
	}
	args = append(args, "--gc-sections")
	if isSharedMode(cfg.BuildMode) {
		if crt == CRTSystem {
			args = append(args, "--entry=_initialize")
		} else {
			args = append(args, "--no-entry")
		}
	}
	args = appendStripFlags(args, cfg, "--strip-debug", "--strip-all", "", false)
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

	wasiLibDir := ""
	if crt == CRTSystem && strings.TrimSpace(tools.SDKPath) != "" {
		wasiLibDir = wasiSysrootLibDir(cfg.Target, tools.SDKPath)
	}
	libDirs := cfg.LibDirs
	if wasiLibDir != "" {
		libDirs = append(slices.Clone(libDirs), wasiLibDir)
	}
	args = appendPrefixed(args, "-L", libDirs)
	if crt == CRTSystem && wasiLibDir != "" && !hasExplicitWasiCRTInput(cfg.Inputs) {
		crtObj := "crt1-command.o"
		if isSharedMode(cfg.BuildMode) {
			crtObj = "crt1-reactor.o"
		}
		args = append(args, path.Join(wasiLibDir, crtObj))
	}
	for _, in := range cfg.Inputs {
		args = append(args, in.Path)
	}
	hasLibC := false
	for _, lib := range cfg.Libs {
		if flag := formatUnixLib(lib); flag != "" {
			hasLibC = hasLibC || flag == "-lc"
			args = append(args, flag)
		}
	}
	if crt == CRTSystem && wasiLibDir != "" && !hasLibC {
		args = append(args, "-lc")
	}
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, true, true)
	args = appendExtraFlags(args, cfg.ExtraFlags, true)
	return newDirectPlan(tool, args, outIdx, "")
}

func planEmbedded(cfg Config, tools toolchain.NativeToolchain, crt CRTMode) *Plan {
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
	args = append(args, cfg.Output)
	if useClang && crt != CRTSystem {
		args = append(args, "-nostdlib")
	}
	args = append(args, ldFlag("--gc-sections"))
	if script := cmp.Or(cfg.LinkerScript, cfg.Target.LinkerScript); script != "" {
		args = append(args, "-T", script)
	}
	args = appendStripFlags(args, cfg, ldFlag("-S"), ldFlag("-s"), ldFlag("-x"), false)
	if useClang {
		args = appendClangLTO(args, cfg, "-Wl,--thinlto-cache-dir=")
	} else if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
		args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
	}
	args = appendLinkerKeyValues(args, direct, "-u", cfg.KeepSymbols)
	args = appendUnixInputsAndLibs(args, cfg, false)
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, direct, true)
	args = appendExtraFlags(args, cfg.ExtraFlags, direct)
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

func formatWindowsLib(lib string) string {
	if lib == "" || strings.HasPrefix(lib, "/") || strings.HasPrefix(lib, "-") || strings.HasSuffix(strings.ToLower(lib), ".lib") {
		return lib
	}
	return lib + ".lib"
}

// needsWindowsMSVCDefaultLibs reports whether planWindows should append the
// default MSVC CRT and Win32 import libraries (libcmt.lib, libvcruntime.lib,
// libucrt.lib, kernel32.lib, bcrypt.lib) needed by the pure-Go Windows runtime.
// Freestanding links (NoDefaultLibs, /NODEFAULTLIB, -nostdlib/-nodefaultlibs,
// freestanding/baremetal build tags, or libc=none) and non-MSVC toolchains
// (MinGW/GNU triples or libc) opt out automatically.
func needsWindowsMSVCDefaultLibs(cfg Config) bool {
	if cfg.NoDefaultLibs {
		return false
	}
	if cfg.Target != nil {
		triple := strings.ToLower(effectiveTriple(cfg.Target))
		if strings.Contains(triple, "mingw") || strings.Contains(triple, "-gnu") || strings.Contains(triple, "-cygnus") {
			return false
		}
		switch strings.ToLower(cfg.Target.Libc) {
		case "none", "mingw", "gnu", "mingw32", "mingw64":
			return false
		}
		if slices.Contains(cfg.Target.BuildTags, "freestanding") || slices.Contains(cfg.Target.BuildTags, "baremetal") {
			return false
		}
		for _, f := range cfg.Target.LDFlags {
			if isWindowsNoDefaultLibFlag(f) {
				return false
			}
		}
	}
	for _, f := range cfg.ExtraFlags {
		if isWindowsNoDefaultLibFlag(f) {
			return false
		}
	}
	return true
}

// isWindowsNoDefaultLibFlag matches bare /NODEFAULTLIB (or -nodefaultlib,
// -nostdlib, -nodefaultlibs), which suppresses ALL default libraries. Selective
// /NODEFAULTLIB:<lib> forms (suppressing only one named library) do not match.
func isWindowsNoDefaultLibFlag(flag string) bool {
	switch strings.ToLower(strings.TrimSpace(flag)) {
	case "/nodefaultlib", "-nodefaultlib", "-nostdlib", "-nodefaultlibs":
		return true
	default:
		return false
	}
}

func hasWindowsEntryFlag(cfg Config) bool {
	isEntry := func(flag string) bool {
		low := strings.ToLower(strings.TrimSpace(flag))
		return low == "/entry" || low == "-entry" ||
			strings.HasPrefix(low, "/entry:") || strings.HasPrefix(low, "-entry:")
	}
	if cfg.Target != nil && slices.ContainsFunc(cfg.Target.LDFlags, isEntry) {
		return true
	}
	return slices.ContainsFunc(cfg.ExtraFlags, isEntry)
}
