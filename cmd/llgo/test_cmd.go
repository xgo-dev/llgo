package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/build"
)

type testCLIFlags struct {
	build       cliFlags
	verbose     bool
	run         string
	skip        string
	bench       string
	benchTime   string
	benchMem    bool
	count       int
	short       bool
	timeout     string
	parallel    int
	failFast    bool
	list        string
	compileOnly bool
	metrics     bool
	printCmds   bool
}

type testCLIExtras struct {
	compilerMode compilerMode
	metrics      bool
	printCmds    bool
}

func (f *testCLIFlags) bind(fs *flag.FlagSet) {
	f.build.bindFlags(fs, true, false)
	fs.StringVar(&f.build.debugTrace, "trace", "", "alias for -debug-trace: write Chrome/Perfetto JSON build trace to path")
	fs.BoolVar(&f.metrics, "metrics", false, "print structured build timings and cache metrics")
	fs.BoolVar(&f.printCmds, "x", false, "print build metrics and test diagnostics")

	fs.BoolVar(&f.verbose, "v", false, "verbose test output (forwards -test.v)")
	fs.StringVar(&f.run, "run", "", "run only tests and examples matching regexp")
	fs.StringVar(&f.skip, "skip", "", "skip tests, benchmarks, and examples matching regexp")
	fs.StringVar(&f.bench, "bench", "", "run benchmarks matching regexp")
	fs.StringVar(&f.benchTime, "benchtime", "", "run enough iterations of each benchmark to take d")
	fs.BoolVar(&f.benchMem, "benchmem", false, "print memory allocation statistics for benchmarks")
	fs.IntVar(&f.count, "count", 0, "run each test and benchmark n times")
	fs.BoolVar(&f.short, "short", false, "tell long-running tests to shorten their run time")
	fs.StringVar(&f.timeout, "timeout", "", "panic test binary after duration d (0 disables)")
	fs.IntVar(&f.parallel, "parallel", 0, "allow parallel execution of test functions up to n")
	fs.BoolVar(&f.failFast, "failfast", false, "do not start new tests after the first test failure")
	fs.StringVar(&f.list, "list", "", "list tests, benchmarks, and examples matching regexp then exit")
	fs.BoolVar(&f.compileOnly, "c", false, "compile the test binary to pkg.test but do not run it")
}

func printTestHelp(w io.Writer) {
	fmt.Fprintln(w, "usage: llgo test [flags] [packages] [-args ...]")
	fmt.Fprintln(w, "\nCompile and run Go package tests.\n\nflags:")
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(w)
	var fl testCLIFlags
	fl.bind(fs)
	fs.PrintDefaults()
	fmt.Fprintln(w, "  -args")
	fmt.Fprintln(w, "        pass the remainder of the command line to the test binary")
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
	"v":         true,
	"run":       true,
	"skip":      true,
	"bench":     true,
	"benchtime": true,
	"benchmem":  true,
	"count":     true,
	"short":     true,
	"timeout":   true,
	"parallel":  true,
	"failfast":  true,
	"list":      true,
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
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var fl testCLIFlags
	fl.bind(fs)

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

	var hasCount, hasParallel bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "count":
			hasCount = true
		case "parallel":
			hasParallel = true
		}
	})
	if hasCount && fl.count < 0 {
		return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("-count must be >= 0 (got %d)", fl.count)
	}
	if hasParallel && fl.parallel <= 0 {
		return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("-parallel must be > 0 (got %d)", fl.parallel)
	}
	if s := strings.TrimSpace(fl.timeout); s != "" {
		if _, err := time.ParseDuration(s); err != nil {
			return build.Config{}, nil, testCLIExtras{}, fmt.Errorf("invalid -timeout %q: %w", fl.timeout, err)
		}
	}

	cfg, err := fl.build.toBuildConfig(wd)
	if err != nil {
		return build.Config{}, nil, testCLIExtras{}, err
	}
	cfg.Test = build.TestOptions{
		CompileOnly: fl.compileOnly,
		Verbose:     fl.verbose,
		Run:         fl.run,
		Skip:        fl.skip,
		Bench:       fl.bench,
		BenchTime:   strings.TrimSpace(fl.benchTime),
		BenchMem:    fl.benchMem,
		Count:       fl.count,
		HasCount:    hasCount,
		Short:       fl.short,
		Timeout:     strings.TrimSpace(fl.timeout),
		Parallel:    fl.parallel,
		FailFast:    fl.failFast,
		List:        fl.list,
		Args:        binArgs,
	}
	extras := testCLIExtras{
		compilerMode: fl.build.compilerMode,
		metrics:      fl.metrics,
		printCmds:    fl.printCmds,
	}
	return cfg, patterns, extras, nil
}

func runTest(args []string, stdout, stderr io.Writer) int {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stderr, "llgo test: %v\n", err)
		return 1
	}
	cfg, patterns, extras, err := parseTestCLIArgs(args, wd, stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(stderr, "llgo test: %v\n", err)
		}
		return 2
	}
	cfg.Test.Stdout = stdout
	cfg.Test.Stderr = stderr

	drv, err := newDriverForCLI(cfg.CacheDir, extras.compilerMode, nil)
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

	results, err := sess.Test(context.Background(), patterns...)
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
