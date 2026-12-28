package build

import (
	"fmt"
	"path/filepath"
	"strings"
)

// GCFlagsPkgTarget describes one compiled package for per-package `-gcflags`
// pattern matching (matching Go's `[pattern=]arg list` rules).
type GCFlagsPkgTarget struct {
	ImportPath string
	Dir        string
	WorkDir    string
	IsMain     bool
	IsStd      bool
}

type bisectCond struct {
	mask   uint64
	bits   uint64
	result bool
}

type parsedBisect struct {
	enable bool
	list   []bisectCond
}

// ValidateGCFlags validates `-lang` and `-d=converthash=<pattern>` settings
// across all `-gcflags` entries so malformed or unsupported selective bisect
// patterns are diagnosed explicitly instead of being silently disabled.
func ValidateGCFlags(entries []string) error {
	if _, err := ParseGCFlagsLang(entries); err != nil {
		return err
	}
	for _, entry := range entries {
		_, payload, ok := splitGCFlagsEntry(entry)
		if !ok {
			continue
		}
		tokens, err := SplitFlagString(payload)
		if err != nil {
			return fmt.Errorf("build: invalid -gcflags %q: %w", entry, err)
		}
		if _, err := parseTokensConverthash(tokens); err != nil {
			return err
		}
	}
	return nil
}

// ResolveGCFlagsConverthash resolves whether `-d=converthash=<pattern>` enables
// saturating float-to-integer lowering for target. Following Go's `-gcflags`
// precedence, the LAST matching `-gcflags` entry replaces earlier matching
// entries for that package (for example, a later `-gcflags=-l` overrides an
// earlier `-gcflags=-d=converthash=qy` for the main package).
func ResolveGCFlagsConverthash(entries []string, target GCFlagsPkgTarget) (bool, error) {
	enabled := false
	for _, entry := range entries {
		pattern, payload, ok := splitGCFlagsEntry(entry)
		if !ok {
			continue
		}
		if !gcFlagsPatternMatches(pattern, target) {
			continue
		}
		tokens, err := SplitFlagString(payload)
		if err != nil {
			return false, fmt.Errorf("build: invalid -gcflags %q: %w", entry, err)
		}
		curEnabled, err := parseTokensConverthash(tokens)
		if err != nil {
			return false, err
		}
		enabled = curEnabled
	}
	return enabled, nil
}

// ParseGCFlagsConverthash is a convenience helper resolving `-d=converthash`
// for the main package (returning false on invalid/selective patterns).
func ParseGCFlagsConverthash(entries []string) bool {
	ok, err := ResolveGCFlagsConverthash(entries, GCFlagsPkgTarget{IsMain: true})
	if err != nil {
		return false
	}
	return ok
}

func splitGCFlagsEntry(entry string) (pattern, payload string, ok bool) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return "", "", false
	}
	if eq := strings.IndexByte(s, '='); eq > 0 && !strings.HasPrefix(s, "-") {
		prefix := s[:eq]
		if !strings.ContainsAny(prefix, " \t") {
			return prefix, strings.TrimSpace(s[eq+1:]), true
		}
	}
	return "", s, true
}

func gcFlagsPatternMatches(pattern string, target GCFlagsPkgTarget) bool {
	pattern = strings.TrimSpace(pattern)
	switch pattern {
	case "", ".", "main":
		return target.IsMain || target.ImportPath == "main"
	case "all", "...":
		return true
	case "std":
		return target.IsStd
	case "cmd":
		return target.ImportPath == "cmd" || strings.HasPrefix(target.ImportPath, "cmd/")
	case "./...":
		if target.IsMain {
			return true
		}
		if target.Dir != "" && target.WorkDir != "" {
			rel, err := filepath.Rel(filepath.Clean(target.WorkDir), filepath.Clean(target.Dir))
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(pattern, "./") {
		if target.Dir != "" && target.WorkDir != "" {
			wantDir := filepath.Clean(filepath.Join(target.WorkDir, filepath.FromSlash(pattern)))
			if strings.HasSuffix(pattern, "/...") {
				base := filepath.Clean(filepath.Join(target.WorkDir, filepath.FromSlash(strings.TrimSuffix(pattern, "/..."))))
				rel, err := filepath.Rel(base, filepath.Clean(target.Dir))
				return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
			}
			return filepath.Clean(target.Dir) == wantDir
		}
	}
	if strings.HasSuffix(pattern, "/...") {
		prefix := strings.TrimSuffix(pattern, "/...")
		return target.ImportPath == prefix || strings.HasPrefix(target.ImportPath, prefix+"/")
	}
	if strings.Contains(pattern, "...") {
		return matchWildcardDots(pattern, target.ImportPath)
	}
	return target.ImportPath == pattern
}

func matchWildcardDots(pattern, s string) bool {
	parts := strings.Split(pattern, "...")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	rem := s[len(parts[0]):]
	for i := 1; i < len(parts)-1; i++ {
		idx := strings.Index(rem, parts[i])
		if idx < 0 {
			return false
		}
		rem = rem[idx+len(parts[i]):]
	}
	return strings.HasSuffix(rem, parts[len(parts)-1])
}

func parseTokensConverthash(tokens []string) (bool, error) {
	enabled := false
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
			en, err := evalGlobalBisectPattern(strings.TrimSpace(v))
			if err != nil {
				return false, err
			}
			enabled = en
		}
	}
	return enabled, nil
}

