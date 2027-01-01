package dag

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// baremetalLibc carries the libc/rtlib build products that
// internal/crosscompile produces for a bare-metal target: header include
// flags for native C sources (CFlags) and the archive link flags for the
// final link (LDFlags).
type baremetalLibc struct {
	CFlags  []string
	LDFlags []string
}

// resolveBaremetalLibc compiles (or reuses from the crosscompile cache) the
// target's libc and runtime libraries and returns the flags that must reach
// native C compilation and the final link. Only bare-metal targets that
// declare a libc or rtlib need it; everything else returns zero flags
// without touching the crosscompile cache.
//
// Without this wiring internal/crosscompile is a manager with no consumer:
// newlib's crt0/libc and compiler-rt never reach the link line (the link
// fails with "undefined symbol: _start") and native C units cannot find
// libc headers (<sys/types.h>).
func resolveBaremetalLibc(spec *target.Spec, cfg build.Config, nativeTC *toolchain.NativeToolchain) (baremetalLibc, error) {
	if spec == nil || !spec.IsBareMetal() {
		return baremetalLibc{}, nil
	}
	if strings.TrimSpace(spec.Libc) == "" && strings.TrimSpace(spec.RTLib) == "" {
		return baremetalLibc{}, nil
	}
	if cfg.CRTMode == build.CRTNone {
		// Explicit freestanding opt-out (-crt=none / LLGO_CRT=none): the link
		// must stay libc-free even when the target declares a libc.
		return baremetalLibc{}, nil
	}
	lto, err := crosscompile.ParseLTOMode(cfg.LTO)
	if err != nil {
		return baremetalLibc{}, err
	}
	envCfg := crosscompile.EnvConfig{CacheDir: strings.TrimSpace(cfg.CacheDir)}
	opts := crosscompile.BareMetalLibOptions{
		OptLevel: toCrosscompileOptLevel(cfg.OptLevel),
		LTO:      lto,
	}
	if nativeTC != nil {
		opts.ClangPath = nativeTC.EspClang
		if opts.ClangPath == "" {
			opts.ClangPath = nativeTC.Clang
		}
		opts.LinkerPath = nativeTC.Linker
	}
	libs, err := crosscompile.ResolveBareMetalLibs(envCfg, spec, opts)
	if err != nil {
		return baremetalLibc{}, fmt.Errorf("dag: crosscompile libc/rtlib for target %s: %w", spec.Name, err)
	}
	return baremetalLibc{
		CFlags:  libcIncludeFlags(libs.CFlags),
		LDFlags: libcLinkFlags(libs.LDFlags),
	}, nil
}

// libcIncludeFlags keeps only the header search flags from the crosscompile
// export. The export's CFLAGS also repeat --target and the target's own
// CFlags, which buildNativeUnitClangArgs already emits; forwarding them again
// would only duplicate flags.
func libcIncludeFlags(flags []string) []string {
	var out []string
	for _, f := range flags {
		switch {
		case strings.HasPrefix(f, "-I"),
			strings.HasPrefix(f, "-isystem"),
			strings.HasPrefix(f, "-idirafter"):
			out = append(out, f)
		}
	}
	return out
}

// libcLinkFlags reduces the crosscompile export's LDFLAGS to the flags that
// link the libc/rtlib archives: -nostdlib, -L<dir> and -l<name>. The export
// also carries clang-driver and target flags (--icf=none, -mllvm -mcpu=...,
// -T script, the target's own LDFlags) that internal/linker already
// synthesizes from the target spec: planEmbedded adds the linker script, the
// Xtensa CPU flags and cfg.Target.LDFlags. Forwarding those would duplicate
// them (passing -T twice redefines the memory regions).
func libcLinkFlags(exportLDFlags []string) []string {
	var out []string
	for i := 0; i < len(exportLDFlags); i++ {
		f := exportLDFlags[i]
		switch {
		case f == "-nostdlib":
			out = append(out, f)
		case strings.HasPrefix(f, "-L") && len(f) > 2:
			out = append(out, f)
		case f == "-L" && i+1 < len(exportLDFlags):
			out = append(out, f, exportLDFlags[i+1])
			i++
		case strings.HasPrefix(f, "-l") && len(f) > 2:
			out = append(out, f)
		}
	}
	return out
}

func toCrosscompileOptLevel(l build.OptLevel) crosscompile.OptLevel {
	switch l {
	case build.OptO0:
		return crosscompile.OptO0
	case build.OptO1:
		return crosscompile.OptO1
	case build.OptO2:
		return crosscompile.OptO2
	case build.OptO3:
		return crosscompile.OptO3
	case build.OptOs:
		return crosscompile.OptOs
	case build.OptOz:
		return crosscompile.OptOz
	default:
		return crosscompile.OptDefault
	}
}
