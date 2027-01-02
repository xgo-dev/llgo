package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func printMetrics(w io.Writer, m *dag.BuildMetrics) {
	if m == nil {
		return
	}
	if stats := m.CompilerStats; stats != nil && stats.Processes.Load() > 0 {
		fmt.Fprintf(w, "llgo: compiler_execs=%d compiler_sent=%d compiler_received=%d compiler_spawn=%s\n", stats.Processes.Load(), stats.BytesSent.Load(), stats.BytesReceived.Load(), time.Duration(stats.SpawnNanos.Load()))
	}
	d := m.StageDurations
	var cacheSuffix strings.Builder
	if m.SysrootHits > 0 {
		fmt.Fprintf(&cacheSuffix, " sysroot_hits=%d", m.SysrootHits)
	}
	if m.RemoteHits > 0 {
		fmt.Fprintf(&cacheSuffix, " remote_hits=%d", m.RemoteHits)
	}
	if m.RemotePuts > 0 {
		fmt.Fprintf(&cacheSuffix, " remote_puts=%d", m.RemotePuts)
	}
	if m.RemoteErrors > 0 {
		fmt.Fprintf(&cacheSuffix, " remote_errors=%d", m.RemoteErrors)
	}
	fmt.Fprintf(
		w,
		"llgo: plan_cache_hit=%v dep_summaries_decoded=%d pkgs_loaded=%d pkgs_stage2=%d spec_rewrites=%d spec_pruned=%d cgus_rebuilt=%d cgus_cache_hit=%d relinked=%v size=%d total=%s (load=%s spec=%s cgo=%s stage1=%s stage2=%s ipa=%s codegen_overhead=%s midend=%s lower=%s asm=%s llvm=%s link=%s)%s\n",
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
		d.CodegenOverhead,
		d.MidEnd,
		d.Lower,
		d.Plan9Asm,
		d.LLVM,
		d.Link,
		cacheSuffix.String(),
	)
}

type cleanFlags struct {
	dir      string
	cache    bool
	cacheDir string
}

func bindCleanFlags(fs *flag.FlagSet, f *cleanFlags) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.BoolVar(&f.cache, "cache", false, "remove the LLGo build artifact cache (required to delete cached artifacts)")
	fs.StringVar(&f.cacheDir, "cache-dir", "", "on-disk artifact cache directory to clean (used with -cache)")
}

type runCLIFlags struct {
	cliFlags
	execProg string
	browser  bool
}

func (f *runCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bindWithOutput(fs, false)
	fs.StringVar(&f.execProg, "exec", "", "invoke the compiled binary using xprog")
	fs.BoolVar(&f.browser, "browser", false, "serve js/wasm output over a local loopback HTTP server with COOP/COEP headers")
}

