package goroot

import (
	"bufio"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
)

func compileCaseFilter(t *testing.T, expr string) *regexp.Regexp {
	t.Helper()
	if expr == "" {
		return nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		t.Fatalf("compile case regexp %q: %v", expr, err)
	}
	return re
}

func parseDirs(csv string) []string {
	parts := strings.Split(csv, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func loadDirectiveMode(t *testing.T, name string) directiveMode {
	t.Helper()
	switch name {
	case "legacy":
		return directiveMode{
			Name: "legacy",
			Directives: map[string]bool{
				"run": true,
			},
			AllowRunArgs: false,
		}
	case "ci":
		return directiveMode{
			Name: "ci",
			Directives: map[string]bool{
				"run":       true,
				"runoutput": true,
				"buildrun":  true,
			},
			AllowRunArgs: true,
		}
	case "runlike":
		return directiveMode{
			Name: "runlike",
			Directives: map[string]bool{
				"run":         true,
				"runoutput":   true,
				"rundir":      true,
				"runindir":    true,
				"buildrun":    true,
				"buildrundir": true,
			},
			AllowRunArgs: true,
		}
	case "coverage":
		return directiveMode{
			Name: "coverage",
			Directives: map[string]bool{
				"compile":             true,
				"errorcheck":          true,
				"errorcheckandrundir": true,
				"run":                 true,
				"runoutput":           true,
				"rundir":              true,
				"runindir":            true,
				"buildrun":            true,
				"buildrundir":         true,
			},
			AllowRunArgs: true,
			Recursive:    true,
		}
	default:
		t.Fatalf("unknown -directive-mode=%q", name)
		return directiveMode{}
	}
}

func filterDirectiveMode(t *testing.T, mode directiveMode, csv string) directiveMode {
	t.Helper()
	if strings.TrimSpace(csv) == "" {
		return mode
	}
	selected := make(map[string]bool)
	for _, directive := range parseDirs(csv) {
		if !mode.Directives[directive] {
			t.Fatalf("directive %q is not enabled by -directive-mode=%s", directive, mode.Name)
		}
		selected[directive] = true
	}
	mode.Directives = selected
	return mode
}

func discoverCases(t *testing.T, testRoot string, envInfo toolchainEnv, dirs []string, filter *regexp.Regexp, limit int, mode directiveMode) []testCase {
	t.Helper()
	ctx := build.Default
	ctx.GOOS = envInfo.GOOS
	ctx.GOARCH = envInfo.GOARCH
	ctx.CgoEnabled = envInfo.CGOEnabled == "1"
	ctx.GOROOT = filepath.Dir(testRoot)
	ctx.ReleaseTags = envInfo.ReleaseTags

	if mode.Recursive {
		dirs = recursiveTestDirs(t, testRoot)
	}
	var cases []testCase
	for _, relDir := range dirs {
		absDir := filepath.Join(testRoot, filepath.FromSlash(relDir))
		entries, err := os.ReadDir(absDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				t.Logf("skipping missing GOROOT/test dir %s", absDir)
				continue
			}
			t.Fatalf("read %s: %v", absDir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".go") {
				continue
			}
			match, err := ctx.MatchFile(absDir, name)
			if err != nil || !match {
				continue
			}
			pathInTest := name
			if relDir != "." {
				pathInTest = path.Join(relDir, name)
			}
			if filter != nil && !filter.MatchString(pathInTest) {
				continue
			}
			directive, args, ok := parseDirective(filepath.Join(absDir, name))
			if !ok || !mode.allows(directive, args) {
				continue
			}
			cases = append(cases, testCase{
				RelPath:      pathInTest,
				Dir:          absDir,
				FileName:     name,
				Directive:    directive,
				DirectiveArg: args,
			})
			if limit > 0 && len(cases) >= limit {
				return cases
			}
		}
	}
	return cases
}

func recursiveTestDirs(t *testing.T, testRoot string) []string {
	t.Helper()
	dirs := []string{"."}
	err := filepath.WalkDir(testRoot, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if current == testRoot || !entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "testdata" {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(testRoot, current)
		if err != nil {
			return err
		}
		dirs = append(dirs, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk GOROOT/test directories: %v", err)
	}
	sort.Strings(dirs)
	return dirs
}

func shardCases(t *testing.T, cases []testCase, shardIndex, shardTotal int) []testCase {
	t.Helper()
	if shardTotal < 1 {
		t.Fatalf("invalid -shard-total=%d; want >= 1", shardTotal)
	}
	if shardIndex < 0 || shardIndex >= shardTotal {
		t.Fatalf("invalid -shard-index=%d for -shard-total=%d", shardIndex, shardTotal)
	}
	if shardTotal == 1 {
		return cases
	}
	selected := make([]testCase, 0, len(cases)/shardTotal+1)
	for i, tc := range cases {
		if i%shardTotal == shardIndex {
			selected = append(selected, tc)
		}
	}
	return selected
}

func parseDirective(filePath string) (string, []string, bool) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "package ") {
			break
		}
		if !strings.HasPrefix(line, "//") {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(line, "//"))
		fields, err := splitQuoted(text)
		if err != nil {
			return "", nil, false
		}
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "run", "runoutput", "compile", "errorcheck", "errorcheckandrundir", "rundir", "runindir", "buildrun", "buildrundir":
			return fields[0], fields[1:], true
		}
	}
	return "", nil, false
}

