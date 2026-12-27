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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type envFlags struct {
	jsonOut bool
	target  string
	changed bool
	write   bool
	unset   bool
}

func bindEnvFlags(fs *flag.FlagSet, f *envFlags) {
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
	"GOARCH":         envKeyWritable,
	"GOOS":           envKeyWritable,
	"GOROOT":         envKeyWritable,
	"LLGOENV":        envKeyReadOnly,
	"LLGO_CACHE":     envKeyWritable,
	"LLGO_CLANG":     envKeyWritable,
	"LLGO_CPU":       envKeyReadOnly,
	"LLGO_CRT":       envKeyWritable,
	"LLGO_FEATURES":  envKeyReadOnly,
	"LLGO_GC":        envKeyWritable,
	"LLGO_ROOT":      envKeyWritable,
	"LLGO_SCHEDULER": envKeyWritable,
	"LLGO_TARGET":    envKeyWritable,
	"LLGO_TRIPLE":    envKeyReadOnly,
}

type envVarEntry struct {
	name    string
	value   string
	defVal  string
	changed bool
}

func defaultLLGOEnvPath() string {
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		return ""
	}
	return filepath.Join(cfgDir, "llgo", "env")
}

func resolveLLGOEnvPath() (path string, disabled bool) {
	if raw := strings.TrimSpace(os.Getenv("LLGOENV")); raw != "" {
		if strings.EqualFold(raw, "off") {
			return "off", true
		}
		return raw, false
	}
	return defaultLLGOEnvPath(), false
}

func readEnvFile(path string) (map[string]string, error) {
	out := make(map[string]string)
	if path == "" {
		return out, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" || strings.ContainsAny(k, " \t") {
			return nil, fmt.Errorf("invalid line %d in %s", i+1, path)
		}
		out[k] = v
	}
	return out, nil
}

var envFileMu sync.Mutex

func acquireEnvFileLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > 30*time.Second {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for lock %s", lockPath)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func updateEnvFile(path string, updates map[string]string, unset []string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("cannot determine LLGOENV file path")
	}
	envFileMu.Lock()
	defer envFileMu.Unlock()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := acquireEnvFileLock(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	perm := os.FileMode(0o644)
	var existingLines []string
	existed := false
	if info, serr := os.Stat(path); serr == nil {
		perm = info.Mode().Perm()
		existed = true
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		content := strings.TrimSuffix(string(raw), "\n")
		content = strings.TrimSuffix(content, "\r")
		if content != "" {
			existingLines = strings.Split(content, "\n")
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return serr
	}

	if !existed && len(updates) == 0 {
		return nil
	}

	unsetSet := make(map[string]bool, len(unset))
	for _, k := range unset {
		unsetSet[k] = true
	}
	emitted := make(map[string]bool, len(updates))
	outLines := make([]string, 0, len(existingLines)+len(updates))
	changed := false

	for i, rawLine := range existingLines {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			outLines = append(outLines, line)
			continue
		}
		k, _, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" || strings.ContainsAny(k, " \t") {
			return fmt.Errorf("invalid line %d in %s", i+1, path)
		}
		if unsetSet[k] {
			changed = true
			continue
		}
		if newVal, hasUpd := updates[k]; hasUpd {
			if !emitted[k] {
				outLines = append(outLines, k+"="+newVal)
				emitted[k] = true
			}
			changed = true
			continue
		}
		outLines = append(outLines, line)
	}

	var addedKeys []string
	for k := range updates {
		if !emitted[k] {
			addedKeys = append(addedKeys, k)
		}
	}
	slices.Sort(addedKeys)
	for _, k := range addedKeys {
		outLines = append(outLines, k+"="+updates[k])
		changed = true
	}
	if !changed {
		return nil
	}

	var sb strings.Builder
	for _, line := range outLines {
		sb.WriteString(line)
		sb.WriteByte('\n')
	}

	tmp, err := os.CreateTemp(dir, ".llgo-env-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.WriteString(tmp, sb.String()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func loadCLIConfigEnv() (map[string]string, error) {
	envPath, disabled := resolveLLGOEnvPath()
	if disabled || envPath == "" {
		return nil, nil
	}
	return readEnvFile(envPath)
}

func effectiveConfigValue(key string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, nil
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(fileEnv[key]), nil
}

