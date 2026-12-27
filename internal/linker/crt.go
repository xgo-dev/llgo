package linker

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// CRTMode selects the C runtime (CRT) startup and libc contract for linking.
type CRTMode uint8

const (
	CRTAuto CRTMode = iota
	CRTSystem
	CRTNone
	CRTHostOwned
)

var crtModeNames = [...]string{"auto", "system", "none", "host-owned"}

func (m CRTMode) String() string {
	if int(m) < len(crtModeNames) {
		return crtModeNames[m]
	}
	return fmt.Sprintf("CRTMode(%d)", uint8(m))
}

func (m CRTMode) Valid() bool { return m <= CRTHostOwned }

// ParseCRTMode parses a textual CRT mode ("", "auto", "system", "none",
// "host-owned", "host_owned", "host").
func ParseCRTMode(s string) (CRTMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return CRTAuto, nil
	case "system":
		return CRTSystem, nil
	case "none":
		return CRTNone, nil
	case "host-owned", "host_owned", "host":
		return CRTHostOwned, nil
	default:
		return CRTAuto, fmt.Errorf("linker: unsupported CRT mode %q (expected auto|system|none|host-owned)", s)
	}
}

// WindowsCRT selects the Windows MSVC CRT linkage model (/MT static vs /MD dynamic).
type WindowsCRT uint8

const (
	WindowsCRTAuto WindowsCRT = iota
	WindowsCRTStatic
	WindowsCRTDynamic
)

var windowsCRTNames = [...]string{"auto", "static", "dynamic"}

func (w WindowsCRT) String() string {
	if int(w) < len(windowsCRTNames) {
		return windowsCRTNames[w]
	}
	return fmt.Sprintf("WindowsCRT(%d)", uint8(w))
}

func (w WindowsCRT) Valid() bool { return w <= WindowsCRTDynamic }

// ParseWindowsCRT parses a Windows CRT selector ("", "auto", "static", "/MT",
// "mt", "dynamic", "/MD", "md").
func ParseWindowsCRT(s string) (WindowsCRT, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return WindowsCRTAuto, nil
	case "static", "/mt", "-mt", "mt":
		return WindowsCRTStatic, nil
	case "dynamic", "/md", "-md", "md":
		return WindowsCRTDynamic, nil
	default:
		return WindowsCRTAuto, fmt.Errorf("linker: unsupported Windows CRT %q (expected auto|static|/MT|dynamic|/MD)", s)
	}
}

// ResolveCRTMode resolves CRTAuto to a concrete mode (CRTSystem, CRTNone, or
// CRTHostOwned) in strict precedence order:
//  1. Explicit cfg.CRTMode when != CRTAuto.
//  2. cfg.Target.CRTMode (e.g. target JSON "crt-mode") when non-empty.
//  3. Build mode: BuildModeCArchive, BuildModeCShared, BuildModePlugin -> CRTHostOwned.
//  4. Embedded targets: CRTNone if freestanding opt-outs apply (NoDefaultLibs,
//     Target.Libc=="none", "freestanding" tag, or -nostdlib/-nodefaultlibs/
//     -nostartfiles flags) or no Target.Libc / CRT startup object is configured;
//     otherwise CRTSystem (e.g. boards declaring libc "picolibc"/"newlib-esp32").
//  5. WASI/Wasm executables: CRTSystem when Tools.SDKPath or explicit crt1*.o
//     is present without freestanding opt-outs; otherwise CRTNone.
//  6. Desktop executables (Darwin, Linux, Windows): CRTNone when freestanding
//     opt-outs apply (NoDefaultLibs, Target.Libc=="none", "freestanding" or
//     "baremetal" tags, or -nostdlib, -nodefaultlibs, -nostartfiles, /NODEFAULTLIB);
//     otherwise CRTSystem. On Windows, CRTNone omits MSVC CRT libraries while
//     keeping Win32 OS import libraries unless opted out via NoDefaultLibs,
//     bare /NODEFAULTLIB, freestanding tags, or non-MSVC triples.
func ResolveCRTMode(cfg Config) (CRTMode, error) {
	if cfg.Target == nil {
		return CRTAuto, errors.New("linker: target spec is required")
	}
	if !cfg.CRTMode.Valid() {
		return CRTAuto, fmt.Errorf("linker: unsupported CRT mode %s", cfg.CRTMode)
	}
	mode := cfg.CRTMode
	if mode == CRTAuto && strings.TrimSpace(cfg.Target.CRTMode) != "" {
		parsed, err := ParseCRTMode(cfg.Target.CRTMode)
		if err != nil {
			return CRTAuto, err
		}
		mode = parsed
	}
	if mode != CRTAuto {
		return mode, nil
	}

	if cfg.BuildMode == BuildModeCArchive || cfg.BuildMode == BuildModeCShared || cfg.BuildMode == BuildModePlugin {
		return CRTHostOwned, nil
	}
	switch classifyPlatform(cfg.Target) {
	case platformEmbedded:
		if hasEmbeddedFreestandingOptOut(cfg) {
			return CRTNone, nil
		}
		if hasEmbeddedCRTBasis(cfg) {
			return CRTSystem, nil
		}
		return CRTNone, nil
	case platformWasm:
		if hasFreestandingOptOut(cfg) {
			return CRTNone, nil
		}
		if hasWasiCRTBasis(cfg) {
			return CRTSystem, nil
		}
		return CRTNone, nil
	default: // platformDarwin, platformLinux, platformWindows
		if hasFreestandingOptOut(cfg) {
			return CRTNone, nil
		}
		return CRTSystem, nil
	}
}

