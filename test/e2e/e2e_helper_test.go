package e2e

import (
	"bytes"
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var (
	resolvedLLGOBin  string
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

	var cleanupDirs []string
	cleanup := func() {
		for _, d := range cleanupDirs {
			_ = os.RemoveAll(d)
		}
	}

	if envBin := strings.TrimSpace(os.Getenv("LLGO")); envBin != "" {
		bin, ok := resolveExistingBinary(envBin)
		if !ok {
			fmt.Fprintf(os.Stderr, "e2e: LLGO=%q does not exist\n", envBin)
			os.Exit(1)
		}
		resolvedLLGOBin = bin
	} else {
		binDir, err := os.MkdirTemp("", "llgo-e2e-bin-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "e2e: create temp bin dir: %v\n", err)
			os.Exit(1)
		}
		cleanupDirs = append(cleanupDirs, binDir)
		binPath := filepath.Join(binDir, "llgo")
		if runtime.GOOS == "windows" {
			binPath += ".exe"
		}
		buildCmd := exec.Command("go", "build", "-o", binPath, "./cmd/llgo")
		buildCmd.Dir = repoRoot
		buildCmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			cleanup()
			fmt.Fprintf(os.Stderr, "e2e: go build ./cmd/llgo failed: %v\n%s\n", err, string(out))
			os.Exit(1)
		}
		resolvedLLGOBin = binPath
	}

	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		absCache, err := filepath.Abs(envCache)
		if err == nil {
			sharedCachePath = absCache
		} else {
			sharedCachePath = envCache
		}
	} else {
		cacheDir, err := os.MkdirTemp("", "llgo-e2e-cache-*")
		if err != nil {
			cleanup()
			fmt.Fprintf(os.Stderr, "e2e: create temp cache dir: %v\n", err)
			os.Exit(1)
		}
		cleanupDirs = append(cleanupDirs, cacheDir)
		sharedCachePath = cacheDir
	}

	code := m.Run()
	cleanup()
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
	if resolvedLLGOBin == "" {
		t.Fatal("llgo binary not resolved in TestMain")
	}
	return resolvedLLGOBin
}

func sharedE2ECache(t *testing.T) string {
	t.Helper()
	if sharedCachePath != "" {
		return sharedCachePath
	}
	return filepath.Join(t.TempDir(), "cache")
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
	clangPath, err := exec.LookPath("clang")
	if err != nil || clangPath == "" {
		t.Skip("clang not found on PATH; skipping native E2E tests")
	}
	return clangPath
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
	LinkerScript string
	LDFlags      []string
	DebugInfo    bool
	Verbose      bool
	Env          []string
	Patterns     []string
}

func (o buildOpts) commonArgs(t *testing.T, subcmd string) []string {
	t.Helper()
	args := []string{subcmd}
	cacheDir := o.CacheDir
	if cacheDir == "" {
		cacheDir = sharedE2ECache(t)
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
	if o.LinkerScript != "" {
		args = append(args, "-T="+o.LinkerScript)
	}
	if o.DebugInfo {
		args = append(args, "-g")
	}
	if o.Verbose {
		args = append(args, "-v")
	}
	for _, lf := range o.LDFlags {
		args = append(args, "-ldflags="+quoteLDFlagToken(lf))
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
	cmd := exec.Command(llgoBin(t), args...)
	cmd.Dir = dir
	cmd.Env = buildLLGOEnv(extraEnv)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func llgoBuild(t *testing.T, opts buildOpts) (string, string) {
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
		t.Fatalf("llgo %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout, stderr)
	}
	return opts.Output, stderr
}

func llgoIR(t *testing.T, opts buildOpts) string {
	t.Helper()
	args := opts.commonArgs(t, "ir")
	stdout, stderr, err := runLLGOCommand(t, opts.Dir, opts.Env, args...)
	if err != nil {
		t.Fatalf("llgo %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout, stderr)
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

func buildAndRun(t *testing.T, opts buildOpts) (string, string) {
	t.Helper()
	binPath, _ := llgoBuild(t, opts)
	return runNativeBinaryStreams(t, binPath)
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

func runNativeBinaryStreams(t *testing.T, binPath string) (string, string) {
	t.Helper()
	cmd := exec.Command(binPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
	cmd := exec.Command(binPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
	cmd := exec.CommandContext(ctx, binPath)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
			if clang, cerr := exec.LookPath("clang"); cerr == nil {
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
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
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