func releaseTagsFor(goVersion string) []string {
	major, minor, ok := parseGoVersion(goVersion)
	if !ok || major != 1 || minor < 1 {
		return nil
	}
	tags := make([]string, 0, minor)
	for i := 1; i <= minor; i++ {
		tags = append(tags, fmt.Sprintf("go1.%d", i))
	}
	return tags
}

func parseGoVersion(goVersion string) (int, int, bool) {
	if !strings.HasPrefix(goVersion, "go") {
		return 0, 0, false
	}
	body := strings.TrimPrefix(goVersion, "go")
	parts := strings.SplitN(body, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minorPart := parts[1]
	var digits strings.Builder
	for _, r := range minorPart {
		if r < '0' || r > '9' {
			break
		}
		digits.WriteRune(r)
	}
	if digits.Len() == 0 {
		return 0, 0, false
	}
	minor, err := strconv.Atoi(digits.String())
	if err != nil {
		return 0, 0, false
	}
	return major, minor, true
}

func (cfg xfailConfig) Match(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.Entries, goVersion, platform, tc)
}

func (cfg notApplicableConfig) Match(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.Entries, goVersion, platform, tc)
}

func (cfg xfailConfig) MatchFlaky(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.Flakes, goVersion, platform, tc)
}

func (cfg xfailConfig) MatchHostSkip(goVersion, platform string, tc testCase) (bool, string) {
	return matchEntries(cfg.HostSkips, goVersion, platform, tc)
}

func (cfg xfailConfig) MatchTimeout(goVersion, platform string, tc testCase) (time.Duration, string, bool) {
	for _, entry := range cfg.Timeouts {
		if !entry.matches(goVersion, platform, tc) {
			continue
		}
		timeout, err := time.ParseDuration(entry.Timeout)
		if err != nil {
			return 0, fmt.Sprintf("invalid timeout override %q for %s: %v", entry.Timeout, entry.Case, err), false
		}
		reason := entry.Reason
		if reason == "" {
			reason = entry.Case
		}
		return timeout, reason, true
	}
	return 0, "", false
}

func matchEntries(entries []xfailEntry, goVersion, platform string, tc testCase) (bool, string) {
	for _, entry := range entries {
		if !entry.matches(goVersion, platform, tc) {
			continue
		}
		reason := entry.Reason
		if reason == "" {
			reason = entry.Case
		}
		return true, reason
	}
	return false, ""
}

func (entry xfailEntry) matches(goVersion, platform string, tc testCase) bool {
	return matchEntry(entry.Version, entry.Platform, entry.Directive, entry.Case, goVersion, platform, tc)
}

func (entry timeoutEntry) matches(goVersion, platform string, tc testCase) bool {
	return matchEntry(entry.Version, entry.Platform, entry.Directive, entry.Case, goVersion, platform, tc)
}

func matchEntry(version, platform, directive, casePattern, goVersion, goPlatform string, tc testCase) bool {
	if version != "" && !matchGoVersion(version, goVersion) {
		return false
	}
	if platform != "" && !matchPlatform(platform, goPlatform) {
		return false
	}
	if directive != "" && directive != tc.Directive {
		return false
	}
	if casePattern == "" {
		return true
	}
	ok, err := path.Match(casePattern, tc.RelPath)
	return err == nil && ok
}

func expectationPlatform(goos, goarch, windowsABI string) string {
	if goos == "windows" && (windowsABI == "msvc" || windowsABI == "mingw") {
		goos += "-" + windowsABI
	}
	return goos + "/" + goarch
}