// ResolveWindowsCRT resolves the effective Windows MSVC CRT linkage mode from
// cfg.WindowsCRT and cfg.Target.WindowsCRT.
func ResolveWindowsCRT(cfg Config) (WindowsCRT, error) {
	if !cfg.WindowsCRT.Valid() {
		return WindowsCRTAuto, fmt.Errorf("linker: unsupported Windows CRT %s", cfg.WindowsCRT)
	}
	if cfg.WindowsCRT != WindowsCRTAuto {
		return cfg.WindowsCRT, nil
	}
	if cfg.Target != nil && strings.TrimSpace(cfg.Target.WindowsCRT) != "" {
		return ParseWindowsCRT(cfg.Target.WindowsCRT)
	}
	return WindowsCRTAuto, nil
}

// ShouldEmitMain reports whether the compiler should synthesize a C `main`
// entry point for cfg. CRTHostOwned and non-executable build modes (c-archive,
// c-shared, plugin) MUST NEVER emit `main`.
func ShouldEmitMain(cfg Config) (bool, error) {
	crt, err := ResolveCRTMode(cfg)
	if err != nil {
		return false, err
	}
	if crt == CRTHostOwned {
		return false, nil
	}
	return cfg.BuildMode == BuildModeExe, nil
}

func validateCRTContract(cfg Config) (CRTMode, WindowsCRT, error) {
	crt, err := ResolveCRTMode(cfg)
	if err != nil {
		return CRTAuto, WindowsCRTAuto, err
	}
	winCRT, err := ResolveWindowsCRT(cfg)
	if err != nil {
		return CRTAuto, WindowsCRTAuto, err
	}
	plat := classifyPlatform(cfg.Target)

	// Gate 1: CRTNone forbids CGo or external C libraries/objects requiring libc.
	if crt == CRTNone {
		if cfg.HasCInterop {
			return CRTAuto, WindowsCRTAuto, fmt.Errorf(
				"linker: CRTNone cannot be combined with CGo or external C libraries/objects requiring libc (target=%s, mode=%s); use CRTSystem or CRTHostOwned",
				plat, cfg.BuildMode,
			)
		}
		if hasExplicitLibcRef(cfg) {
			return CRTAuto, WindowsCRTAuto, errors.New("linker: CRTNone forbids linking standard C runtime / libc libraries; use CRTSystem or CRTHostOwned")
		}
		if reason := crtNoneBypassFlagReason(cfg, plat); reason != "" {
			return CRTAuto, WindowsCRTAuto, fmt.Errorf("linker: CRTNone forbids %s (could pull external C/libc inputs); use CRTSystem or CRTHostOwned", reason)
		}
	}

	// Gate 2: Windows CRT validation (/MT vs /MD conflict detection).
	if plat == platformWindows {
		if err := validateWindowsCRTConfig(cfg, crt, winCRT); err != nil {
			return CRTAuto, WindowsCRTAuto, err
		}
	}

	if cfg.BuildMode == BuildModeCArchive {
		return crt, winCRT, nil
	}

	// Gate 3: Linux CRTSystem directLD protection (never silently drop crt1.o).
	if plat == platformLinux && crt == CRTSystem {
		if isLinuxDirectLD(cfg) {
			toolName := normalizeDirectLinker(cfg.Tools.Linker, platformLinux)
			if cfg.BuildMode == BuildModeExe && !hasExplicitLinuxCRTStartInputs(cfg.Inputs) {
				return CRTAuto, WindowsCRTAuto, fmt.Errorf(
					"linker: linux CRTSystem cannot invoke %s directly without CRT startup objects (crt1.o/Scrt1.o); configure Tools.Clang or use CRTNone for freestanding links",
					toolName,
				)
			}
			if isSharedMode(cfg.BuildMode) && !hasExplicitLinuxSharedCRTInputs(cfg.Inputs) {
				return CRTAuto, WindowsCRTAuto, fmt.Errorf(
					"linker: linux CRTSystem shared link cannot invoke %s directly without CRT objects (crti.o/crtbeginS.o); configure Tools.Clang or use CRTHostOwned",
					toolName,
				)
			}
		} else if hasUnixNoStdlibFlag(cfg) {
			return CRTAuto, WindowsCRTAuto, errors.New("linker: linux CRTSystem conflicts with -nostdlib/-nostartfiles; use CRTNone for freestanding links")
		}
	}

	// Gate 4: Darwin CRTSystem conflicts with -nostdlib/-nostartfiles.
	if plat == platformDarwin && crt == CRTSystem && hasUnixNoStdlibFlag(cfg) {
		return CRTAuto, WindowsCRTAuto, errors.New("linker: darwin CRTSystem conflicts with -nostdlib/-nostartfiles; use CRTNone for freestanding links")
	}

	// Gate 5: WASI CRTSystem requires wasi-sdk sysroot or explicit crt1*.o.
	if plat == platformWasm && crt == CRTSystem && !hasWasiCRTBasis(cfg) {
		return CRTAuto, WindowsCRTAuto, errors.New(
			"linker: wasi CRTSystem requires Tools.SDKPath (wasi-sdk sysroot) or explicit crt1-command.o/crt1-reactor.o input; use CRTNone for freestanding Wasm",
		)
	}

	// Gate 6: Bare-metal embedded CRTSystem requires explicit libc or crt0.o.
	if plat == platformEmbedded && crt == CRTSystem && !hasEmbeddedCRTBasis(cfg) {
		return CRTAuto, WindowsCRTAuto, errors.New(
			"linker: embedded bare-metal target cannot use CRTSystem without Target.Libc or explicit CRT startup objects; use CRTNone or CRTHostOwned",
		)
	}

	return crt, winCRT, nil
}

