package e2e

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	etxtbsyMaxAttempts = 8
	etxtbsyBaseBackoff = 2 * time.Millisecond
)

func runWithETXTBSYRetry(ctx context.Context, fn func() error) error {
	backoff := etxtbsyBaseBackoff
	var err error
	for attempt := 0; attempt < etxtbsyMaxAttempts; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) || !isETXTBSY(err) {
			return err
		}
		if attempt == etxtbsyMaxAttempts-1 {
			break
		}
		if ctx != nil {
			if cerr := ctx.Err(); cerr != nil {
				return errors.Join(err, cerr)
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return errors.Join(err, ctx.Err())
			case <-timer.C:
			}
		} else {
			time.Sleep(backoff)
		}
		backoff *= 2
	}
	return err
}

var (
	llgoOnce         sync.Once
	resolvedLLGOBin  string
	resolvedLLGOErr  string
	resolvedLLGOSkip string
	llgoTempBinDir   string
	resolvedRepoRoot string
	sharedCachePath  string
)

func TestMain(m *testing.M) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: resolve repo root: %v\n", err)
		os.Exit(1)
	}
	resolvedRepoRoot = repoRoot

	var tempCacheDir string
	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		if absCache, err := filepath.Abs(envCache); err == nil {
			sharedCachePath = absCache
		} else {
			sharedCachePath = envCache
		}
	} else {
		cacheDir, err := os.MkdirTemp("", "llgo-e2e-cache-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e: create temp cache dir: %v\n", err)
			os.Exit(1)
		}
		tempCacheDir = cacheDir
		sharedCachePath = cacheDir
	}

	code := m.Run()
	if llgoTempBinDir != "" {
		_ = os.RemoveAll(llgoTempBinDir)
	}
	if tempCacheDir != "" {
		_ = os.RemoveAll(tempCacheDir)
	}
	os.Exit(code)
}

func resolveExistingBinary(raw string) (string, bool) {
	if filepath.IsAbs(raw) {
		if st, err := os.Stat(raw); err == nil && !st.IsDir() {
			return raw, true
		}
		return "", false
	}
	for _, base := range []string{".", "..", filepath.Join("..", "..")} {
		cand, err := filepath.Abs(filepath.Join(base, raw))
		if err == nil {
			if st, statErr := os.Stat(cand); statErr == nil && !st.IsDir() {
				return cand, true
			}
		}
	}
	if lp, err := exec.LookPath(raw); err == nil {
		return lp, true
	}
	return "", false
}

func llgoBin(t *testing.T) string {
	t.Helper()
	// Honor the documented test/ compiler override precedence matching
	// test/cmd/llgo/command_llgo_test.go.
	for _, envName := range []string{"LLGO_TEST_COMPILER", "LLGO_TEST_LLGO", "LLGO"} {
		if envBin := strings.TrimSpace(os.Getenv(envName)); envBin != "" {
			bin, ok := resolveExistingBinary(envBin)
			if !ok {
				t.Fatalf("e2e: %s=%q does not exist", envName, envBin)
			}
			return bin
		}
	}

	llgoOnce.Do(func() {
		if _, err := os.Stat(filepath.Join(resolvedRepoRoot, "cmd", "llgo")); err != nil {
			if lp, lerr := exec.LookPath("llgo"); lerr == nil {
				resolvedLLGOBin = lp
				return
			}
			resolvedLLGOSkip = "llgo binary not found (set LLGO_TEST_COMPILER, LLGO_TEST_LLGO, or LLGO)"
			return
		}
		binDir, err := os.MkdirTemp("", "llgo-e2e-bin-*")
		if err != nil {
			resolvedLLGOErr = fmt.Sprintf("create temp bin dir: %v", err)
			return
		}
		llgoTempBinDir = binDir
		binPath := filepath.Join(binDir, "llgo")
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		buildCmd := exec.Command("go", "build", "-o", binPath, "./cmd/llgo")
		buildCmd.Dir = resolvedRepoRoot
		buildCmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			resolvedLLGOErr = fmt.Sprintf("go build ./cmd/llgo failed (set LLGO_TEST_COMPILER, LLGO_TEST_LLGO, or LLGO to use a prebuilt binary): %v\n%s", err, string(out))
			return
		}
		resolvedLLGOBin = binPath
	})
	if resolvedLLGOSkip != "" {
		t.Skip(resolvedLLGOSkip)
	}
	if resolvedLLGOErr != "" {
		t.Fatalf("e2e: %s", resolvedLLGOErr)
	}
	return resolvedLLGOBin
}

