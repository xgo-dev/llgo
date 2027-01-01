package goroot

import (
	"bytes"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/modfile"
)

func runCase(t *testing.T, repoRoot, goroot, goCmd, llgoBin string, tc testCase, buildTimeout, runTimeout time.Duration) error {
	return runCaseWithImportCfg(t, repoRoot, goroot, goCmd, llgoBin, "", tc, buildTimeout, runTimeout)
}

func runCaseWithImportCfg(t *testing.T, repoRoot, goroot, goCmd, llgoBin, stdlibImportCfg string, tc testCase, buildTimeout, runTimeout time.Duration) error {
	t.Helper()
	opts, err := parseDirectiveOptions(tc.Directive, tc.DirectiveArg, runTimeout)
	if err != nil {
		return err
	}
	if stdlibImportCfg != "" {
		opts.ExtraEnv = upsertEnv(opts.ExtraEnv, "STDLIB_IMPORTCFG="+stdlibImportCfg)
	}
	externalBaseline, err := needsExternalCgoBaseline(runtime.GOOS, runtime.GOARCH, tc)
	if err != nil {
		return err
	}
	if externalBaseline {
		// Go's internal Windows/ARM64 linker does not resolve CRT references
		// from runtime/cgo when the supported C compiler is LLVM-MinGW. Use
		// the Go tool's standard external-link selection for those baselines.
		opts.ExtraEnv = upsertEnv(opts.ExtraEnv, "GO_EXTLINK_ENABLED=1")
	}
	opts.ExtraEnv = boundedCaseEnv(runtime.GOOS, runtime.GOARCH, tc, opts.ExtraEnv)
	switch tc.Directive {
	case "compile":
		return runCompileCase(t, repoRoot, goroot, llgoBin, tc, opts, buildTimeout)
	case "errorcheck":
		return runErrorCheckCase(t, repoRoot, goroot, llgoBin, tc, opts, buildTimeout)
	case "errorcheckandrundir":
		return runErrorCheckAndRunCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "run", "buildrun":
		return runSingleFileCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "runoutput":
		return runOutputCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "rundir":
		return runDirCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, false, buildTimeout)
	case "runindir":
		return runInDirCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, buildTimeout)
	case "buildrundir":
		return runDirCase(t, repoRoot, goroot, goCmd, llgoBin, tc, opts, true, buildTimeout)
	default:
		return fmt.Errorf("unsupported directive %q", tc.Directive)
	}
}

func boundedCaseEnv(goos, goarch string, tc testCase, extra []string) []string {
	return boundedCaseEnvFor(goos, goarch, runtime.GOMAXPROCS(0), tc, extra)
}

func boundedCaseEnvFor(goos, goarch string, maxProcs int, tc testCase, extra []string) []string {
	if (goos == "linux" && (goarch == "amd64" || goarch == "arm64") || goos == "windows" && (goarch == "amd64" || goarch == "arm64") || goos == "darwin" && goarch == "arm64") &&
		tc.Directive == "runoutput" && tc.RelPath == "rangegen.go" {
		// The generated 6.4 MB compiler torture test exceeded the 4 GiB
		// process-group RSS guard on high-core runners where llgo spawns
		// GOMAXPROCS parallel clang subprocesses outside Go's GOMEMLIMIT.
		// Bound both Go's heap and parallel codegen workers for this case
		// so total process-group RSS stays comfortably below 4 GiB.
		limit := "1GiB"
		if goos == "darwin" && goarch == "arm64" {
			limit = "2GiB"
		}
		out := upsertEnv(extra, "GOMEMLIMIT="+limit)
		if maxProcs > 4 {
			out = upsertEnv(out, "GOMAXPROCS=4")
		}
		return out
	}
	return extra
}

func needsExternalCgoBaseline(goos, goarch string, tc testCase) (bool, error) {
	if goos != "windows" || goarch != "arm64" {
		return false, nil
	}
	filename := filepath.Join(tc.Dir, tc.FileName)
	src, err := os.ReadFile(filename)
	if err != nil {
		return false, fmt.Errorf("read imports from %s: %w", tc.RelPath, err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), filename, src, parser.ImportsOnly)
	if err != nil {
		// Errorcheck inputs deliberately contain malformed syntax. This probe
		// only selects the official Go link mode for otherwise buildable cgo
		// baselines; leave source diagnostics to the directive runner.
		return false, nil
	}
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return false, fmt.Errorf("parse import path in %s: %w", tc.RelPath, err)
		}
		if path == "runtime/cgo" {
			return true, nil
		}
	}
	return false, nil
}

func effectiveBuildTimeout(defaultBuildTimeout, caseTimeout time.Duration) time.Duration {
	if caseTimeout > defaultBuildTimeout {
		return caseTimeout
	}
	return defaultBuildTimeout
}

