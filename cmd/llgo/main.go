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

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const llgoVersion = "newgen-dev"

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, " ") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

type cliFlags struct {
	output      string
	optO0       bool
	optO1       bool
	optO2       bool
	optO3       bool
	optOs       bool
	optOz       bool
	ldflags     multiStringFlag
	debugTrace  string
	cacheDir    string
	gcProfile   string
	coroMode    string
	tags        string
	buildMode   string
	lto         string
	debugInfo   bool
	race        bool
	asan        bool
	cover       bool
	pgo         string
	llvmPGO     string
	jobs        int
	verbose     bool
	targetName  string
	triple      string
	cpu         string
	features    string
	wasmProfile string
}

func (f *cliFlags) optLevel() build.OptLevel {
	switch {
	case f.optO3:
		return build.OptO3
	case f.optO2:
		return build.OptO2
	case f.optO1:
		return build.OptO1
	case f.optOs:
		return build.OptOs
	case f.optOz:
		return build.OptOz
	default:
		return build.OptO0
	}
}

func (f *cliFlags) parseBuildMode() (build.BuildMode, error) {
	switch strings.ToLower(strings.TrimSpace(f.buildMode)) {
	case "", "exe", "default":
		return build.ModeExe, nil
	case "c-archive":
		return build.ModeCArchive, nil
	case "c-shared":
		return build.ModeCShared, nil
	case "plugin":
		return build.ModePlugin, nil
	default:
		return build.ModeExe, fmt.Errorf("unsupported -buildmode %q", f.buildMode)
	}
}

func (f *cliFlags) bind(fs *flag.FlagSet) {
	f.bindWithOutput(fs, true)
}

func (f *cliFlags) bindWithOutput(fs *flag.FlagSet, allowOutput bool) {
	f.bindFlags(fs, allowOutput, true)
}

func (f *cliFlags) bindFlags(fs *flag.FlagSet, allowOutput, includeVerbose bool) {
	if allowOutput {
		fs.StringVar(&f.output, "o", "", "output file path")
	}
	fs.BoolVar(&f.optO0, "O0", false, "optimization level O0")
	fs.BoolVar(&f.optO1, "O1", false, "optimization level O1")
	fs.BoolVar(&f.optO2, "O2", false, "optimization level O2")
	fs.BoolVar(&f.optO3, "O3", false, "optimization level O3")
	fs.BoolVar(&f.optOs, "Os", false, "optimization level Os")
	fs.BoolVar(&f.optOz, "Oz", false, "optimization level Oz")
	fs.Var(&f.ldflags, "ldflags", "linker flags (e.g. -X pkg.Var=val)")
	fs.StringVar(&f.debugTrace, "debug-trace", "", "write Chrome/Perfetto JSON build trace to path")
	fs.StringVar(&f.cacheDir, "cache-dir", "", "on-disk artifact cache directory")
	fs.StringVar(&f.gcProfile, "gc", "", "GC profile (precise|linear|tiny|nogc|bdwgc|arena)")
	fs.StringVar(&f.coroMode, "coro", "", "coroutine mode (stackless|stackful|pthread)")
	fs.StringVar(&f.tags, "tags", "", "comma- or space-separated build tags")
	fs.StringVar(&f.buildMode, "buildmode", "exe", "build mode (exe|c-archive|c-shared|plugin)")
	fs.StringVar(&f.lto, "lto", "", "LTO mode (off|thin|full)")
	fs.BoolVar(&f.debugInfo, "g", false, "emit DWARF debug information")
	fs.BoolVar(&f.race, "race", false, "enable thread sanitizer instrumentation")
	fs.BoolVar(&f.asan, "asan", false, "enable address sanitizer instrumentation")
	fs.BoolVar(&f.cover, "cover", false, "enable coverage instrumentation (not yet supported)")
	fs.StringVar(&f.pgo, "pgo", "", "Go CPU pprof profile path (not yet supported)")
	fs.StringVar(&f.llvmPGO, "llvmpgo", "", "LLVM IR PGO mode or .profdata path")
	fs.IntVar(&f.jobs, "j", 0, "parallel build jobs")
	if includeVerbose {
		fs.BoolVar(&f.verbose, "v", false, "print structured stage timings and cache metrics")
	}
	fs.StringVar(&f.targetName, "target", "", "named target or target JSON path")
	fs.StringVar(&f.triple, "triple", "", "override LLVM target triple")
	fs.StringVar(&f.cpu, "cpu", "", "override target CPU")
	fs.StringVar(&f.features, "features", "", "override target CPU features")
	fs.StringVar(&f.wasmProfile, "wasm-profile", "", "override Wasm profile (wasi|j32|j64)")
}

