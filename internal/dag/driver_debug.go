package dag

import (
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

func effectiveBuildDebugInfoWithArtifact(spec *target.Spec, cfg build.Config, ldSpec build.LDFlagsSpec, isIR bool) bool {
	return !build.EffectiveOmitDWARFWithArtifact(spec, cfg.Mode, isIR, cfg.DebugInfo, ldSpec, cfg.DebugArtifact)
}

func isNamedTargetSpec(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	name := strings.TrimSpace(spec.Name)
	return name != "" && name != spec.GOOS+"/"+spec.GOARCH
}

// effectiveLinkCompressDWARF reports whether the Linux ELF linker should emit
// compressed zlib DWARF sections (--compress-debug-sections=zlib).
// Explicit -ldflags=-compressdwarf=false disables compression; explicit
// -ldflags=-compressdwarf / -compressdwarf=true enables it on Linux ELF;
// omitted -compressdwarf defaults to true on native Linux ELF builds.
func effectiveLinkCompressDWARF(spec *target.Spec, cfg build.Config, effDbg bool) bool {
	if !effDbg || spec == nil || !spec.IsLinux() || spec.IsBareMetal() || cfg.Mode == build.ModeCArchive {
		return false
	}
	if cfg.CompressDWARFSet {
		return cfg.CompressDWARF
	}
	return !isNamedTargetSpec(spec)
}

func encodePCLNLoadPolicy(p build.PCLNLoadPolicy) uint32 {
	switch p {
	case build.PCLNLoadRequired:
		return 1
	case build.PCLNLoadBackground:
		return 2
	case build.PCLNLoadNone:
		return 3
	default:
		return 0
	}
}
