package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type envFlags struct {
	dir     string
	jsonOut bool
	target  string
	changed bool
	write   bool
	unset   bool
}

func bindEnvFlags(fs *flag.FlagSet, f *envFlags) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.BoolVar(&f.jsonOut, "json", false, "print the environment in JSON format")
	fs.StringVar(&f.target, "target", "", "resolve target-specific environment defaults for a named preset or JSON path")
	fs.BoolVar(&f.changed, "changed", false, "print only settings whose effective value differs from the default")
	fs.BoolVar(&f.write, "w", false, "persist user overrides to the LLGo environment file (NAME=VALUE ...)")
	fs.BoolVar(&f.unset, "u", false, "unset persisted user overrides from the LLGo environment file (NAME ...)")
}

type envKeyAccess uint8

const (
	envKeyUnknown envKeyAccess = iota
	envKeyWritable
	envKeyReadOnly
)

var llgoEnvKeyAccess = map[string]envKeyAccess{
	"GOARCH":                     envKeyWritable,
	"GOFLAGS":                    envKeyWritable,
	"GOOS":                       envKeyWritable,
	"GOROOT":                     envKeyWritable,
	"LLGOENV":                    envKeyReadOnly,
	"LLGO_CACHE":                 envKeyWritable,
	"LLGO_CLANG":                 envKeyWritable,
	"LLGO_CPU":                   envKeyReadOnly,
	"LLGO_CRT":                   envKeyWritable,
	"LLGO_FEATURES":              envKeyReadOnly,
	"LLGO_GC":                    envKeyWritable,
	"LLGO_REMOTE_CACHE":          envKeyWritable,
	"LLGO_REMOTE_CACHE_READONLY": envKeyWritable,
	"LLGO_ROOT":                  envKeyWritable,
	"LLGO_SCHEDULER":             envKeyWritable,
	"LLGO_SYSROOT_CACHE":         envKeyWritable,
	"LLGO_TARGET":                envKeyWritable,
	"LLGO_TRIPLE":                envKeyReadOnly,
}

type envVarEntry struct {
	name    string
	value   string
	defVal  string
	changed bool
}

