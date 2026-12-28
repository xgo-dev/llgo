package build

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

type overlayJSON struct {
	Replace map[string]string `json:"Replace"`
}

// ValidateModMode validates a Go -mod flag value.
func ValidateModMode(mode string) error {
	switch strings.TrimSpace(mode) {
	case "", "readonly", "vendor", "mod":
		return nil
	default:
		return fmt.Errorf("build: invalid -mod=%q (expected readonly, vendor, or mod)", mode)
	}
}

// LoadOverlayFile parses a Go `-overlay` JSON file (`{"Replace": {"old": "new"}}`)
// and materializes its file replacements into an overlay map keyed by cleaned
// absolute path. Empty replacement values map to nil bytes (marking the file
// deleted, matching Go's -overlay contract).
func LoadOverlayFile(dir, overlayFile string) (map[string][]byte, error) {
	overlayFile = strings.TrimSpace(overlayFile)
	if overlayFile == "" {
		return nil, nil
	}
	baseDir := strings.TrimSpace(dir)
	if baseDir == "" {
		var err error
		baseDir, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("build: resolve working dir for overlay: %w", err)
		}
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("build: resolve working dir %q: %w", baseDir, err)
	}
	ovPath := overlayFile
	if !filepath.IsAbs(ovPath) {
		ovPath = filepath.Join(absBase, ovPath)
	}
	ovPath = filepath.Clean(ovPath)

	raw, err := os.ReadFile(ovPath)
	if err != nil {
		return nil, fmt.Errorf("build: read overlay file %q: %w", overlayFile, err)
	}
	var spec overlayJSON
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return nil, fmt.Errorf("build: parse overlay file %q: %w", overlayFile, err)
	}
	if len(spec.Replace) == 0 {
		return nil, nil
	}

	out := make(map[string][]byte, len(spec.Replace))
	for oldPath, newPath := range spec.Replace {
		if strings.TrimSpace(oldPath) == "" {
			return nil, fmt.Errorf("build: overlay file %q contains empty source path", overlayFile)
		}
		absOld := oldPath
		if !filepath.IsAbs(absOld) {
			absOld = filepath.Join(absBase, absOld)
		}
		absOld = filepath.Clean(absOld)
		if newPath == "" {
			out[absOld] = nil
			continue
		}
		absNew := newPath
		if !filepath.IsAbs(absNew) {
			absNew = filepath.Join(absBase, absNew)
		}
		absNew = filepath.Clean(absNew)
		data, err := os.ReadFile(absNew)
		if err != nil {
			return nil, fmt.Errorf("build: read overlay target %q for %q: %w", newPath, oldPath, err)
		}
		out[absOld] = data
	}
	return out, nil
}

// MergeOverlay returns a new map combining base with override (override wins).
func MergeOverlay(base, override map[string][]byte) map[string][]byte {
	if len(base) == 0 {
		return override
	}
	if len(override) == 0 {
		return base
	}
	out := make(map[string][]byte, len(base)+len(override))
	maps.Copy(out, base)
	maps.Copy(out, override)
	return out
}

// ParseGCFlagsLang extracts and validates the last `-lang=go1.XX` / `-lang go1.XX`
// setting from `-gcflags` entries (stripping any optional `<pattern>=` prefix).
func ParseGCFlagsLang(entries []string) (string, error) {
	lang := ""
	for _, entry := range entries {
		payload := strings.TrimSpace(entry)
		if payload == "" {
			continue
		}
		if eq := strings.IndexByte(payload, '='); eq > 0 && !strings.HasPrefix(payload, "-") {
			prefix := payload[:eq]
			if !strings.ContainsAny(prefix, " \t") {
				payload = strings.TrimSpace(payload[eq+1:])
			}
		}
		tokens, err := SplitFlagString(payload)
		if err != nil {
			return "", fmt.Errorf("build: invalid -gcflags %q: %w", entry, err)
		}
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			if !strings.HasPrefix(tok, "-") || tok == "-" {
				continue
			}
			trimmed := strings.TrimPrefix(tok, "-")
			trimmed = strings.TrimPrefix(trimmed, "-")
			name, val, hasEq := strings.Cut(trimmed, "=")
			if name != "lang" {
				continue
			}
			if !hasEq {
				if i+1 >= len(tokens) {
					return "", errors.New("build: -gcflags -lang missing argument")
				}
				i++
				val = tokens[i]
			}
			val = strings.TrimSpace(val)
			if !version.IsValid(val) {
				return "", fmt.Errorf("build: invalid -gcflags -lang value %q (expected go1.XX)", val)
			}
			lang = val
		}
	}
	return lang, nil
}

// ParseGCFlagsConverthash reports whether the last global `-gcflags` entry
// enables saturating float-to-integer conversions via `-d=converthash=<pattern>`
// (matching Go's internal/bisect global-enable patterns such as `qy` or `y`).
func ParseGCFlagsConverthash(entries []string) bool {
	enabled := false
	hasSetting := false
	for _, entry := range entries {
		payload := strings.TrimSpace(entry)
		if payload == "" {
			continue
		}
		if eq := strings.IndexByte(payload, '='); eq > 0 && !strings.HasPrefix(payload, "-") {
			prefix := payload[:eq]
			if !strings.ContainsAny(prefix, " \t") {
				if prefix != "all" {
					continue
				}
				payload = strings.TrimSpace(payload[eq+1:])
			}
		}
		tokens, err := SplitFlagString(payload)
		if err != nil {
			continue
		}
		for i := 0; i < len(tokens); i++ {
			tok := tokens[i]
			if !strings.HasPrefix(tok, "-") || tok == "-" {
				continue
			}
			trimmed := strings.TrimPrefix(tok, "-")
			trimmed = strings.TrimPrefix(trimmed, "-")
			name, val, hasEq := strings.Cut(trimmed, "=")
			if name != "d" {
				continue
			}
			if !hasEq {
				if i+1 >= len(tokens) {
					break
				}
				i++
				val = tokens[i]
			}
			for _, setting := range strings.Split(val, ",") {
				k, v, ok := strings.Cut(strings.TrimSpace(setting), "=")
				if k != "converthash" {
					continue
				}
				if !ok {
					v = "1"
				}
				enabled = bisectPatternAlwaysEnabled(strings.TrimSpace(v))
				hasSetting = true
			}
		}
	}
	if !hasSetting {
		return false
	}
	return enabled
}

func bisectPatternAlwaysEnabled(pattern string) bool {
	if strings.HasPrefix(pattern, "q") {
		pattern = pattern[1:]
	}
	for strings.HasPrefix(pattern, "v") {
		pattern = pattern[1:]
	}
	enable := true
	for strings.HasPrefix(pattern, "!") {
		enable = !enable
		pattern = pattern[1:]
	}
	if pattern == "n" {
		enable = !enable
		pattern = "y"
	}
	return enable && pattern == "y"
}
