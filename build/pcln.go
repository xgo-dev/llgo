package build

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// PCLNMode controls how Go program counter and line metadata is packaged.
type PCLNMode uint8

const (
	// PCLNEmbedded keeps the metadata inside the executable. It is the default.
	PCLNEmbedded PCLNMode = iota
	// PCLNExternal writes the metadata to an optional <output>.pclntab sidecar.
	PCLNExternal
	// PCLNNone omits PCLN metadata and its runtime loading support.
	PCLNNone
)

var pclnModeNames = [...]string{"embedded", "external", "none"}

func (m PCLNMode) String() string {
	if int(m) < len(pclnModeNames) {
		return pclnModeNames[m]
	}
	return fmt.Sprintf("PCLNMode(%d)", uint8(m))
}

// Valid reports whether m is a recognized PCLNMode constant.
func (m PCLNMode) Valid() bool {
	return m <= PCLNNone
}

// ParsePCLNMode parses a textual -pclntab value ("", "embedded", "external", "none").
func ParsePCLNMode(s string) (PCLNMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "embedded":
		return PCLNEmbedded, nil
	case "external":
		return PCLNExternal, nil
	case "none":
		return PCLNNone, nil
	default:
		return PCLNEmbedded, fmt.Errorf("invalid pclntab mode %q (valid: embedded, external, none)", s)
	}
}

// PCLNLoadPolicy controls when a hosted Wasm executable loads its external
// .pclntab sidecar.
type PCLNLoadPolicy string

const (
	PCLNLoadLazy       PCLNLoadPolicy = ""
	PCLNLoadRequired   PCLNLoadPolicy = "required"
	PCLNLoadBackground PCLNLoadPolicy = "background"
	PCLNLoadNone       PCLNLoadPolicy = "none"
)

func (p PCLNLoadPolicy) String() string {
	if p == PCLNLoadLazy {
		return "lazy"
	}
	return string(p)
}

// StartsAtEntry reports whether p initiates external PCLN loading during startup.
func (p PCLNLoadPolicy) StartsAtEntry() bool {
	return p == PCLNLoadRequired || p == PCLNLoadBackground
}

// Valid reports whether p is a recognized PCLNLoadPolicy value.
func (p PCLNLoadPolicy) Valid() bool {
	switch p {
	case PCLNLoadLazy, PCLNLoadRequired, PCLNLoadBackground, PCLNLoadNone:
		return true
	default:
		return false
	}
}

// ParsePCLNLoadPolicy parses a textual -pclntab-load value
// ("", "lazy", "required", "background", "none").
func ParsePCLNLoadPolicy(s string) (PCLNLoadPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "lazy":
		return PCLNLoadLazy, nil
	case "required":
		return PCLNLoadRequired, nil
	case "background":
		return PCLNLoadBackground, nil
	case "none":
		return PCLNLoadNone, nil
	default:
		return PCLNLoadLazy, fmt.Errorf("invalid PCLN loading policy %q (valid: lazy, required, background, none)", s)
	}
}

func isNamedTarget(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	name := strings.TrimSpace(spec.Name)
	return name != "" && name != spec.GOOS+"/"+spec.GOARCH
}

func buildModeString(mode BuildMode) string {
	switch mode {
	case ModeExe:
		return "exe"
	case ModeCArchive:
		return "c-archive"
	case ModeCShared:
		return "c-shared"
	case ModePlugin:
		return "plugin"
	default:
		return fmt.Sprintf("BuildMode(%d)", uint8(mode))
	}
}

// ValidatePCLNConfig checks whether pclnMode, loadPolicy, and lto are valid
// for the selected target, build mode, and output kind (isIR is true for
// `llgo ir`).
func ValidatePCLNConfig(spec *target.Spec, mode BuildMode, pclnMode PCLNMode, loadPolicy PCLNLoadPolicy, lto string, isIR bool) error {
	if !pclnMode.Valid() {
		return fmt.Errorf("build: invalid PCLN mode %d", uint8(pclnMode))
	}
	switch loadPolicy {
	case PCLNLoadLazy:
	case PCLNLoadRequired, PCLNLoadBackground, PCLNLoadNone:
		if pclnMode != PCLNExternal {
			return fmt.Errorf("build: -pclntab-load=%s requires -pclntab=external", loadPolicy)
		}
	default:
		return fmt.Errorf("build: invalid PCLN loading policy %q", loadPolicy)
	}
	if pclnMode != PCLNExternal {
		return nil
	}
	if isIR {
		return fmt.Errorf("build: external PCLN metadata is not supported in IR mode")
	}
	if mode != ModeExe {
		return fmt.Errorf("build: external PCLN metadata is not supported for -buildmode=%s", buildModeString(mode))
	}
	switch ltoMode := strings.ToLower(strings.TrimSpace(lto)); ltoMode {
	case "", "off":
	default:
		return fmt.Errorf("build: external PCLN metadata is not supported with -lto=%s", ltoMode)
	}
	if spec == nil {
		return fmt.Errorf("build: external PCLN metadata requires a resolved target")
	}
	if spec.IsWasm() {
		switch spec.GOOS {
		case "wasip1", "js":
			return nil
		default:
			return fmt.Errorf("build: external PCLN metadata is not supported for Wasm target GOOS=%s", spec.GOOS)
		}
	}
	if spec.IsBareMetal() || spec.IsEmbedded() || isNamedTarget(spec) {
		return fmt.Errorf("build: external PCLN metadata is not supported for target %q", spec.Name)
	}
	switch spec.GOOS {
	case "darwin", "linux":
	default:
		return fmt.Errorf("build: external PCLN metadata is not supported for GOOS=%s", spec.GOOS)
	}
	switch spec.GOARCH {
	case "amd64", "arm64":
	default:
		return fmt.Errorf("build: external PCLN metadata is not supported for GOARCH=%s", spec.GOARCH)
	}
	return nil
}
