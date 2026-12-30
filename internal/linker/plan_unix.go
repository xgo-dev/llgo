package linker

import (
	"cmp"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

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

func planDarwin(cfg Config, tools toolchain.NativeToolchain, crt CRTMode) *Plan {
	extLD := strings.TrimSpace(cfg.ExtLD)
	directLD := tools.SDKPath != "" && !cfg.Race && !cfg.ASan && !cfg.MSan && cfg.PGOProfile == ""
	if extLD != "" && !isDirectLinkerTool(extLD) {
		directLD = false
	}
	platform, minVer := darwinPlatformVersion(cfg.Target)
	args := make([]string, 0, 24+len(cfg.Inputs)+len(cfg.Libs)+len(cfg.Frameworks)*2+len(cfg.ExtLDFlags))

	var tool string
	if !directLD {
		tool = cmp.Or(extLD, tools.Clang, "clang")
		if platform != "macos" && isClangDriver(tool) {
			args = append(args, "--target="+effectiveTriple(cfg.Target))
		}
	}
	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output)
	if arch := darwinArch(cfg.Target); arch != "" {
		args = append(args, "-arch", arch)
	}

	ltoObjIdx, ltoObjPrefix := 0, ""
	preserveDarwinDebug := !cfg.StripDebug && (!cfg.Strip || cfg.PreserveDebug)
	if directLD {
		tool = normalizeDirectLinker(cmp.Or(extLD, tools.Linker, "/usr/bin/ld"), platformDarwin)
		args = append(args, "-platform_version", platform, minVer, minVer, "-syslibroot", tools.SDKPath)
		if isSharedMode(cfg.BuildMode) {
			args = append(args, "-dylib", "-install_name", "@rpath/"+filepath.Base(cfg.Output))
		}
		args = append(args, "-dead_strip")
		args = appendStripFlags(args, cfg, "-S", "-x", "-x", true)
		if cfg.MapFile != "" {
			args = append(args, "-map", cfg.MapFile)
		}
		if cfg.LTOMode != LTOOff {
			if tools.LibLTO != "" && !isDarwinLLDLinker(tool) && !hasDarwinFlag(cfg, "-lto_library") {
				args = append(args, "-lto_library", tools.LibLTO)
			}
			if preserveDarwinDebug && !isDarwinLLDLinker(tool) && !hasDarwinFlag(cfg, "-object_path_lto") {
				args = append(args, "-object_path_lto", cfg.Output+".lto.o")
				ltoObjIdx = len(args)
			}
			if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
				if isDarwinLLDLinker(tool) {
					args = append(args, "--lto-O"+ltoNum)
				} else {
					args = append(args, "-mllvm", "-O"+ltoNum)
				}
			}
		}
		if cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
			args = append(args, "-cache_path_lto", cfg.LTOCacheDir)
		}
		if cfg.DisableShrinkWrap && cfg.LTOMode != LTOOff {
			args = append(args, "-mllvm", "-enable-shrink-wrap=false")
		}
	} else {
		if tools.SDKPath != "" {
			args = append(args, "-isysroot", tools.SDKPath)
		}
		if crt == CRTNone && !hasUnixNoStdlibFlag(cfg) {
			args = append(args, "-nostdlib")
		}
		if isSharedMode(cfg.BuildMode) {
			args = append(args, "-dynamiclib", "-Wl,-install_name,@rpath/"+filepath.Base(cfg.Output))
		}
		args = append(args, "-Wl,-dead_strip")
		args = appendStripFlags(args, cfg, "-Wl,-S", "-Wl,-x", "-Wl,-x", true)
		if cfg.MapFile != "" {
			args = append(args, "-Wl,-map,"+cfg.MapFile)
		}
		args = appendClangLTO(args, cfg, "-Wl,-cache_path_lto,")
		if cfg.LTOMode != LTOOff {
			if tools.LibLTO != "" && !isDarwinLLDLinker(cmp.Or(extLD, tools.Linker)) && !hasDarwinFlag(cfg, "-lto_library") {
				args = append(args, "-Wl,-lto_library,"+tools.LibLTO)
			}
			if preserveDarwinDebug && !isDarwinLLDLinker(cmp.Or(extLD, tools.Linker)) && !hasDarwinFlag(cfg, "-object_path_lto") {
				ltoObjPrefix = "-Wl,-object_path_lto,"
				args = append(args, ltoObjPrefix+cfg.Output+".lto.o")
				ltoObjIdx = len(args)
			}
			if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
				if isDarwinLLDLinker(cmp.Or(extLD, tools.Linker)) {
					args = append(args, "-Wl,--lto-O"+ltoNum)
				} else {
					args = append(args, "-Wl,-mllvm,-O"+ltoNum)
				}
			}
		}
		args = appendSanitizersAndPGO(args, cfg)
	}

	args = appendLinkerKeyValues(args, directLD, "-u", cfg.KeepSymbols)
	args = appendLinkerKeyValues(args, directLD, "-rpath", cfg.RPaths)
	args = appendUnixInputsAndLibs(args, cfg, directLD && crt != CRTNone)
	for _, fw := range dedupeStrings(cfg.Frameworks) {
		args = append(args, "-framework", fw)
	}
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, directLD, false)
	args = appendExtraFlags(args, cfg.ExtraFlags, directLD)
	args = appendExtraFlags(args, cfg.ExtLDFlags, directLD)
	plan := newDirectPlan(tool, args, outIdx, "")
	plan.ltoObjArgPos = ltoObjIdx
	plan.ltoObjArgPrefix = ltoObjPrefix
	return plan
}

