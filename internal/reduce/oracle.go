package reduce

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultTimeout is the default per-step oracle execution timeout.
	DefaultTimeout = 30 * time.Second
	// DefaultMaxSteps is the default safety bound on oracle evaluations.
	DefaultMaxSteps = 1000
	maxOracleOutput = 4 << 20 // 4 MiB cap on captured oracle output
)

var errBudgetReached = errors.New("reduce: max-steps budget reached")

// Predicate defines when a candidate action bundle is considered "interesting"
// (reproduces the target bug or diagnostic).
type Predicate struct {
	Match        string        // Required substring in combined stdout/stderr
	MatchRE      string        // Required regular expression in combined stdout/stderr
	ExitCode     *int          // Optional exact exit code (nil = any non-zero for replay, 0 for custom -cmd)
	Cmd          string        // Optional custom oracle command ($1 / LLGO_REDUCE_ACTION)
	Timeout      time.Duration // Per-step timeout (defaults to DefaultTimeout)
	CompilerMode string        // "inprocess" (default) or "exec"
	ReplayBin    string        // Path to llgo executable (defaults to os.Executable)
}

// OracleResult records the outcome of a single oracle evaluation.
type OracleResult struct {
	Interesting bool
	ExitCode    int
	TimedOut    bool
	Output      string
}

// Oracle evaluates whether a staged candidate action manifest reproduces the
// target failure predicate.
type Oracle interface {
	Check(ctx context.Context, manifestPath, action string) (OracleResult, error)
}

// ExecOracle runs either `llgo tool compile -replay` or a user-supplied custom
// oracle script in an isolated subprocess with bounded timeout and output.
type ExecOracle struct {
	pred Predicate
	re   *regexp.Regexp
	bin  string
	mode string
}

// NewExecOracle validates p and constructs a subprocess-backed Oracle.
func NewExecOracle(p Predicate) (*ExecOracle, error) {
	if p.Match == "" && p.MatchRE == "" && p.ExitCode == nil && strings.TrimSpace(p.Cmd) == "" {
		return nil, errors.New("reduce: at least one predicate (-match, -match-re, -exit-code, or -cmd) is required")
	}
	var re *regexp.Regexp
	if p.MatchRE != "" {
		var err error
		re, err = regexp.Compile(p.MatchRE)
		if err != nil {
			return nil, fmt.Errorf("reduce: invalid -match-re %q: %w", p.MatchRE, err)
		}
	}
	if p.Timeout <= 0 {
		p.Timeout = DefaultTimeout
	}
	mode := strings.TrimSpace(p.CompilerMode)
	if mode == "" {
		mode = "inprocess"
	}
	if mode != "inprocess" && mode != "exec" {
		return nil, fmt.Errorf("reduce: unsupported -compiler-mode %q (expected inprocess or exec)", mode)
	}
	bin := p.ReplayBin
	if bin == "" {
		var err error
		bin, err = os.Executable()
		if err != nil && strings.TrimSpace(p.Cmd) == "" {
			return nil, fmt.Errorf("reduce: locate llgo executable: %w", err)
		}
	}
	return &ExecOracle{
		pred: p,
		re:   re,
		bin:  bin,
		mode: mode,
	}, nil
}

// Check executes the predicate against manifestPath.
func (o *ExecOracle) Check(ctx context.Context, manifestPath, action string) (OracleResult, error) {
	if err := ctx.Err(); err != nil {
		return OracleResult{}, err
	}
	stepCtx, cancel := context.WithTimeout(ctx, o.pred.Timeout)
	defer cancel()

	var cmd *exec.Cmd
	if strings.TrimSpace(o.pred.Cmd) != "" {
		cmd = buildCustomOracleCmd(stepCtx, o.pred.Cmd, manifestPath)
		env := append(os.Environ(),
			"LLGO_REDUCE_ACTION="+manifestPath,
			"LLGO_REDUCE_ACTION_DIR="+filepath.Dir(manifestPath),
			"LLGO_REDUCE_EMIT="+action,
		)
		if o.bin != "" {
			env = append(env, "LLGO_REDUCE_LLGO="+o.bin)
		}
		cmd.Env = env
	} else {
		tmpDir, err := os.MkdirTemp("", "llgo-reduce-out-*")
		if err != nil {
			return OracleResult{}, fmt.Errorf("reduce: create oracle output dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		tmpOut := filepath.Join(tmpDir, "candidate.out")
		args := []string{
			"tool", "compile",
			"-compiler-mode=" + o.mode,
			"-replay", manifestPath,
			"-emit=" + action,
			"-o", tmpOut,
		}
		cmd = exec.CommandContext(stepCtx, o.bin, args...)
	}
	cmd.WaitDelay = 2 * time.Second

	var buf limitedBuffer
	buf.limit = maxOracleOutput
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return OracleResult{}, ctx.Err()
	}

	res := OracleResult{
		Output: buf.String(),
	}
	if errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			return res, fmt.Errorf("reduce: execute oracle: %w", runErr)
		}
	}

	res.Interesting = o.matches(res)
	return res, nil
}