func isLinuxDirectLD(cfg Config) bool {
	if extLD := strings.TrimSpace(cfg.ExtLD); extLD != "" && !isDirectLinkerTool(extLD) {
		return false
	}
	if cfg.Tools == nil {
		return false
	}
	effLinker := cfg.Tools.Linker
	if extLD := strings.TrimSpace(cfg.ExtLD); extLD != "" && isDirectLinkerTool(extLD) {
		effLinker = extLD
	}
	return cfg.Tools.Clang == "" &&
		(isLLDLinker(effLinker) || isMoldLinker(effLinker)) &&
		!cfg.Race && !cfg.ASan && !cfg.MSan && cfg.PGOProfile == ""
}

func forEachFlagToken(flags []string, fn func(tok string) bool) bool {
	for i := 0; i < len(flags); i++ {
		tok := strings.TrimSpace(flags[i])
		if tok == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(tok, "-Wl,"); ok {
			parts := strings.Split(rest, ",")
			for j := 0; j < len(parts); j++ {
				p := strings.TrimSpace(parts[j])
				if p == "" {
					continue
				}
				if paired, consumed := pairLinkerFlag(p, parts, j); consumed {
					j++
					if fn(paired) {
						return true
					}
					continue
				}
				if fn(p) {
					return true
				}
			}
			continue
		}
		if paired, consumed := pairLinkerFlag(tok, flags, i); consumed {
			i++
			if fn(paired) {
				return true
			}
			continue
		}
		if fn(tok) {
			return true
		}
	}
	return false
}

func pairLinkerFlag(tok string, list []string, idx int) (string, bool) {
	if idx+1 >= len(list) {
		return "", false
	}
	next := strings.TrimSpace(list[idx+1])
	switch tok {
	case "-l":
		return "-l" + next, true
	case "--just-symbols":
		return "--just-symbols=" + next, true
	case "-T":
		return "-T" + next, true
	case "--script":
		return "--script=" + next, true
	default:
		return "", false
	}
}