// evalGlobalBisectPattern parses Go's internal/bisect pattern grammar and
// classifies whether the pattern enables every hash (true), disables every hash
// (false), or is selective/invalid (error).
func evalGlobalBisectPattern(pattern string) (bool, error) {
	if pattern == "" {
		// Empty pattern disables hash override (matches cmd/compile default).
		return false, nil
	}
	pb, err := parseBisectPattern(pattern)
	if err != nil {
		return false, err
	}
	allTrue, allFalse := classifyBisectAll(pb)
	if allTrue {
		return true, nil
	}
	if allFalse {
		return false, nil
	}
	return false, fmt.Errorf("build: selective -gcflags -d=converthash=%q is not supported; use a global bisect pattern such as qy or qn", pattern)
}

func parseBisectPattern(pattern string) (parsedBisect, error) {
	p := pattern
	if len(p) > 0 && p[0] == 'q' {
		p = p[1:]
		if p == "" {
			return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
		}
	}
	for len(p) > 0 && p[0] == 'v' {
		p = p[1:]
		if p == "" {
			return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
		}
	}
	enable := true
	for len(p) > 0 && p[0] == '!' {
		enable = !enable
		p = p[1:]
		if p == "" {
			return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
		}
	}
	if p == "n" {
		enable = !enable
		p = "y"
	}

	var list []bisectCond
	result := true
	var bits uint64
	start := 0
	wid := 1
	for i := 0; i <= len(p); i++ {
		c := byte('-')
		if i < len(p) {
			c = p[i]
		}
		if i == start && wid == 1 && c == 'x' {
			start = i + 1
			wid = 4
			continue
		}
		switch c {
		default:
			return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
		case '2', '3', '4', '5', '6', '7', '8', '9':
			if wid != 4 {
				return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
			}
			bits = (bits << wid) | uint64(c-'0')
		case '0', '1':
			bits = (bits << wid) | uint64(c-'0')
		case 'a', 'b', 'c', 'd', 'e', 'f', 'A', 'B', 'C', 'D', 'E', 'F':
			if wid != 4 {
				return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
			}
			bits = (bits << 4) | uint64((c&^0x20)-'A'+10)
		case 'y':
			if i+1 < len(p) && (p[i+1] == '0' || p[i+1] == '1') {
				return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
			}
			bits = 0
		case '+', '-':
			if c == '+' && !result {
				return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q (+ after -)", pattern)
			}
			if i > 0 {
				n := (i - start) * wid
				if n > 64 || n <= 0 {
					return parsedBisect{}, fmt.Errorf("build: invalid -gcflags -d=converthash pattern %q", pattern)
				}
				if p[start] == 'y' {
					n = 0
				}
				var mask uint64
				if n == 64 {
					mask = ^uint64(0)
				} else {
					mask = (uint64(1) << n) - 1
				}
				list = append(list, bisectCond{mask: mask, bits: bits, result: result})
			} else if c == '-' {
				list = append(list, bisectCond{mask: 0, bits: 0, result: true})
			}
			bits = 0
			result = c == '+'
			start = i + 1
			wid = 1
		}
	}
	return parsedBisect{enable: enable, list: list}, nil
}

// classifyBisectAll determines by exact suffix-trie splitting whether pb
// evaluates to true for all 64-bit hashes, false for all 64-bit hashes, or
// depends on the hash value.
func classifyBisectAll(pb parsedBisect) (allTrue, allFalse bool) {
	seenTrue := false
	seenFalse := false
	var walk func(knownMask, knownBits uint64)
	walk = func(knownMask, knownBits uint64) {
		if seenTrue && seenFalse {
			return
		}
		for i := len(pb.list) - 1; i >= 0; i-- {
			c := pb.list[i]
			// Incompatible with known bits: skip condition.
			if (knownMask & c.mask & (knownBits ^ c.bits)) != 0 {
				continue
			}
			// Fully satisfied by known bits: decisive for this entire subtree.
			if (knownMask & c.mask) == c.mask {
				if c.result == pb.enable {
					seenTrue = true
				} else {
					seenFalse = true
				}
				return
			}
			// Split on the lowest undecided bit required by this highest-priority condition.
			undecided := c.mask &^ knownMask
			bit := undecided & -undecided
			walk(knownMask|bit, knownBits)
			walk(knownMask|bit, knownBits|bit)
			return
		}
		// No condition matched: default matchResult is false.
		if !pb.enable {
			seenTrue = true
		} else {
			seenFalse = true
		}
	}
	walk(0, 0)
	return seenTrue && !seenFalse, seenFalse && !seenTrue
}