func walkUpForLLGORoot(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	cur := dir
	for {
		if target.IsValidLLGORoot(cur) {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func resolveOnDiskLLGORootFrom(wd string) string {
	if executablePath != nil {
		if exe, err := executablePath(); err == nil && strings.TrimSpace(exe) != "" {
			candidates := []string{exe}
			if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" && resolved != exe {
				candidates = append(candidates, resolved)
			}
			for _, p := range candidates {
				exeDir := filepath.Dir(p)
				for _, root := range []string{filepath.Dir(exeDir), exeDir} {
					if target.IsValidLLGORoot(root) {
						return root
					}
				}
			}
		}
	}
	if root := walkUpForLLGORoot(wd); root != "" {
		return root
	}
	if cwd, err := os.Getwd(); err == nil && cwd != "" && cwd != wd {
		if root := walkUpForLLGORoot(cwd); root != "" {
			return root
		}
	}
	return ""
}

func resolveDefaultLLGORootFromWithCache(wd, cacheDir string) string {
	if root := resolveOnDiskLLGORootFrom(wd); root != "" {
		return root
	}
	return target.ResolveEmbeddedLLGORootInCache(cacheDir)
}

func resolveEffectiveLLGORootInDirWithCache(fileEnv map[string]string, wd, explicitCacheDir string) string {
	if root := strings.TrimSpace(os.Getenv("LLGO_ROOT")); target.IsValidLLGORoot(root) {
		return root
	}
	if root := strings.TrimSpace(fileEnv["LLGO_ROOT"]); target.IsValidLLGORoot(root) {
		return root
	}
	if root := resolveOnDiskLLGORootFrom(wd); root != "" {
		return root
	}
	cacheDir := strings.TrimSpace(explicitCacheDir)
	if cacheDir == "" {
		cacheDir = pickEnvValue("LLGO_CACHE", fileEnv, "")
	}
	return target.ResolveEmbeddedLLGORootInCache(cacheDir)
}

func resolveEffectiveLLGORootInDir(fileEnv map[string]string, wd string) string {
	return resolveEffectiveLLGORootInDirWithCache(fileEnv, wd, "")
}

func resolveEffectiveLLGORoot(fileEnv map[string]string) string {
	return resolveEffectiveLLGORootInDir(fileEnv, "")
}

func resolveDefaultGOROOT() string {
	// 1. Discover from `go` on PATH independently of $GOROOT.
	if goBin, err := exec.LookPath("go"); err == nil {
		var cands []string
		addBin := func(bin string) {
			parent := filepath.Dir(filepath.Dir(bin))
			cands = append(cands, parent, filepath.Join(parent, "libexec"))
		}
		if resolved, err := filepath.EvalSymlinks(goBin); err == nil && resolved != "" {
			addBin(resolved)
		}
		addBin(goBin)
		for _, cand := range cands {
			if goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: cand}); err == nil {
				return goTC.GOROOT
			}
		}
		cmd := exec.Command(goBin, "env", "GOROOT")
		filtered := make([]string, 0, len(os.Environ()))
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "GOROOT=") {
				filtered = append(filtered, kv)
			}
		}
		cmd.Env = filtered
		if out, err := cmd.Output(); err == nil {
			if gr := strings.TrimSpace(string(out)); gr != "" {
				return gr
			}
		}
	}
	// 2. When $GOROOT is unset, runtime.GOROOT() reflects the compiled-in default;
	//    when $GOROOT is set, runtime.GOROOT() echoes $GOROOT and must be skipped.
	if strings.TrimSpace(os.Getenv("GOROOT")) == "" {
		if goTC, err := toolchain.ResolveGo(toolchain.GoOptions{}); err == nil {
			return goTC.GOROOT
		}
		if gr := strings.TrimSpace(runtime.GOROOT()); gr != "" {
			return gr
		}
	}
	// 3. On Linux, probe distro-versioned Go installations (/usr/lib/go-1.*).
	if runtime.GOOS == "linux" {
		if entries, err := os.ReadDir("/usr/lib"); err == nil {
			bestMinor, bestRoot := 0, ""
			for _, e := range entries {
				if rest, ok := strings.CutPrefix(e.Name(), "go-1."); ok {
					var minor int
					if _, err := fmt.Sscanf(rest, "%d", &minor); err == nil && minor >= toolchain.MinGoMinor && minor >= bestMinor {
						if goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: filepath.Join("/usr/lib", e.Name())}); err == nil {
							bestMinor, bestRoot = minor, goTC.GOROOT
						}
					}
				}
			}
			if bestRoot != "" {
				return bestRoot
			}
		}
	}
	return ""
}

func resolveEffectiveGOROOT(fileEnv map[string]string, defaultGOROOT string) string {
	if gr := strings.TrimSpace(os.Getenv("GOROOT")); gr != "" {
		if goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: gr}); err == nil {
			return goTC.GOROOT
		}
		return gr
	}
	if gr := strings.TrimSpace(fileEnv["GOROOT"]); gr != "" {
		if goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: gr}); err == nil {
			return goTC.GOROOT
		}
		return gr
	}
	return defaultGOROOT
}