func (o *ExecOracle) matches(res OracleResult) bool {
	if res.TimedOut {
		return false
	}
	if o.pred.ExitCode != nil {
		if res.ExitCode != *o.pred.ExitCode {
			return false
		}
	} else if strings.TrimSpace(o.pred.Cmd) != "" {
		if res.ExitCode != 0 {
			return false
		}
	} else {
		if res.ExitCode == 0 {
			return false
		}
	}
	if o.pred.Match != "" && !strings.Contains(res.Output, o.pred.Match) {
		return false
	}
	if o.re != nil && !o.re.MatchString(res.Output) {
		return false
	}
	return true
}

func buildCustomOracleCmd(ctx context.Context, script, candidatePath string) *exec.Cmd {
	name, args := buildCustomOracleArgs(runtime.GOOS, script, candidatePath)
	return exec.CommandContext(ctx, name, args...)
}

func buildCustomOracleArgs(goos, script, candidatePath string) (string, []string) {
	trimmed := strings.TrimSpace(script)
	// If script is a single path to an executable file (no shell operators or
	// whitespace), invoke it directly via an absolute path so relative names
	// without "./" do not fail $PATH lookup and $1/%1 is candidatePath.
	if !strings.ContainsAny(trimmed, " \t\n;|&><$`'\"*?()[]{}") {
		if fi, err := os.Stat(trimmed); err == nil && !fi.IsDir() && (goos == "windows" || fi.Mode()&0o111 != 0) {
			execPath := trimmed
			if abs, err := filepath.Abs(trimmed); err == nil {
				execPath = abs
			}
			return execPath, []string{candidatePath}
		}
	}
	if goos == "windows" {
		return "cmd", []string{"/C", script, candidatePath}
	}
	return "/bin/sh", []string{"-c", script, "llgo-reduce", candidatePath}
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if l.limit > 0 && l.buf.Len() < l.limit {
		rem := l.limit - l.buf.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = l.buf.Write(p)
	}
	return origLen, nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

// evalTracker enforces step budgets, deduplicates identical candidates via
// content hashes, and records evaluation statistics.
type evalTracker struct {
	ctx           context.Context
	oracle        Oracle
	action        string
	maxSteps      int
	evals         int
	cacheHits     int
	accepted      int
	budgetReached bool
	cache         map[[32]byte]bool
	log           io.Writer
}

func newEvalTracker(ctx context.Context, oracle Oracle, action string, maxSteps int, log io.Writer) *evalTracker {
	return &evalTracker{
		ctx:      ctx,
		oracle:   oracle,
		action:   action,
		maxSteps: maxSteps,
		cache:    make(map[[32]byte]bool, 64),
		log:      log,
	}
}

func (t *evalTracker) eval(key [32]byte, stageFn func() (string, error)) (bool, error) {
	if err := t.ctx.Err(); err != nil {
		return false, err
	}
	if cached, ok := t.cache[key]; ok {
		t.cacheHits++
		return cached, nil
	}
	if t.maxSteps > 0 && t.evals >= t.maxSteps {
		t.budgetReached = true
		return false, errBudgetReached
	}
	manifestPath, err := stageFn()
	if err != nil {
		return false, err
	}
	t.evals++
	res, err := t.oracle.Check(t.ctx, manifestPath, t.action)
	if err != nil {
		return false, err
	}
	t.cache[key] = res.Interesting
	if res.Interesting {
		t.accepted++
	}
	return res.Interesting, nil
}

func (t *evalTracker) logf(format string, args ...any) {
	if t.log != nil {
		fmt.Fprintf(t.log, format, args...)
	}
}

func truncateOutput(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "\n... (truncated)"
}