func pickEnvValue(key string, fileEnv map[string]string, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if v := strings.TrimSpace(fileEnv[key]); v != "" {
		return v
	}
	return fallback
}

func resolveDefaultLLGORoot() string {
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
	if wd, err := os.Getwd(); err == nil {
		cur := wd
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
	}
	return ""
}

func resolveEffectiveLLGORoot(fileEnv map[string]string) string {
	if root := strings.TrimSpace(os.Getenv("LLGO_ROOT")); target.IsValidLLGORoot(root) {
		return resolveLLGORoot()
	}
	if root := strings.TrimSpace(fileEnv["LLGO_ROOT"]); target.IsValidLLGORoot(root) {
		return root
	}
	return resolveLLGORoot()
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
	if namedTarget != "" {
		isFile := strings.HasSuffix(namedTarget, ".json") || filepath.IsAbs(namedTarget) || strings.ContainsAny(namedTarget, `/\`)
		if !isFile && llgoRoot != "" {
			return target.ResolveWithTargetsDir(goos, goarch, namedTarget, filepath.Join(llgoRoot, "targets"))
		}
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

func collectEnvEntries(targetFlag string, fileEnv map[string]string, envPath string) ([]envVarEntry, error) {
	defEnvPath := defaultLLGOEnvPath()
	defCacheDir := ""
	if dir, err := dag.DefaultCacheDir(); err == nil {
		defCacheDir = dir
	}
	defLLGORoot := resolveDefaultLLGORoot()
	effLLGORoot := resolveEffectiveLLGORoot(fileEnv)
	defGOROOT := resolveDefaultGOROOT()
	effGOROOT := resolveEffectiveGOROOT(fileEnv, defGOROOT)
	defClang := resolveDefaultClang()
	effClang := resolveEffectiveClang(fileEnv, defClang)
	effCacheDir := pickEnvValue("LLGO_CACHE", fileEnv, defCacheDir)

	defSpec, _ := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	effTargetName := strings.TrimSpace(targetFlag)
	if effTargetName == "" {
		effTargetName = pickEnvValue("LLGO_TARGET", fileEnv, "")
	}
	reqGOOS := pickEnvValue("GOOS", fileEnv, runtime.GOOS)
	reqGOARCH := pickEnvValue("GOARCH", fileEnv, runtime.GOARCH)

	effSpec, specErr := resolveTargetSpecForEnv(reqGOOS, reqGOARCH, effTargetName, effLLGORoot)
	if specErr != nil && effTargetName != "" {
		return nil, specErr
	}

	eff := extractSpecFields(effSpec, reqGOOS, reqGOARCH)
	eff.gc = pickEnvValue("LLGO_GC", fileEnv, eff.gc)
	eff.sched = pickEnvValue("LLGO_SCHEDULER", fileEnv, eff.sched)
	eff.crt = pickEnvValue("LLGO_CRT", fileEnv, eff.crt)
	def := extractSpecFields(defSpec, runtime.GOOS, runtime.GOARCH)

	entries := []envVarEntry{
		{name: "GOARCH", value: eff.goarch, defVal: def.goarch},
		{name: "GOOS", value: eff.goos, defVal: def.goos},
		{name: "GOROOT", value: effGOROOT, defVal: defGOROOT},
		{name: "LLGOENV", value: envPath, defVal: defEnvPath},
		{name: "LLGO_CACHE", value: effCacheDir, defVal: defCacheDir},
		{name: "LLGO_CLANG", value: effClang, defVal: defClang},
		{name: "LLGO_CPU", value: eff.cpu, defVal: def.cpu},
		{name: "LLGO_CRT", value: eff.crt, defVal: def.crt},
		{name: "LLGO_FEATURES", value: eff.features, defVal: def.features},
		{name: "LLGO_GC", value: eff.gc, defVal: def.gc},
		{name: "LLGO_ROOT", value: effLLGORoot, defVal: defLLGORoot},
		{name: "LLGO_SCHEDULER", value: eff.sched, defVal: def.sched},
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

func runEnv(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl envFlags
	bindEnvFlags(fs, &fl)
	if err := fs.Parse(args); err != nil {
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

	entries, err := collectEnvEntries(fl.target, fileEnv, envPath)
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
