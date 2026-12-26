package main

import (
	"context"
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
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/toolchain"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func printMetrics(w io.Writer, m *dag.BuildMetrics) {
	if m == nil {
		return
	}
	if stats := m.CompilerStats; stats != nil {
		fmt.Fprintf(w, "llgo: compiler_execs=%d compiler_sent=%d compiler_received=%d compiler_start=%s\n", stats.Processes.Load(), stats.BytesSent.Load(), stats.BytesReceived.Load(), time.Duration(stats.StartNanos.Load()))
	}
	d := m.StageDurations
	fmt.Fprintf(
		w,
		"llgo: plan_cache_hit=%v dep_summaries_decoded=%d pkgs_loaded=%d pkgs_stage2=%d spec_rewrites=%d spec_pruned=%d cgus_rebuilt=%d cgus_cache_hit=%d relinked=%v size=%d total=%s (load=%s spec=%s cgo=%s stage1=%s stage2=%s ipa=%s midend=%s lower=%s asm=%s llvm=%s link=%s)\n",
		m.PlanCacheHit,
		m.DepSummariesDecoded,
		m.PackagesLoaded,
		m.PackagesCompiledStage2,
		m.SpecializeRewrites,
		m.SpecializePackagesPruned,
		m.CGUsRebuilt,
		m.CGUsCacheHit,
		m.Relinked,
		m.ArtifactSizeBytes,
		d.Total,
		d.Load,
		d.Specialize,
		d.CGo,
		d.ParseTypecheck,
		d.GoIR,
		d.IPA,
		d.MidEnd,
		d.Lower,
		d.Plan9Asm,
		d.LLVM,
		d.Link,
	)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: llgo <command> [flags] [packages]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "commands:")
	fmt.Fprintln(w, "  build    compile and link Go packages into a native executable or library")
	fmt.Fprintln(w, "  run      compile and execute a Go program")
	fmt.Fprintln(w, "  test     compile and run Go package tests")
	fmt.Fprintln(w, "  tool     run specified llgo tool (e.g. compile)")
	fmt.Fprintln(w, "  ir       emit LLVM textual IR for Go packages")
	fmt.Fprintln(w, "  env      print LLGo environment configuration")
	fmt.Fprintln(w, "  clean    remove cached build artifacts")
	fmt.Fprintln(w, "  version  print llgo version and LLVM toolchain info")
}

func runHelp(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return 0
	}
	switch args[0] {
	case "build":
		fmt.Fprintln(stdout, "usage: llgo build [flags] [packages]")
		fmt.Fprintln(stdout, "\nCompile and link Go packages into a native executable or library.\n\nflags:")
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		fs.SetOutput(stdout)
		var fl cliFlags
		bindBuildFlags(fs, &fl)
		fs.PrintDefaults()
		return 0
	case "run":
		fmt.Fprintln(stdout, "usage: llgo run [flags] [package] [arguments...]")
		fmt.Fprintln(stdout, "\nCompile and execute a Go program.\n\nflags:")
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		fs.SetOutput(stdout)
		var fl cliFlags
		fl.bind(fs)
		fs.PrintDefaults()
		return 0
	case "test":
		printTestHelp(stdout)
		return 0
	case "tool":
		fmt.Fprintln(stdout, "usage: llgo tool <tool> [args...]")
		fmt.Fprintln(stdout, "\nRun an LLGo compiler tool (currently supported: compile).")
		return 0
	case "ir":
		fmt.Fprintln(stdout, "usage: llgo ir [flags] [packages]")
		fmt.Fprintln(stdout, "\nEmit LLVM textual IR for Go packages.\n\nflags:")
		fs := flag.NewFlagSet("ir", flag.ContinueOnError)
		fs.SetOutput(stdout)
		var fl cliFlags
		fl.bind(fs)
		fs.PrintDefaults()
		return 0
	case "clean":
		fmt.Fprintln(stdout, "usage: llgo clean [-cache] [-cache-dir dir]")
		fmt.Fprintln(stdout, "\nRemove cached build artifacts.")
		return 0
	case "env":
		fmt.Fprintln(stdout, "usage: llgo env [var ...]")
		fmt.Fprintln(stdout, "\nPrint LLGo environment configuration.")
		return 0
	case "version":
		fmt.Fprintln(stdout, "usage: llgo version")
		fmt.Fprintln(stdout, "\nPrint llgo version and LLVM toolchain info.")
		return 0
	default:
		fmt.Fprintf(stderr, "llgo help: unknown help topic %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func newDriverForCLI(cacheDir string, mode compilerMode, trace *dag.ActionTrace) (*dag.Driver, error) {
	effCacheDir := strings.TrimSpace(cacheDir)
	if effCacheDir == "" {
		effCacheDir = strings.TrimSpace(os.Getenv("LLGO_CACHE"))
	}
	if effCacheDir == "" {
		dir, err := dag.DefaultCacheDir()
		if err != nil {
			return nil, err
		}
		effCacheDir = dir
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		return nil, err
	}
	client, err := mode.client()
	if err != nil {
		_ = be.Close()
		return nil, err
	}
	drv, err := dag.NewDriver(dag.DriverConfig{
		Compiler:    client,
		ActionTrace: trace,
		Backend:     be,
		CacheDir:    effCacheDir,
		ClangPath:   be.ClangPath(),
	})
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		_ = be.Close()
		return nil, err
	}
	return drv, nil
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "-h", "-help", "--help":
		usage(stdout)
		return 0

	case "help":
		return runHelp(rest, stdout, stderr)

	case "version":
		be, err := llvm.New(llvm.Config{})
		clangVer := "none"
		if err == nil {
			clangVer = be.ClangVersion()
			_ = be.Close()
		}
		fmt.Fprintln(stdout, formatVersion(clangVer))
		return 0

	case "env":
		return runEnv(rest, stdout, stderr)

	case "clean":
		return runClean(rest, stderr)

	case "build":
		return runBuild(rest, stderr)

	case "run":
		return runExec(rest, stdin, stdout, stderr)

	case "test":
		return runTest(rest, stdout, stderr)

	case "tool":
		return runTool(rest, stdout, stderr)

	case "ir":
		return runIR(rest, stdout, stderr)

	default:
		fmt.Fprintf(stderr, "llgo: unknown subcommand %q\n", cmd)
		usage(stderr)
		return 2
	}
}