func sharedE2ECache() string {
	return sharedCachePath
}

// discoverClangPath matches internal/backend/llvm/backend.go: check LLGO_CLANG
// first, then fall back to "clang" on PATH.
func discoverClangPath() (string, error) {
	if env := strings.TrimSpace(os.Getenv("LLGO_CLANG")); env != "" {
		resolved, err := exec.LookPath(env)
		if err != nil {
			return "", fmt.Errorf("LLGO_CLANG %q not found: %w", env, err)
		}
		return resolved, nil
	}
	if resolved, err := exec.LookPath("clang"); err == nil {
		return resolved, nil
	}
	return "", nil
}

func requireClang(t *testing.T) string {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("native compile-link-run tests skipped under wasm")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX native E2E harness skipped on windows")
	}
	return requireClangAnyHost(t)
}

func requireClangAnyHost(t *testing.T) string {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("clang toolchain tests skipped under wasm")
	}
	clangPath, err := discoverClangPath()
	if err != nil {
		t.Fatalf("e2e: %v", err)
	}
	if clangPath == "" {
		t.Skip("clang not found (LLGO_CLANG unset and clang not on PATH); skipping native E2E tests")
	}
	return clangPath
}

func clangSupportsTarget(clangPath, triple string) (bool, string) {
	probe := exec.Command(clangPath, "-x", "ir", "-target", triple, "-c", "-o", os.DevNull, "-")
	probe.Stdin = strings.NewReader(fmt.Sprintf("target triple = %q\ndefine void @f() { ret void }\n", triple))
	out, err := probe.CombinedOutput()
	if err != nil {
		return false, strings.TrimSpace(string(out))
	}
	return true, ""
}

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	return full
}

type buildOpts struct {
	Dir          string
	Output       string
	CacheDir     string
	Opt          string
	GC           string
	Coro         string
	BuildMode    string
	Target       string
	Triple       string
	Features     string
	Tags         string
	LinkerScript string
	PCLNTab      string
	LDFlags      []string
	RawLDFlags   []string
	TrimPath     bool
	DebugInfo    bool
	ASan         bool
	Race         bool
	Verbose      bool
	Jobs         int
	Env          []string
	Patterns     []string
}

