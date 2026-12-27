package build

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// DebugArtifactMode controls where debugger-owned DWARF metadata is packaged.
type DebugArtifactMode uint8

const (
	// DebugArtifactDefault derives DWARF packaging from target/mode defaults and -ldflags.
	DebugArtifactDefault DebugArtifactMode = iota
	// DebugArtifactEmbedded retains DWARF inside the primary output artifact.
	DebugArtifactEmbedded
	// DebugArtifactExternal writes debugger-owned DWARF to an adjacent sidecar.
	DebugArtifactExternal
	// DebugArtifactHost keeps a full host-side debug executable while derived images are stripped.
	DebugArtifactHost
	// DebugArtifactNone omits DWARF metadata (equivalent to -ldflags=-w).
	DebugArtifactNone
)

var debugArtifactModeNames = [...]string{"default", "embedded", "external", "host", "none"}

func (m DebugArtifactMode) String() string {
	if int(m) < len(debugArtifactModeNames) {
		return debugArtifactModeNames[m]
	}
	return fmt.Sprintf("DebugArtifactMode(%d)", uint8(m))
}

// Valid reports whether m is a recognized DebugArtifactMode constant.
func (m DebugArtifactMode) Valid() bool {
	return m <= DebugArtifactNone
}

// ParseDebugArtifactMode parses a textual -debug-artifact value
// ("", "embedded", "external", "host", "none").
func ParseDebugArtifactMode(s string) (DebugArtifactMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return DebugArtifactDefault, nil
	case "embedded":
		return DebugArtifactEmbedded, nil
	case "external":
		return DebugArtifactExternal, nil
	case "host":
		return DebugArtifactHost, nil
	case "none":
		return DebugArtifactNone, nil
	default:
		return DebugArtifactDefault, fmt.Errorf("invalid debug artifact mode %q (valid: embedded, external, host, none)", s)
	}
}

// ValidateDebugArtifactConfig validates da against spec, mode, ldSpec, and isIR.
func ValidateDebugArtifactConfig(spec *target.Spec, mode BuildMode, da DebugArtifactMode, ldSpec LDFlagsSpec, isIR bool) error {
	if !da.Valid() {
		return fmt.Errorf("build: invalid debug artifact mode %d", uint8(da))
	}
	if da == DebugArtifactDefault {
		return nil
	}
	isWasm := spec != nil && spec.IsWasm()
	switch da {
	case DebugArtifactNone:
		if ldSpec.ExplicitPreserveDebug() {
			return fmt.Errorf("build: -debug-artifact=none conflicts with -ldflags=-w=false")
		}
	case DebugArtifactExternal:
		if isIR || mode != ModeExe {
			return fmt.Errorf("build: -debug-artifact=external requires an executable build")
		}
		if ldSpec.EffectiveStripDebug() {
			return fmt.Errorf("build: -debug-artifact=external conflicts with -ldflags=-w/-s")
		}
		if spec != nil && !isWasm && !spec.IsDarwin() && !spec.IsLinux() && !spec.IsWindows() {
			return fmt.Errorf("build: -debug-artifact=external is not supported for target %q", spec.Name)
		}
	case DebugArtifactHost:
		if isIR || mode != ModeExe {
			return fmt.Errorf("build: -debug-artifact=host requires an executable build")
		}
		if isWasm {
			return fmt.Errorf("build: -debug-artifact=host requires a non-WebAssembly target")
		}
		if ldSpec.EffectiveStripDebug() {
			return fmt.Errorf("build: -debug-artifact=host conflicts with -ldflags=-w/-s")
		}
	case DebugArtifactEmbedded:
		if isIR {
			return fmt.Errorf("build: -debug-artifact=embedded is not supported in IR mode")
		}
		if ldSpec.EffectiveStripDebug() {
			return fmt.Errorf("build: -debug-artifact=embedded conflicts with -ldflags=-w/-s")
		}
	}
	return nil
}

// EffectiveOmitDWARFWithArtifact extends EffectiveOmitDWARF with explicit
// -debug-artifact mode precedence.
func EffectiveOmitDWARFWithArtifact(spec *target.Spec, mode BuildMode, isIR, debugInfo bool, ldSpec LDFlagsSpec, da DebugArtifactMode) bool {
	switch da {
	case DebugArtifactNone:
		return true
	case DebugArtifactEmbedded, DebugArtifactExternal, DebugArtifactHost:
		return false
	default:
		return EffectiveOmitDWARF(spec, mode, isIR, debugInfo, ldSpec)
	}
}
