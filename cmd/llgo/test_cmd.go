package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/build"
)

type testCLIFlags struct {
	build          cliFlags
	jsonOut        bool
	execProg       string
	verbose        bool
	run            string
	skip           string
	bench          string
	benchTime      string
	benchMem       bool
	count          int
	cpu            string
	short          bool
	timeout        string
	parallel       int
	failFast       bool
	list           string
	fullPath       bool
	shuffle        string
	outputDir      string
	cpuProfile     string
	memProfile     string
	memProfileRate int
	blockProfile   string
	mutexProfile   string
	trace          string
	coverProfile   string
	compileOnly    bool
	metrics        bool
	printCmds      bool
}

type testCLIExtras struct {
	metrics    bool
	printCmds  bool
	buildFlags cliFlags
}

func (f *testCLIFlags) bind(fs *flag.FlagSet) {
	f.build.bindFlags(fs, true, false)
	fs.BoolVar(&f.metrics, "metrics", false, "print structured build timings and cache metrics")
	fs.BoolVar(&f.printCmds, "x", false, "print build metrics and test diagnostics")

	fs.BoolVar(&f.jsonOut, "json", false, "log verbose output and test results in JSON")
	fs.StringVar(&f.execProg, "exec", "", "invoke the test binary using xprog")
	fs.BoolVar(&f.verbose, "v", false, "verbose test output (forwards -test.v)")
	fs.StringVar(&f.run, "run", "", "run only tests and examples matching regexp")
	fs.StringVar(&f.skip, "skip", "", "skip tests, benchmarks, and examples matching regexp")
	fs.StringVar(&f.bench, "bench", "", "run benchmarks matching regexp")
	fs.StringVar(&f.benchTime, "benchtime", "", "run enough iterations of each benchmark to take d")
	fs.BoolVar(&f.benchMem, "benchmem", false, "print memory allocation statistics for benchmarks")
	fs.IntVar(&f.count, "count", 0, "run each test and benchmark n times")
	fs.StringVar(&f.cpu, "cpu", "", "comma-separated list of GOMAXPROCS values for which tests or benchmarks should be executed")
	fs.BoolVar(&f.short, "short", false, "tell long-running tests to shorten their run time")
	fs.StringVar(&f.timeout, "timeout", "", "panic test binary after duration d (default 10m, 0 disables)")
	fs.IntVar(&f.parallel, "parallel", 0, "allow parallel execution of test functions up to n")
	fs.BoolVar(&f.failFast, "failfast", false, "do not start new tests after the first test failure")
	fs.StringVar(&f.list, "list", "", "list tests, benchmarks, and examples matching regexp then exit")
	fs.BoolVar(&f.fullPath, "fullpath", false, "show full file names in error messages")
	fs.StringVar(&f.shuffle, "shuffle", "", "randomize the execution order of tests and benchmarks (off|on|N)")
	fs.StringVar(&f.outputDir, "outputdir", "", "write profiles and trace files to dir")
	fs.StringVar(&f.cpuProfile, "cpuprofile", "", "write a CPU profile to the specified file before exiting")
	fs.StringVar(&f.memProfile, "memprofile", "", "write an allocation profile to the file after all tests have passed")
	fs.IntVar(&f.memProfileRate, "memprofilerate", 0, "enable more precise (and expensive) memory allocation profiles by setting runtime.MemProfileRate")
	fs.StringVar(&f.blockProfile, "blockprofile", "", "write a goroutine blocking profile to the specified file when all tests are complete")
	fs.StringVar(&f.mutexProfile, "mutexprofile", "", "write a mutex contention profile to the specified file when all tests are complete")
	fs.StringVar(&f.trace, "trace", "", "write an execution trace to the specified file before exiting (forwards -test.trace)")
	fs.StringVar(&f.coverProfile, "coverprofile", "", "write a coverage profile to the file after all tests have passed")
	fs.BoolVar(&f.compileOnly, "c", false, "compile the test binary to pkg.test but do not run it")
}

