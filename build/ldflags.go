package build

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// LDFlagsSpec holds parsed Go-compatible `-ldflags` options shared by build,
// cmd/llgo, and internal/dag.
type LDFlagsSpec struct {
	StringOverrides  map[string]string
	Strip            bool
	StripDebug       bool
	StripDebugSet    bool
	CompressDWARF    bool
	CompressDWARFSet bool
	ExtLD            string
	ExtLDFlags       []string
	DirectExtra      []string
	Extra            []string
}

// EffectiveCompressDWARF reports whether DWARF compression is enabled
// (defaulting to true when -compressdwarf was not explicitly specified).
func (s LDFlagsSpec) EffectiveCompressDWARF() bool {
	if s.CompressDWARFSet {
		return s.CompressDWARF
	}
	return true
}

// EffectiveStripDebug reports whether -ldflags requests omitting DWARF debug
// information. Matching Go's cmd/link, -s implies -w unless -w was explicitly
// specified (so "-s -w=false" and "-w=false -s" both preserve DWARF).
func (s LDFlagsSpec) EffectiveStripDebug() bool {
	if s.StripDebugSet {
		return s.StripDebug
	}
	return s.Strip
}

// ExplicitPreserveDebug reports whether -ldflags explicitly requested
// preserving DWARF via -w=false.
func (s LDFlagsSpec) ExplicitPreserveDebug() bool {
	return s.StripDebugSet && !s.StripDebug
}

// EffectiveOmitDWARF reports whether DWARF debug metadata should be omitted for
// a build targeting spec in mode (or IR inspection when isIR is true), given
// explicit -g (debugInfo) and parsed -ldflags (ldSpec).
//
// Precedence:
//  1. Explicit -ldflags=-w / -ldflags=-w=false always wins (regardless of -s order).
//  2. Explicit -g preserves DWARF.
//  3. -ldflags=-s without explicit -w implies -w (omits DWARF).
//  4. Defaults when neither -g nor -s/-w was specified:
//     - IR mode (`llgo ir`), Wasm, embedded/bare-metal, named targets, and
//     Darwin c-shared default to omitting DWARF.
//     - Hosted native executables, archives, plugins, and non-Darwin shared
//     libraries preserve DWARF by default.
func EffectiveOmitDWARF(spec *target.Spec, mode BuildMode, isIR, debugInfo bool, ldSpec LDFlagsSpec) bool {
	if ldSpec.StripDebugSet {
		return ldSpec.StripDebug
	}
	if debugInfo {
		return false
	}
	if ldSpec.Strip {
		return true
	}
	if isIR {
		return true
	}
	if spec == nil {
		return false
	}
	if spec.IsWasm() || spec.IsBareMetal() || spec.IsEmbedded() || isNamedTarget(spec) {
		return true
	}
	if spec.IsDarwin() && mode == ModeCShared {
		return true
	}
	return false
}

