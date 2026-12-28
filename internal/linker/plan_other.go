package linker

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// defaultWindowsStackReserve is the default PE virtual stack reserve (8 MiB)
// emitted for Windows executables via /STACK:<bytes>, matching the default
// 8 MiB main-thread stack on Linux and macOS instead of PE's 1 MiB default.
// PE /STACK reserves virtual address space only (commit stays at 4 KiB).
const defaultWindowsStackReserve int64 = 8 << 20

func planWindows(cfg Config, tools toolchain.NativeToolchain, crt CRTMode, winCRT WindowsCRT) *Plan {
	tool := normalizeDirectLinker(cmp.Or(strings.TrimSpace(cfg.ExtLD), tools.Linker, "lld-link"), platformWindows)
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
	if cfg.BuildMode == BuildModeExe && !hasWindowsStackFlag(cfg) {
		// Windows PE executables default to a 1 MiB virtual stack reserve,
		// which overflows during deep Go recursion (e.g. GOROOT/test/stackobj2.go).
		// Emit an 8 MiB virtual reserve by default unless PthreadStackSize or
		// an explicit /STACK flag overrides it.
		stackSize := cfg.PthreadStackSize
		if stackSize <= 0 {
			stackSize = defaultWindowsStackReserve
		}
		direct = append(direct, "/STACK:"+strconv.FormatInt(stackSize, 10))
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
	direct = append(direct, cfg.ExtLDFlags...)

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
	tool := normalizeDirectLinker(cmp.Or(strings.TrimSpace(cfg.ExtLD), tools.Linker, "wasm-ld"), platformWasm)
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
	} else if cfg.PthreadStackSize > 0 {
		args = append(args, "-z", "stack-size="+strconv.FormatInt(cfg.PthreadStackSize, 10))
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
	args = appendExtraFlags(args, cfg.ExtLDFlags, true)
	plan := newDirectPlan(tool, args, outIdx, "")
	// wasm-ld has no flag that strips only the custom "name" section while
	// preserving DWARF; LinkWithPlan strips the "name" section post-link when
	// Strip && PreserveDebug is requested (e.g. -ldflags="-s -w=false").
	plan.stripWasmNames = cfg.Strip && cfg.PreserveDebug
	return plan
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
	var resolvedScripts []string
	if script := cmp.Or(cfg.LinkerScript, cfg.Target.LinkerScript); script != "" {
		resolved := resolveEmbeddedScriptPath(script, cfg.WorkDir)
		resolvedScripts = append(resolvedScripts, resolved)
		args = append(args, "-T", resolved)
	}
	args = appendStripFlags(args, cfg, ldFlag("-S"), ldFlag("-s"), ldFlag("-x"), false)
	if useClang {
		args = appendClangLTO(args, cfg, "-Wl,--thinlto-cache-dir=")
	} else if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
		args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
	}
	args = appendLinkerKeyValues(args, direct, "-u", cfg.KeepSymbols)
	args = appendUnixInputsAndLibs(args, cfg, false)
	targetLDFlags := resolveTargetLDFlagScripts(cfg.Target.LDFlags, cfg.WorkDir)
	resolvedScripts = append(resolvedScripts, collectScriptPathsFromFlags(targetLDFlags)...)
	args = appendTargetLDFlags(args, targetLDFlags, direct, true)
	args = appendExtraFlags(args, cfg.ExtraFlags, direct)
	args = appendExtraFlags(args, cfg.ExtLDFlags, direct)
	args = appendEmbeddedScriptDefaults(args, cfg, resolvedScripts, ldFlag)
	return newDirectPlan(tool, args, outIdx, "")
}

func collectScriptPathsFromFlags(flags []string) []string {
	var scripts []string
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		switch {
		case (f == "-T" || f == "--script") && i+1 < len(flags):
			scripts = append(scripts, flags[i+1])
			i++
		case strings.HasPrefix(f, "-T") && len(f) > 2:
			scripts = append(scripts, f[2:])
		case strings.HasPrefix(f, "--script="):
			scripts = append(scripts, strings.TrimPrefix(f, "--script="))
		}
	}
	return scripts
}

