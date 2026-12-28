package build

import (
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// GCFlagsPkgTarget describes one compiled package for per-package `-gcflags`
// pattern matching (matching Go's `[pattern=]arg list` rules).
type GCFlagsPkgTarget struct {
	ImportPath string
	Dir        string
	WorkDir    string
	IsCmdLine  bool
	IsMain     bool
	IsStd      bool
}

// GCFlagsPkgOptions captures the resolved per-package compiler flags from
// `-gcflags` after applying Go's last-matching-entry-replaces-earlier rule.
type GCFlagsPkgOptions struct {
	SaturatingFloatToInt bool
	DisableInline        bool
	DisableOpt           bool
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

type gcFlagsTokenState struct {
	nCount             int
	lCount             int
	hasConverthash     bool
	converthashPattern string
	converthashBisect  parsedBisect
}

// ValidateGCFlags validates `-lang`, flag-list quoting, and `-d=converthash`
// bisect pattern syntax across all `-gcflags` entries. Unsupported selective
// bisect patterns are only diagnosed when they actually take effect on a
// compiled package during ResolveGCFlagsPkg / ResolveGCFlagsConverthash.
func ValidateGCFlags(entries []string) error {
	if _, err := ParseGCFlagsLang(entries); err != nil {
		return err
	}
	for _, entry := range entries {
		_, payload := splitGCFlagsEntry(entry)
		tokens, err := SplitFlagString(payload)
		if err != nil {
			return fmt.Errorf("build: invalid -gcflags %q: %w", entry, err)
		}
		if _, err := parseTokensPkgState(tokens); err != nil {
			return err
		}
	}
	return nil
}

// ResolveGCFlagsPkg resolves per-package `-gcflags` options for target.
// Following Go's `-gcflags` precedence, the LAST matching `-gcflags` entry
// (including an explicit empty `-gcflags=` or `-gcflags=pat=`) replaces earlier
// matching entries for that package. Unsupported selective `-d=converthash`
// patterns are rejected only when the winning entry is selective.
func ResolveGCFlagsPkg(entries []string, target GCFlagsPkgTarget) (GCFlagsPkgOptions, error) {
	var (
		opts           GCFlagsPkgOptions
		hasConverthash bool
		winPattern     string
		winBisect      parsedBisect
	)
	for _, entry := range entries {
		pattern, payload := splitGCFlagsEntry(entry)
		if !gcFlagsPatternMatches(pattern, target) {
			continue
		}
		tokens, err := SplitFlagString(payload)
		if err != nil {
			return GCFlagsPkgOptions{}, fmt.Errorf("build: invalid -gcflags %q: %w", entry, err)
		}
		st, err := parseTokensPkgState(tokens)
		if err != nil {
			return GCFlagsPkgOptions{}, err
		}
		opts.DisableInline = st.lCount == 1
		opts.DisableOpt = st.nCount != 0
		hasConverthash = st.hasConverthash
		winPattern = st.converthashPattern
		winBisect = st.converthashBisect
	}
	if hasConverthash {
		allTrue, allFalse := classifyBisectAll(winBisect)
		switch {
		case allTrue:
			opts.SaturatingFloatToInt = true
		case allFalse:
			opts.SaturatingFloatToInt = false
		default:
			pkgLabel := target.ImportPath
			if pkgLabel == "" {
				pkgLabel = "main"
			}
			return GCFlagsPkgOptions{}, fmt.Errorf("build: selective -gcflags -d=converthash=%q is not supported for package %s; use a global bisect pattern such as qy or qn", winPattern, pkgLabel)
		}
	}
	return opts, nil
}

// ResolveGCFlagsConverthash resolves whether `-d=converthash=<pattern>` enables
// saturating float-to-integer lowering for target.
func ResolveGCFlagsConverthash(entries []string, target GCFlagsPkgTarget) (bool, error) {
	opts, err := ResolveGCFlagsPkg(entries, target)
	if err != nil {
		return false, err
	}
	return opts.SaturatingFloatToInt, nil
}

// ParseGCFlagsConverthash is a convenience helper resolving `-d=converthash`
// for the command-line main package (returning false on invalid/selective patterns).
func ParseGCFlagsConverthash(entries []string) bool {
	ok, err := ResolveGCFlagsConverthash(entries, GCFlagsPkgTarget{IsCmdLine: true, IsMain: true})
	if err != nil {
		return false
	}
	return ok
}

func splitGCFlagsEntry(entry string) (pattern, payload string) {
	s := strings.TrimSpace(entry)
	if s == "" {
		return "", ""
	}
	if eq := strings.IndexByte(s, '='); eq > 0 && !strings.HasPrefix(s, "-") {
		prefix := s[:eq]
		if !strings.ContainsAny(prefix, " \t") {
			return prefix, strings.TrimSpace(s[eq+1:])
		}
	}
	return "", s
}

func gcFlagsPatternMatches(pattern string, target GCFlagsPkgTarget) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return target.IsCmdLine || target.IsMain
	}
	switch pattern {
	case "main":
		return target.IsMain || target.ImportPath == "main"
	case "all", "...":
		return true
	case "std":
		return target.IsStd
	case "cmd":
		return target.ImportPath == "cmd" || strings.HasPrefix(target.ImportPath, "cmd/")
	}
	normPat := filepath.ToSlash(pattern)
	if normPat == "." || normPat == ".." || strings.HasPrefix(normPat, "./") || strings.HasPrefix(normPat, "../") {
		return matchRelDirPattern(normPat, target.Dir, target.WorkDir)
	}
	return matchDotPattern(normPat, target.ImportPath)
}