func (f *cliFlags) validate() error {
	if f.cover {
		return errors.New("-cover coverage instrumentation is not yet supported")
	}
	if pgo := strings.TrimSpace(f.pgo); pgo != "" && !strings.EqualFold(pgo, "off") {
		return fmt.Errorf("-pgo=%q is not yet supported (omit -pgo or pass -pgo=off)", f.pgo)
	}
	if lto := strings.ToLower(strings.TrimSpace(f.lto)); lto != "" && lto != "off" && lto != "thin" && lto != "full" {
		return fmt.Errorf("unsupported -lto %q (expected off|thin|full)", f.lto)
	}
	if _, err := build.ParseLDFlags([]string(f.ldflags)); err != nil {
		return err
	}
	return nil
}

func (f *cliFlags) toBuildConfig(dir string) (build.Config, error) {
	if err := f.validate(); err != nil {
		return build.Config{}, err
	}
	mode, err := f.parseBuildMode()
	if err != nil {
		return build.Config{}, err
	}
	goos := os.Getenv("GOOS")
	goarch := os.Getenv("GOARCH")
	spec, err := target.Resolve(goos, goarch, f.targetName)
	if err != nil {
		return build.Config{}, err
	}
	if s := strings.TrimSpace(f.triple); s != "" {
		spec.Triple = s
	}
	if s := strings.TrimSpace(f.cpu); s != "" {
		spec.CPU = s
	}
	if s := strings.TrimSpace(f.features); s != "" {
		spec.Features = s
	}
	if s := strings.TrimSpace(f.wasmProfile); s != "" {
		spec.WasmProfile = s
	}
	if s := strings.TrimSpace(f.gcProfile); s != "" {
		spec.GC = s
	}
	if s := strings.TrimSpace(f.coroMode); s != "" {
		spec.Scheduler = s
	}

	var tags []string
	if strings.TrimSpace(f.tags) != "" {
		for _, tok := range strings.FieldsFunc(f.tags, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			if tok != "" {
				tags = append(tags, tok)
			}
		}
	}
	cacheDir := strings.TrimSpace(f.cacheDir)
	if cacheDir == "" {
		cacheDir = strings.TrimSpace(os.Getenv("LLGO_CACHE"))
	}
	return build.Config{
		Dir:        dir,
		OutputPath: f.output,
		Target:     spec,
		Mode:       mode,
		OptLevel:   f.optLevel(),
		LTO:        f.lto,
		CoroMode:   f.coroMode,
		GCProfile:  f.gcProfile,
		BuildTags:  tags,
		LDFlags:    slices.Clone([]string(f.ldflags)),
		CacheDir:   cacheDir,
		DebugInfo:  f.debugInfo,
		Race:       f.race,
		ASan:       f.asan,
		LLVMPGO:    f.llvmPGO,
		DebugTrace: f.debugTrace,
		Jobs:       f.jobs,
	}, nil
}

func printMetrics(w io.Writer, m *dag.BuildMetrics) {
	if m == nil {
		return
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
		fl.bind(fs)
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

func newDriverForCLI(cacheDir string) (*dag.Driver, error) {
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
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:   be,
		CacheDir:  effCacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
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
		fmt.Fprintf(stdout, "llgo version %s (%s/%s, clang=%s)\n", llgoVersion, runtime.GOOS, runtime.GOARCH, clangVer)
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

func runBuild(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cliFlags
	fl.bind(fs)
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
	drv, err := newDriverForCLI(cfg.CacheDir)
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

	drv, err := newDriverForCLI(cfg.CacheDir)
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
	drv, err := newDriverForCLI(cfg.CacheDir)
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