// ParseLDFlags parses Go-compatible `-ldflags` entries:
//   - `-X importpath.name=value` and `-X=importpath.name=value` populate StringOverrides.
//   - `-s[=bool]` and `-w[=bool]` control Strip and StripDebug.
//   - `-extldflags <flags>` / `-extldflags=<flags>` expand, validate, and append
//     tokens to Extra for forwarding to the native linker.
//   - Go cmd/link-only flags (see consumeGoLinkerOnlyFlag) are validated for
//     syntax/control characters and dropped rather than forwarded to native ld.
//   - All remaining flags are validated against disallowed linker arguments and
//     forwarded in Extra.
func ParseLDFlags(rawFlags []string) (LDFlagsSpec, error) {
	spec := LDFlagsSpec{
		StringOverrides: make(map[string]string),
	}
	var tokens []string
	for _, entry := range rawFlags {
		trimmed := strings.TrimSpace(entry)
		if rest, ok := strings.CutPrefix(trimmed, "all="); ok {
			entry = rest
		}
		parts, err := SplitFlagString(entry)
		if err != nil {
			return spec, err
		}
		tokens = append(tokens, parts...)
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-s" || tok == "--s":
			spec.Strip = true
		case strings.HasPrefix(tok, "-s=") || strings.HasPrefix(tok, "--s="):
			_, valStr, _ := strings.Cut(tok, "=")
			val, err := strconv.ParseBool(valStr)
			if err != nil {
				return spec, fmt.Errorf("build: invalid -ldflags %q: %w", tok, err)
			}
			spec.Strip = val
		case tok == "-w" || tok == "--w":
			spec.StripDebug = true
			spec.StripDebugSet = true
		case strings.HasPrefix(tok, "-w=") || strings.HasPrefix(tok, "--w="):
			_, valStr, _ := strings.Cut(tok, "=")
			val, err := strconv.ParseBool(valStr)
			if err != nil {
				return spec, fmt.Errorf("build: invalid -ldflags %q: %w", tok, err)
			}
			spec.StripDebug = val
			spec.StripDebugSet = true
		case tok == "-X":
			if i+1 >= len(tokens) {
				return spec, errors.New("build: -ldflags -X missing argument")
			}
			i++
			arg := tokens[i]
			sym, val, ok := strings.Cut(arg, "=")
			if !ok || sym == "" {
				return spec, fmt.Errorf("build: invalid -ldflags -X %q (expected importpath.name=value)", arg)
			}
			spec.StringOverrides[sym] = val
		case strings.HasPrefix(tok, "-X="):
			arg := strings.TrimPrefix(tok, "-X=")
			sym, val, ok := strings.Cut(arg, "=")
			if !ok || sym == "" {
				return spec, fmt.Errorf("build: invalid -ldflags %q (expected -X=importpath.name=value)", tok)
			}
			spec.StringOverrides[sym] = val
		case tok == "-compressdwarf" || tok == "--compressdwarf":
			spec.CompressDWARF = true
			spec.CompressDWARFSet = true
		case strings.HasPrefix(tok, "-compressdwarf=") || strings.HasPrefix(tok, "--compressdwarf="):
			_, valStr, _ := strings.Cut(tok, "=")
			val, err := strconv.ParseBool(valStr)
			if err != nil {
				return spec, fmt.Errorf("build: invalid -ldflags %q: %w", tok, err)
			}
			spec.CompressDWARF = val
			spec.CompressDWARFSet = true
		case tok == "-extld" || tok == "--extld" || strings.HasPrefix(tok, "-extld=") || strings.HasPrefix(tok, "--extld="):
			var extLD string
			if tok == "-extld" || tok == "--extld" {
				if i+1 >= len(tokens) {
					return spec, errors.New("build: -ldflags -extld missing argument")
				}
				i++
				extLD = tokens[i]
			} else {
				_, extLD, _ = strings.Cut(tok, "=")
			}
			if err := validateControlChars(extLD); err != nil {
				return spec, err
			}
			extLD = strings.TrimSpace(extLD)
			if extLD == "" {
				return spec, errors.New("build: -ldflags -extld requires a non-empty linker path")
			}
			spec.ExtLD = extLD
		case tok == "-extldflags" || tok == "--extldflags" || strings.HasPrefix(tok, "-extldflags=") || strings.HasPrefix(tok, "--extldflags="):
			var extRaw string
			if tok == "-extldflags" || tok == "--extldflags" {
				if i+1 >= len(tokens) {
					return spec, errors.New("build: -ldflags -extldflags missing argument")
				}
				i++
				extRaw = tokens[i]
			} else {
				_, extRaw, _ = strings.Cut(tok, "=")
			}
			extTokens, err := SplitFlagString(extRaw)
			if err != nil {
				return spec, err
			}
			for _, extTok := range extTokens {
				if err := validateExtraLDFlag(extTok); err != nil {
					return spec, err
				}
				spec.ExtLDFlags = append(spec.ExtLDFlags, extTok)
				spec.Extra = append(spec.Extra, extTok)
			}
		default:
			if consumed, ok, err := consumeGoLinkerOnlyFlag(tokens, i); err != nil {
				return spec, err
			} else if ok {
				i += consumed - 1
				continue
			}
			if err := validateExtraLDFlag(tok); err != nil {
				return spec, err
			}
			spec.DirectExtra = append(spec.DirectExtra, tok)
			spec.Extra = append(spec.Extra, tok)
		}
	}
	if len(spec.StringOverrides) == 0 {
		spec.StringOverrides = nil
	}
	return spec, nil
}

// consumeGoLinkerOnlyFlag identifies flags specific to Go's cmd/link that have
// no native linker equivalent and should be dropped before invoking ld/clang.
func consumeGoLinkerOnlyFlag(tokens []string, idx int) (consumed int, matched bool, err error) {
	tok := tokens[idx]
	if !strings.HasPrefix(tok, "-") || tok == "-" {
		return 0, false, nil
	}
	name, _, hasEq := strings.Cut(strings.TrimPrefix(tok, "-"), "=")
	if name == "" {
		return 0, false, nil
	}

	// Handle Go cmd/link -B <note> / -B=<note> while letting native linker
	// flags such as -Bsymbolic, -Bstatic, and -Bdynamic pass through (their
	// flag name is "Bsymbolic", not "B").
	if name == "B" {
		if err := validateControlChars(tok); err != nil {
			return 0, false, err
		}
		if hasEq {
			return 1, true, nil
		}
		if idx+1 >= len(tokens) {
			return 0, false, errors.New("build: -ldflags -B missing argument")
		}
		if err := validateControlChars(tokens[idx+1]); err != nil {
			return 0, false, err
		}
		return 2, true, nil
	}

	switch name {
	// Go cmd/link boolean flags (accept -flag and -flag=<bool>).
	case "aslr", "bindnow", "checklinkname", "debugnosplit",
		"dumpdep", "linkshared", "pruneweakmap", "setcfg":
		if err := validateControlChars(tok); err != nil {
			return 0, false, err
		}
		return 1, true, nil

	// Go cmd/link value flags (accept -flag=<val> or -flag <val>).
	case "H", "benchmark", "benchmarkprofile", "buildid", "buildmode",
		"capturehostobjs", "cpuprofile", "debugtextsize", "debugtramp",
		"extar", "fipso", "funcalign", "importcfg", "installsuffix",
		"k", "libgcc", "linkmode", "macos", "macsdk", "memprofile",
		"memprofilerate", "pkgdir", "pluginpath", "randlayout", "strictdups",
		"tmpdir":
		if err := validateControlChars(tok); err != nil {
			return 0, false, err
		}
		if hasEq {
			return 1, true, nil
		}
		if idx+1 >= len(tokens) {
			return 0, false, fmt.Errorf("build: -ldflags -%s missing argument", name)
		}
		if err := validateControlChars(tokens[idx+1]); err != nil {
			return 0, false, err
		}
		return 2, true, nil
	}
	return 0, false, nil
}