func planLinux(cfg Config, tools toolchain.NativeToolchain, crt CRTMode) *Plan {
	extLD := strings.TrimSpace(cfg.ExtLD)
	effLinker := tools.Linker
	if extLD != "" && isDirectLinkerTool(extLD) {
		effLinker = extLD
	}
	isLLD := isLLDLinker(effLinker)
	isMold := isMoldLinker(effLinker)
	directLD := isLinuxDirectLD(cfg)
	args := make([]string, 0, 24+len(cfg.Inputs)+len(cfg.Libs)+len(cfg.ExtLDFlags))

	var tool string
	usesLLD := directLD && isLLD
	usesMold := directLD && isMold
	if directLD {
		tool = normalizeDirectLinker(effLinker, platformLinux)
		if emul := elfEmulation(cfg.Target); emul != "" && !hasEmulationFlag(cfg.Target.LDFlags) && !hasEmulationFlag(cfg.ExtraFlags) && !hasEmulationFlag(cfg.ExtLDFlags) {
			args = append(args, "-m", emul)
		}
	} else {
		if extLD != "" && !isDirectLinkerTool(extLD) {
			tool = extLD
		} else {
			tool = cmp.Or(tools.Clang, "clang")
		}
		if triple := effectiveTriple(cfg.Target); triple != "" && isClangDriver(tool) {
			args = append(args, "--target="+triple)
		}
	}
	if tools.SDKPath != "" {
		args = append(args, "--sysroot="+tools.SDKPath)
	}
	if !directLD {
		switch {
		case effLinker == "":
			// Use the driver's default linker instead of assuming lld is installed.
		case effLinker == "lld" || effLinker == "ld.lld":
			usesLLD = true
			args = append(args, "-fuse-ld=lld")
		case isLLD:
			usesLLD = true
			args = append(args, "-fuse-ld="+normalizeDirectLinker(effLinker, platformLinux))
		case effLinker == "mold" || effLinker == "ld.mold":
			usesMold = true
			args = append(args, "-fuse-ld=mold")
		case isMold:
			usesMold = true
			args = append(args, "-fuse-ld="+effLinker)
		default:
			args = append(args, "-fuse-ld="+effLinker)
		}
	}

	args = append(args, "-o")
	outIdx := len(args)
	args = append(args, cfg.Output)
	if !directLD && crt == CRTNone && !hasUnixNoStdlibFlag(cfg) {
		args = append(args, "-nostdlib")
	}
	if isSharedMode(cfg.BuildMode) {
		args = append(args, "-shared")
		args = appendLinkerKeyValues(args, directLD, "-soname", []string{filepath.Base(cfg.Output)})
	}

	ldFlag := func(f string) string {
		if directLD {
			return f
		}
		return "-Wl," + f
	}
	args = append(args, ldFlag("--gc-sections"))
	if (usesLLD || usesMold) && !cfg.FastLink {
		args = append(args, ldFlag("--icf=safe"))
	}
	if directLD {
		if isLLD && cfg.LTOMode != LTOOff {
			if ltoNum := ltoOptLevelNum(cfg.OptLevel); ltoNum != "" {
				args = append(args, "--lto-O"+ltoNum)
			}
		}
		if isLLD && cfg.LTOMode == LTOThin && cfg.LTOCacheDir != "" {
			args = append(args, "--thinlto-cache-dir="+cfg.LTOCacheDir)
		}
	} else {
		cachePrefix := ""
		if usesLLD {
			cachePrefix = "-Wl,--thinlto-cache-dir="
		}
		args = appendClangLTO(args, cfg, cachePrefix)
		args = appendSanitizersAndPGO(args, cfg)
	}
	if cfg.ExportDynamic {
		args = append(args, ldFlag("--export-dynamic"))
	}
	args = appendStripFlags(args, cfg, ldFlag("-S"), ldFlag("-s"), ldFlag("-x"), false)
	if cfg.CompressDWARF && (!cfg.Strip || cfg.PreserveDebug) && !cfg.StripDebug && !hasCompressDebugFlag(cfg) {
		args = append(args, ldFlag("--compress-debug-sections=zlib"))
	}
	if script := cmp.Or(cfg.LinkerScript, cfg.Target.LinkerScript); script != "" {
		args = appendLinkerKeyValues(args, directLD, "-T", []string{script})
	}
	args = appendLinkerKeyValues(args, directLD, "-u", cfg.KeepSymbols)
	if crt != CRTNone && !cfg.NoDefaultLibs && !hasUnixNoStdlibFlag(cfg) && hasLinuxStaticLinkFlag(cfg) && cfg.HasCInterop {
		// Static libc/libpthread archives extract members lazily; pull the
		// full pthread worker attribute set before inputs/archives on both
		// clang-driver and direct-LD paths so static CGo workers never fall
		// back to raw clone(2) or undersized libc default stacks.
		args = appendLinkerKeyValues(args, directLD, "-u", linuxStaticCGoPthreadSyms)
	}
	args = appendLinkerKeyValues(args, directLD, "-rpath", cfg.RPaths)
	args = appendUnixInputsAndLibs(args, cfg, false)
	args = appendTargetLDFlags(args, cfg.Target.LDFlags, directLD, true)
	args = appendExtraFlags(args, cfg.ExtraFlags, directLD)
	args = appendExtraFlags(args, cfg.ExtLDFlags, directLD)
	if !directLD && crt != CRTNone && !cfg.NoDefaultLibs && !hasUnixNoStdlibFlag(cfg) {
		if hasLinuxStaticLinkFlag(cfg) {
			args = append(args, "-Wl,--as-needed", "-lm", "-lpthread", "-Wl,--no-as-needed")
		} else {
			// Pass -lpthread under --no-as-needed so glibc < 2.34 (where
			// pthread_create lives in libpthread.so rather than libc.so) still
			// resolves weak runtime pthread symbols even without user -lpthread.
			// On glibc >= 2.34 and musl, libpthread is an empty stub archive and
			// introduces no extra DT_NEEDED entry.
			args = append(args, "-Wl,--no-as-needed", "-lpthread", "-Wl,--as-needed", "-lm", "-Wl,--no-as-needed")
		}
	}
	return newDirectPlan(tool, args, outIdx, "")
}

