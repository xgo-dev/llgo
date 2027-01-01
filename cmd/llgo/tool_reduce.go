package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/internal/reduce"
)

type optionalIntFlag struct {
	set bool
	val int
}

func (f *optionalIntFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.Itoa(f.val)
}

func (f *optionalIntFlag) Set(s string) error {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return err
	}
	f.set = true
	f.val = v
	return nil
}

func (f *optionalIntFlag) ptr() *int {
	if !f.set {
		return nil
	}
	v := f.val
	return &v
}

type toolReduceFlags struct {
	action       string
	match        string
	matchRE      string
	exitCode     optionalIntFlag
	cmd          string
	outDir       string
	timeout      time.Duration
	maxSteps     int
	compilerMode compilerMode
	verbose      bool
}

func (f *toolReduceFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.action, "action", "", "captured -work action manifest (.json) or -work directory")
	fs.StringVar(&f.match, "match", "", "substring required in replay stdout/stderr")
	fs.StringVar(&f.matchRE, "match-re", "", "regular expression required in replay stdout/stderr")
	fs.Var(&f.exitCode, "exit-code", "expected exit code (default: any non-zero for replay, 0 for -cmd)")
	fs.StringVar(&f.cmd, "cmd", "", "custom oracle command receiving candidate action path as $1 and LLGO_REDUCE_ACTION (exit 0 = interesting)")
	fs.StringVar(&f.outDir, "out", "", "output directory for minimized reproducer bundle, repro.go, and replay.sh")
	fs.DurationVar(&f.timeout, "timeout", reduce.DefaultTimeout, "per-step oracle timeout")
	fs.IntVar(&f.maxSteps, "max-steps", reduce.DefaultMaxSteps, "maximum oracle evaluations (0 = unlimited)")
	f.compilerMode.bind(fs)
	fs.BoolVar(&f.verbose, "v", false, "print reduction progress to stderr")
}

func runToolReduce(workDir string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reduce", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: llgo tool reduce -action <manifest.json|work-dir> (-match <str> | -match-re <re> | -exit-code <N> | -cmd <script>) [-out <dir>] [options]")
		fs.PrintDefaults()
	}
	var fl toolReduceFlags
	fl.bind(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	actionPath := strings.TrimSpace(fl.action)
	if actionPath == "" && fs.NArg() == 1 {
		actionPath = strings.TrimSpace(fs.Arg(0))
	} else if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "llgo tool reduce: unexpected positional arguments")
		fs.Usage()
		return 2
	}
	if actionPath == "" {
		fmt.Fprintln(stderr, "llgo tool reduce: -action <manifest.json|work-dir> is required")
		fs.Usage()
		return 2
	}
	if fl.match == "" && fl.matchRE == "" && !fl.exitCode.set && strings.TrimSpace(fl.cmd) == "" {
		fmt.Fprintln(stderr, "llgo tool reduce: at least one predicate (-match, -match-re, -exit-code, or -cmd) is required")
		fs.Usage()
		return 2
	}
	if fl.timeout <= 0 {
		fmt.Fprintf(stderr, "llgo tool reduce: -timeout must be positive (got %s)\n", fl.timeout)
		return 2
	}
	if fl.maxSteps < 0 {
		fmt.Fprintf(stderr, "llgo tool reduce: -max-steps must be >= 0 (got %d)\n", fl.maxSteps)
		return 2
	}

	actionPath = resolvePathFromDir(workDir, actionPath)
	outDir := ""
	if strings.TrimSpace(fl.outDir) != "" {
		outDir = resolvePathFromDir(workDir, fl.outDir)
	}
	cmdStr := fl.cmd
	if workDir != "" && strings.TrimSpace(cmdStr) != "" && !strings.ContainsAny(cmdStr, " \t\n;|&><$`'\"*?()[]{}") && !filepath.IsAbs(cmdStr) {
		cand := filepath.Join(workDir, cmdStr)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			cmdStr = cand
		}
	}

	var logWriter io.Writer
	if fl.verbose {
		logWriter = stderr
	}
	res, err := reduce.Run(context.Background(), reduce.Options{
		ActionPath: actionPath,
		OutDir:     outDir,
		MaxSteps:   fl.maxSteps,
		Log:        logWriter,
		Predicate: reduce.Predicate{
			Match:        fl.match,
			MatchRE:      fl.matchRE,
			ExitCode:     fl.exitCode.ptr(),
			Cmd:          cmdStr,
			Timeout:      fl.timeout,
			CompilerMode: string(fl.compilerMode),
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "llgo tool reduce: %v\n", err)
		return 1
	}

	fmt.Fprint(stdout, res.FormatReport())
	return 0
}
