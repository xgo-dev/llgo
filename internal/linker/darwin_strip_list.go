package linker

import (
	"strconv"
	"strings"
)

const darwinNonGlobalStripPlaceholder = "\x00llgo-darwin-non-global-strip-list"

// darwinNonGlobalStripList names compiler-internal non-global Mach-O metadata
// symbols stripped on default (unstripped) Darwin links via ld64's
// -non_global_symbols_strip_list. All Go function symbols (including thunks,
// eq/hash helpers, and promoted wrappers), user globals, runtime probes
// (_runtime.rtLocalSymProbeAnchor), and deduplicated GC masks (_rtti.gcdata.*)
// remain intact for nm, Instruments, dsymutil, and profilers.
const darwinNonGlobalStripList = "" +
	"_$ls$*\n" +
	"_$lp$*\n" +
	"_$le$*\n" +
	"_$lc$*\n" +
	"_$lcp$*\n" +
	"_rtti.type.*\n" +
	"_rtti.name.*\n" +
	"_rtti.mname.*\n" +
	"_rtti.eqval.*\n" +
	"_rtti.hashval.*\n" +
	"_rtti.itab.*\n" +
	"*$fval\n" +
	"GCC_except_table*\n" +
	"_OUTLINED_FUNCTION_*\n" +
	"*.$static.*\n" +
	"*.$str.*\n" +
	"*.$strdata\n" +
	"*.$slicedata\n" +
	"*.$lit.*\n" +
	"*.$mapk.*\n" +
	"*.$mapv.*\n" +
	"*.$cbox.*\n" +
	"*.$zerobase\n" +
	"*.$gcRoots\n" +
	"*.$gcRootNode\n" +
	"*.$gcMask.*\n" +
	"*.$gcCoroBitmaps\n" +
	"*.$*gcCoroNode\n" +
	"*.$itabCache.*\n" +
	"*.$typelinks\n" +
	"*.$typelinkNode\n" +
	"*..inittask\n"

func hasDarwinNonGlobalStripFlag(cfg Config) bool {
	isStripList := func(tok string) bool {
		return tok == "-non_global_symbols_strip_list" ||
			tok == "-non_global_symbols_no_strip_list" ||
			strings.HasPrefix(tok, "-non_global_symbols_strip_list=") ||
			strings.HasPrefix(tok, "-non_global_symbols_no_strip_list=")
	}
	if cfg.Target != nil && forEachFlagToken(cfg.Target.LDFlags, isStripList) {
		return true
	}
	return forEachFlagToken(cfg.ExtraFlags, isStripList) || forEachFlagToken(cfg.ExtLDFlags, isStripList)
}

func appendDarwinNonGlobalStripArgs(args []string, cfg Config, directLD bool) ([]string, int, string) {
	if cfg.Strip || hasDarwinNonGlobalStripFlag(cfg) {
		return args, 0, ""
	}
	if directLD {
		args = append(args, "-non_global_symbols_strip_list", darwinNonGlobalStripPlaceholder)
		return args, len(args), ""
	}
	const prefix = "-Wl,-non_global_symbols_strip_list,"
	args = append(args, prefix+darwinNonGlobalStripPlaceholder)
	return args, len(args), prefix
}

func darwinSupportsFixupChains(platform, minVer, arch string) bool {
	majorStr, _, _ := strings.Cut(minVer, ".")
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return false
	}
	switch platform {
	case "macos":
		return (arch == "arm64" && major >= 11) || major >= 12
	case "ios", "ios-simulator":
		return major >= 15
	default:
		return false
	}
}

func hasDarwinFixupChainsFlag(flagSets ...[]string) bool {
	for _, set := range flagSets {
		for _, f := range set {
			if strings.Contains(f, "fixup_chains") {
				return true
			}
		}
	}
	return false
}