var linuxStaticCGoPthreadSyms = []string{
	"pthread_create",
	"pthread_detach",
	"pthread_attr_init",
	"pthread_attr_setstacksize",
	"pthread_attr_setdetachstate",
	"pthread_attr_destroy",
}

func hasLinuxStaticLinkFlag(cfg Config) bool {
	isStatic := func(tok string) bool {
		return tok == "-static" || tok == "--static" || tok == "-static-pie"
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, isStatic) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, isStatic) || forEachFlagToken(cfg.ExtLDFlags, isStatic)
}

func hasCompressDebugFlag(cfg Config) bool {
	isCompress := func(tok string) bool {
		return tok == "--compress-debug-sections" || strings.HasPrefix(tok, "--compress-debug-sections=")
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, isCompress) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, isCompress) || forEachFlagToken(cfg.ExtLDFlags, isCompress)
}

func hasDarwinFlag(cfg Config, name string) bool {
	match := func(tok string) bool {
		return tok == name || strings.HasPrefix(tok, name+"=")
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, match) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, match) || forEachFlagToken(cfg.ExtLDFlags, match)
}

func appendStripFlags(args []string, cfg Config, debugFlag, allFlag, keepDebugStripFlag string, stripNeedsBoth bool) []string {
	if cfg.Strip {
		if cfg.PreserveDebug {
			if keepDebugStripFlag != "" {
				return append(args, keepDebugStripFlag)
			}
			return args
		}
		if stripNeedsBoth {
			return append(args, debugFlag, allFlag)
		}
		return append(args, allFlag)
	}
	if cfg.StripDebug && !cfg.PreserveDebug {
		return append(args, debugFlag)
	}
	return args
}

