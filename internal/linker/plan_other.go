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
	if cfg.LTOMode != LTOOff {
		if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
			direct = append(direct, "/opt:lldlto="+ltoNum)
		}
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
	if cfg.LTOMode != LTOOff {
		if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
			args = append(args, "--lto-O"+ltoNum)
		}
	}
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
	} else if !hasWasmStackSizeFlag(cfg.ExtraFlags) && (cfg.Target.WasmInitialMemory == 0 || cfg.Target.WasmInitialMemory > 1<<20) {
		// wasm-ld defaults to a 64 KiB shadow stack, which overflows on
		// large init functions (e.g. golang.org/x/tools/go/ast/edge.init)
		// and recursive Go parsers/interpreters. Default to 1 MiB unless
		// constrained by an explicit target/user stack or small initial memory.
		args = append(args, "-z", "stack-size=1048576")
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
	plan.exportWasmMem = cfg.BuildMode == BuildModeExe && !isWasm64(cfg.Target) &&
		strings.EqualFold(cfg.Target.GOOS, "js") &&
		!strings.EqualFold(strings.TrimSpace(cfg.Target.WasmProvider), "emscripten") &&
		!slices.Contains(cfg.Target.BuildTags, "llgo.wasm.emscripten") &&
		!slices.Contains(cfg.Target.BuildTags, "llgo.wasm.emscripten.memory64")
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
		triple := effectiveTriple(cfg.Target)
		if triple != "" {
			if strings.EqualFold(triple, "xtensa") {
				cpu := strings.ToLower(strings.TrimSpace(cfg.Target.CPU))
				if strings.HasPrefix(cpu, "esp") {
					triple = "xtensa-" + cpu + "-elf"
				} else {
					triple = "xtensa-esp-elf"
				}
			}
			args = append(args, "--target="+triple)
		}
		if isXtensaSpec(cfg.Target) {
			if cpu := strings.TrimSpace(cfg.Target.CPU); cpu != "" {
				args = append(args, "-mcpu="+cpu)
			}
			if features := strings.TrimSpace(cfg.Target.Features); features != "" {
				// -mattr is an LLVM backend option; the clang driver accepts it
				// through -mllvm for LTO links and warns it is unused on plain
				// link-only invocations, so silence that expected warning.
				args = append(args, "-mllvm", "-mattr="+features, "-Wno-unused-command-line-argument")
			}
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
	} else {
		if cfg.LTOMode != LTOOff {
			if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
				args = append(args, "--lto-O"+ltoNum)
			}
		}
		if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
			args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
		}
	}
	args = appendLinkerKeyValues(args, direct, "-u", cfg.KeepSymbols)
	args = appendUnixInputsAndLibs(args, cfg, false)
	targetLDFlags := resolveTargetLDFlagScripts(cfg.Target.LDFlags, cfg.WorkDir)
	resolvedScripts = append(resolvedScripts, collectScriptPathsFromFlags(targetLDFlags)...)
	args = appendEmbeddedScriptSearchDirs(args, resolvedScripts)
	args = appendTargetLDFlags(args, targetLDFlags, direct, true)
	args = appendExtraFlags(args, cfg.ExtraFlags, direct)
	args = appendExtraFlags(args, cfg.ExtLDFlags, direct)
	args = appendEmbeddedScriptDefaults(args, cfg, resolvedScripts, ldFlag)
	return newDirectPlan(tool, args, outIdx, "")
}

func isXtensaSpec(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	return spec.Caps().Has(target.CapXtensa) ||
		strings.EqualFold(spec.GOARCH, "xtensa") ||
		strings.HasPrefix(strings.ToLower(spec.Triple), "xtensa")
}

func resolveEmbeddedTool(cfg Config, tools toolchain.NativeToolchain) (string, bool) {
	if extLD := strings.TrimSpace(cfg.ExtLD); extLD != "" {
		if isDirectLinkerTool(extLD) {
			return normalizeDirectLinker(extLD, platformEmbedded), false
		}
		return extLD, true
	}
	isXtensa := isXtensaSpec(cfg.Target)
	switch {
	case isXtensa && tools.EspClang != "":
		if cfg.Target.Linker != "" && !isClangDriver(cfg.Target.Linker) {
			sib := filepath.Join(filepath.Dir(tools.EspClang), normalizeDirectLinker(cfg.Target.Linker, platformEmbedded))
			if info, err := os.Stat(sib); err == nil && !info.IsDir() {
				return sib, false
			}
		}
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

// ensureWasmMemExport adds a "mem" alias export pointing to linear memory 0
// alongside wasm-ld's default "memory" export so standard Go wasm_exec.js
// (which accesses instance.exports.mem) works seamlessly without breaking
// hosts expecting instance.exports.memory.
func ensureWasmMemExport(raw []byte) ([]byte, bool, error) {
	if len(raw) < len(wasmBinaryHeader) || !bytes.Equal(raw[:len(wasmBinaryHeader)], wasmBinaryHeader) {
		return nil, false, errors.New("linker: invalid WebAssembly binary header")
	}
	out := make([]byte, 0, len(raw)+16)
	out = append(out, raw[:len(wasmBinaryHeader)]...)
	pos := len(wasmBinaryHeader)
	patched := false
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

		if secID == 7 && !patched {
			payload := raw[payloadStart:secEnd]
			count, cn := binary.Uvarint(payload)
			if cn <= 0 {
				return nil, false, errors.New("linker: invalid WebAssembly export count")
			}
			off := cn
			hasMemAlias := false
			hasMemory0 := false
			for range count {
				nameLen, nn := binary.Uvarint(payload[off:])
				if nn <= 0 || nameLen > uint64(len(payload)-off-nn) {
					return nil, false, errors.New("linker: invalid WebAssembly export name")
				}
				off += nn
				name := string(payload[off : off+int(nameLen)])
				off += int(nameLen)
				if off >= len(payload) {
					return nil, false, errors.New("linker: truncated WebAssembly export kind")
				}
				kind := payload[off]
				off++
				idx, in := binary.Uvarint(payload[off:])
				if in <= 0 {
					return nil, false, errors.New("linker: invalid WebAssembly export index")
				}
				off += in
				if name == "mem" {
					hasMemAlias = true
				}
				if name == "memory" && kind == 0x02 && idx == 0 {
					hasMemory0 = true
				}
			}
			if hasMemory0 && !hasMemAlias {
				var newPayload []byte
				newPayload = binary.AppendUvarint(newPayload, count+1)
				newPayload = append(newPayload, payload[cn:]...)
				newPayload = append(newPayload, 3, 'm', 'e', 'm', 0x02, 0x00)
				out = append(out, secID)
				out = binary.AppendUvarint(out, uint64(len(newPayload)))
				out = append(out, newPayload...)
				patched = true
				continue
			}
		}
		out = append(out, raw[secStart:secEnd]...)
	}
	if !patched {
		return raw, false, nil
	}
	return out, true, nil
}

func ensureWasmMemExportFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("linker: read wasm output for mem export: %w", err)
	}
	patchedBytes, changed, err := ensureWasmMemExport(raw)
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
	if err := os.WriteFile(path, patchedBytes, mode); err != nil {
		return fmt.Errorf("linker: write mem-exported wasm output: %w", err)
	}
	return nil
}

func hasWasmStackSizeFlag(flags []string) bool {
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if strings.HasPrefix(f, "-zstack-size=") || strings.HasPrefix(f, "--stack-size=") {
			return true
		}
		if f == "-z" && i+1 < len(flags) && strings.HasPrefix(flags[i+1], "stack-size=") {
			return true
		}
	}
	return false
}