func validateControlChars(tok string) error {
	for i := range len(tok) {
		c := tok[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("build: disallowed control character in -ldflags token %q", tok)
		}
	}
	return nil
}

func validateExtraLDFlag(tok string) error {
	if err := validateControlChars(tok); err != nil {
		return err
	}
	if strings.HasPrefix(tok, "@") {
		return fmt.Errorf("build: response file %q is disallowed in -ldflags", tok)
	}
	if isDisallowedLinkerArg(tok) {
		return fmt.Errorf("build: disallowed linker flag %q in -ldflags", tok)
	}
	if strings.HasPrefix(tok, "-Wl,") {
		for _, part := range strings.Split(tok[4:], ",") {
			if strings.HasPrefix(part, "@") || isDisallowedLinkerArg(part) {
				return fmt.Errorf("build: disallowed linker passthrough flag %q in -ldflags", tok)
			}
		}
	}
	return nil
}

func isDisallowedLinkerArg(tok string) bool {
	low := strings.ToLower(tok)
	switch {
	case tok == "-object_path_lto" || strings.HasPrefix(tok, "-object_path_lto="):
		return false
	case strings.HasPrefix(tok, "-o"):
		return true
	case tok == "--output", strings.HasPrefix(tok, "--output="):
		return true
	case strings.HasPrefix(low, "/out:"), strings.HasPrefix(low, "-out:"):
		return true
	case tok == "--plugin", strings.HasPrefix(tok, "--plugin="),
		tok == "-plugin", strings.HasPrefix(tok, "-plugin="),
		tok == "--plugin-opt", strings.HasPrefix(tok, "--plugin-opt="),
		tok == "-plugin-opt", strings.HasPrefix(tok, "-plugin-opt="):
		return true
	case strings.HasPrefix(tok, "-fplugin"):
		return true
	case tok == "-wrapper", strings.HasPrefix(tok, "-wrapper="),
		strings.HasPrefix(tok, "-specs="), strings.HasPrefix(tok, "--specs="),
		tok == "-Xclang", tok == "-mllvm", strings.HasPrefix(tok, "-mllvm="):
		return true
	case tok == "--dynamic-linker", strings.HasPrefix(tok, "--dynamic-linker="),
		tok == "-dynamic-linker", strings.HasPrefix(tok, "-dynamic-linker="):
		return true
	}
	return false
}

// SplitFlagString tokenizes a shell-style flag string honoring single quotes,
// double quotes, and backslash escapes.
func SplitFlagString(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
			if inToken {
				out = append(out, cur.String())
				cur.Reset()
				inToken = false
			}
		case '\'', '"':
			quote = c
			inToken = true
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				inToken = true
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("build: unterminated quote in -ldflags %q", s)
	}
	if inToken {
		out = append(out, cur.String())
	}
	return out, nil
}

// PartitionStringOverrides groups `-ldflags -X` string overrides by owning
// package path. When entryIsMain is true, overrides targeting either
// entryNodePkgPath or "main" are normalized onto entryPkgPath.
func PartitionStringOverrides(
	overrides map[string]string,
	entryNodePkgPath string,
	entryIsMain bool,
	entryPkgPath string,
) map[string]map[string]string {
	if len(overrides) == 0 {
		return nil
	}
	out := make(map[string]map[string]string)
	for _, sym := range slices.Sorted(maps.Keys(overrides)) {
		val := overrides[sym]
		dot := strings.LastIndexByte(sym, '.')
		if dot <= 0 || dot+1 >= len(sym) {
			continue
		}
		pkgPart := sym[:dot]
		varPart := sym[dot+1:]
		targetPkg := pkgPart
		targetSym := sym
		if entryIsMain && (pkgPart == entryNodePkgPath || pkgPart == "main") {
			targetPkg = entryPkgPath
			targetSym = entryPkgPath + "." + varPart
		}
		if out[targetPkg] == nil {
			out[targetPkg] = make(map[string]string)
		}
		out[targetPkg][targetSym] = val
	}
	return out
}