// HasExternalCLibFlags reports whether flags reference external C libraries,
// frameworks, precompiled archive/shared/object inputs, @response files, or
// --just-symbols inputs (unwrapping -Wl, wrappers and classifying Unix absolute
// paths by extension while ignoring Windows slash flags like /OPT:REF or
// /SUBSYSTEM:CONSOLE and Mach-O @rpath/@loader_path/@executable_path tokens).
func HasExternalCLibFlags(flags []string) bool {
	return forEachFlagToken(flags, isExternalCLibToken)
}

// HasLinkerScriptFlags reports whether flags contain custom linker script
// directives (-T / --script, including -Wl,-T,... / -Wl,--script=...).
func HasLinkerScriptFlags(flags []string) bool {
	return forEachFlagToken(flags, isLinkerScriptFlag)
}

func isResponseFileToken(tok string) bool {
	if len(tok) <= 1 || tok[0] != '@' {
		return false
	}
	low := strings.ToLower(tok)
	for _, machoPrefix := range []string{"@rpath", "@loader_path", "@executable_path"} {
		if low == machoPrefix || strings.HasPrefix(low, machoPrefix+"/") {
			return false
		}
	}
	return true
}

func isJustSymbolsToken(tok string) bool {
	return tok == "--just-symbols" || strings.HasPrefix(tok, "--just-symbols=")
}

func isLinkerScriptFlag(tok string) bool {
	return tok == "-T" || strings.HasPrefix(tok, "-T") ||
		tok == "--script" || strings.HasPrefix(tok, "--script=")
}

func crtNoneBypassFlagReason(cfg Config, plat platformFamily) string {
	var targetLD []string
	if cfg.Target != nil {
		targetLD = cfg.Target.LDFlags
	}
	if forEachFlagToken(targetLD, isResponseFileToken) || forEachFlagToken(cfg.ExtraFlags, isResponseFileToken) || forEachFlagToken(cfg.ExtLDFlags, isResponseFileToken) {
		return "@response files"
	}
	if forEachFlagToken(targetLD, isJustSymbolsToken) || forEachFlagToken(cfg.ExtraFlags, isJustSymbolsToken) || forEachFlagToken(cfg.ExtLDFlags, isJustSymbolsToken) {
		return "--just-symbols"
	}
	if plat != platformEmbedded && (HasLinkerScriptFlags(targetLD) || HasLinkerScriptFlags(cfg.ExtraFlags) || HasLinkerScriptFlags(cfg.ExtLDFlags)) {
		return "custom linker scripts (-T/--script) on non-embedded targets"
	}
	return ""
}