func resolveDefaultClang() string {
	if resolved, err := exec.LookPath("clang"); err == nil {
		return resolved
	}
	if runtime.GOOS == "windows" {
		for _, cand := range toolchain.WellKnownWindowsLLVMPaths("clang", os.Getenv) {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	return ""
}

func resolveEffectiveClang(fileEnv map[string]string, defaultClang string) string {
	if c := strings.TrimSpace(os.Getenv("LLGO_CLANG")); c != "" {
		if be, err := llvm.New(llvm.Config{ClangPath: c}); err == nil {
			p := be.ClangPath()
			_ = be.Close()
			return p
		}
		return c
	}
	if c := strings.TrimSpace(fileEnv["LLGO_CLANG"]); c != "" {
		if be, err := llvm.New(llvm.Config{ClangPath: c}); err == nil {
			p := be.ClangPath()
			_ = be.Close()
			return p
		}
		return c
	}
	return defaultClang
}

func resolveTargetSpecForEnv(goos, goarch, namedTarget, llgoRoot string) (*target.Spec, error) {
	namedTarget = strings.TrimSpace(namedTarget)
	if namedTarget != "" && llgoRoot != "" {
		return target.ResolveWithTargetsDir(goos, goarch, namedTarget, filepath.Join(llgoRoot, "targets"))
	}
	return target.Resolve(goos, goarch, namedTarget)
}

type specFields struct {
	goos, goarch, triple, cpu, features, gc, sched, crt string
}

func extractSpecFields(spec *target.Spec, fallbackGOOS, fallbackGOARCH string) specFields {
	out := specFields{goos: fallbackGOOS, goarch: fallbackGOARCH, crt: "auto"}
	if spec != nil {
		out.goos = spec.GOOS
		out.goarch = spec.GOARCH
		out.triple = spec.EffectiveTriple()
		out.cpu = spec.CPU
		out.features = spec.Features
		out.gc = spec.GC
		out.sched = spec.Scheduler
		out.crt = dag.ResolveDefaultCRTMode(spec, "")
	}
	return out
}

func collectEnvEntriesInDir(targetFlag string, fileEnv map[string]string, envPath, workDir string) ([]envVarEntry, error) {
	defEnvPath := defaultLLGOEnvPath()
	defCacheDir := ""
	if dir, err := dag.DefaultCacheDir(); err == nil {
		defCacheDir = dir
	}
	effCacheDir := pickEnvValue("LLGO_CACHE", fileEnv, defCacheDir)
	defLLGORoot := resolveDefaultLLGORootFromWithCache(workDir, effCacheDir)
	effLLGORoot := resolveEffectiveLLGORootInDirWithCache(fileEnv, workDir, effCacheDir)
	defGOROOT := resolveDefaultGOROOT()
	effGOROOT := resolveEffectiveGOROOT(fileEnv, defGOROOT)
	defClang := resolveDefaultClang()
	effClang := resolveEffectiveClang(fileEnv, defClang)
	exePath := ""
	if executablePath != nil {
		exePath, _ = executablePath()
	}
	defSysrootCache := dag.DetectSysrootCacheDir(exePath)
	effSysrootCache := pickEnvValue("LLGO_SYSROOT_CACHE", fileEnv, defSysrootCache)
	effRemoteCache := dag.RedactRemoteURL(pickEnvValue("LLGO_REMOTE_CACHE", fileEnv, ""))
	effRemoteReadOnly := pickEnvValue("LLGO_REMOTE_CACHE_READONLY", fileEnv, "")
	effGOFLAGS := resolveGOFLAGSValue(fileEnv)

	defSpec, _ := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	effTargetName := strings.TrimSpace(targetFlag)
	if effTargetName == "" {
		effTargetName = pickEnvValue("LLGO_TARGET", fileEnv, "")
	}
	resolveTargetArg := effTargetName
	if resolveTargetArg != "" && (strings.HasSuffix(resolveTargetArg, ".json") || strings.ContainsAny(resolveTargetArg, `/\`)) {
		resolveTargetArg = resolvePathFromDir(workDir, resolveTargetArg)
	}
	reqGOOS := pickEnvValue("GOOS", fileEnv, runtime.GOOS)
	reqGOARCH := pickEnvValue("GOARCH", fileEnv, runtime.GOARCH)

	effSpec, specErr := resolveTargetSpecForEnv(reqGOOS, reqGOARCH, resolveTargetArg, effLLGORoot)
	if specErr != nil && effTargetName != "" {
		return nil, specErr
	}
	if effSpec != nil {
		if goarm64 := pickEnvValue("GOARM64", fileEnv, ""); goarm64 != "" {
			if err := target.ApplyGOARM64(effSpec, goarm64); err != nil {
				return nil, err
			}
		}
	}

	eff := extractSpecFields(effSpec, reqGOOS, reqGOARCH)
	eff.gc = pickEnvValue("LLGO_GC", fileEnv, eff.gc)
	eff.sched = pickEnvValue("LLGO_SCHEDULER", fileEnv, eff.sched)
	eff.crt = pickEnvValue("LLGO_CRT", fileEnv, eff.crt)
	def := extractSpecFields(defSpec, runtime.GOOS, runtime.GOARCH)

	entries := []envVarEntry{
		{name: "GOARCH", value: eff.goarch, defVal: def.goarch},
		{name: "GOFLAGS", value: effGOFLAGS, defVal: ""},
		{name: "GOOS", value: eff.goos, defVal: def.goos},
		{name: "GOROOT", value: effGOROOT, defVal: defGOROOT},
		{name: "LLGOENV", value: envPath, defVal: defEnvPath},
		{name: "LLGO_CACHE", value: effCacheDir, defVal: defCacheDir},
		{name: "LLGO_CLANG", value: effClang, defVal: defClang},
		{name: "LLGO_CPU", value: eff.cpu, defVal: def.cpu},
		{name: "LLGO_CRT", value: eff.crt, defVal: def.crt},
		{name: "LLGO_FEATURES", value: eff.features, defVal: def.features},
		{name: "LLGO_GC", value: eff.gc, defVal: def.gc},
		{name: "LLGO_REMOTE_CACHE", value: effRemoteCache, defVal: ""},
		{name: "LLGO_REMOTE_CACHE_READONLY", value: effRemoteReadOnly, defVal: ""},
		{name: "LLGO_ROOT", value: effLLGORoot, defVal: defLLGORoot},
		{name: "LLGO_SCHEDULER", value: eff.sched, defVal: def.sched},
		{name: "LLGO_SYSROOT_CACHE", value: effSysrootCache, defVal: defSysrootCache},
		{name: "LLGO_TARGET", value: effTargetName, defVal: ""},
		{name: "LLGO_TRIPLE", value: eff.triple, defVal: def.triple},
	}
	for i := range entries {
		entries[i].changed = entries[i].value != entries[i].defVal
	}
	return entries, nil
}

func runEnvWrite(args []string, envPath string, disabled bool, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "llgo env -w: requires at least one NAME=VALUE argument")
		return 2
	}
	if disabled {
		fmt.Fprintln(stderr, "llgo env -w: cannot write env file when LLGOENV=off")
		return 1
	}
	if strings.TrimSpace(envPath) == "" {
		fmt.Fprintln(stderr, "llgo env -w: cannot determine LLGOENV file path")
		return 1
	}

	updates := make(map[string]string, len(args))
	for _, arg := range args {
		key, val, ok := strings.Cut(arg, "=")
		if !ok || key == "" {
			fmt.Fprintf(stderr, "llgo env -w: arguments must be NAME=VALUE: invalid argument %q\n", arg)
			return 2
		}
		if _, dup := updates[key]; dup {
			fmt.Fprintf(stderr, "llgo env -w: multiple values for key %s\n", key)
			return 2
		}
		switch llgoEnvKeyAccess[key] {
		case envKeyUnknown:
			fmt.Fprintf(stderr, "llgo env -w: unknown llgo environment variable %s\n", key)
			return 1
		case envKeyReadOnly:
			fmt.Fprintf(stderr, "llgo env -w: %s cannot be modified\n", key)
			return 1
		}
		if strings.ContainsAny(val, "\r\n\x00") {
			fmt.Fprintf(stderr, "llgo env -w: invalid control character in %s value\n", key)
			return 1
		}
		updates[key] = val
	}

	if err := updateEnvFile(envPath, updates, nil); err != nil {
		fmt.Fprintf(stderr, "llgo env -w: update %s: %v\n", envPath, err)
		return 1
	}
	return 0
}

func runEnvUnset(args []string, envPath string, disabled bool, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "llgo env -u: requires at least one variable name")
		return 2
	}
	if disabled {
		fmt.Fprintln(stderr, "llgo env -u: cannot update env file when LLGOENV=off")
		return 1
	}
	if strings.TrimSpace(envPath) == "" {
		fmt.Fprintln(stderr, "llgo env -u: cannot determine LLGOENV file path")
		return 1
	}

	for _, key := range args {
		if key == "" || strings.Contains(key, "=") {
			fmt.Fprintf(stderr, "llgo env -u: invalid variable name %q\n", key)
			return 2
		}
		switch llgoEnvKeyAccess[key] {
		case envKeyUnknown:
			fmt.Fprintf(stderr, "llgo env -u: unknown llgo environment variable %s\n", key)
			return 1
		case envKeyReadOnly:
			fmt.Fprintf(stderr, "llgo env -u: %s cannot be modified\n", key)
			return 1
		}
	}

	if err := updateEnvFile(envPath, nil, args); err != nil {
		fmt.Fprintf(stderr, "llgo env -u: update %s: %v\n", envPath, err)
		return 1
	}
	return 0
}

func envMutateConflict(fl envFlags) string {
	op := ""
	switch {
	case fl.write && fl.unset:
		return "cannot use -w with -u"
	case fl.write:
		op = "-w"
	case fl.unset:
		op = "-u"
	default:
		return ""
	}
	switch {
	case fl.jsonOut:
		return "cannot use " + op + " with -json"
	case fl.changed:
		return "cannot use " + op + " with -changed"
	case strings.TrimSpace(fl.target) != "":
		return "cannot use " + op + " with -target"
	}
	return ""
}

func runEnv(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo env: %v\n", err)
		return code
	}

	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl envFlags
	bindEnvFlags(fs, &fl)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo env: -C flag must be first")
		return 2
	}

	if msg := envMutateConflict(fl); msg != "" {
		fmt.Fprintln(stderr, "llgo env: "+msg)
		return 2
	}

	envPath, disabled := resolveLLGOEnvPath()
	pos := fs.Args()
	if fl.write {
		return runEnvWrite(pos, envPath, disabled, stderr)
	}
	if fl.unset {
		return runEnvUnset(pos, envPath, disabled, stderr)
	}

	var fileEnv map[string]string
	if !disabled && envPath != "" {
		var err error
		fileEnv, err = readEnvFile(envPath)
		if err != nil {
			fmt.Fprintf(stderr, "llgo env: read %s: %v\n", envPath, err)
			return 1
		}
	}

	entries, err := collectEnvEntriesInDir(fl.target, fileEnv, envPath, wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo env: %v\n", err)
		return 1
	}

	byName := make(map[string]envVarEntry, len(entries))
	for _, e := range entries {
		byName[e.name] = e
	}

	if fl.jsonOut {
		obj := make(map[string]string)
		if len(pos) == 0 {
			for _, e := range entries {
				if fl.changed && !e.changed {
					continue
				}
				obj[e.name] = e.value
			}
		} else {
			for _, name := range pos {
				if e, ok := byName[name]; ok {
					if fl.changed && !e.changed {
						continue
					}
					obj[name] = e.value
				} else if !fl.changed {
					obj[name] = os.Getenv(name)
				}
			}
		}
		enc, err := json.MarshalIndent(obj, "", "\t")
		if err != nil {
			fmt.Fprintf(stderr, "llgo env: marshal json: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(enc))
		return 0
	}

	if len(pos) == 0 {
		for _, e := range entries {
			if fl.changed && !e.changed {
				continue
			}
			fmt.Fprintf(stdout, "%s=%q\n", e.name, e.value)
		}
		return 0
	}

	if fl.changed {
		for _, name := range pos {
			if e, ok := byName[name]; ok && e.changed {
				fmt.Fprintf(stdout, "%s=%q\n", e.name, e.value)
			}
		}
		return 0
	}

	for _, name := range pos {
		if e, ok := byName[name]; ok {
			fmt.Fprintln(stdout, e.value)
		} else {
			fmt.Fprintln(stdout, os.Getenv(name))
		}
	}
	return 0
}
