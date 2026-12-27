package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

const goToolChildGuard = "LLGO_INTERNAL_GO_TOOL"

var defaultLLGOBuildTags = []string{"llgo"}

func goExecutableName(goos string) string {
	if goos == "windows" {
		return "go.exe"
	}
	return "go"
}

// findRealGoTool locates a real Go executable from absolute PATH entries (or
// configured GOROOT fallback), skipping any symlink or alias pointing to self.
// The LLGO_INTERNAL_GO_TOOL guard halts recursive loops through copied wrappers.
func findRealGoTool(self, pathEnv, goroot string) (string, error) {
	if os.Getenv(goToolChildGuard) != "" {
		return "", errors.New("recursive LLGo invocation while locating the Go toolchain")
	}
	var selfInfo os.FileInfo
	if self != "" {
		if info, err := os.Stat(self); err == nil {
			selfInfo = info
		}
	}
	isSelf := func(candidate string) bool {
		if selfInfo == nil {
			return false
		}
		info, err := os.Stat(candidate)
		return err == nil && os.SameFile(selfInfo, info)
	}

	name := goExecutableName(runtime.GOOS)
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if !isSelf(candidate) {
			return candidate, nil
		}
	}
	if gr := strings.TrimSpace(goroot); gr != "" {
		candidate := filepath.Join(gr, "bin", name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && !isSelf(candidate) {
			return candidate, nil
		}
	}
	return "", errors.New("Go toolchain not found in PATH (a go link to llgo is not a Go toolchain)")
}

type goCommandInvocation struct {
	command string
	args    []string
	env     []string
	dir     string
}

type goBuildQuery struct {
	target string
	module bool
	tags   []string
	goArgs []string
}

func parseGoBuildQuery(args []string) (goBuildQuery, error) {
	var q goBuildQuery
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			q.goArgs = append(q.goArgs, args[i:]...)
			break
		}
		if i == 0 && (arg == "-C" || arg == "--C") {
			if i+1 >= len(args) {
				return goBuildQuery{}, errors.New("-C requires a value")
			}
			q.goArgs = append(q.goArgs, arg, args[i+1])
			i++
			continue
		}
		switch {
		case arg == "-target" || arg == "--target" || arg == "-tags" || arg == "--tags":
			if i+1 >= len(args) {
				return goBuildQuery{}, fmt.Errorf("%s requires a value", arg)
			}
			i++
			if arg == "-target" || arg == "--target" {
				q.target = strings.TrimSpace(args[i])
				if q.target == "" {
					return goBuildQuery{}, errors.New("-target requires a non-empty value")
				}
			} else {
				q.tags = append(q.tags, splitBuildTags(args[i])...)
			}
		case strings.HasPrefix(arg, "-target=") || strings.HasPrefix(arg, "--target="):
			_, val, _ := strings.Cut(arg, "=")
			q.target = strings.TrimSpace(val)
			if q.target == "" {
				return goBuildQuery{}, errors.New("-target requires a non-empty value")
			}
		case strings.HasPrefix(arg, "-tags=") || strings.HasPrefix(arg, "--tags="):
			_, val, _ := strings.Cut(arg, "=")
			q.tags = append(q.tags, splitBuildTags(val)...)
		case arg == "-m" || arg == "--m":
			q.module = true
			q.goArgs = append(q.goArgs, arg)
		case strings.HasPrefix(arg, "-m=") || strings.HasPrefix(arg, "--m="):
			_, val, _ := strings.Cut(arg, "=")
			if enabled, err := strconv.ParseBool(val); err == nil {
				q.module = enabled
			}
			q.goArgs = append(q.goArgs, arg)
		default:
			q.goArgs = append(q.goArgs, arg)
		}
	}
	return q, nil
}

func injectBuildTagsPreservingC(args []string, tagFlag string) ([]string, error) {
	insertAt := 0
	if len(args) > 0 {
		switch {
		case args[0] == "-C" || args[0] == "--C":
			if len(args) < 2 {
				return nil, errors.New("-C requires a value")
			}
			insertAt = 2
		case strings.HasPrefix(args[0], "-C=") || strings.HasPrefix(args[0], "--C="):
			insertAt = 1
		}
	}
	return slices.Insert(slices.Clone(args), insertAt, tagFlag), nil
}

func splitBuildTags(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
}

func mergeBuildTags(groups ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, group := range groups {
		for _, tag := range group {
			if tag != "" && !seen[tag] {
				seen[tag] = true
				out = append(out, tag)
			}
		}
	}
	return out
}