func appendClangLTO(args []string, cfg Config, cacheFlagPrefix string) []string {
	switch cfg.LTOMode {
	case LTOThin:
		args = append(args, "-flto=thin")
		if optFlag := clangLTOOptFlag(cfg.OptLevel); optFlag != "" {
			args = append(args, optFlag)
		}
		if cfg.LTOCacheDir != "" && cacheFlagPrefix != "" {
			args = append(args, cacheFlagPrefix+cfg.LTOCacheDir)
		}
	case LTOFull:
		args = append(args, "-flto=full")
		if optFlag := clangLTOOptFlag(cfg.OptLevel); optFlag != "" {
			args = append(args, optFlag)
		}
	}
	if cfg.DisableShrinkWrap && cfg.LTOMode != LTOOff && cfg.Target != nil && cfg.Target.IsDarwin() {
		args = append(args, "-Wl,-mllvm,-enable-shrink-wrap=false")
	}
	return args
}

func clangLTOOptFlag(optLevel string) string {
	switch strings.TrimPrefix(strings.TrimSpace(optLevel), "-") {
	case "O0", "O1", "O2", "O3", "Os", "Oz":
		return "-" + strings.TrimPrefix(strings.TrimSpace(optLevel), "-")
	default:
		return ""
	}
}

func ltoOptLevelNum(optLevel string) string {
	switch strings.TrimPrefix(strings.TrimSpace(optLevel), "-") {
	case "O0":
		return "0"
	case "O1":
		return "1"
	case "O2", "Os", "Oz":
		return "2"
	case "O3":
		return "3"
	default:
		return ""
	}
}