func matchRelDirPattern(normPat, pkgDir, workDir string) bool {
	if pkgDir == "" || workDir == "" {
		return false
	}
	cleanPkg := filepath.Clean(pkgDir)
	cleanWork := filepath.Clean(workDir)
	cleaned := path.Clean(normPat)
	if !strings.Contains(cleaned, "...") {
		wantDir := filepath.Clean(filepath.Join(cleanWork, filepath.FromSlash(cleaned)))
		return cleanPkg == wantDir
	}
	anchor := cleanWork
	rest := cleaned
	for strings.HasPrefix(rest, "../") {
		anchor = filepath.Dir(anchor)
		rest = strings.TrimPrefix(rest, "../")
	}
	rest = strings.TrimPrefix(rest, "./")
	rel, err := filepath.Rel(anchor, cleanPkg)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." {
		relSlash = ""
	}
	if rest == "..." {
		return true
	}
	return matchDotPattern(rest, relSlash)
}

func matchDotPattern(pattern, s string) bool {
	if !strings.Contains(pattern, "...") {
		return pattern == s
	}
	if matchWildcardDots(pattern, s) {
		return true
	}
	if strings.HasSuffix(pattern, "/...") {
		return matchWildcardDots(strings.TrimSuffix(pattern, "/..."), s)
	}
	return false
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

func applyGCFlagsCount(cur int, val string, hasEq bool) int {
	if !hasEq {
		return cur + 1
	}
	if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil {
		return n
	}
	if b, err := strconv.ParseBool(strings.TrimSpace(val)); err == nil {
		if b {
			return cur + 1
		}
		return 0
	}
	return cur
}

func parseTokensPkgState(tokens []string) (gcFlagsTokenState, error) {
	var st gcFlagsTokenState
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		trimmed := strings.TrimPrefix(tok, "-")
		trimmed = strings.TrimPrefix(trimmed, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		switch name {
		case "N":
			st.nCount = applyGCFlagsCount(st.nCount, val, hasEq)
			continue
		case "l":
			st.lCount = applyGCFlagsCount(st.lCount, val, hasEq)
			continue
		case "d":
		default:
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
			pat := strings.TrimSpace(v)
			if pat == "" {
				st.hasConverthash = false
				st.converthashPattern = ""
				st.converthashBisect = parsedBisect{}
				continue
			}
			pb, err := parseBisectPattern(pat)
			if err != nil {
				return gcFlagsTokenState{}, err
			}
			st.hasConverthash = true
			st.converthashPattern = pat
			st.converthashBisect = pb
		}
	}
	return st, nil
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
			if (knownMask & c.mask & (knownBits ^ c.bits)) != 0 {
				continue
			}
			if (knownMask & c.mask) == c.mask {
				if c.result == pb.enable {
					seenTrue = true
				} else {
					seenFalse = true
				}
				return
			}
			undecided := c.mask &^ knownMask
			bit := undecided & -undecided
			walk(knownMask|bit, knownBits)
			walk(knownMask|bit, knownBits|bit)
			return
		}
		if !pb.enable {
			seenTrue = true
		} else {
			seenFalse = true
		}
	}
	walk(0, 0)
	return seenTrue && !seenFalse, seenFalse && !seenTrue
}