func runEnv(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("env", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	goos := os.Getenv("GOOS")
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := os.Getenv("GOARCH")
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	goroot := os.Getenv("GOROOT")
	if goTC, err := toolchain.ResolveGo(toolchain.GoOptions{}); err == nil {
		goroot = goTC.GOROOT
	}
	cacheDir := strings.TrimSpace(os.Getenv("LLGO_CACHE"))
	if cacheDir == "" {
		if dir, err := dag.DefaultCacheDir(); err == nil {
			cacheDir = dir
		}
	}
	clangPath := ""
	if be, err := llvm.New(llvm.Config{}); err == nil {
		clangPath = be.ClangPath()
		_ = be.Close()
	}

	vars := []struct {
		k string
		v string
	}{
		{"GOOS", goos},
		{"GOARCH", goarch},
		{"GOROOT", goroot},
		{"LLGO_ROOT", resolveLLGORoot()},
		{"LLGO_CACHE", cacheDir},
		{"LLGO_CLANG", clangPath},
	}

	want := fs.Args()
	if len(want) == 0 {
		for _, kv := range vars {
			fmt.Fprintf(stdout, "%s=%q\n", kv.k, kv.v)
		}
		return 0
	}
	lookup := make(map[string]string, len(vars))
	for _, kv := range vars {
		lookup[kv.k] = kv.v
	}
	for _, name := range want {
		if v, ok := lookup[name]; ok {
			fmt.Fprintln(stdout, v)
		} else {
			fmt.Fprintln(stdout, os.Getenv(name))
		}
	}
	return 0
}

func runClean(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cleanCache bool
	var cacheDir string
	fs.BoolVar(&cleanCache, "cache", false, "remove the LLGo build artifact cache")
	fs.StringVar(&cacheDir, "cache-dir", "", "on-disk artifact cache directory to clean")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !cleanCache {
		return 0
	}
	dir := strings.TrimSpace(cacheDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("LLGO_CACHE"))
	}
	if dir == "" {
		var err error
		dir, err = dag.DefaultCacheDir()
		if err != nil {
			fmt.Fprintf(stderr, "llgo clean: resolve default cache dir: %v\n", err)
			return 1
		}
	}
	if dir == "" || !filepath.IsAbs(dir) {
		fmt.Fprintf(stderr, "llgo clean: refusing to remove relative or empty cache path %q\n", dir)
		return 1
	}
	clean := filepath.Clean(dir)
	if clean == filepath.Dir(clean) {
		fmt.Fprintf(stderr, "llgo clean: refusing to remove root cache path %q\n", dir)
		return 1
	}
	info, err := os.Lstat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		fmt.Fprintf(stderr, "llgo clean: stat cache %q: %v\n", clean, err)
		return 1
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		fmt.Fprintf(stderr, "llgo clean: refusing to remove non-directory cache path %q\n", clean)
		return 1
	}
	if !dag.IsDiskCacheDir(clean) {
		fmt.Fprintf(stderr, "llgo clean: refusing to remove %q: missing LLGo cache marker %q\n", clean, dag.DiskCacheMarkerFile)
		return 1
	}
	if err := os.RemoveAll(clean); err != nil {
		fmt.Fprintf(stderr, "llgo clean: remove cache %q: %v\n", clean, err)
		return 1
	}
	return 0
}