func prepareGoCommand(command string, buildAware bool, workDir string, args []string, baseEnv []string, fileEnv map[string]string) (goCommandInvocation, error) {
	env := slices.Clone(baseEnv)
	if !buildAware {
		return goCommandInvocation{
			command: command,
			args:    slices.Clone(args),
			env:     env,
			dir:     workDir,
		}, nil
	}

	q, err := parseGoBuildQuery(args)
	if err != nil {
		return goCommandInvocation{}, err
	}

	goos := pickEnvValueFrom(env, "GOOS", fileEnv, runtime.GOOS)
	goarch := pickEnvValueFrom(env, "GOARCH", fileEnv, runtime.GOARCH)
	targetName := q.target
	if targetName == "" {
		targetName = pickEnvValueFrom(env, "LLGO_TARGET", fileEnv, "")
	}

	var targetTags []string
	if targetName != "" {
		targetBaseDir := workDir
		if dirArg, _, foundC, cerr := extractLeadingDirFlag(q.goArgs); cerr == nil && foundC {
			if resolvedC, rerr := resolveWorkDir(workDir, dirArg); rerr == nil {
				targetBaseDir = resolvedC
			}
		}
		llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, targetBaseDir)
		targetArg := targetName
		if strings.HasSuffix(targetArg, ".json") || strings.ContainsAny(targetArg, `/\`) {
			targetArg = resolvePathFromDir(targetBaseDir, targetArg)
		}
		spec, err := resolveTargetSpecForEnv(goos, goarch, targetArg, llgoRoot)
		if err != nil {
			return goCommandInvocation{}, err
		}
		if spec.GOOS != "" {
			goos = spec.GOOS
		}
		if spec.GOARCH != "" {
			goarch = spec.GOARCH
		}
		targetTags = spec.BuildTags
	}

	var defaults []string
	if command != "list" || !q.module {
		defaults = defaultLLGOBuildTags
	}
	mergedTags := mergeBuildTags(defaults, targetTags, q.tags)
	goArgs := q.goArgs
	if len(mergedTags) > 0 {
		goArgs, err = injectBuildTagsPreservingC(goArgs, "-tags="+strings.Join(mergedTags, ","))
		if err != nil {
			return goCommandInvocation{}, err
		}
	}
	env = replaceEnvPairs(env, "GOOS", goos, "GOARCH", goarch)
	return goCommandInvocation{
		command: command,
		args:    goArgs,
		env:     env,
		dir:     workDir,
	}, nil
}

func runGoCommand(command string, buildAware bool, workDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo %s: read LLGOENV: %v\n", command, err)
		return 1
	}
	inv, err := prepareGoCommand(command, buildAware, workDir, args, os.Environ(), fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo %s: %v\n", command, err)
		return 1
	}

	self := ""
	if executablePath != nil {
		if exe, err := executablePath(); err == nil {
			self = exe
		}
	}
	goroot := pickEnvValue("GOROOT", fileEnv, "")
	goExe, err := findRealGoTool(self, envLookup(inv.env, "PATH"), goroot)
	if err != nil {
		fmt.Fprintf(stderr, "llgo %s: %v\n", command, err)
		return 1
	}

	cmd := exec.Command(goExe, append([]string{inv.command}, inv.args...)...)
	cmd.Dir = inv.dir
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = append(slices.Clone(inv.env), goToolChildGuard+"=1")
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr, "llgo %s: %v\n", command, err)
		return 1
	}
	return 0
}

func envLookup(environ []string, name string) string {
	prefix := name + "="
	for i := len(environ) - 1; i >= 0; i-- {
		if envKeyMatches(environ[i], prefix) {
			return environ[i][len(prefix):]
		}
	}
	return ""
}

func pickEnvValueFrom(environ []string, key string, fileEnv map[string]string, fallback string) string {
	if v := strings.TrimSpace(envLookup(environ, key)); v != "" {
		return v
	}
	if v := strings.TrimSpace(fileEnv[key]); v != "" {
		return v
	}
	return fallback
}

func replaceEnvPairs(environ []string, pairs ...string) []string {
	out := slices.Clone(environ)
	for i := 0; i+1 < len(pairs); i += 2 {
		name, val := pairs[i], pairs[i+1]
		prefix := name + "="
		found := false
		for j, kv := range out {
			if envKeyMatches(kv, prefix) {
				out[j] = prefix + val
				found = true
			}
		}
		if !found {
			out = append(out, prefix+val)
		}
	}
	return out
}

func envKeyMatches(entry, prefix string) bool {
	if len(entry) < len(prefix) {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(entry[:len(prefix)], prefix)
	}
	return strings.HasPrefix(entry, prefix)
}
