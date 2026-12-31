package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

type execDriver struct {
	llgoBin string
}

// ExecDriver returns a pure-Go Driver that invokes an external `llgo` binary
// (`llgo build` / `llgo test`), keeping CGo and LLVM strictly out of the
// public `build` package's transitive dependency closure.
func ExecDriver(llgoBin string) Driver {
	return &execDriver{llgoBin: strings.TrimSpace(llgoBin)}
}

func (d *execDriver) resolveBin() (string, error) {
	return resolveBinForOS(runtime.GOOS, d.llgoBin)
}

func resolveBinForOS(goos, bin string) (string, error) {
	if bin == "" {
		bin = "llgo"
	}
	if filepath.IsAbs(bin) || strings.ContainsAny(bin, `/\`) {
		st, err := os.Stat(bin)
		if err == nil {
			if !st.IsDir() {
				return bin, nil
			}
			err = fmt.Errorf("%q is a directory", bin)
		}
		if goos == "windows" && !strings.HasSuffix(strings.ToLower(bin), ".exe") {
			withExe := bin + ".exe"
			if st2, err2 := os.Stat(withExe); err2 == nil && !st2.IsDir() {
				return withExe, nil
			}
		}
		return "", fmt.Errorf("build: llgo binary %q not usable: %w", bin, err)
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("build: locate %q on PATH: %w", bin, err)
	}
	return resolved, nil
}

func optLevelFlag(level OptLevel) string {
	switch level {
	case OptO0:
		return "-O0"
	case OptO1:
		return "-O1"
	case OptO2:
		return "-O2"
	case OptO3:
		return "-O3"
	case OptOs:
		return "-Os"
	case OptOz:
		return "-Oz"
	default:
		return "-O0"
	}
}

func buildModeFlag(mode BuildMode) string {
	switch mode {
	case ModeCArchive:
		return "c-archive"
	case ModeCShared:
		return "c-shared"
	case ModePlugin:
		return "plugin"
	default:
		return ""
	}
}

func buildExecArgs(subcmd string, cfg Config, patterns []string) []string {
	args := make([]string, 0, 16+len(patterns))
	args = append(args, subcmd)

	if (subcmd == "build" || subcmd == "test") && cfg.OutputPath != "" {
		args = append(args, "-o", cfg.OutputPath)
	}
	args = append(args, optLevelFlag(cfg.OptLevel))

	if cfg.Target != nil {
		if name := strings.TrimSpace(cfg.Target.Name); name != "" && name != cfg.Target.GOOS+"/"+cfg.Target.GOARCH {
			args = append(args, "-target="+name)
		}
		if triple := strings.TrimSpace(cfg.Target.Triple); triple != "" {
			args = append(args, "-triple="+triple)
		}
		if cpu := strings.TrimSpace(cfg.Target.CPU); cpu != "" {
			if subcmd == "test" {
				args = append(args, "-mcpu="+cpu)
			} else {
				args = append(args, "-cpu="+cpu)
			}
		}
		if features := strings.TrimSpace(cfg.Target.Features); features != "" {
			args = append(args, "-features="+features)
		}
		if wp := strings.TrimSpace(cfg.Target.WasmProfile); wp != "" {
			args = append(args, "-wasm-profile="+wp)
		}
		if ls := strings.TrimSpace(cfg.Target.LinkerScript); ls != "" {
			args = append(args, "-T="+ls)
		}
	}

	if bm := buildModeFlag(cfg.Mode); bm != "" {
		args = append(args, "-buildmode="+bm)
	}
	if cfg.LTO != "" {
		args = append(args, "-lto="+cfg.LTO)
	}
	coroMode := strings.TrimSpace(cfg.CoroMode)
	if coroMode == "" && cfg.Target != nil {
		coroMode = strings.TrimSpace(cfg.Target.Scheduler)
	}
	if coroMode != "" {
		args = append(args, "-coro="+coroMode)
	}
	gcProfile := strings.TrimSpace(cfg.GCProfile)
	if gcProfile == "" && cfg.Target != nil {
		gcProfile = strings.TrimSpace(cfg.Target.GC)
	}
	if gcProfile != "" {
		args = append(args, "-gc="+gcProfile)
	}
	if len(cfg.BuildTags) > 0 {
		args = append(args, "-tags="+strings.Join(cfg.BuildTags, ","))
	}
	if len(cfg.LDFlags) > 0 {
		args = append(args, "-ldflags="+strings.Join(cfg.LDFlags, " "))
	}
	if cfg.CompressDWARFSet {
		parsedLD, _ := ParseLDFlags(cfg.LDFlags)
		if !parsedLD.CompressDWARFSet {
			args = append(args, "-ldflags=-compressdwarf="+strconv.FormatBool(cfg.CompressDWARF))
		}
	}
	if cfg.PCLNMode != PCLNEmbedded {
		args = append(args, "-pclntab="+cfg.PCLNMode.String())
	}
	if cfg.PCLNLoad != PCLNLoadLazy {
		args = append(args, "-pclntab-load="+cfg.PCLNLoad.String())
	}
	if cfg.CacheDir != "" {
		args = append(args, "-cache-dir="+cfg.CacheDir)
	}
	gcFlags := slices.Clone(cfg.GCFlags)
	if len(gcFlags) == 0 && cfg.SaturatingFloatToInt {
		gcFlags = []string{"all=-d=converthash=qy"}
	}
	if cfg.GoVersion != "" {
		existingLang, _ := ParseGCFlagsLang(gcFlags)
		if existingLang != cfg.GoVersion {
			if existingLang == "" {
				// Emit GoVersion before user -gcflags so it never overrides
				// later per-package -gcflags under last-match-wins precedence.
				gcFlags = append([]string{"all=-lang=" + cfg.GoVersion}, gcFlags...)
			} else if len(gcFlags) > 0 {
				last := gcFlags[len(gcFlags)-1]
				pat, payload := splitGCFlagsEntry(last)
				if payload == "" {
					payload = "-lang=" + cfg.GoVersion
				} else {
					payload = payload + " -lang=" + cfg.GoVersion
				}
				if pat != "" {
					gcFlags[len(gcFlags)-1] = pat + "=" + payload
				} else {
					gcFlags[len(gcFlags)-1] = payload
				}
			}
		}
	}
	for _, gf := range gcFlags {
		args = append(args, "-gcflags="+gf)
	}
	if cfg.ForceRebuild {
		args = append(args, "-a")
	}
	if cfg.ModMode != "" {
		args = append(args, "-mod="+cfg.ModMode)
	}
	if cfg.ModFile != "" {
		args = append(args, "-modfile="+cfg.ModFile)
	}
	if cfg.ModCacheRW {
		args = append(args, "-modcacherw")
	}
	if cfg.OverlayFile != "" {
		args = append(args, "-overlay="+cfg.OverlayFile)
	}
	if cfg.DebugArtifact != DebugArtifactDefault {
		args = append(args, "-debug-artifact="+cfg.DebugArtifact.String())
	}
	if cfg.DebugTrace != "" {
		args = append(args, "-debug-trace="+cfg.DebugTrace)
	}
	if cfg.TrimPath {
		args = append(args, "-trimpath")
	}
	if cfg.DebugInfo {
		args = append(args, "-g")
	}
	if cfg.Race {
		args = append(args, "-race")
	}
	if cfg.ASan {
		args = append(args, "-asan")
	}
	if cfg.MSan {
		args = append(args, "-msan")
	}
	if cfg.PthreadStackSize > 0 {
		args = append(args, "-pthread-stack-size="+strconv.FormatInt(cfg.PthreadStackSize, 10))
	}
	if cfg.ForceEspClang {
		args = append(args, "-force-esp-clang")
	}
	if cfg.Cover {
		args = append(args, "-cover")
	}
	if s := strings.TrimSpace(cfg.CoverMode); s != "" {
		args = append(args, "-covermode="+s)
	}
	if len(cfg.CoverPkg) > 0 {
		args = append(args, "-coverpkg="+strings.Join(cfg.CoverPkg, ","))
	}
	if cfg.PGOProfile != "" {
		args = append(args, "-pgo="+cfg.PGOProfile)
	}
	if cfg.LLVMPGO != "" {
		args = append(args, "-llvmpgo="+cfg.LLVMPGO)
	}
	if cfg.Jobs > 0 {
		args = append(args, "-j="+strconv.Itoa(cfg.Jobs))
	}

	if subcmd == "test" {
		args = appendTestExecArgs(args, cfg.Test)
	}

	if len(patterns) == 0 {
		args = append(args, ".")
	} else {
		args = append(args, patterns...)
	}
	if subcmd == "test" && len(cfg.Test.Args) > 0 {
		args = append(args, "-args")
		args = append(args, cfg.Test.Args...)
	}
	return args
}

func appendTestExecArgs(args []string, opts TestOptions) []string {
	if opts.CompileOnly {
		args = append(args, "-c")
	}
	if opts.JSON {
		args = append(args, "-json")
	}
	if opts.Exec != "" {
		args = append(args, "-exec="+opts.Exec)
	}
	if opts.Verbose {
		args = append(args, "-v")
	}
	if opts.Run != "" {
		args = append(args, "-run="+opts.Run)
	}
	if opts.Skip != "" {
		args = append(args, "-skip="+opts.Skip)
	}
	if opts.Bench != "" {
		args = append(args, "-bench="+opts.Bench)
	}
	if opts.BenchTime != "" {
		args = append(args, "-benchtime="+opts.BenchTime)
	}
	if opts.BenchMem {
		args = append(args, "-benchmem")
	}
	if opts.HasCount || opts.Count > 0 {
		args = append(args, "-count="+strconv.Itoa(opts.Count))
	}
	if opts.CPU != "" {
		args = append(args, "-cpu="+opts.CPU)
	}
	if opts.Short {
		args = append(args, "-short")
	}
	if opts.Timeout != "" {
		args = append(args, "-timeout="+opts.Timeout)
	}
	if opts.Parallel > 0 {
		args = append(args, "-parallel="+strconv.Itoa(opts.Parallel))
	}
	if opts.FailFast {
		args = append(args, "-failfast")
	}
	if opts.List != "" {
		args = append(args, "-list="+opts.List)
	}
	if opts.FullPath {
		args = append(args, "-fullpath")
	}
	if opts.Shuffle != "" {
		args = append(args, "-shuffle="+opts.Shuffle)
	}
	if opts.OutputDir != "" {
		args = append(args, "-outputdir="+opts.OutputDir)
	}
	if opts.CPUProfile != "" {
		args = append(args, "-cpuprofile="+opts.CPUProfile)
	}
	if opts.MemProfile != "" {
		args = append(args, "-memprofile="+opts.MemProfile)
	}
	if opts.HasMemProfileRate || opts.MemProfileRate > 0 {
		args = append(args, "-memprofilerate="+strconv.Itoa(opts.MemProfileRate))
	}
	if opts.BlockProfile != "" {
		args = append(args, "-blockprofile="+opts.BlockProfile)
	}
	if opts.MutexProfile != "" {
		args = append(args, "-mutexprofile="+opts.MutexProfile)
	}
	if opts.Trace != "" {
		args = append(args, "-trace="+opts.Trace)
	}
	if opts.CoverProfile != "" {
		args = append(args, "-coverprofile="+opts.CoverProfile)
	}
	return args
}

func buildExecEnv(cfg Config) []string {
	env := os.Environ()
	if cfg.Target != nil {
		if cfg.Target.GOOS != "" {
			env = setEnvVar(env, "GOOS", cfg.Target.GOOS)
		}
		if cfg.Target.GOARCH != "" {
			env = setEnvVar(env, "GOARCH", cfg.Target.GOARCH)
		}
	}
	return env
}

func setEnvVar(env []string, key, val string) []string {
	return setEnvVarForOS(runtime.GOOS, env, key, val)
}

func setEnvVarForOS(goos string, env []string, key, val string) []string {
	fold := goos == "windows"
	for i, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if (fold && strings.EqualFold(k, key)) || (!fold && k == key) {
			env[i] = key + "=" + val
			return env
		}
	}
	return append(env, key+"="+val)
}

func validateExecConfig(cfg Config) error {
	if len(cfg.Overlay) > 0 {
		return errors.New("build: ExecDriver does not support in-memory Config.Overlay (use an in-process dag.Driver)")
	}
	if cfg.CRTMode != CRTAuto {
		return fmt.Errorf("build: ExecDriver does not support Config.CRTMode=%s (use an in-process dag.Driver)", cfg.CRTMode)
	}
	if strings.TrimSpace(cfg.WindowsCRT) != "" {
		return fmt.Errorf("build: ExecDriver does not support Config.WindowsCRT=%q (use an in-process dag.Driver)", cfg.WindowsCRT)
	}
	if cfg.Target != nil {
		if strings.TrimSpace(cfg.Target.CRTMode) != "" {
			return fmt.Errorf("build: ExecDriver does not support Target.CRTMode=%q (use an in-process dag.Driver)", cfg.Target.CRTMode)
		}
		if strings.TrimSpace(cfg.Target.WindowsCRT) != "" {
			return fmt.Errorf("build: ExecDriver does not support Target.WindowsCRT=%q (use an in-process dag.Driver)", cfg.Target.WindowsCRT)
		}
	}
	return nil
}

func (d *execDriver) Build(ctx context.Context, cfg Config, patterns ...string) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateExecConfig(cfg); err != nil {
		return nil, err
	}
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}

	args := buildExecArgs("build", cfg, patterns)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cfg.Dir
	cmd.Env = buildExecEnv(cfg)
	var combined bytes.Buffer
	cmd.Stdout = &combined
	cmd.Stderr = &combined
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(combined.String())
		if msg != "" {
			return nil, fmt.Errorf("build: %s build failed: %w\n%s", bin, err, msg)
		}
		return nil, fmt.Errorf("build: %s build failed: %w", bin, err)
	}

	outPath := cfg.OutputPath
	if outPath != "" && !filepath.IsAbs(outPath) && cfg.Dir != "" {
		outPath = filepath.Join(cfg.Dir, outPath)
	}
	res := &Result{OutputPath: outPath}
	if outPath != "" {
		if info, serr := os.Stat(outPath); serr == nil && info.Mode().IsRegular() {
			res.Size = &SizeReport{
				Path:  outPath,
				Total: uint64(info.Size()),
			}
		}
	}
	return res, nil
}

func (d *execDriver) Test(ctx context.Context, cfg Config, patterns ...string) ([]*TestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateExecConfig(cfg); err != nil {
		return nil, err
	}
	bin, err := d.resolveBin()
	if err != nil {
		return nil, err
	}

	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	results := make([]*TestResult, 0, len(patterns))
	for _, pat := range patterns {
		args := buildExecArgs("test", cfg, []string{pat})
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = cfg.Dir
		cmd.Env = buildExecEnv(cfg)
		out, runErr := cmd.CombinedOutput()
		tr := &TestResult{
			PkgPath: pat,
			Passed:  runErr == nil,
			Output:  out,
		}
		results = append(results, tr)
		if runErr != nil {
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) {
				return results, fmt.Errorf("build: %s test %s failed: %w", bin, pat, runErr)
			}
		}
	}
	return results, nil
}

func (d *execDriver) Close() error { return nil }
