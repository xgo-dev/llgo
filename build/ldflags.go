package build

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// LDFlagsSpec holds parsed Go-compatible `-ldflags` options shared by build,
// cmd/llgo, and internal/dag.
type LDFlagsSpec struct {
	StringOverrides map[string]string
	Strip           bool
	StripDebug      bool
	Extra           []string
}

// ParseLDFlags parses Go-compatible `-ldflags` entries (including
// `-X importpath.name=value`, `-X=importpath.name=value`, `-s`, and `-w`) and
// validates unrecognized extra linker flags.
func ParseLDFlags(rawFlags []string) (LDFlagsSpec, error) {
	spec := LDFlagsSpec{
		StringOverrides: make(map[string]string),
	}
	var tokens []string
	for _, entry := range rawFlags {
		parts, err := SplitFlagString(entry)
		if err != nil {
			return spec, err
		}
		tokens = append(tokens, parts...)
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-s":
			spec.Strip = true
		case tok == "-w":
			spec.StripDebug = true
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
		default:
			if err := validateExtraLDFlag(tok); err != nil {
				return spec, err
			}
			spec.Extra = append(spec.Extra, tok)
		}
	}
	if len(spec.StringOverrides) == 0 {
		spec.StringOverrides = nil
	}
	return spec, nil
}

func validateExtraLDFlag(tok string) error {
	for i := range len(tok) {
		c := tok[i]
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("build: disallowed control character in -ldflags token %q", tok)
		}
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