func isExternalCLibToken(tok string) bool {
	if tok == "" {
		return false
	}
	if isResponseFileToken(tok) || isJustSymbolsToken(tok) {
		return true
	}
	if tok == "-l" || (strings.HasPrefix(tok, "-l") && len(tok) > 2) || tok == "-framework" {
		return true
	}
	low := strings.ToLower(tok)
	if strings.HasPrefix(low, "/defaultlib:") || strings.HasPrefix(low, "-defaultlib:") ||
		strings.HasPrefix(low, "/wholearchive:") || strings.HasPrefix(low, "-wholearchive:") {
		return true
	}
	if strings.HasPrefix(tok, "-") {
		return false
	}
	norm := strings.ReplaceAll(tok, `\`, "/")
	base := strings.ToLower(path.Base(norm))
	if strings.Contains(base, ".so.") {
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".a", ".so", ".dylib", ".lib", ".dll", ".o", ".obj", ".tbd":
		return true
	default:
		return false
	}
}

func hasEmbeddedFreestandingOptOut(cfg Config) bool {
	if cfg.NoDefaultLibs {
		return true
	}
	if cfg.Target != nil {
		if strings.EqualFold(strings.TrimSpace(cfg.Target.Libc), "none") {
			return true
		}
		if slices.Contains(cfg.Target.BuildTags, "freestanding") {
			return true
		}
		if forEachFlagToken(cfg.Target.LDFlags, isFreestandingLinkFlag) {
			return true
		}
	}
	return forEachFlagToken(cfg.ExtraFlags, isFreestandingLinkFlag) || forEachFlagToken(cfg.ExtLDFlags, isFreestandingLinkFlag)
}

func hasFreestandingOptOut(cfg Config) bool {
	if hasEmbeddedFreestandingOptOut(cfg) {
		return true
	}
	return cfg.Target != nil && slices.Contains(cfg.Target.BuildTags, "baremetal")
}

// isFreestandingLinkFlag matches whole-link freestanding flags including bare
// /NODEFAULTLIB (which suppresses all default libraries, distinct from
// selective /NODEFAULTLIB:<lib>).
func isFreestandingLinkFlag(flag string) bool {
	switch strings.ToLower(strings.TrimSpace(flag)) {
	case "-nostdlib", "-nodefaultlibs", "-nostartfiles", "/nodefaultlib", "-nodefaultlib":
		return true
	default:
		return false
	}
}

func hasUnixNoStdlibFlag(cfg Config) bool {
	isNoStdlib := func(tok string) bool {
		switch tok {
		case "-nostdlib", "-nostartfiles", "-nodefaultlibs":
			return true
		default:
			return false
		}
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, isNoStdlib) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, isNoStdlib) || forEachFlagToken(cfg.ExtLDFlags, isNoStdlib)
}

func hasExplicitLibcRef(cfg Config) bool {
	for _, lib := range cfg.Libs {
		if isStandardLibcToken(lib) {
			return true
		}
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, isStandardLibcToken) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, isStandardLibcToken) || forEachFlagToken(cfg.ExtLDFlags, isStandardLibcToken)
}

func isStandardLibcToken(tok string) bool {
	t := strings.TrimSpace(tok)
	if t == "" {
		return false
	}
	if rest, ok := strings.CutPrefix(t, "-l:"); ok {
		t = rest
	} else if rest, ok := strings.CutPrefix(t, "-l"); ok {
		t = rest
	}
	base := strings.ToLower(path.Base(strings.ReplaceAll(t, `\`, "/")))
	if strings.HasPrefix(base, "libc.so.") {
		return true
	}
	switch base {
	case "c", "system", "libc.a", "libc.so", "libsystem.tbd", "libsystem.dylib":
		return true
	}
	if isWindowsStaticCRTLib(base) || isWindowsDynamicCRTLib(base) {
		return true
	}
	return false
}

func hasExplicitLinuxCRTStartInputs(inputs []Input) bool {
	for _, in := range inputs {
		base := strings.ToLower(path.Base(strings.ReplaceAll(in.Path, `\`, "/")))
		switch base {
		case "crt0.o", "crt1.o", "scrt1.o", "rcrt1.o", "gcrt1.o", "mcrt1.o":
			return true
		}
	}
	return false
}

func hasExplicitLinuxSharedCRTInputs(inputs []Input) bool {
	for _, in := range inputs {
		base := strings.ToLower(path.Base(strings.ReplaceAll(in.Path, `\`, "/")))
		switch base {
		case "crti.o", "crtn.o", "crtbegins.o", "crtends.o":
			return true
		}
	}
	return false
}

func hasExplicitWasiCRTInput(inputs []Input) bool {
	for _, in := range inputs {
		base := strings.ToLower(path.Base(strings.ReplaceAll(in.Path, `\`, "/")))
		if base == "crt1.o" || base == "crt1-command.o" || base == "crt1-reactor.o" {
			return true
		}
	}
	return false
}

func hasWasiCRTBasis(cfg Config) bool {
	if cfg.Tools != nil && strings.TrimSpace(cfg.Tools.SDKPath) != "" {
		return true
	}
	return hasExplicitWasiCRTInput(cfg.Inputs)
}

func hasEmbeddedCRTBasis(cfg Config) bool {
	if cfg.Target != nil {
		libc := strings.ToLower(strings.TrimSpace(cfg.Target.Libc))
		if libc != "" && libc != "none" {
			return true
		}
	}
	return hasExplicitLinuxCRTStartInputs(cfg.Inputs)
}

func wasiSysrootLibDir(spec *target.Spec, sdkPath string) string {
	sdk := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(sdkPath), `\`, "/"), "/")
	if sdk == "" {
		return ""
	}
	triple := ""
	goos := ""
	if spec != nil {
		triple = strings.ToLower(effectiveTriple(spec))
		goos = strings.ToLower(spec.GOOS)
	}
	arch := "wasm32"
	if spec != nil && isWasm64(spec) {
		arch = "wasm64"
	}
	osDir := "wasi"
	if strings.Contains(triple, "wasip1") || goos == "wasip1" {
		osDir = "wasip1"
	}
	return path.Join(sdk, "lib", arch+"-"+osDir)
}

func classifyWindowsCRTLibs(cfg Config) (staticLibs, dynamicLibs []string) {
	seenStatic := make(map[string]struct{})
	seenDynamic := make(map[string]struct{})
	check := func(raw string) {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			return
		}
		low := strings.ToLower(tok)
		if strings.HasPrefix(low, "/defaultlib:") || strings.HasPrefix(low, "-defaultlib:") {
			tok = tok[len("/defaultlib:"):]
		}
		if strings.HasPrefix(tok, "/") || strings.HasPrefix(tok, "-") {
			return
		}
		base := strings.ToLower(path.Base(strings.ReplaceAll(tok, `\`, "/")))
		if !strings.HasSuffix(base, ".lib") {
			base += ".lib"
		}
		if isWindowsStaticCRTLib(base) {
			if _, dup := seenStatic[base]; !dup {
				seenStatic[base] = struct{}{}
				staticLibs = append(staticLibs, base)
			}
		} else if isWindowsDynamicCRTLib(base) {
			if _, dup := seenDynamic[base]; !dup {
				seenDynamic[base] = struct{}{}
				dynamicLibs = append(dynamicLibs, base)
			}
		}
	}
	for _, lib := range cfg.Libs {
		check(lib)
	}
	for _, in := range cfg.Inputs {
		check(in.Path)
	}
	if cfg.Target != nil {
		for _, f := range cfg.Target.LDFlags {
			check(f)
		}
	}
	for _, f := range cfg.ExtraFlags {
		check(f)
	}
	for _, f := range cfg.ExtLDFlags {
		check(f)
	}
	return staticLibs, dynamicLibs
}

func validateWindowsCRTConfig(cfg Config, crt CRTMode, winCRT WindowsCRT) error {
	staticLibs, dynamicLibs := classifyWindowsCRTLibs(cfg)
	if len(staticLibs) > 0 && len(dynamicLibs) > 0 {
		return fmt.Errorf(
			"linker: conflicting Windows CRT libraries: mixed static /MT (%s) and dynamic /MD (%s); select a single CRT via WindowsCRT",
			strings.Join(staticLibs, ","), strings.Join(dynamicLibs, ","),
		)
	}
	if winCRT == WindowsCRTStatic && len(dynamicLibs) > 0 {
		return fmt.Errorf(
			"linker: conflicting Windows CRT configuration: WindowsCRT=static (/MT) conflicts with dynamic /MD libraries (%s)",
			strings.Join(dynamicLibs, ","),
		)
	}
	if winCRT == WindowsCRTDynamic && len(staticLibs) > 0 {
		return fmt.Errorf(
			"linker: conflicting Windows CRT configuration: WindowsCRT=dynamic (/MD) conflicts with static /MT libraries (%s)",
			strings.Join(staticLibs, ","),
		)
	}
	if crt == CRTSystem && hasWindowsNoDefaultLibFlag(cfg) {
		return errors.New("linker: windows CRTSystem conflicts with /NODEFAULTLIB or -nostdlib; use CRTNone for freestanding links")
	}
	return nil
}

func hasWindowsNoDefaultLibFlag(cfg Config) bool {
	if cfg.NoDefaultLibs {
		return true
	}
	if cfg.Target != nil {
		for _, f := range cfg.Target.LDFlags {
			if isWindowsNoDefaultLibFlag(f) {
				return true
			}
		}
	}
	for _, f := range cfg.ExtraFlags {
		if isWindowsNoDefaultLibFlag(f) {
			return true
		}
	}
	for _, f := range cfg.ExtLDFlags {
		if isWindowsNoDefaultLibFlag(f) {
			return true
		}
	}
	return false
}

func isWindowsStaticCRTLib(base string) bool {
	switch base {
	case "libcmt.lib", "libcmtd.lib", "libvcruntime.lib", "libvcruntimed.lib", "libucrt.lib", "libucrtd.lib":
		return true
	default:
		return false
	}
}

func isWindowsDynamicCRTLib(base string) bool {
	switch base {
	case "msvcrt.lib", "msvcrtd.lib", "vcruntime.lib", "vcruntimed.lib", "ucrt.lib", "ucrtd.lib":
		return true
	default:
		return false
	}
}
