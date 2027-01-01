package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func isValidTestCPUList(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, part := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n <= 0 {
			return false
		}
	}
	return true
}

func isGOFlagsSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// splitGOFLAGS tokenizes a GOFLAGS value using Go's cmd/internal/quoted.Split
// rules: whitespace separates tokens, and single or double quotes around an
// entire token preserve internal spaces without backslash unescaping.
func splitGOFLAGS(s string) ([]string, error) {
	var fields []string
	for len(s) > 0 {
		for len(s) > 0 && isGOFlagsSpace(s[0]) {
			s = s[1:]
		}
		if len(s) == 0 {
			break
		}
		if s[0] == '"' || s[0] == '\'' {
			quote := s[0]
			s = s[1:]
			i := 0
			for i < len(s) && s[i] != quote {
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated %c string", quote)
			}
			fields = append(fields, s[:i])
			s = s[i+1:]
			continue
		}
		i := 0
		for i < len(s) && !isGOFlagsSpace(s[i]) {
			i++
		}
		fields = append(fields, s[:i])
		s = s[i:]
	}
	return fields, nil
}

// knownGOFlags enumerates flags accepted in GOFLAGS across LLGo build, run,
// install, ir, and test commands. Matching cmd/go, -C is explicitly excluded.
var knownGOFlags = map[string]bool{
	"a":              true,
	"o":              true,
	"O0":             true,
	"O1":             true,
	"O2":             true,
	"O3":             true,
	"Os":             true,
	"Oz":             true,
	"gcflags":        true,
	"ldflags":        true,
	"pclntab":        true,
	"pclntab-load":   true,
	"debug-trace":    true,
	"cache-dir":      true,
	"compiler-mode":  true,
	"gc":             true,
	"coro":           true,
	"scheduler":      true,
	"tags":           true,
	"buildmode":      true,
	"lto":            true,
	"mod":            true,
	"modfile":        true,
	"modcacherw":     true,
	"overlay":        true,
	"trimpath":       true,
	"g":              true,
	"race":           true,
	"asan":           true,
	"cover":          true,
	"covermode":      true,
	"coverpkg":       true,
	"coverprofile":   true,
	"pgo":            true,
	"llvmpgo":        true,
	"j":              true,
	"p":              true,
	"v":              true,
	"target":         true,
	"triple":         true,
	"cpu":            true,
	"mcpu":           true,
	"features":       true,
	"mattr":          true,
	"T":              true,
	"wasm-profile":   true,
	"exec":           true,
	"json":           true,
	"metrics":        true,
	"x":              true,
	"run":            true,
	"skip":           true,
	"bench":          true,
	"benchtime":      true,
	"benchmem":       true,
	"count":          true,
	"short":          true,
	"timeout":        true,
	"parallel":       true,
	"failfast":       true,
	"list":           true,
	"c":              true,
	"fullpath":       true,
	"shuffle":        true,
	"outputdir":      true,
	"cpuprofile":     true,
	"memprofile":     true,
	"memprofilerate": true,
	"blockprofile":   true,
	"mutexprofile":   true,
	"trace":          true,
}

func resolveGOFLAGSValue(fileEnv map[string]string) string {
	if v, ok := os.LookupEnv("GOFLAGS"); ok {
		return v
	}
	return fileEnv["GOFLAGS"]
}

