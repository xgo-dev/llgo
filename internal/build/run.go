/*
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package build

import (
	stdcontext "context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/shellparse"
)

type testProgram struct {
	coverage         bool
	app              string
	pkgDir           string
	pkgName          string
	temporaryOutputs *OutFmtDetails
	runner           string
	runnerEnv        map[string]string
	profile          string
}

type testRunResult struct {
	failed  bool
	skipped int
}

type testProgramResult struct {
	index   int
	program testProgram
	output  []byte
	err     error
}

const (
	runnerStatusInvalidCommand = "invalid-command"
	runnerStatusNotConfigured  = "not-configured"
	runnerStatusUnavailable    = "unavailable"
	runnerStatusExit           = "exit"
	runnerStatusStart          = "start-error"
	runnerStatusTimeout        = "timeout"
	runnerStatusOutputTimeout  = "output-timeout"
)

// runnerDetails identifies the command boundary that owns a host process.
// Keep this independent from the target command template: aliases such as
// wasm and wasip1 can share a runner while retaining their selected target and
// physical ABI in diagnostics.
type runnerDetails struct {
	phase       string
	target      string
	profile     string
	artifact    string
	packageName string
	timeout     time.Duration
	nativeTest  bool
	waitDelay   time.Duration
}

// runnerFailure preserves the host-runner outcome while adding enough build
// context to reproduce it. In particular, a missing runner and a program that
// deliberately exits non-zero must not collapse into the same bare exec error.
type runnerFailure struct {
	runnerDetails
	runner   string
	status   string
	exitCode int
	err      error
}

func (e *runnerFailure) Error() string {
	var message strings.Builder
	message.WriteString("runner failed")
	if e.phase != "" {
		fmt.Fprintf(&message, ": phase=%s", e.phase)
	}
	if e.target != "" {
		fmt.Fprintf(&message, " target=%s", e.target)
	}
	if e.profile != "" {
		fmt.Fprintf(&message, " profile=%s", e.profile)
	}
	if e.artifact != "" {
		fmt.Fprintf(&message, " artifact=%q", e.artifact)
	}
	if e.runner != "" {
		fmt.Fprintf(&message, " runner=%q", e.runner)
	}
	if e.packageName != "" {
		fmt.Fprintf(&message, " package=%q", e.packageName)
	}
	if e.status != "" {
		fmt.Fprintf(&message, " status=%s", e.status)
	}
	if e.status == runnerStatusTimeout && e.timeout > 0 {
		fmt.Fprintf(&message, " timeout=%s", e.timeout)
	}
	if e.exitCode >= 0 {
		fmt.Fprintf(&message, " exit_code=%d", e.exitCode)
	}
	if e.err != nil {
		fmt.Fprintf(&message, ": %v", e.err)
	}
	return message.String()
}

func (e *runnerFailure) Unwrap() error {
	return e.err
}

// RunnerExitCode reports a guest program's exit status from llgo run. Setup,
// timeout, and test-runner failures are host errors and keep the CLI's status 1.
func RunnerExitCode(err error) (int, bool) {
	var failure *runnerFailure
	if errors.As(err, &failure) && failure.phase == "run" &&
		failure.status == runnerStatusExit && failure.exitCode >= 0 {
		return failure.exitCode, true
	}
	return 0, false
}

func newRunnerFailure(details runnerDetails, runner, status string, exitCode int, err error) error {
	return &runnerFailure{
		runnerDetails: details,
		runner:        runner,
		status:        status,
		exitCode:      exitCode,
		err:           err,
	}
}

func runnerPhase(mode Mode) string {
	switch mode {
	case ModeRun:
		return "run"
	case ModeTest:
		return "test"
	case ModeCmpTest:
		return "cmptest"
	default:
		return "execute"
	}
}

func runNativeTest(commands commandEnv, program testProgram, conf *Config, stdout, stderr io.Writer) error {
	if conf.llvmProfile != nil && conf.llvmProfile.testOutput != "" {
		commands.environ = withEnv(commands.environ, "LLVM_PROFILE_FILE="+conf.llvmProfile.testOutput)
	}
	if conf.TestJSON {
		copyConf := *conf
		copyConf.RunArgs = testJSONArgs(conf.RunArgs)
		conf = &copyConf
	}
	if conf.coverage != nil {
		return runCoveredTest(commands, program, conf, stdout, stderr)
	}
	defer removeOutFmts(program.temporaryOutputs)
	if len(conf.Exec) != 0 {
		if program.pkgDir != "" {
			commands.dir = program.pkgDir
			commands.environ = withEnv(commands.environ, "PWD="+program.pkgDir)
		}
		return runWithExec(commands, program.app, conf,
			runnerDetails{phase: "test", target: conf.Target, profile: program.profile, artifact: program.app, packageName: program.pkgName, timeout: conf.RunnerTimeout},
			stdout, stderr)
	}
	if program.runner != "" {
		// Like native go test, execute each package in its source directory.
		// WASI runners forward PWD explicitly into the guest environment.
		if program.pkgDir != "" {
			commands.dir = program.pkgDir
			commands.environ = withEnv(commands.environ, "PWD="+program.pkgDir)
		}
		return runEmuCmdTo(commands, program.runnerEnv, program.runner, conf.RunArgs, false, conf.PrintCommands,
			runnerDetails{phase: "test", target: conf.Target, profile: program.profile, artifact: program.app, packageName: program.pkgName, timeout: conf.RunnerTimeout},
			stdout, stderr)
	}
	if conf.Target != "" {
		details := runnerDetails{phase: "test", target: conf.Target, profile: program.profile, artifact: program.app, packageName: program.pkgName}
		return newRunnerFailure(details, "", runnerStatusNotConfigured, -1,
			fmt.Errorf("target %s does not have an emulator configured", conf.Target))
	}
	if conf.PrintCommands {
		fmt.Fprintf(stderr, "%s %s\n", program.app, strings.Join(conf.RunArgs, " "))
	}
	// The testing watchdog can itself stall with the runtime. Reuse the
	// independent host deadline, preserving native tests' EOF stdin. A passing
	// test must also finish its inherited output within the pipe-drain grace.
	commands.dir = program.pkgDir
	details := runnerDetails{
		phase:       "test",
		profile:     program.profile,
		artifact:    program.app,
		packageName: program.pkgName,
		timeout:     conf.RunnerTimeout,
		nativeTest:  true,
		waitDelay:   conf.NativeTestWaitDelay,
	}
	// Like cmd/go, allow benchmark and fuzz phases to run indefinitely. Their
	// duration is not governed by the test watchdog. Keep external runners'
	// existing deadlines and the caller's shared configuration unchanged.
	options := parseTestBinaryOptions(conf.RunArgs)
	if options.bench || options.fuzz {
		details.timeout = 0
	}
	err := runHostCommand(commands, program.app, conf.RunArgs, details, nil, stdout, stderr)
	var failure *runnerFailure
	if errors.As(err, &failure) {
		if failure.status == runnerStatusTimeout || failure.status == runnerStatusOutputTimeout {
			return err
		}
		// Native tests retain their original exit errors and diagnostics.
		err = failure.err
	}
	if err == nil {
		return nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		if !program.coverage || !exitErr.Exited() {
			if exitErr.Exited() {
				fmt.Fprintf(stderr, "%s: exit code %d\n", program.app, exitErr.ExitCode())
			} else {
				// Signal termination has no exit code; retain the OS reason.
				fmt.Fprintf(stderr, "%s: %v\n", program.app, exitErr)
			}
		}
	} else {
		fmt.Fprintf(stderr, "failed to run test %s: %v\n", program.app, err)
	}
	return err
}

func runWithExec(commands commandEnv, app string, conf *Config, details runnerDetails, stdout, stderr io.Writer) error {
	args := make([]string, 0, len(conf.Exec)+len(conf.RunArgs))
	args = append(args, conf.Exec[1:]...)
	args = append(args, app)
	args = append(args, conf.RunArgs...)
	if conf.PrintCommands {
		fmt.Fprintf(stderr, "%s %s\n", conf.Exec[0], strings.Join(args, " "))
	}
	return runRunnerCommand(commands, conf.Exec[0], args, details, stdout, stderr)
}

func runNativeTestPrograms(commands commandEnv, programs []testProgram, conf *Config, stdout, stderr io.Writer) testRunResult {
	defer func() {
		// Fail-fast can leave programs unstarted; reclaim their implicit outputs
		// as well as the ones runNativeTest already removed.
		for _, program := range programs {
			removeOutFmts(program.temporaryOutputs)
		}
	}()
	// "go test -c" links test binaries but never executes them. Keep this
	// check at the batch execution boundary so it also applies when several
	// test roots were linked from one shared build graph.
	if conf.CompileOnly {
		return testRunResult{}
	}
	if conf.testOutput == nil {
		copyConf := *conf
		copyConf.testOutput = newTestOutputPolicy(conf, false, len(programs))
		conf = &copyConf
	}
	parallelism := conf.BuildParallelism
	if conf.TestRunSequential {
		parallelism = 1
	}
	return runTestPrograms(programs, parallelism, conf, stdout, stderr,
		func(program testProgram, output io.Writer) error {
			return runNativeTest(commands, program, conf, output, output)
		})
}

func runTestPrograms(
	programs []testProgram,
	parallelism int,
	conf *Config,
	stdout, stderr io.Writer,
	run func(testProgram, io.Writer) error,
) testRunResult {
	if len(programs) == 0 {
		return testRunResult{}
	}
	if parallelism == 0 {
		parallelism = runtime.GOMAXPROCS(0)
	}
	if parallelism < 1 {
		parallelism = 1
	}
	if parallelism > len(programs) {
		parallelism = len(programs)
	}

	results := make(chan testProgramResult, parallelism)
	stdout = &lockedTestWriter{w: stdout}
	stderr = &lockedTestWriter{w: stderr}
	report := testResultReporter(len(programs), stdout)
	start := func(index int) {
		program := programs[index]
		go func() {
			result := runTestProgram(program, conf, len(programs), stdout, stderr,
				func(output io.Writer) error { return run(program, output) })
			result.index = index
			results <- result
		}()
	}

	next := 0
	running := 0
	for next < len(programs) && running < parallelism {
		start(next)
		next++
		running++
	}

	var result testRunResult
	for running != 0 {
		completed := <-results
		report(completed.index, &completed)
		if completed.err != nil {
			result.failed = true
		}
		running--
		if next < len(programs) && !(conf.TestFailFast && result.failed) {
			start(next)
			next++
			running++
		}
	}
	result.skipped = len(programs) - next
	return result
}

func runNative(ctx *context, app, pkgDir, pkgName string, conf *Config, mode Mode) error {
	// Skip execution if CompileOnly is true
	if conf.CompileOnly {
		return nil
	}

	switch mode {
	case ModeRun:
		details := runnerDetails{phase: "run", target: conf.Target, artifact: app, packageName: pkgName, timeout: conf.RunnerTimeout}
		args := make([]string, 0, len(conf.RunArgs)+1)
		if isWasmTarget(conf.Goos) {
			wasmer := os.ExpandEnv(WasmRuntime())
			wasmerArgs := strings.Split(wasmer, " ")
			wasmerCmd := wasmerArgs[0]
			wasmerArgs = wasmerArgs[1:]
			switch wasmer {
			case "wasmtime":
				args = append(args, "--wasm", "multi-memory=true", app)
				args = append(args, conf.RunArgs...)
			case "wasmer":
				envMap := map[string]string{"": app}
				if conf.PCLNMode == PCLNExternal {
					envMap["pclntab"] = pclnSidecarPath(app)
				}
				return runEmuCmd(ctx.commands, envMap, crosscompile.WASIThreadedEmulator,
					conf.RunArgs, false, conf.PrintCommands, details)
			default:
				args = append(args, wasmerArgs...)
				args = append(args, app)
				args = append(args, conf.RunArgs...)
			}
			app = wasmerCmd
		} else {
			args = conf.RunArgs
		}
		if conf.PrintCommands {
			fmt.Fprintf(os.Stderr, "%s %s\n", app, strings.Join(args, " "))
		}
		return runRunnerCommand(ctx.commands, app, args, details, os.Stdout, os.Stderr)
	case ModeCmpTest:
		cmpTest(ctx.commands, pkgDir, pkgName, app, conf)
	}
	return nil
}

func runInEmulator(commands commandEnv, emulator, profile string, envMap map[string]string, pkgDir, pkgName string, conf *Config, mode Mode, verbose bool) error {
	// Skip execution if CompileOnly is true
	if conf.CompileOnly {
		return nil
	}
	details := runnerDetails{
		phase:       runnerPhase(mode),
		target:      conf.Target,
		profile:     profile,
		artifact:    envMap["out"],
		packageName: pkgName,
		timeout:     conf.RunnerTimeout,
	}

	if emulator == "" {
		err := fmt.Errorf("target %s does not have an emulator configured", conf.Target)
		return newRunnerFailure(details, "", runnerStatusNotConfigured, -1, err)
	}
	if verbose {
		fmt.Fprintf(os.Stderr, "Using emulator: %s\n", emulator)
	}

	switch mode {
	case ModeRun, ModeTest:
		return runEmuCmd(commands, envMap, emulator, conf.RunArgs, verbose, conf.PrintCommands, details)
	case ModeCmpTest:
		cmpTest(commands, pkgDir, pkgName, envMap["out"], conf)
		return nil
	}
	return nil
}

// runEmuCmd runs the application in emulator by formatting the emulator command template
func runEmuCmd(commands commandEnv, envMap map[string]string, emulatorTemplate string, runArgs []string, verbose bool, printCmds bool, details runnerDetails) error {
	return runEmuCmdTo(commands, envMap, emulatorTemplate, runArgs, verbose, printCmds, details, os.Stdout, os.Stderr)
}

func runEmuCmdTo(commands commandEnv, envMap map[string]string, emulatorTemplate string, runArgs []string, verbose bool, printCmds bool, details runnerDetails, stdout, stderr io.Writer) error {
	// Expand the emulator command template
	emulatorCmd := emulatorTemplate
	for placeholder, path := range envMap {
		var target string
		if placeholder == "" {
			target = "{}"
		} else {
			target = "{" + placeholder + "}"
		}
		emulatorCmd = strings.ReplaceAll(emulatorCmd, target, path)
	}

	if verbose {
		fmt.Fprintf(stderr, "Running in emulator: %s\n", emulatorCmd)
	}

	// Parse command and arguments safely handling quoted strings
	cmdParts, err := shellparse.Parse(emulatorCmd)
	if err != nil {
		return newRunnerFailure(details, "", runnerStatusInvalidCommand, -1,
			fmt.Errorf("failed to parse emulator command: %w", err))
	}
	if len(cmdParts) == 0 {
		return newRunnerFailure(details, "", runnerStatusInvalidCommand, -1,
			errors.New("empty emulator command"))
	}
	runner, err := crosscompile.ResolveESPQEMU(cmdParts[0], cmdParts[1:])
	if err != nil {
		return newRunnerFailure(details, cmdParts[0], runnerStatusUnavailable, -1, err)
	}
	cmdParts[0] = runner
	if emulatorTemplate == crosscompile.WASIThreadedEmulator {
		if details.phase == "test" {
			// Wasmer tracing and guest stderr share the same stream. Disable
			// engine tracing at its source for tests, while keeping module
			// caching and guest output intact. Ordinary runs retain RUST_LOG.
			commands.environ = withEnv(commands.environ, "RUST_LOG=off")
		}
		// Map the actual working directory so guest PWD, Getwd and Chdir
		// agree even when a test temporarily changes its working directory.
		cwd := commands.dir
		if cwd == "" {
			cwd = "."
		}
		cwd, err = filepath.Abs(cwd)
		if err != nil {
			return newRunnerFailure(details, "", runnerStatusInvalidCommand, -1,
				fmt.Errorf("resolve Wasmer working directory: %w", err))
		}
		workVolume, tempVolume, guestCwd := wasiHostDirectories(cwd, os.TempDir(), runtime.GOOS == "windows")
		for i, part := range cmdParts {
			if part == "--volume=." {
				cmdParts[i] = "--volume=" + workVolume
			} else if part == "--volume=/tmp" {
				cmdParts[i] = "--volume=" + tempVolume
			}
		}
		// wasmer does not inherit host environment variables into the guest.
		// Preserve the raw WASI run/test PWD and PATH contract without exposing
		// every host variable. PWD follows the package directory/preopen.
		cmdParts = slices.Insert(cmdParts, len(cmdParts)-1, "--env=PWD="+guestCwd)
		if sidecar := envMap["pclntab"]; sidecar != "" {
			// Run/test artifacts can live outside both cwd and /tmp (notably
			// macOS's per-user temporary directory). Use a POSIX guest path
			// independent of the host's argv[0] spelling, including on Windows.
			absolute, err := filepath.Abs(sidecar)
			if err != nil {
				return newRunnerFailure(details, "", runnerStatusInvalidCommand, -1, err)
			}
			cmdParts = slices.Insert(cmdParts, len(cmdParts)-1,
				"--volume="+filepath.Dir(absolute)+":/llgo-symbols",
				"--env=LLGO_PCLNTAB=/llgo-symbols/"+filepath.Base(absolute))
		}
		if path := commands.lookup("PATH"); path != "" {
			cmdParts = slices.Insert(cmdParts, len(cmdParts)-1, "--env=PATH="+path)
		}
		// Preserve the reviewed timer-stress profile used by the full audit.
		if stress := commands.lookup("LLGO_STRESS_PROFILE"); stress != "" {
			cmdParts = slices.Insert(cmdParts, len(cmdParts)-1,
				"--env=LLGO_STRESS_PROFILE="+stress)
		}
		// Guest flags such as -test.v must not be parsed as Wasmer options.
		cmdParts = append(cmdParts, "--")
	}

	// Add run arguments to the end
	cmdParts = append(cmdParts, runArgs...)
	if printCmds {
		fmt.Fprintf(stderr, "%s %s\n", cmdParts[0], strings.Join(cmdParts[1:], " "))
	}

	return runRunnerCommand(commands, cmdParts[0], cmdParts[1:], details, stdout, stderr)
}

func wasiHostDirectories(cwd, tempDir string, windows bool) (workVolume, tempVolume, guestCwd string) {
	if windows {
		// Wasmer splits a volume at its last colon. Give drive-letter host
		// paths explicit POSIX guest names, including Go's default /tmp.
		return cwd + ":/work", tempDir + ":/tmp", "/work"
	}
	return cwd, "/tmp", cwd
}

func runRunnerCommand(commands commandEnv, name string, args []string, details runnerDetails, stdout, stderr io.Writer) error {
	return runHostCommand(commands, name, args, details, os.Stdin, stdout, stderr)
}

func runHostCommand(commands commandEnv, name string, args []string, details runnerDetails, stdin io.Reader, stdout, stderr io.Writer) error {
	// The test binary owns its Go-level watchdog. This independent deadline
	// also covers a stalled native watchdog or an external runner that stops
	// forwarding guest termination.
	var runContext stdcontext.Context = stdcontext.Background()
	cancel := func() {}
	if details.timeout > 0 {
		runContext, cancel = stdcontext.WithTimeout(runContext, details.timeout)
	}
	defer cancel()
	cmd := exec.CommandContext(runContext, name, args...)
	commands.configure(cmd)
	cmd.Stdin = stdin
	if details.timeout > 0 {
		var restore func()
		if details.nativeTest {
			restore = configureNativeTestCancellation(cmd)
			cmd.WaitDelay = details.waitDelay
			if cmd.WaitDelay <= 0 {
				cmd.WaitDelay = 5 * time.Second
			}
		} else {
			restore = configureRunnerCancellation(cmd, details.phase == "run")
			cmd.WaitDelay = time.Second
		}
		defer restore()
	}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err != nil && details.timeout > 0 {
		// A failed runner can leave descendants holding output pipes. Wait
		// preserves a nonzero exit status over ErrWaitDelay. An isolated Unix
		// runner group remains killable after its leader exits. Native Unix
		// tests retain their caller's group; Windows needs a Job Object for
		// post-exit descendant cleanup.
		cleanupRunnerAfterExit(cmd)
	}
	if err != nil {
		status := runnerStatusStart
		exitCode := -1
		var exitErr *exec.ExitError
		switch {
		case errors.Is(runContext.Err(), stdcontext.DeadlineExceeded):
			status = runnerStatusTimeout
			err = fmt.Errorf("runner exceeded %s: %w", details.timeout, stdcontext.DeadlineExceeded)
		case errors.Is(err, exec.ErrWaitDelay):
			status = runnerStatusOutputTimeout
			if details.nativeTest {
				err = fmt.Errorf("test I/O incomplete %s after exiting: %w", cmd.WaitDelay, err)
			}
		case errors.As(err, &exitErr):
			status = runnerStatusExit
			exitCode = exitErr.ExitCode()
		case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
			status = runnerStatusUnavailable
		}
		return newRunnerFailure(details, name, status, exitCode, err)
	}
	// Returning normally keeps cleanup of implicit modules and target sidecars reachable.
	return nil
}