func isBoolFlag(f *flag.Flag) bool {
	if f == nil {
		return false
	}
	type boolFlag interface {
		IsBoolFlag() bool
	}
	bf, ok := f.Value.(boolFlag)
	return ok && bf.IsBoolFlag()
}

var testPrefixAliases = map[string]bool{
	"v":              true,
	"run":            true,
	"skip":           true,
	"bench":          true,
	"benchtime":      true,
	"benchmem":       true,
	"count":          true,
	"cpu":            true,
	"short":          true,
	"timeout":        true,
	"parallel":       true,
	"failfast":       true,
	"list":           true,
	"fullpath":       true,
	"shuffle":        true,
	"outputdir":      true,
	"cpuprofile":     true,
	"memprofile":     true,
	"memprofilerate": true,
	"blockprofile":   true,
	"mutexprofile":   true,
	"trace":          true,
	"coverprofile":   true,
}

func splitTestCLIArgs(fs *flag.FlagSet, args []string) (flagArgs, patterns, binArgs []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-args" || arg == "--args" {
			binArgs = append(binArgs, args[i+1:]...)
			break
		}
		if arg == "--" {
			patterns = append(patterns, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			patterns = append(patterns, arg)
			continue
		}

		trimmed := strings.TrimLeft(arg, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		f := fs.Lookup(name)
		normalized := arg
		if f == nil {
			if shortName, ok := strings.CutPrefix(name, "test."); ok && testPrefixAliases[shortName] {
				f = fs.Lookup(shortName)
				if hasEq {
					normalized = "-" + shortName + "=" + val
				} else {
					normalized = "-" + shortName
				}
			}
		}
		flagArgs = append(flagArgs, normalized)
		if f != nil && !hasEq && !isBoolFlag(f) && i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}
	return flagArgs, patterns, binArgs
}

func parseTestCLIArgs(args []string, wd string, errOut io.Writer) (build.Config, []string, testCLIExtras, error) {
	return parseTestCLIArgsWithEnv(args, wd, nil, errOut)
}