func appendSanitizersAndPGO(args []string, cfg Config) []string {
	if cfg.Race {
		args = append(args, "-fsanitize=thread")
	}
	if cfg.ASan {
		args = append(args, "-fsanitize=address")
	}
	if cfg.MSan {
		args = append(args, "-fsanitize=memory")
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
			args = appendDirectLinkerFlag(args, f)
			continue
		}
		switch f {
		case "-T", "-framework":
			args = append(args, f)
			if i+1 < len(flags) {
				i++
				args = append(args, flags[i])
			}
		case "-z", "-u", "-Map", "-rpath", "-soname", "-m", "--defsym", "--script":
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

// appendExtraFlags appends caller ExtraFlags, unwrapping "-Wl,a,b" wrappers
// when invoking a linker directly instead of through a compiler driver.
func appendExtraFlags(args, flags []string, direct bool) []string {
	if !direct {
		return append(args, flags...)
	}
	for _, f := range flags {
		if f == "" {
			continue
		}
		args = appendDirectLinkerFlag(args, f)
	}
	return args
}

func appendDirectLinkerFlag(args []string, f string) []string {
	if rest, ok := strings.CutPrefix(f, "-Wl,"); ok {
		for _, part := range strings.Split(rest, ",") {
			if part != "" {
				args = append(args, part)
			}
		}
		return args
	}
	if f == "-pthread" {
		return append(args, "-lpthread")
	}
	return append(args, f)
}

func isClangDriverFlag(f string) bool {
	if !strings.HasPrefix(f, "-") {
		return true
	}
	switch f {
	case "-nostdlib", "-nodefaultlibs", "-nostartfiles", "-static", "--static", "-static-pie", "-shared",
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

func toolBaseName(name string) string {
	idx := strings.LastIndexAny(name, `/\`)
	if idx >= 0 {
		return name[idx+1:]
	}
	return name
}

func normalizeDirectLinker(name string, plat platformFamily) string {
	hasDir := strings.ContainsAny(name, `/\`)
	ext := ""
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".exe") {
		ext = name[len(name)-4:]
	}
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")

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
			if strings.ContainsRune(name, '\\') {
				idx := strings.LastIndexAny(name, `/\`)
				return name[:idx+1] + flavor + ext
			}
			return path.Join(path.Dir(name), flavor+ext)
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

func isSharedMode(m BuildMode) bool { return m == BuildModeCShared || m == BuildModePlugin }

func isLLDLinker(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")
	return base == "lld" || base == "ld.lld" || strings.HasPrefix(base, "ld.lld-")
}

func isDarwinLLDLinker(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")
	return base == "ld64.lld" || strings.HasPrefix(base, "ld64.lld-")
}

func isMoldLinker(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")
	return base == "mold" || base == "ld.mold" ||
		strings.HasPrefix(base, "mold-") || strings.HasPrefix(base, "ld.mold-")
}

func isDirectLinkerTool(name string) bool {
	if name == "" {
		return false
	}
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")
	switch base {
	case "ld", "ld64", "ld64.lld", "lld", "ld.lld", "ld.bfd", "ld.gold", "mold", "ld.mold", "lld-link", "wasm-ld":
		return true
	}
	return strings.HasPrefix(base, "ld.lld-") || strings.HasPrefix(base, "mold-") ||
		strings.HasPrefix(base, "ld.mold-") || strings.HasPrefix(base, "ld64.lld-") ||
		strings.HasPrefix(base, "lld-link-") || strings.HasPrefix(base, "wasm-ld-")
}

func isClangDriver(name string) bool {
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")
	return base == "clang" || base == "clang++" ||
		strings.HasPrefix(base, "clang-") || strings.HasPrefix(base, "esp-clang") || strings.HasSuffix(base, "-clang")
}

func isArchiverTool(name string) bool {
	if name == "" {
		return false
	}
	base := strings.TrimSuffix(strings.ToLower(toolBaseName(name)), ".exe")
	return base == "ar" || base == "llvm-ar" || strings.HasPrefix(base, "llvm-ar-") || strings.HasSuffix(base, "-ar")
}

func formatUnixLib(lib string) string {
	if lib == "" || strings.HasPrefix(lib, "-") || strings.ContainsAny(lib, `/\`) {
		return lib
	}
	return "-l" + lib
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