func bindBuildFlags(fs *flag.FlagSet, fl *cliFlags) {
	fl.bind(fs)
	fs.BoolVar(&fl.work, "work", false, "save compiler inputs for replay and print WORK")
	fs.BoolVar(&fl.printActions, "x", false, "print executed compiler actions or replay commands with -work")
}

func runBuild(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cliFlags
	bindBuildFlags(fs, &fl)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	cfg, err := fl.toBuildConfig(wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	var trace *dag.ActionTrace
	if fl.work || fl.printActions {
		trace = &dag.ActionTrace{Config: cfg}
		if fl.work {
			trace.WorkDir, err = os.MkdirTemp("", "llgo-work-*")
			if err != nil {
				fmt.Fprintf(stderr, "llgo build: %v\n", err)
				return 1
			}
			fmt.Fprintf(stderr, "WORK=%s\n", trace.WorkDir)
		}
		if fl.printActions {
			trace.Log = stderr
		}
	}
	drv, err := newDriverForCLI(cfg.CacheDir, fl.compilerMode, trace)
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	defer sess.Close()

	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	if _, err := sess.Build(context.Background(), patterns...); err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}
	return 0
}

func runExec(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cliFlags
	fl.bindWithOutput(fs, false)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pos := fs.Args()
	var patterns []string
	var progArgs []string
	if sep := slices.Index(pos, "--"); sep >= 0 {
		patterns = pos[:sep]
		progArgs = pos[sep+1:]
	} else if len(pos) > 0 && strings.HasSuffix(pos[0], ".go") {
		i := 0
		for i < len(pos) && strings.HasSuffix(pos[i], ".go") {
			i++
		}
		patterns = pos[:i]
		progArgs = pos[i:]
	} else if len(pos) > 0 {
		patterns = pos[:1]
		progArgs = pos[1:]
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	cfg, err := fl.toBuildConfig(wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	tmpDir, err := os.MkdirTemp("", "llgo-run-*")
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmpDir)

	binPath := filepath.Join(tmpDir, "llgo-run-bin")
	if cfg.Target != nil && cfg.Target.IsWindows() {
		binPath += ".exe"
	}
	cfg.OutputPath = binPath

	drv, err := newDriverForCLI(cfg.CacheDir, fl.compilerMode, nil)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	defer sess.Close()

	if _, err := sess.Build(context.Background(), patterns...); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}

	cmd := exec.Command(binPath, progArgs...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr, "llgo run: exec %s: %v\n", binPath, err)
		return 1
	}
	return 0
}

func runIR(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ir", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cliFlags
	fl.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	cfg, err := fl.toBuildConfig(wd)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	drv, err := newDriverForCLI(cfg.CacheDir, fl.compilerMode, nil)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	defer drv.Close()

	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	artifacts, metrics, err := drv.InspectPackages(context.Background(), cfg, false, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, metrics)
	}

	pkgs := make([]string, 0, len(artifacts))
	for p := range artifacts {
		pkgs = append(pkgs, p)
	}
	slices.Sort(pkgs)

	var sb strings.Builder
	for i, p := range pkgs {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString("; === Package: ")
		sb.WriteString(p)
		sb.WriteString(" ===\n")
		sb.WriteString(artifacts[p].IR)
	}
	if fl.output != "" {
		if err := os.WriteFile(fl.output, []byte(sb.String()), 0o644); err != nil {
			fmt.Fprintf(stderr, "llgo ir: write %s: %v\n", fl.output, err)
			return 1
		}
		return 0
	}
	_, _ = io.WriteString(stdout, sb.String())
	return 0
}