func flagsHaveDefsym(flags []string, sym string) bool {
	eqPrefix := "--defsym=" + sym + "="
	valPrefix := sym + "="
	for i := 0; i < len(flags); i++ {
		raw := strings.TrimSpace(flags[i])
		if raw == "--defsym" && i+1 < len(flags) {
			if strings.HasPrefix(strings.TrimSpace(flags[i+1]), valPrefix) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(raw, eqPrefix) {
			return true
		}
		if strings.HasPrefix(raw, "-Wl,") {
			parts := strings.Split(strings.TrimPrefix(raw, "-Wl,"), ",")
			for j := 0; j < len(parts); j++ {
				p := strings.TrimSpace(parts[j])
				if strings.HasPrefix(p, eqPrefix) {
					return true
				}
				if p == "--defsym" && j+1 < len(parts) && strings.HasPrefix(strings.TrimSpace(parts[j+1]), valPrefix) {
					return true
				}
			}
		}
	}
	return false
}

func hasDefsymFlag(cfg Config, sym string) bool {
	if cfg.Target != nil && flagsHaveDefsym(cfg.Target.LDFlags, sym) {
		return true
	}
	return flagsHaveDefsym(cfg.ExtraFlags, sym) || flagsHaveDefsym(cfg.ExtLDFlags, sym)
}

func lineDefinesLinkerSym(line, sym string) bool {
	t := strings.TrimSpace(line)
	for _, kw := range []string{"PROVIDE_HIDDEN", "PROVIDE"} {
		if strings.HasPrefix(t, kw) {
			rest := strings.TrimSpace(strings.TrimPrefix(t, kw))
			if strings.HasPrefix(rest, "(") {
				t = strings.TrimSpace(rest[1:])
			}
		}
	}
	if !strings.HasPrefix(t, sym) {
		return false
	}
	rest := strings.TrimSpace(t[len(sym):])
	return strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "==")
}

func scriptNeedsSymbol(scripts []string, workDir, sym string) bool {
	referenced := false
	for _, p := range scripts {
		readPath := p
		if !filepath.IsAbs(readPath) && workDir != "" {
			readPath = filepath.Join(workDir, readPath)
		}
		raw, err := os.ReadFile(readPath)
		if err != nil {
			continue
		}
		text := string(raw)
		if !strings.Contains(text, sym) {
			continue
		}
		referenced = true
		for _, line := range strings.Split(text, "\n") {
			if lineDefinesLinkerSym(line, sym) {
				return false
			}
		}
	}
	return referenced
}

func appendEmbeddedScriptDefaults(args []string, cfg Config, scripts []string, ldFlag func(string) string) []string {
	if len(scripts) == 0 || cfg.Target == nil {
		return args
	}
	if cfg.Target.DefaultStackSize > 0 && !hasDefsymFlag(cfg, "_stack_size") && scriptNeedsSymbol(scripts, cfg.WorkDir, "_stack_size") {
		args = append(args, ldFlag(fmt.Sprintf("--defsym=_stack_size=%d", cfg.Target.DefaultStackSize)))
	}
	if !hasDefsymFlag(cfg, "_bootloader_size") && scriptNeedsSymbol(scripts, cfg.WorkDir, "_bootloader_size") {
		args = append(args, ldFlag("--defsym=_bootloader_size=0"))
	}
	return args
}

func resolveEmbeddedScriptPath(script, workDir string) string {
	script = strings.TrimSpace(script)
	if script == "" || filepath.IsAbs(script) {
		return script
	}
	local := script
	if workDir != "" {
		local = filepath.Join(workDir, script)
	}
	if _, err := os.Stat(local); err == nil {
		return script
	}
	if root := target.ResolveLLGORoot(); root != "" {
		cand := filepath.Join(root, script)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return script
}

func resolveTargetLDFlagScripts(flags []string, workDir string) []string {
	if len(flags) == 0 {
		return flags
	}
	var out []string
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		switch {
		case (f == "-T" || f == "--script") && i+1 < len(flags):
			resolved := resolveEmbeddedScriptPath(flags[i+1], workDir)
			if resolved != flags[i+1] {
				if out == nil {
					out = slices.Clone(flags)
				}
				out[i+1] = resolved
			}
			i++
		case strings.HasPrefix(f, "-T") && len(f) > 2:
			resolved := resolveEmbeddedScriptPath(f[2:], workDir)
			if resolved != f[2:] {
				if out == nil {
					out = slices.Clone(flags)
				}
				out[i] = "-T" + resolved
			}
		case strings.HasPrefix(f, "--script="):
			val := strings.TrimPrefix(f, "--script=")
			resolved := resolveEmbeddedScriptPath(val, workDir)
			if resolved != val {
				if out == nil {
					out = slices.Clone(flags)
				}
				out[i] = "--script=" + resolved
			}
		}
	}
	if out != nil {
		return out
	}
	return flags
}