func matchPlatform(want, got string) bool {
	if want == got {
		return true
	}
	switch got {
	case "J32-GoJS", "J32-Emscripten", "J64-Emscripten":
		return want == "js/wasm"
	case "W32-WASI":
		return want == "wasip1/wasm"
	}
	if strings.HasPrefix(got, "windows-msvc/") || strings.HasPrefix(got, "windows-mingw/") {
		_, arch, ok := strings.Cut(got, "/")
		return ok && want == "windows/"+arch
	}
	return false
}

func matchGoVersion(version, goVersion string) bool {
	if goVersion == version {
		return true
	}
	suffix, ok := strings.CutPrefix(goVersion, version)
	if !ok {
		return false
	}
	return strings.HasPrefix(suffix, ".") || strings.HasPrefix(suffix, "rc") || strings.HasPrefix(suffix, "beta")
}

func splitQuoted(s string) ([]string, error) {
	var args []string
	arg := make([]rune, len(s))
	escaped := false
	quoted := false
	quote := '\x00'
	i := 0
	for _, r := range s {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
			continue
		case quote != '\x00':
			if r == quote {
				quote = '\x00'
				continue
			}
		case r == '"' || r == '\'':
			quoted = true
			quote = r
			continue
		case unicode.IsSpace(r):
			if quoted || i > 0 {
				quoted = false
				args = append(args, string(arg[:i]))
				i = 0
			}
			continue
		}
		arg[i] = r
		i++
	}
	if quoted || i > 0 {
		args = append(args, string(arg[:i]))
	}
	if quote != '\x00' {
		return args, errors.New("unclosed quote")
	}
	return args, nil
}

func parseDirectiveOptions(directive string, args []string, defaultRunTimeout time.Duration) (directiveOptions, error) {
	opts := directiveOptions{
		Timeout:   defaultRunTimeout,
		WantError: directive == "errorcheck",
	}
	args = append([]string(nil), args...)
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "-1":
			opts.WantError = true
			args = args[1:]
		case "-0":
			opts.WantError = false
			args = args[1:]
		case "-s":
			opts.SingleFilePkgs = true
			args = args[1:]
		case "-t":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -t", directive)
			}
			secs, err := strconv.Atoi(args[1])
			if err != nil {
				return directiveOptions{}, fmt.Errorf("%s: invalid -t value %q: %w", directive, args[1], err)
			}
			opts.Timeout = time.Duration(secs) * time.Second
			args = args[2:]
		case "-goexperiment":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -goexperiment", directive)
			}
			opts.ExtraEnv = appendDirectiveEnv(opts.ExtraEnv, "GOEXPERIMENT", args[1])
			args = args[2:]
		case "-godebug":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -godebug", directive)
			}
			opts.ExtraEnv = appendDirectiveEnv(opts.ExtraEnv, "GODEBUG", args[1])
			args = args[2:]
		case "-gomodversion":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -gomodversion", directive)
			}
			opts.GoModVersion = args[1]
			args = args[2:]
		case "-gcflags", "-tags":
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for %s", directive, args[0])
			}
			opts.BuildFlags = append(opts.BuildFlags, args[0], args[1])
			args = args[2:]
		case "-ldflags":
			if usesCompilerFlags(directive) {
				opts.LinkerFlags = append(opts.LinkerFlags, args[1:]...)
				args = nil
				continue
			}
			if len(args) < 2 {
				return directiveOptions{}, fmt.Errorf("%s: missing value for -ldflags", directive)
			}
			payload := []string{args[1]}
			args = args[2:]
			for len(args) > 0 && strings.HasPrefix(args[0], "-") {
				switch args[0] {
				case "-1", "-0", "-s", "-t", "-goexperiment", "-godebug", "-gomodversion", "-gcflags", "-tags", "-ldflags":
					goto doneLDFlags
				}
				payload = append(payload, args[0])
				args = args[1:]
			}
		doneLDFlags:
			opts.BuildFlags = append(opts.BuildFlags, "-ldflags", strings.Join(payload, " "))
		default:
			if usesCompilerFlags(directive) {
				opts.CompilerFlags = append(opts.CompilerFlags, args[0])
			} else {
				opts.BuildFlags = append(opts.BuildFlags, args[0])
			}
			args = args[1:]
		}
	}
	opts.ProgramArgs = append(opts.ProgramArgs, args...)
	return opts, nil
}

func usesCompilerFlags(directive string) bool {
	switch directive {
	case "compile", "errorcheck", "errorcheckandrundir", "rundir":
		return true
	default:
		return false
	}
}

func appendDirectiveEnv(env []string, key, value string) []string {
	kv := key + "=" + value
	for i, item := range env {
		if strings.HasPrefix(item, key+"=") {
			env[i] = item + "," + value
			return env
		}
	}
	return append(env, kv)
}