func (o buildOpts) commonArgs(t *testing.T, subcmd string) []string {
	t.Helper()
	args := []string{subcmd}
	cacheDir := o.CacheDir
	if cacheDir == "" {
		cacheDir = sharedE2ECache()
	}
	args = append(args, "-cache-dir="+cacheDir)
	if o.Output != "" {
		args = append(args, "-o", o.Output)
	}
	if o.Opt != "" {
		opt := o.Opt
		if !strings.HasPrefix(opt, "-") {
			opt = "-" + opt
		}
		args = append(args, opt)
	}
	if o.GC != "" {
		args = append(args, "-gc="+o.GC)
	}
	if o.Coro != "" {
		args = append(args, "-coro="+o.Coro)
	}
	if o.BuildMode != "" {
		args = append(args, "-buildmode="+o.BuildMode)
	}
	if o.Target != "" {
		args = append(args, "-target="+o.Target)
	}
	if o.Triple != "" {
		args = append(args, "-triple="+o.Triple)
	}
	if o.Features != "" {
		args = append(args, "-features="+o.Features)
	}
	if o.Tags != "" {
		args = append(args, "-tags="+o.Tags)
	}
	if o.LinkerScript != "" {
		args = append(args, "-T="+o.LinkerScript)
	}
	if o.PCLNTab != "" {
		args = append(args, "-pclntab="+o.PCLNTab)
	}
	if o.TrimPath {
		args = append(args, "-trimpath")
	}
	if o.DebugInfo {
		args = append(args, "-g")
	}
	if o.ASan {
		args = append(args, "-asan")
	}
	if o.Race {
		args = append(args, "-race")
	}
	if o.Verbose {
		args = append(args, "-v")
	}
	if o.Jobs > 0 {
		args = append(args, "-j="+strconv.Itoa(o.Jobs))
	}
	for _, lf := range o.LDFlags {
		args = append(args, "-ldflags="+quoteLDFlagToken(lf))
	}
	for _, lf := range o.RawLDFlags {
		args = append(args, "-ldflags="+lf)
	}
	if len(o.Patterns) > 0 {
		args = append(args, o.Patterns...)
	} else {
		args = append(args, ".")
	}
	return args
}

func quoteLDFlagToken(tok string) string {
	if !strings.ContainsAny(tok, " \t'\"") {
		return tok
	}
	escaped := strings.ReplaceAll(tok, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

func buildLLGOEnv(extra []string) []string {
	env := append([]string(nil), os.Environ()...)
	env = append(env, "GOWORK=off")
	if strings.TrimSpace(os.Getenv("LLGO_ROOT")) == "" && resolvedRepoRoot != "" {
		env = append(env, "LLGO_ROOT="+resolvedRepoRoot)
	}
	env = append(env, extra...)
	return env
}

func runLLGOCommand(t *testing.T, dir string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	bin := llgoBin(t)
	env := buildLLGOEnv(extraEnv)
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		cmd.Env = env
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	return stdout.String(), stderr.String(), err
}

func llgoBuildErr(t *testing.T, opts buildOpts) (string, string, error) {
	t.Helper()
	if opts.Output == "" {
		opts.Output = filepath.Join(t.TempDir(), "e2e-app")
		if runtime.GOOS == "windows" && opts.BuildMode == "" && opts.Target == "" {
			opts.Output += ".exe"
		}
	}
	args := opts.commonArgs(t, "build")
	stdout, stderr, err := runLLGOCommand(t, opts.Dir, opts.Env, args...)
	if err != nil {
		return opts.Output, stdout + stderr, err
	}
	return opts.Output, stderr, nil
}

func llgoBuild(t *testing.T, opts buildOpts) (string, string) {
	t.Helper()
	outPath, output, err := llgoBuildErr(t, opts)
	if err != nil {
		t.Fatalf("llgo build failed: %v\noutput:\n%s", err, output)
	}
	return outPath, output
}

func llgoIRErr(t *testing.T, opts buildOpts) (string, string, error) {
	t.Helper()
	args := opts.commonArgs(t, "ir")
	return runLLGOCommand(t, opts.Dir, opts.Env, args...)
}

func llgoIR(t *testing.T, opts buildOpts) string {
	t.Helper()
	stdout, stderr, err := llgoIRErr(t, opts)
	if err != nil {
		t.Fatalf("llgo ir failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if opts.Output != "" {
		outPath := opts.Output
		if !filepath.IsAbs(outPath) && opts.Dir != "" {
			outPath = filepath.Join(opts.Dir, outPath)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read llgo ir output %s: %v", outPath, err)
		}
		return string(data)
	}
	return stdout
}

func extractPackageIR(irDump, pkg string) string {
	header := "; === Package: " + pkg + " ===\n"
	idx := strings.Index(irDump, header)
	if idx < 0 {
		return ""
	}
	rest := irDump[idx+len(header):]
	if next := strings.Index(rest, "\n; === Package: "); next >= 0 {
		return rest[:next]
	}
	return rest
}

func buildAndCompareWithGo(t *testing.T, opts buildOpts) {
	t.Helper()
	wantOut := runStockGoRunRaw(t, opts.Dir)
	binPath, _ := llgoBuild(t, opts)
	gotOut := runNativeBinaryRaw(t, binPath)
	if !bytes.Equal(gotOut, wantOut) {
		t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
	}
}

func runBuiltBinaryCombinedOutput(ctx context.Context, binPath string, extraEnv ...string) ([]byte, error) {
	var out bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		out.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		if len(extraEnv) > 0 {
			cmd.Env = append(os.Environ(), extraEnv...)
		}
		cmd.Stdout = &out
		cmd.Stderr = &out
		return cmd.Run()
	})
	return out.Bytes(), err
}

func runNativeBinaryStreams(t *testing.T, binPath string) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(binPath)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String())
}