func resolveEmbeddedTool(cfg Config, tools toolchain.NativeToolchain) (string, bool) {
	if extLD := strings.TrimSpace(cfg.ExtLD); extLD != "" {
		if isDirectLinkerTool(extLD) {
			return normalizeDirectLinker(extLD, platformEmbedded), false
		}
		return extLD, true
	}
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
	for _, f := range cfg.ExtLDFlags {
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

func hasWindowsFlag(cfg Config, name string) bool {
	slash := "/" + name
	dash := "-" + name
	slashPrefix := slash + ":"
	dashPrefix := dash + ":"
	match := func(flag string) bool {
		low := strings.ToLower(strings.TrimSpace(flag))
		return low == slash || low == dash ||
			strings.HasPrefix(low, slashPrefix) || strings.HasPrefix(low, dashPrefix)
	}
	if cfg.Target != nil && slices.ContainsFunc(cfg.Target.LDFlags, match) {
		return true
	}
	return slices.ContainsFunc(cfg.ExtraFlags, match) || slices.ContainsFunc(cfg.ExtLDFlags, match)
}

func hasWindowsEntryFlag(cfg Config) bool {
	return hasWindowsFlag(cfg, "entry")
}

func hasWindowsStackFlag(cfg Config) bool {
	return hasWindowsFlag(cfg, "stack")
}

var wasmBinaryHeader = []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}

// stripWasmNameSection removes WebAssembly custom "name" sections from raw
// while leaving all code, data, DWARF (.debug_*), sourceMappingURL, producers,
// target_features, and unknown custom sections intact.
func stripWasmNameSection(raw []byte) ([]byte, bool, error) {
	if len(raw) < len(wasmBinaryHeader) || !bytes.Equal(raw[:len(wasmBinaryHeader)], wasmBinaryHeader) {
		return nil, false, errors.New("linker: invalid WebAssembly binary header")
	}
	out := make([]byte, 0, len(raw))
	out = append(out, raw[:len(wasmBinaryHeader)]...)
	pos := len(wasmBinaryHeader)
	stripped := false
	for pos < len(raw) {
		secStart := pos
		secID := raw[pos]
		pos++
		secLen, n := binary.Uvarint(raw[pos:])
		if n <= 0 || secLen > uint64(len(raw)-pos-n) {
			return nil, false, fmt.Errorf("linker: invalid WebAssembly section length at offset %d", secStart)
		}
		pos += n
		payloadStart := pos
		secEnd := pos + int(secLen)
		pos = secEnd

		if secID == 0 {
			nameLen, nn := binary.Uvarint(raw[payloadStart:secEnd])
			if nn <= 0 || nameLen > uint64(secEnd-payloadStart-nn) {
				return nil, false, fmt.Errorf("linker: invalid WebAssembly custom section name at offset %d", secStart)
			}
			name := string(raw[payloadStart+nn : payloadStart+nn+int(nameLen)])
			if name == "name" {
				stripped = true
				continue
			}
		}
		out = append(out, raw[secStart:secEnd]...)
	}
	if !stripped {
		return raw, false, nil
	}
	return out, true, nil
}

func stripWasmNameSectionFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("linker: read wasm output for name strip: %w", err)
	}
	strippedBytes, changed, err := stripWasmNameSection(raw)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	info, err := os.Stat(path)
	mode := os.FileMode(0o644)
	if err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.WriteFile(path, strippedBytes, mode); err != nil {
		return fmt.Errorf("linker: write name-stripped wasm output: %w", err)
	}
	return nil
}