// applyGOFLAGS parses GOFLAGS (from the environment or persisted LLGOENV) and
// applies matching flags to fs BEFORE explicit CLI flags are parsed, so CLI
// flags naturally override GOFLAGS defaults.
func applyGOFLAGS(fs *flag.FlagSet, fileEnv map[string]string) error {
	raw := resolveGOFLAGSValue(fileEnv)
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	tokens, err := splitGOFLAGS(raw)
	if err != nil {
		return fmt.Errorf("parsing GOFLAGS: %w", err)
	}
	for _, tok := range tokens {
		if !strings.HasPrefix(tok, "-") || tok == "-" || tok == "--" ||
			strings.HasPrefix(tok, "---") || strings.HasPrefix(tok, "-=") || strings.HasPrefix(tok, "--=") {
			return fmt.Errorf("parsing GOFLAGS: non-flag %q", tok)
		}
		trimmed := tok[1:]
		if strings.HasPrefix(trimmed, "-") {
			trimmed = trimmed[1:]
		}
		name, val, hasEq := strings.Cut(trimmed, "=")
		if name == "C" {
			return errors.New("parsing GOFLAGS: cannot use -C in GOFLAGS")
		}
		if shortName, ok := strings.CutPrefix(name, "test."); ok && testPrefixAliases[shortName] {
			if fs.Name() != "test" {
				continue
			}
			name = shortName
		} else if !knownGOFlags[name] {
			return fmt.Errorf("parsing GOFLAGS: unknown flag -%s", name)
		}
		if name == "cpu" && fs.Name() != "test" && hasEq && isValidTestCPUList(val) {
			// Standard Go treats GOFLAGS=-cpu=1,4 as a `go test` flag and
			// ignores it on non-test commands such as `go build`.
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if isBoolFlag(f) {
			if hasEq {
				if err := fs.Set(f.Name, val); err != nil {
					return fmt.Errorf("invalid boolean value %q for flag -%s (from GOFLAGS): %w", val, name, err)
				}
			} else {
				if err := fs.Set(f.Name, "true"); err != nil {
					return fmt.Errorf("invalid boolean flag -%s (from GOFLAGS): %w", name, err)
				}
			}
			continue
		}
		if !hasEq {
			return fmt.Errorf("flag needs an argument: -%s (from GOFLAGS)", name)
		}
		if err := fs.Set(f.Name, val); err != nil {
			return fmt.Errorf("invalid value %q for flag -%s (from GOFLAGS): %w", val, name, err)
		}
	}
	return nil
}

// extractLeadingDirFlag extracts a leading `-C <dir>`, `-C=<dir>`, `--C <dir>`,
// or `--C=<dir>` flag from args.
func extractLeadingDirFlag(args []string) (dir string, rest []string, found bool, err error) {
	if len(args) == 0 {
		return "", args, false, nil
	}
	arg := args[0]
	switch {
	case arg == "-C" || arg == "--C":
		if len(args) < 2 {
			return "", nil, true, errors.New("-C requires a directory argument")
		}
		dir = args[1]
		if strings.TrimSpace(dir) == "" {
			return "", nil, true, errors.New("-C requires a non-empty directory")
		}
		return dir, args[2:], true, nil
	case strings.HasPrefix(arg, "-C=") || strings.HasPrefix(arg, "--C="):
		_, dir, _ = strings.Cut(arg, "=")
		if strings.TrimSpace(dir) == "" {
			return "", nil, true, errors.New("-C requires a non-empty directory")
		}
		return dir, args[1:], true, nil
	default:
		return "", args, false, nil
	}
}

func resolveWorkDir(baseWD, dirFlag string) (string, error) {
	if strings.TrimSpace(dirFlag) == "" {
		if baseWD != "" {
			return baseWD, nil
		}
		return os.Getwd()
	}
	target := dirFlag
	if !filepath.IsAbs(target) {
		if baseWD == "" {
			var err error
			baseWD, err = os.Getwd()
			if err != nil {
				return "", err
			}
		}
		target = filepath.Join(baseWD, target)
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("chdir %s: %w", dirFlag, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("chdir %s: %w", dirFlag, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("chdir %s: not a directory", dirFlag)
	}
	return filepath.Clean(abs), nil
}

// resolveSubcommandWorkDir resolves any leading -C flag on a subcommand,
// combining it cleanly with any -C already supplied before the subcommand.
func resolveSubcommandWorkDir(preWorkDir string, args []string) (wd string, rest []string, exitCode int, err error) {
	dirFlag, rem, found, parseErr := extractLeadingDirFlag(args)
	if parseErr != nil {
		return "", nil, 2, parseErr
	}
	if found && preWorkDir != "" {
		return "", nil, 2, errors.New("-C flag cannot be used more than once")
	}
	if found {
		wd, err = resolveWorkDir("", dirFlag)
		if err != nil {
			return "", nil, 1, err
		}
		return wd, rem, 0, nil
	}
	if preWorkDir != "" {
		return preWorkDir, rem, 0, nil
	}
	wd, err = os.Getwd()
	if err != nil {
		return "", nil, 1, err
	}
	return wd, rem, 0, nil
}

func resolvePathFromDir(wd, p string) string {
	p = strings.TrimSpace(p)
	if p == "" || filepath.IsAbs(p) || wd == "" {
		return p
	}
	return filepath.Clean(filepath.Join(wd, p))
}
