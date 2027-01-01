package target

import (
	"fmt"
	"strings"
)

// ParseGOARM64Features translates a Go GOARM64 environment value (such as
// "v8.0", "v8.0,lse", "v8.0,crypto", "v8.2", or "v9.0") into canonical LLVM
// AArch64 target feature flags. An empty string returns ("", nil).
func ParseGOARM64Features(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	parts := strings.Split(raw, ",")
	ver := strings.TrimSpace(parts[0])
	if len(ver) != 4 || ver[0] != 'v' || ver[2] != '.' {
		return "", fmt.Errorf("target: invalid GOARM64 %q (expected v8.0..v8.9 or v9.0..v9.5 with optional ,lse/,crypto)", raw)
	}
	major := int(ver[1] - '0')
	minor := int(ver[3] - '0')
	valid := (major == 8 && minor >= 0 && minor <= 9) || (major == 9 && minor >= 0 && minor <= 5)
	if !valid {
		return "", fmt.Errorf("target: unsupported GOARM64 version %q", raw)
	}

	hasLSE := major > 8 || minor >= 1
	hasCrypto := false
	seenMod := make(map[string]bool, 2)
	for _, mod := range parts[1:] {
		m := strings.TrimSpace(mod)
		if m == "" || seenMod[m] {
			return "", fmt.Errorf("target: invalid GOARM64 modifier %q in %q", mod, raw)
		}
		seenMod[m] = true
		switch m {
		case "lse":
			hasLSE = true
		case "crypto":
			hasCrypto = true
		default:
			return "", fmt.Errorf("target: unsupported GOARM64 modifier %q in %q", mod, raw)
		}
	}

	feats := make([]string, 0, 4)
	if major == 8 && minor == 0 {
		if hasLSE {
			feats = append(feats, "+lse")
		} else {
			// Explicitly disable LSE so Darwin's default apple-m1 CPU does not
			// emit ARMv8.1 LSE instructions when GOARM64=v8.0 is requested.
			feats = append(feats, "-lse")
		}
	} else {
		feats = append(feats, fmt.Sprintf("+v%d.%da", major, minor))
		if hasLSE {
			feats = append(feats, "+lse")
		}
	}
	if hasCrypto {
		feats = append(feats, "+aes", "+sha2")
	}
	return strings.Join(feats, ","), nil
}

// MergeFeatures combines comma-separated LLVM target feature strings in order,
// omitting empty entries so later overrides take precedence in LLVM.
func MergeFeatures(lists ...string) string {
	var out []string
	for _, list := range lists {
		for _, tok := range strings.Split(list, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				out = append(out, t)
			}
		}
	}
	return strings.Join(out, ",")
}

// ApplyGOARM64 applies a GOARM64 environment value to an AArch64 non-bare-metal
// target Spec, preserving any existing features and letting later explicit
// -features/-mattr overrides take precedence.
func ApplyGOARM64(spec *Spec, raw string) error {
	raw = strings.TrimSpace(raw)
	if spec == nil || raw == "" || spec.IsBareMetal() {
		return nil
	}
	isArm64 := strings.EqualFold(spec.GOARCH, "arm64") || strings.EqualFold(spec.GOARCH, "aarch64") || spec.Caps().Has(CapAArch64)
	if !isArm64 {
		return nil
	}
	feats, err := ParseGOARM64Features(raw)
	if err != nil {
		return err
	}
	spec.Features = MergeFeatures(spec.Features, feats)
	return nil
}