type cliCommand struct {
	name       string
	usage      string
	summary    string
	long       string
	run        func(workDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int
	bindFlags  func(*flag.FlagSet)
	extraFlags string
}

var cliCommands []cliCommand

func goDelegatedCommand(name, usage, summary, long string, buildAware bool) cliCommand {
	return cliCommand{
		name:    name,
		usage:   usage,
		summary: summary,
		long:    long,
		run: func(workDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
			return runGoCommand(name, buildAware, workDir, args, stdin, stdout, stderr)
		},
	}
}

func init() {
	cliCommands = []cliCommand{
		{
			name:    "build",
			usage:   "llgo build [flags] [packages]",
			summary: "compile and link Go packages into a native executable or library",
			long:    "Compile and link Go packages into a native executable or library.",
			run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
				return runBuild(workDir, args, stdout, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl cliFlags
				fl.bind(fs)
			},
		},
		{
			name:    "install",
			usage:   "llgo install [flags] [packages]",
			summary: "compile and install Go packages and executables",
			long:    "Compile and install Go packages and executables into GOBIN or GOPATH/bin.",
			run: func(workDir string, args []string, _ io.Reader, _, stderr io.Writer) int {
				return runInstall(workDir, args, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl cliFlags
				fl.bindWithOutput(fs, false)
			},
		},
		{
			name:    "run",
			usage:   "llgo run [flags] [package] [arguments...]",
			summary: "compile and execute a Go program",
			long:    "Compile and execute a Go program.",
			run:     runExec,
			bindFlags: func(fs *flag.FlagSet) {
				var fl runCLIFlags
				fl.bind(fs)
			},
		},
		{
			name:    "test",
			usage:   "llgo test [flags] [packages] [-args ...]",
			summary: "compile and run Go package tests",
			long:    "Compile and run Go package tests.",
			run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
				return runTest(workDir, args, stdout, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl testCLIFlags
				fl.bind(fs)
			},
			extraFlags: "  -args\n        pass the remainder of the command line to the test binary\n",
		},
		{
			name:    "tool",
			usage:   "llgo tool <tool> [args...]",
			summary: "run specified llgo tool (compile, reduce, symbolize)",
			long:    "Run an LLGo compiler tool (currently supported: compile, reduce, symbolize).",
			run:     runTool,
		},
		flashCommand(),
		monitorCommand(),
		wasmpackCommand(),
		debugCommand(),
		gdbCommand(),
		lldbCommand(),
		{
			name:    "ir",
			usage:   "llgo ir [flags] [packages]",
			summary: "emit LLVM textual IR or inspect/assert function attributes",
			long:    "Emit LLVM textual IR for Go packages. Pass -attrs or -check-attrs to inspect or assert compiler-proven function attributes.",
			run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
				return runIR(workDir, args, stdout, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl irCLIFlags
				fl.bind(fs)
			},
		},
		sizeCommand(),
		ipaCommand(),
		{
			name:    "env",
			usage:   "llgo env [-C dir] [-json] [-changed] [-target name] [-w NAME=VALUE ...] [-u NAME ...] [var ...]",
			summary: "print or update LLGo environment configuration",
			long:    "Print or update LLGo environment configuration. Pass -json for JSON output, -target to inspect resolved target defaults, -changed to print only non-default values, -w NAME=VALUE to persist user overrides, or -u NAME to unset persisted user overrides.",
			run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
				return runEnv(workDir, args, stdout, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl envFlags
				bindEnvFlags(fs, &fl)
			},
		},
		{
			name:    "clean",
			usage:   "llgo clean -cache [-cache-dir dir]",
			summary: "remove cached build artifacts",
			long:    "Remove cached build artifacts. Pass -cache to remove the build artifact cache; without -cache, clean exits without deleting anything.",
			run: func(workDir string, args []string, _ io.Reader, _, stderr io.Writer) int {
				return runClean(workDir, args, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl cleanFlags
				bindCleanFlags(fs, &fl)
			},
		},
		cacheCommand(),
		{
			name:    "bug",
			usage:   "llgo bug [-C dir] [-n]",
			summary: "start a bug report",
			long:    "Prepare an LLGo bug report containing LLGo, LLVM/Clang, and Go environment details. Pass -n to print the report to stdout without opening a browser.",
			run: func(workDir string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
				return runBug(workDir, args, stdout, stderr)
			},
			bindFlags: func(fs *flag.FlagSet) {
				var fl bugFlags
				bindBugFlags(fs, &fl)
			},
		},
		goDelegatedCommand("doc", "llgo doc [doc flags] [package|[package.]symbol[.methodOrField]]", "show documentation for package or symbol", "Show Go documentation for a package or symbol via the Go toolchain.", false),
		goDelegatedCommand("fix", "llgo fix [-target name] [fix flags] [packages]", "update packages to use new APIs", "Run go fix on packages with LLGo build tags and target selection.", true),
		goDelegatedCommand("fmt", "llgo fmt [-n] [-x] [packages]", "gofmt (reformat) package sources", "Format Go package sources via the Go toolchain.", false),
		goDelegatedCommand("generate", "llgo generate [-target name] [generate flags] [file.go... | packages]", "generate Go files by processing source", "Run go generate with LLGo build tags and target selection.", true),
		goDelegatedCommand("get", "llgo get [-target name] [get flags] [packages]", "add dependencies to current module and install them", "Update module dependencies via the Go toolchain with LLGo build tags and target selection.", true),
		goDelegatedCommand("list", "llgo list [-target name] [list flags] [packages]", "list packages or modules", "List packages or modules via the Go toolchain with LLGo build tags and target selection.", true),
		goDelegatedCommand("mod", "llgo mod <command> [arguments]", "module maintenance", "Run Go module maintenance commands via the Go toolchain.", false),
		goDelegatedCommand("vet", "llgo vet [-target name] [vet flags] [packages]", "report likely mistakes in packages", "Run go vet on packages with LLGo build tags and target selection.", true),
		goDelegatedCommand("work", "llgo work <command> [arguments]", "workspace maintenance", "Run Go workspace maintenance commands via the Go toolchain.", false),
		{
			name:    "version",
			usage:   "llgo version",
			summary: "print llgo version and LLVM toolchain info",
			long:    "Print llgo version and LLVM toolchain info.",
			run: func(_ string, _ []string, _ io.Reader, stdout, _ io.Writer) int {
				return runVersion(stdout)
			},
		},
		{
			name:    "help",
			usage:   "llgo help [command]",
			summary: "show help for a command",
			long:    "Show usage information for llgo or a specific subcommand.",
			run: func(_ string, args []string, _ io.Reader, stdout, stderr io.Writer) int {
				return runHelp(args, stdout, stderr)
			},
		},
	}
}

func runVersion(stdout io.Writer) int {
	clangPath := ""
	if fileEnv, err := loadCLIConfigEnv(); err == nil {
		clangPath = pickEnvValue("LLGO_CLANG", fileEnv, "")
	}
	be, err := llvm.New(llvm.Config{ClangPath: clangPath})
	clangVer := "none"
	if err == nil {
		clangVer = be.ClangVersion()
		_ = be.Close()
	}
	fmt.Fprintln(stdout, formatVersion(clangVer))
	return 0
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: llgo <command> [flags] [packages]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "commands:")
	for _, c := range cliCommands {
		fmt.Fprintf(w, "  %-7s  %s\n", c.name, c.summary)
	}
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, `Use "llgo help <command>" for more information.`)
}

func runHelp(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stdout)
		return 0
	}
	if len(args) == 1 {
		switch args[0] {
		case "-h", "-help", "--help":
			usage(stdout)
			return 0
		}
	}
	if len(args) > 1 {
		fmt.Fprintln(stderr, "llgo help: too many arguments")
		usage(stderr)
		return 2
	}
	topic := args[0]
	for _, c := range cliCommands {
		if c.name != topic {
			continue
		}
		fmt.Fprintf(stdout, "usage: %s\n", c.usage)
		fmt.Fprintf(stdout, "\n%s\n", c.long)
		if c.bindFlags != nil || c.extraFlags != "" {
			fmt.Fprintln(stdout, "\nflags:")
			if c.bindFlags != nil {
				fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
				fs.SetOutput(stdout)
				c.bindFlags(fs)
				fs.PrintDefaults()
			}
			if c.extraFlags != "" {
				fmt.Fprint(stdout, c.extraFlags)
			}
		}
		return 0
	}
	fmt.Fprintf(stderr, "llgo help: unknown help topic %q\n", topic)
	usage(stderr)
	return 2
}