func parseTestCLIArgsWithEnv(args []string, wd string, fileEnv map[string]string, errOut io.Writer) (build.Config, []string, testCLIExtras, error) {
	if fileEnv == nil {
		var err error
		fileEnv, err = loadCLIConfigEnv()
		if err != nil {
			return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("read LLGOENV: %w", err)
		}
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var fl testCLIFlags
	fl.bind(fs)

	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		return build.Config{}, nil, testCLIExtras{}, err
	}

	flagArgs, patterns, binArgs := splitTestCLIArgs(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return build.Config{}, nil, testCLIExtras{}, err
	}
	if extra := fs.Args(); len(extra) > 0 {
		patterns = append(patterns, extra...)
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	var hasCount, hasParallel, hasMemProfileRate bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "count":
			hasCount = true
		case "parallel":
			hasParallel = true
		case "memprofilerate":
			hasMemProfileRate = true
		}
	})
	if hasCount && fl.count < 0 {
		return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("-count must be >= 0 (got %d)", fl.count)
	}
	if s := strings.TrimSpace(fl.cpu); s != "" && !isValidTestCPUList(s) {
		return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("invalid -cpu %q (expected comma-separated positive integers; use -mcpu to override target CPU)", fl.cpu)
	}
	if hasParallel && fl.parallel <= 0 {
		return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("-parallel must be > 0 (got %d)", fl.parallel)
	}
	if s := strings.TrimSpace(fl.timeout); s != "" {
		if _, err := time.ParseDuration(s); err != nil {
			return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("invalid -timeout %q: %w", fl.timeout, err)
		}
	}
	if s := strings.TrimSpace(fl.shuffle); s != "" && s != "off" && s != "on" {
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("invalid -shuffle %q (expected off, on, or integer seed)", fl.shuffle)
		}
	}
	if strings.TrimSpace(fl.execProg) != "" {
		if _, err := build.SplitFlagString(fl.execProg); err != nil {
			return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("invalid -exec %q: %w", fl.execProg, err)
		}
	}

	if strings.TrimSpace(fl.coverProfile) != "" {
		fl.build.cover = true
	}

	cfg, err := fl.build.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		return build.Config{}, nil, testCLIExtras{}, err
	}
	cfg.Test = build.TestOptions{
		CompileOnly:       fl.compileOnly,
		JSON:              fl.jsonOut,
		Exec:              strings.TrimSpace(fl.execProg),
		Verbose:           fl.verbose,
		Run:               fl.run,
		Skip:              fl.skip,
		Bench:             fl.bench,
		BenchTime:         strings.TrimSpace(fl.benchTime),
		BenchMem:          fl.benchMem,
		Count:             fl.count,
		HasCount:          hasCount,
		CPU:               strings.TrimSpace(fl.cpu),
		Short:             fl.short,
		Timeout:           strings.TrimSpace(fl.timeout),
		Parallel:          fl.parallel,
		FailFast:          fl.failFast,
		List:              fl.list,
		FullPath:          fl.fullPath,
		Shuffle:           strings.TrimSpace(fl.shuffle),
		OutputDir:         strings.TrimSpace(fl.outputDir),
		CPUProfile:        strings.TrimSpace(fl.cpuProfile),
		MemProfile:        strings.TrimSpace(fl.memProfile),
		MemProfileRate:    fl.memProfileRate,
		HasMemProfileRate: hasMemProfileRate,
		BlockProfile:      strings.TrimSpace(fl.blockProfile),
		MutexProfile:      strings.TrimSpace(fl.mutexProfile),
		Trace:             strings.TrimSpace(fl.trace),
		CoverProfile:      strings.TrimSpace(fl.coverProfile),
		Args:              binArgs,
	}
	extras := testCLIExtras{
		metrics:    fl.metrics,
		printCmds:  fl.printCmds,
		buildFlags: fl.build,
	}
	return cfg, patterns, extras, nil
}

func runTest(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo test: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo test: read LLGOENV: %v\n", err)
		return 1
	}
	cfg, patterns, extras, err := parseTestCLIArgsWithEnv(rest, wd, fileEnv, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "llgo test: %v\n", err)
		return 2
	}
	cfg.Test.Stdout = stdout
	cfg.Test.Stderr = stderr
	if extras.buildFlags.emulator && strings.TrimSpace(cfg.Test.Exec) == "" {
		llgoRoot := resolveEffectiveLLGORootInDir(fileEnv, wd)
		emExec, err := resolveTestEmulatorExec(cfg.Target, llgoRoot)
		if err != nil {
			fmt.Fprintf(stderr, "llgo test: %v\n", err)
			return 1
		}
		cfg.Test.Exec = emExec
	}
	reportOut := stderr
	if cfg.Test.CompileOnly && !cfg.Test.JSON {
		reportOut = stdout
	}
	cfg.Test.OnCompiled = func(_, binPath string) error {
		_, err := finalizePostLinkArtifacts(binPath, cfg.Target, cfg, &extras.buildFlags, stderr, reportOut, true)
		return err
	}

	drv, err := newDriverForCompilerMode(&cfg, fileEnv, wd, extras.buildFlags.compilerMode, nil)
	if err != nil {
		fmt.Fprintf(stderr, "llgo test: %v\n", err)
		return 1
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		fmt.Fprintf(stderr, "llgo test: %v\n", err)
		return 1
	}
	defer sess.Close()

	ctx, stop := extras.buildFlags.compilerMode.buildContext()
	defer stop()
	results, err := sess.Test(ctx, patterns...)
	if extras.metrics || extras.printCmds {
		printMetrics(stderr, drv.LastMetrics())
	}
	if err != nil {
		fmt.Fprintf(stderr, "llgo test: %v\n", err)
		return 1
	}
	for _, r := range results {
		if r != nil && !r.Passed {
			return 1
		}
	}
	return 0
}