func prepareCaseWorkspace(repoRoot string) (caseWorkspace, error) {
	root, err := os.MkdirTemp("", "llgo-goroot-*")
	if err != nil {
		return caseWorkspace{}, err
	}
	gopath := filepath.Join(root, "gopath")
	goMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, fmt.Errorf("read repository module path: %w", err)
	}
	modulePath := modfile.ModulePath(goMod)
	if modulePath == "" {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, fmt.Errorf("read repository module path: go.mod has no module directive")
	}
	linkPath := filepath.Join(gopath, "src", filepath.FromSlash(modulePath))
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, err
	}
	if err := os.Symlink(repoRoot, linkPath); err != nil && !errors.Is(err, os.ErrExist) {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, fmt.Errorf("symlink %q -> %q: %w", linkPath, repoRoot, err)
	}
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		_ = os.RemoveAll(root)
		return caseWorkspace{}, err
	}
	return caseWorkspace{
		rootDir: root,
		workDir: workDir,
		gopath:  gopath,
		cleanup: func() { _ = os.RemoveAll(root) },
	}, nil
}

func runnerEnv(repoRoot, goroot, gopath string, extra []string) []string {
	env := append([]string{}, os.Environ()...)
	pathFound := false
	for i, item := range env {
		key, value, _ := strings.Cut(item, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		switch key {
		case "GOROOT":
			env[i] = "GOROOT=" + goroot
		case "GOENV":
			env[i] = "GOENV=off"
		case "GOFLAGS":
			env[i] = "GOFLAGS="
		case "GOTOOLCHAIN":
			env[i] = "GOTOOLCHAIN=local"
		case "LLGO_ROOT":
			env[i] = "LLGO_ROOT=" + repoRoot
		case "GOPATH":
			env[i] = "GOPATH=" + gopath
		case "GO111MODULE":
			env[i] = "GO111MODULE=off"
		case "PATH":
			pathFound = true
			env[i] = "PATH=" + filepath.Join(goroot, "bin") + string(os.PathListSeparator) + value
		}
	}
	if !pathFound {
		env = append(env, "PATH="+filepath.Join(goroot, "bin"))
	}
	env = appendIfMissing(env, "GOROOT="+goroot)
	env = appendIfMissing(env, "GOENV=off")
	env = appendIfMissing(env, "GOFLAGS=")
	env = appendIfMissing(env, "GOTOOLCHAIN=local")
	env = appendIfMissing(env, "LLGO_ROOT="+repoRoot)
	env = appendIfMissing(env, "GOPATH="+gopath)
	env = appendIfMissing(env, "GO111MODULE=off")
	for _, kv := range extra {
		env = upsertEnv(env, kv)
	}
	return env
}

func baselineGoEnv() []string {
	env := append([]string{}, os.Environ()...)
	env = upsertEnv(env, "GOENV=off")
	env = upsertEnv(env, "GOFLAGS=")
	return baselineCgoEnv(upsertEnv(env, "GOTOOLCHAIN=local"))
}

func appendIfMissing(env []string, kv string) []string {
	key := strings.SplitN(kv, "=", 2)[0] + "="
	for _, item := range env {
		if strings.HasPrefix(item, key) {
			return env
		}
	}
	return append(env, kv)
}

func upsertEnv(env []string, kv string) []string {
	key := strings.SplitN(kv, "=", 2)[0] + "="
	for i, item := range env {
		if strings.HasPrefix(item, key) {
			env[i] = kv
			return env
		}
	}
	return append(env, kv)
}

func restoreProcessEnv(env []string, key string) []string {
	prefix := key + "="
	out := env[:0]
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			out = append(out, item)
		}
	}
	if value, ok := os.LookupEnv(key); ok {
		out = append(out, prefix+value)
	}
	return out
}

var runProgramWaitDelay = 5 * time.Second