func newDriverForCLI(cacheDir string) (*dag.Driver, error) {
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		return nil, fmt.Errorf("read LLGOENV: %w", err)
	}
	cfg := build.Config{CacheDir: cacheDir}
	return newDriverForBuildConfig(&cfg, fileEnv, "")
}

func runCLI(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	dirFlag, rem, foundDir, err := extractLeadingDirFlag(args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo: %v\n", err)
		return 2
	}
	workDir := ""
	if foundDir {
		workDir, err = resolveWorkDir("", dirFlag)
		if err != nil {
			fmt.Fprintf(stderr, "llgo: %v\n", err)
			return 1
		}
	}
	if len(rem) == 0 {
		usage(stderr)
		return 2
	}
	cmd := rem[0]
	rest := rem[1:]

	switch cmd {
	case "-h", "-help", "--help":
		usage(stdout)
		return 0
	}
	for _, c := range cliCommands {
		if c.name == cmd {
			return c.run(workDir, rest, stdin, stdout, stderr)
		}
	}
	fmt.Fprintf(stderr, "llgo: unknown subcommand %q\n", cmd)
	usage(stderr)
	return 2
}

func runClean(preWorkDir string, args []string, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo clean: %v\n", err)
		return code
	}
	fs := flag.NewFlagSet("clean", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cleanFlags
	bindCleanFlags(fs, &fl)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo clean: -C flag must be first")
		return 2
	}
	if !fl.cache {
		return 0
	}
	dir := strings.TrimSpace(fl.cacheDir)
	if dir == "" {
		var err error
		dir, err = effectiveConfigValue("LLGO_CACHE")
		if err != nil {
			fmt.Fprintf(stderr, "llgo clean: read LLGOENV: %v\n", err)
			return 1
		}
	}
	if dir == "" {
		var err error
		dir, err = dag.DefaultCacheDir()
		if err != nil {
			fmt.Fprintf(stderr, "llgo clean: resolve default cache dir: %v\n", err)
			return 1
		}
	}
	_ = wd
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

