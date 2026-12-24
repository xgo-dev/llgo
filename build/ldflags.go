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

// ParseLDFlags parses Go-compatible `-ldflags` entries (including `-X pkg.Var=val`,
// `-X pkg.Var val`, `-X=pkg.Var=val`, `-s`, and `-w`).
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
			if sym, val, ok := strings.Cut(arg, "="); ok {
				spec.StringOverrides[sym] = val
			} else {
				if i+1 >= len(tokens) {
					return spec, fmt.Errorf("build: -ldflags -X %q missing value", arg)
				}
				i++
				spec.StringOverrides[arg] = tokens[i]
			}
		case strings.HasPrefix(tok, "-X="):
			arg := strings.TrimPrefix(tok, "-X=")
			sym, val, ok := strings.Cut(arg, "=")
			if !ok {
				return spec, fmt.Errorf("build: invalid -ldflags %q (expected -X=pkg.Var=val)", tok)
			}
			spec.StringOverrides[sym] = val
		default:
			spec.Extra = append(spec.Extra, tok)
		}
	}
	if len(spec.StringOverrides) == 0 {
		spec.StringOverrides = nil
	}
	return spec, nil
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