func runProgram(dir, app string, env []string, timeout time.Duration, args ...string) ([]byte, []byte, int, time.Duration, error) {
	start := time.Now()
	if err := checkSystemMemoryPressure(); err != nil {
		return nil, nil, 0, time.Since(start), err
	}
	cmd := exec.Command(app, args...)
	// A descendant may keep stdout/stderr open after the direct child exits.
	// Do not let the pipe-copy goroutines make Wait unbounded in that case.
	cmd.WaitDelay = runProgramWaitDelay
	configureProcessGroup(cmd)
	cmd.Dir = dir
	cmd.Env = upsertEnv(append([]string{}, env...), "PWD="+dir)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, nil, 0, time.Since(start), err
	}
	tree, treeErr := newProcessTree(cmd)
	if treeErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, nil, 0, time.Since(start), fmt.Errorf("track process tree: %w", treeErr)
	}
	defer tree.close()

	waitCh := make(chan error, 1)
	var waitFinished time.Time
	go func() {
		err := cmd.Wait()
		waitFinished = time.Now()
		waitCh <- err
	}()

	var err error
	var terminationErr error
	var timeoutTimer *time.Timer
	var timeoutCh <-chan time.Time
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
		timeoutTimer = time.NewTimer(timeout)
		timeoutCh = timeoutTimer.C
		defer timeoutTimer.Stop()
	}
	var rssTicker *time.Ticker
	var rssCh <-chan time.Time
	if (*flagMaxRSSMiB > 0 || *flagRSSWarnMiB > 0) && resourceMonitoringSupported() {
		poll := *flagRSSPoll
		if poll <= 0 {
			poll = 100 * time.Millisecond
		}
		rssTicker = time.NewTicker(poll)
		rssCh = rssTicker.C
		defer rssTicker.Stop()
	}
	var memoryTicker *time.Ticker
	var memoryCh <-chan time.Time
	if systemMemoryMonitoringSupported() && (*flagMinMemPct > 0 || *flagMinSwapMiB > 0) {
		poll := *flagMemPoll
		if poll <= 0 {
			poll = time.Second
		}
		memoryTicker = time.NewTicker(poll)
		memoryCh = memoryTicker.C
		defer memoryTicker.Stop()
	}
	var peakRSS uint64
	for {
		// Completion takes priority over a queued sampling tick or timeout,
		// especially when a slow resource query outlives the direct child.
		select {
		case err = <-waitCh:
			goto waited
		default:
		}
		select {
		case <-timeoutCh:
			goto timedOut
		default:
		}
		select {
		case err = <-waitCh:
			goto waited
		case <-timeoutCh:
			goto timedOut
		case <-rssCh:
			rssBytes, rssErr := tree.rss()
			if rssErr != nil {
				continue
			}
			if rssBytes > peakRSS {
				peakRSS = rssBytes
			}
			limitBytes := uint64(*flagMaxRSSMiB) << 20
			if *flagMaxRSSMiB > 0 && rssBytes > limitBytes {
				terminationErr = &resourceLimitError{message: fmt.Sprintf("process-group RSS %s exceeded limit %s", formatBytes(rssBytes), formatBytes(limitBytes))}
				tree.kill()
				err = waitTerminatedProgram(cmd, waitCh, 10*time.Second)
				goto finished
			}
		case <-memoryCh:
			if memoryErr := checkSystemMemoryPressure(); memoryErr != nil {
				terminationErr = memoryErr
				tree.kill()
				err = waitTerminatedProgram(cmd, waitCh, 10*time.Second)
				goto finished
			}
		}
	}

timedOut:
	select {
	case err = <-waitCh:
		goto waited
	default:
	}
	terminationErr = fmt.Errorf("timed out after %s", timeout)
	tree.kill()
	err = waitTerminatedProgram(cmd, waitCh, 10*time.Second)
	goto finished
waited:
	// Receiving waitCh also publishes waitFinished. Preserve the deadline
	// for children that finish late, even if completion and timeout were both
	// queued while a resource query was running.
	if !deadline.IsZero() && waitFinished.After(deadline) {
		terminationErr = fmt.Errorf("timed out after %s", timeout)
	}
	// ErrWaitDelay identifies a pipe-copy timeout after a successful direct
	// child, but an ExitError masks it after a non-zero exit. Either error
	// can therefore leave descendants alive.
	if err != nil || terminationErr != nil {
		tree.kill()
	}
finished:
	if *flagRSSWarnMiB > 0 && peakRSS >= uint64(*flagRSSWarnMiB)<<20 {
		fmt.Fprintf(os.Stderr, "goroot resource warning: %s peak process-group RSS %s\n", filepath.Base(app), formatBytes(peakRSS))
	}
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr):
			exitCode = exitErr.ExitCode()
		default:
			return nil, nil, 0, time.Since(start), err
		}
	}
	elapsed := time.Since(start)
	if terminationErr != nil {
		if exitCode == 0 {
			exitCode = -1
		}
		return stdout.Bytes(), stderr.Bytes(), exitCode, elapsed, terminationErr
	}
	return stdout.Bytes(), stderr.Bytes(), exitCode, elapsed, nil
}

func waitTerminatedProgram(cmd *exec.Cmd, waitCh <-chan error, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-waitCh:
		return err
	case <-timer.C:
		// Returning captured buffers here would race with a still-running pipe
		// copier. Fail the runner instead of abandoning a live Wait goroutine.
		panic(fmt.Sprintf("goroot command %q (pid %d) did not finish within %s after termination", cmd.Args, cmd.Process.Pid, grace))
	}
}