func runNativeBinary(t *testing.T, binPath string) string {
	t.Helper()
	stdout, stderr := runNativeBinaryStreams(t, binPath)
	if stdout != "" {
		t.Fatalf("expected empty stdout for builtin println binary %s, got stdout=%q stderr=%q", binPath, stdout, stderr)
	}
	return stderr
}

func runNativeBinaryRaw(t *testing.T, binPath string) []byte {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(binPath)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for stdout binary %s, got stderr=%q", binPath, stderr.String())
	}
	return stdout.Bytes()
}

func runNativeBinaryWithEnv(t *testing.T, binPath string, extraEnv []string, timeout time.Duration) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		if len(extraEnv) > 0 {
			cmd.Env = append(os.Environ(), extraEnv...)
		}
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for %s, got %q", binPath, stderr.String())
	}
	return stdout.Bytes()
}

func runStockGoRunRaw(t *testing.T, modDir string) []byte {
	t.Helper()
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = modDir
	env := append(os.Environ(), "GOWORK=off")
	if os.Getenv("CC") == "" {
		if _, err := exec.LookPath("gcc"); err != nil {
			if clang, cerr := discoverClangPath(); cerr == nil && clang != "" {
				env = append(env, "CGO_ENABLED=1", "CC="+clang)
			}
		}
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("stock `go run .` in %s failed: %v\nstdout:\n%s\nstderr:\n%s", modDir, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes()
}

func runCommandOutput(t *testing.T, name string, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(context.Background(), func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.Command(name, args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("command %s %v failed: %v\nstdout:\n%s\nstderr:\n%s",
			name, args, err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

func binarySymbolNames(t *testing.T, binPath string) []string {
	t.Helper()
	if f, err := macho.Open(binPath); err == nil {
		defer f.Close()
		if f.Symtab == nil {
			t.Fatalf("macho %s has nil symtab", binPath)
		}
		out := make([]string, 0, len(f.Symtab.Syms))
		for _, s := range f.Symtab.Syms {
			out = append(out, s.Name)
		}
		return out
	}
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		syms, err := f.Symbols()
		if err != nil {
			t.Fatalf("elf %s symbols: %v", binPath, err)
		}
		out := make([]string, 0, len(syms))
		for _, s := range syms {
			out = append(out, s.Name)
		}
		return out
	}
	if f, err := pe.Open(binPath); err == nil {
		defer f.Close()
		out := make([]string, 0, len(f.Symbols))
		for _, s := range f.Symbols {
			out = append(out, s.Name)
		}
		return out
	}
	t.Fatalf("unsupported binary format for symbol inspection: %s", binPath)
	return nil
}

func assertSymbolsAbsent(t *testing.T, syms []string, forbidden ...string) {
	t.Helper()
	for _, sym := range syms {
		for _, f := range forbidden {
			if strings.Contains(sym, f) {
				t.Fatalf("binary unexpectedly retained pruned symbol %q (matched %q)", sym, f)
			}
		}
	}
}
