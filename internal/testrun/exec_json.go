package testrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/test2json"
)

func hasTestProfileFlags(opts build.TestOptions) bool {
	return strings.TrimSpace(opts.OutputDir) != "" ||
		strings.TrimSpace(opts.CPUProfile) != "" ||
		strings.TrimSpace(opts.MemProfile) != "" ||
		strings.TrimSpace(opts.BlockProfile) != "" ||
		strings.TrimSpace(opts.MutexProfile) != "" ||
		strings.TrimSpace(opts.Trace) != ""
}

func validateTestCPUOption(cpu string) error {
	s := strings.TrimSpace(cpu)
	if s == "" {
		return nil
	}
	for _, part := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n <= 0 {
			return fmt.Errorf("dag: invalid test -cpu %q (expected comma-separated positive integers)", cpu)
		}
	}
	return nil
}

func validateShuffleOption(shuffle string) error {
	s := strings.TrimSpace(shuffle)
	if s == "" || s == "off" || s == "on" {
		return nil
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return fmt.Errorf("dag: invalid test -shuffle %q (expected off, on, or integer seed)", shuffle)
	}
	return nil
}

func buildTestExecCommand(ctx context.Context, binPath string, binArgs []string, execProg string) (*exec.Cmd, error) {
	if strings.TrimSpace(execProg) == "" {
		return exec.CommandContext(ctx, binPath, binArgs...), nil
	}
	parts, err := build.SplitFlagString(execProg)
	if err != nil {
		return nil, fmt.Errorf("dag: invalid -exec %q: %w", execProg, err)
	}
	if len(parts) == 0 {
		return exec.CommandContext(ctx, binPath, binArgs...), nil
	}
	argv := make([]string, 0, len(parts)-1+1+len(binArgs))
	argv = append(argv, parts[1:]...)
	argv = append(argv, binPath)
	argv = append(argv, binArgs...)
	return exec.CommandContext(ctx, parts[0], argv...), nil
}

func resolveTestOutputDir(outputDir, cfgDir string) string {
	dir := strings.TrimSpace(outputDir)
	if dir == "" {
		dir = strings.TrimSpace(cfgDir)
	} else if !filepath.IsAbs(dir) && strings.TrimSpace(cfgDir) != "" {
		dir = filepath.Join(cfgDir, dir)
	}
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return filepath.Clean(dir)
}

func buildTestBinaryArgsForDir(opts build.TestOptions, cfgDir string) []string {
	var args []string
	if opts.JSON {
		args = append(args, "-test.v=test2json")
	} else if opts.Verbose {
		args = append(args, "-test.v")
	}
	if opts.Run != "" {
		args = append(args, "-test.run="+opts.Run)
	}
	if opts.Skip != "" {
		args = append(args, "-test.skip="+opts.Skip)
	}
	if opts.Bench != "" {
		args = append(args, "-test.bench="+opts.Bench)
	}
	if opts.BenchTime != "" {
		args = append(args, "-test.benchtime="+opts.BenchTime)
	}
	if opts.BenchMem {
		args = append(args, "-test.benchmem")
	}
	if opts.HasCount || opts.Count > 0 {
		args = append(args, "-test.count="+strconv.Itoa(opts.Count))
	}
	if s := strings.TrimSpace(opts.CPU); s != "" {
		args = append(args, "-test.cpu="+s)
	}
	if opts.Short {
		args = append(args, "-test.short")
	}
	if s := strings.TrimSpace(opts.Timeout); s != "" {
		args = append(args, "-test.timeout="+s)
	} else {
		args = append(args, "-test.timeout="+defaultTestTimeout)
	}
	if opts.Parallel > 0 {
		args = append(args, "-test.parallel="+strconv.Itoa(opts.Parallel))
	}
	if opts.FailFast {
		args = append(args, "-test.failfast")
	}
	if opts.List != "" {
		args = append(args, "-test.list="+opts.List)
	}
	if opts.FullPath {
		args = append(args, "-test.fullpath")
	}
	if s := strings.TrimSpace(opts.Shuffle); s != "" {
		args = append(args, "-test.shuffle="+s)
	}
	if hasTestProfileFlags(opts) {
		if outDir := resolveTestOutputDir(opts.OutputDir, cfgDir); outDir != "" {
			args = append(args, "-test.outputdir="+outDir)
		}
	}
	if s := strings.TrimSpace(opts.CPUProfile); s != "" {
		args = append(args, "-test.cpuprofile="+s)
	}
	if s := strings.TrimSpace(opts.MemProfile); s != "" {
		args = append(args, "-test.memprofile="+s)
	}
	if opts.HasMemProfileRate || opts.MemProfileRate > 0 {
		args = append(args, "-test.memprofilerate="+strconv.Itoa(opts.MemProfileRate))
	}
	if s := strings.TrimSpace(opts.BlockProfile); s != "" {
		args = append(args, "-test.blockprofile="+s)
	}
	if s := strings.TrimSpace(opts.MutexProfile); s != "" {
		args = append(args, "-test.mutexprofile="+s)
	}
	if s := strings.TrimSpace(opts.Trace); s != "" {
		args = append(args, "-test.trace="+s)
	}
	if s := strings.TrimSpace(opts.CoverProfile); s != "" {
		args = append(args, "-test.coverprofile="+s)
	}
	if len(opts.Args) > 0 {
		args = append(args, opts.Args...)
	}
	return args
}

func emitNoTestFilesOutput(stdout io.Writer, pkgPath string, jsonMode bool) {
	if stdout == nil {
		return
	}
	if !jsonMode {
		fmt.Fprintf(stdout, "?   \t%s\t[no test files]\n", pkgPath)
		return
	}
	conv := test2json.NewConverter(stdout, pkgPath, test2json.Timestamp)
	fmt.Fprintf(conv, "?   \t%s\t[no test files]\n", pkgPath)
	_ = conv.Close()
}