func formatBytes(bytes uint64) string {
	const mib = uint64(1 << 20)
	return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(mib))
}

type resourceLimitError struct {
	message string
}

func (err *resourceLimitError) Error() string { return err.message }

type systemMemoryState struct {
	freePercent int
	swapFree    uint64
	swapPresent bool
}

func checkSystemMemoryPressure() error {
	if !systemMemoryMonitoringSupported() || (*flagMinMemPct <= 0 && *flagMinSwapMiB <= 0) {
		return nil
	}
	state, err := readSystemMemoryState()
	if err != nil {
		return &resourceLimitError{message: fmt.Sprintf("read system memory pressure: %v", err)}
	}
	return validateSystemMemoryState(state)
}

func validateSystemMemoryState(state systemMemoryState) error {
	if *flagMinMemPct > 0 && state.freePercent < *flagMinMemPct {
		return &resourceLimitError{message: fmt.Sprintf("system free memory %d%% is below minimum %d%%", state.freePercent, *flagMinMemPct)}
	}
	if *flagMinSwapMiB > 0 && state.swapPresent {
		minimum := uint64(*flagMinSwapMiB) << 20
		if state.swapFree < minimum {
			return &resourceLimitError{message: fmt.Sprintf("free swap %s is below minimum %s", formatBytes(state.swapFree), formatBytes(minimum))}
		}
	}
	return nil
}

func requireSuccessfulExit(err error, exitCode int) error {
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("process exited with code %d", exitCode)
	}
	return nil
}

func commandFailure(prefix string, elapsed time.Duration, err error, stdout, stderr []byte, exitCode int) error {
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s failed: %v", prefix, err)
	fmt.Fprintf(&msg, "\nduration: %s", elapsed.Round(time.Millisecond))
	if exitCode != 0 {
		fmt.Fprintf(&msg, "\nexit code: %d", exitCode)
	}
	if len(stdout) != 0 {
		fmt.Fprintf(&msg, "\nstdout:\n%s", normalizeOutput(stdout))
	}
	if len(stderr) != 0 {
		fmt.Fprintf(&msg, "\nstderr:\n%s", normalizeOutput(stderr))
	}
	return &commandFailureError{message: msg.String(), cause: err}
}

type commandFailureError struct {
	message string
	cause   error
}

func (err *commandFailureError) Error() string { return err.message }
func (err *commandFailureError) Unwrap() error { return err.cause }

func logSlowCase(t *testing.T, casePath string, goBuildDur, llgoBuildDur, goRunDur, llgoRunDur time.Duration) {
	t.Helper()
	slowBuild := *flagSlowBld > 0 && (goBuildDur >= *flagSlowBld || llgoBuildDur >= *flagSlowBld)
	slowRun := *flagSlowRun > 0 && (goRunDur >= *flagSlowRun || llgoRunDur >= *flagSlowRun)
	if !slowBuild && !slowRun {
		return
	}
	// setup-go's problem matcher treats "file.go: message" as a compiler
	// error, even when the message only reports timing for a passing case.
	fmt.Fprintf(
		os.Stderr,
		"slow goroot case %s (go build=%s, llgo build=%s, go run=%s, llgo run=%s)\n",
		casePath,
		goBuildDur.Round(time.Millisecond),
		llgoBuildDur.Round(time.Millisecond),
		goRunDur.Round(time.Millisecond),
		llgoRunDur.Round(time.Millisecond),
	)
}

func normalizeOutput(in []byte) []byte {
	in = bytes.ReplaceAll(in, []byte("\r\n"), []byte("\n"))
	in = bytes.ReplaceAll(in, []byte("\r"), []byte("\n"))
	lines := bytes.SplitAfter(in, []byte{'\n'})
	if len(lines) == 0 {
		return in
	}
	var out bytes.Buffer
	for _, line := range lines {
		out.WriteString(trimLogTimestampPrefix(string(line)))
	}
	return out.Bytes()
}

func filterNoise(in []byte) []byte {
	lines := bytes.SplitAfter(in, []byte{'\n'})
	if len(lines) == 0 {
		return in
	}
	var out bytes.Buffer
	for _, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		switch {
		case strings.HasPrefix(trimmed, "WARNING: Using LLGO root for devel:"):
			continue
		case strings.HasPrefix(trimmed, "WARNING: LLGO_ROOT is not a valid LLGO root:"):
			continue
		case strings.HasPrefix(trimmed, "ld64.lld: warning:"):
			continue
		case strings.HasPrefix(trimmed, "ld.lld: warning:"):
			continue
		case strings.HasPrefix(trimmed, "ld: warning:"):
			continue
		case strings.Contains(trimmed, "could not import ") && strings.Contains(trimmed, "(no metadata for "):
			continue
		}
		out.Write(line)
	}
	return out.Bytes()
}