// Exec emitters run in separate process groups. Let the driver cancel
// and reap them before exiting, even when only the driver gets SIGINT.
func (m compilerMode) buildContext() (context.Context, context.CancelFunc) {
	if m != modeExec {
		return context.Background(), func() {}
	}
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func runBuild(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl cliFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	var trace *dag.ActionTrace
	if fl.work || fl.printActions {
		trace = &dag.ActionTrace{}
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
	drv, err := newDriverForCompilerMode(&cfg, fileEnv, wd, fl.compilerMode, trace)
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
	ctx, stop := fl.compilerMode.buildContext()
	defer stop()
	return executeBuildSession(ctx, drv, sess, cfg, &fl, patterns, stdout, stderr)
}

func buildRunExecCommand(execProg, binPath string, progArgs []string) (*exec.Cmd, error) {
	if strings.TrimSpace(execProg) == "" {
		return exec.Command(binPath, progArgs...), nil
	}
	parts, err := build.SplitFlagString(execProg)
	if err != nil {
		return nil, fmt.Errorf("invalid -exec %q: %w", execProg, err)
	}
	if len(parts) == 0 {
		return exec.Command(binPath, progArgs...), nil
	}
	argv := make([]string, 0, len(parts)-1+1+len(progArgs))
	argv = append(argv, parts[1:]...)
	argv = append(argv, binPath)
	argv = append(argv, progArgs...)
	return exec.Command(parts[0], argv...), nil
}

func runExec(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl runCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.execProg) != "" {
		if _, err := build.SplitFlagString(fl.execProg); err != nil {
			fmt.Fprintf(stderr, "llgo run: invalid -exec %q: %v\n", fl.execProg, err)
			return 2
		}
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

	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	if fl.browser && (cfg.Target == nil || !cfg.Target.IsWasm() || cfg.Target.GOOS != "js") {
		fmt.Fprintln(stderr, "llgo run: -browser requires a js/wasm target")
		return 2
	}
	if fl.emulator && (cfg.Target == nil || strings.TrimSpace(cfg.Target.Emulator) == "") {
		name := ""
		if cfg.Target != nil {
			name = cfg.Target.Name
		}
		fmt.Fprintf(stderr, "llgo run: target %q does not define an emulator\n", name)
		return 1
	}
	if err := validateHostRunTarget(cfg.Target, &fl); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	tmpDir, err := os.MkdirTemp("", "llgo-run-*")
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmpDir)

	binPath := filepath.Join(tmpDir, runBinaryFileName(cfg.Target))
	cfg.OutputPath = binPath

	drv, err := newDriverForCompilerMode(&cfg, fileEnv, wd, fl.compilerMode, nil)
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

	ctx, stop := fl.compilerMode.buildContext()
	res, err := sess.Build(ctx, patterns...)
	stop() // Restore normal terminal signal handling before running the program.
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}
	if _, err := finalizePostLinkArtifacts(res.OutputPath, cfg.Target, cfg, &fl.cliFlags, stderr, stderr, false); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	return executeRunTarget(wd, res.OutputPath, cfg, &fl, progArgs, fileEnv, stdin, stdout, stderr)
}

func runIR(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("ir", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl irCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cfg, err := fl.toBuildConfigWithEnv(wd, true, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"."}
	}
	drv, err := newDriverForIRConfig(&cfg, fileEnv, wd, fl.compilerMode)
	if err != nil {
		fmt.Fprintf(stderr, "llgo ir: %v\n", err)
		return 1
	}
	defer drv.Close()
	if fl.attrs || len(fl.checkAttrs) > 0 {
		return runIRAttrs(wd, &fl, cfg, drv, patterns, stdout, stderr)
	}
	ctx, stop := fl.compilerMode.buildContext()
	defer stop()
	artifacts, metrics, err := drv.InspectPackages(ctx, cfg, false, patterns...)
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
		outPath := resolvePathFromDir(wd, fl.output)
		if err := os.WriteFile(outPath, []byte(sb.String()), 0o644); err != nil {
			fmt.Fprintf(stderr, "llgo ir: write %s: %v\n", outPath, err)
			return 1
		}
		return 0
	}
	_, _ = io.WriteString(stdout, sb.String())
	return 0
}