func emitBuildFailedOutput(stdout io.Writer, pkgPath string, buildErr error, jsonMode bool) {
	if stdout == nil {
		return
	}
	if !jsonMode {
		fmt.Fprintf(stdout, "FAIL\t%s [build failed]\n", pkgPath)
		return
	}
	conv := test2json.NewConverter(stdout, pkgPath, test2json.Timestamp)
	conv.SetFailedBuild(pkgPath)
	fmt.Fprintf(conv, "FAIL\t%s [build failed]\n", pkgPath)
	conv.Exited(buildErr)
	_ = conv.Close()
}

func shouldPrintTestExitErr(outBytes []byte, runErr error) bool {
	if runErr == nil {
		return false
	}
	if len(outBytes) == 0 {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) && exitErr.ExitCode() != 1 {
		return true
	}
	return false
}

func runTestBinaryWithOutput(
	ctx context.Context,
	cfg build.Config,
	tgt *testTarget,
	binPath string,
	binArgs []string,
) (outBytes []byte, dur time.Duration, passed bool, execErr error) {
	if strings.TrimSpace(cfg.Test.OutputDir) != "" {
		if outDir := resolveTestOutputDir(cfg.Test.OutputDir, cfg.Dir); outDir != "" {
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				return nil, 0, false, fmt.Errorf("dag: create test -outputdir %q: %w", outDir, err)
			}
		}
	}

	var outBuf lockedBuffer
	var outMu sync.Mutex

	var conv *test2json.Converter
	var convWriter io.Writer
	if cfg.Test.JSON && cfg.Test.Stdout != nil {
		conv = test2json.NewConverter(cfg.Test.Stdout, tgt.pkgPath, test2json.Timestamp)
		convWriter = &lockedWriter{mu: &outMu, w: conv}
	}
	stream := cfg.Test.Verbose || cfg.Test.Bench != "" || cfg.Test.List != ""

	start := time.Now()
	runErr := RunWithETXTBSYRetry(ctx, func() error {
		outBuf.Reset()
		cmd, err := buildTestExecCommand(ctx, binPath, binArgs, cfg.Test.Exec)
		if err != nil {
			return err
		}
		cmd.Dir = tgt.dir
		if convWriter != nil {
			mw := io.MultiWriter(&outBuf, convWriter)
			cmd.Stdout = mw
			cmd.Stderr = mw
		} else {
			if stream && cfg.Test.Stdout != nil {
				cmd.Stdout = io.MultiWriter(&outBuf, &lockedWriter{mu: &outMu, w: cfg.Test.Stdout})
			} else {
				cmd.Stdout = &outBuf
			}
			if stream && cfg.Test.Stderr != nil {
				cmd.Stderr = io.MultiWriter(&outBuf, &lockedWriter{mu: &outMu, w: cfg.Test.Stderr})
			} else if stream && cfg.Test.Stdout != nil {
				cmd.Stderr = io.MultiWriter(&outBuf, &lockedWriter{mu: &outMu, w: cfg.Test.Stdout})
			} else {
				cmd.Stderr = &outBuf
			}
		}
		return cmd.Run()
	})
	dur = time.Since(start)
	outBytes = outBuf.Bytes()
	passed = runErr == nil

	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			if conv != nil {
				conv.Exited(runErr)
				_ = conv.Close()
			}
			return outBytes, dur, false, fmt.Errorf("dag: exec test %s: %w", tgt.pkgPath, runErr)
		}
	}

	if conv != nil {
		if len(outBytes) > 0 && outBytes[len(outBytes)-1] != '\n' {
			_, _ = io.WriteString(conv, "\n")
		}
		if passed {
			fmt.Fprintf(conv, "ok  \t%s\t%.3fs\n", tgt.pkgPath, dur.Seconds())
		} else {
			if shouldPrintTestExitErr(outBytes, runErr) {
				fmt.Fprintf(conv, "%s\n", runErr)
			}
			fmt.Fprintf(conv, "\x16FAIL\t%s\t%.3fs\n", tgt.pkgPath, dur.Seconds())
		}
		conv.Exited(runErr)
		_ = conv.Close()
		return outBytes, dur, passed, nil
	}

	if cfg.Test.Stdout != nil {
		if !passed && !stream && len(outBytes) > 0 {
			_, _ = cfg.Test.Stdout.Write(outBytes)
			if outBytes[len(outBytes)-1] != '\n' {
				_, _ = io.WriteString(cfg.Test.Stdout, "\n")
			}
		} else if !passed && stream && len(outBytes) > 0 && outBytes[len(outBytes)-1] != '\n' {
			_, _ = io.WriteString(cfg.Test.Stdout, "\n")
		}
		if passed {
			if !stream && isTestCoverageEnabled(cfg) {
				if covLine := extractCoverageSummaryLine(outBytes); covLine != "" {
					fmt.Fprintf(cfg.Test.Stdout, "ok  \t%s\t%.3fs\t%s\n", tgt.pkgPath, dur.Seconds(), covLine)
					return outBytes, dur, passed, nil
				}
			}
			fmt.Fprintf(cfg.Test.Stdout, "ok  \t%s\t%.3fs\n", tgt.pkgPath, dur.Seconds())
		} else {
			if shouldPrintTestExitErr(outBytes, runErr) {
				fmt.Fprintf(cfg.Test.Stdout, "%s\n", runErr)
			}
			fmt.Fprintf(cfg.Test.Stdout, "FAIL\t%s\t%.3fs\n", tgt.pkgPath, dur.Seconds())
		}
	}
	return outBytes, dur, passed, nil
}
