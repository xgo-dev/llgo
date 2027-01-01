package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// CmdResult holds timing, process memory, and output captured from a subprocess.
type CmdResult struct {
	Stdout      string
	Stderr      string
	Duration    time.Duration
	MaxRSSBytes uint64
}

// RunCommand executes name with args in dir using env, capturing wall time,
// MaxRSS, stdout, and stderr.
func RunCommand(ctx context.Context, dir string, env []string, name string, args ...string) (CmdResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)

	res := CmdResult{
		Stdout:      stdout.String(),
		Stderr:      stderr.String(),
		Duration:    elapsed,
		MaxRSSBytes: maxRSSBytes(cmd.ProcessState),
	}
	if err != nil {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		if detail != "" {
			return res, fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, detail)
		}
		return res, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return res, nil
}

// BuildEnv constructs an environment map overriding selected keys while keeping
// the rest of the current environment intact.
func BuildEnv(overrides map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[k]; replaced {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func nativeExePath(path string) string {
	if runtime.GOOS == "windows" && filepath.Ext(path) == "" {
		return path + ".exe"
	}
	return path
}

// StripBinary strips symbol and debug tables from a Clang-linked native binary.
func StripBinary(ctx context.Context, path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	stripBin, err := exec.LookPath("strip")
	if err != nil {
		return fmt.Errorf("strip tool not found: %w", err)
	}
	_, err = RunCommand(ctx, "", os.Environ(), stripBin, path)
	return err
}

// CompileClangC compiles one or more C translation units separately with -O3
// (without LTO so cross-TU ABI boundaries remain intact) and links them into outBin.
func CompileClangC(ctx context.Context, clangBin, workDir string, includeDir string, cFiles []string, outBin string, stripOut bool) error {
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	objs := make([]string, 0, len(cFiles))
	for idx, src := range cFiles {
		obj := filepath.Join(workDir, fmt.Sprintf("tu_%d.o", idx))
		args := []string{"-O3", "-c", "-I" + includeDir, src, "-o", obj}
		if _, err := RunCommand(ctx, workDir, os.Environ(), clangBin, args...); err != nil {
			return err
		}
		objs = append(objs, obj)
	}
	linkArgs := append([]string{"-O3"}, objs...)
	linkArgs = append(linkArgs, "-o", outBin)
	if runtime.GOOS != "windows" {
		linkArgs = append(linkArgs, "-lm")
	}
	if _, err := RunCommand(ctx, workDir, os.Environ(), clangBin, linkArgs...); err != nil {
		return err
	}
	if stripOut {
		if err := StripBinary(ctx, outBin); err != nil {
			return err
		}
	}
	return nil
}

// ResolveOrBuildLLGo returns the LLGo binary path. If explicit is non-empty it
// resolves it; otherwise it builds ./cmd/llgo into tmpDir from repoRoot.
func ResolveOrBuildLLGo(ctx context.Context, explicit, goBin, repoRoot, tmpDir string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if filepath.IsAbs(explicit) || strings.ContainsRune(explicit, filepath.Separator) {
			abs, err := filepath.Abs(explicit)
			if err != nil {
				return "", err
			}
			if !fileExists(abs) {
				return "", fmt.Errorf("llgo binary not found: %s", abs)
			}
			return abs, nil
		}
		p, err := exec.LookPath(explicit)
		if err != nil {
			return "", fmt.Errorf("lookup llgo %q: %w", explicit, err)
		}
		return p, nil
	}
	outBin := nativeExePath(filepath.Join(tmpDir, "llgo-bin"))
	env := BuildEnv(map[string]string{
		"GOMEMLIMIT": "2GiB",
		"GOGC":       "50",
	})
	if _, err := RunCommand(ctx, repoRoot, env, goBin, "build", "-o", outBin, "./cmd/llgo"); err != nil {
		return "", fmt.Errorf("auto-build ./cmd/llgo: %w", err)
	}
	return outBin, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

func detectEnvInfo(ctx context.Context, repoRoot, goBin, llgoBin, clangBin string) EnvInfo {
	info := EnvInfo{
		TimestampUTC: time.Now().UTC().Format(time.RFC3339),
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		NumCPU:       runtime.NumCPU(),
		GoBinary:     goBin,
		LLGoBinary:   llgoBin,
		ClangBinary:  clangBin,
	}

	if res, err := RunCommand(ctx, repoRoot, os.Environ(), goBin, "version"); err == nil {
		info.GoVersion = firstLine(res.Stdout)
	}
	if llgoBin != "" {
		if res, err := RunCommand(ctx, repoRoot, os.Environ(), llgoBin, "version"); err == nil {
			info.LLGoVersion = firstLine(res.Stdout)
		}
	}
	if clangBin != "" {
		if res, err := RunCommand(ctx, repoRoot, os.Environ(), clangBin, "--version"); err == nil {
			info.ClangVersion = firstLine(res.Stdout)
		}
	}
	if res, err := RunCommand(ctx, repoRoot, os.Environ(), "git", "rev-parse", "--short=10", "HEAD"); err == nil {
		info.GitCommit = firstLine(res.Stdout)
	}
	if res, err := RunCommand(ctx, repoRoot, os.Environ(), "uname", "-srm"); err == nil {
		info.OSVersion = firstLine(res.Stdout)
	}
	info.CPUModel = detectCPUModel(ctx)
	info.RAMGiB = detectRAMGiB(ctx)
	return info
}

func detectCPUModel(ctx context.Context) string {
	switch runtime.GOOS {
	case "darwin":
		if res, err := RunCommand(ctx, "", os.Environ(), "sysctl", "-n", "machdep.cpu.brand_string"); err == nil {
			return firstLine(res.Stdout)
		}
	case "linux":
		if raw, err := os.ReadFile("/proc/cpuinfo"); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "model name") {
					if _, v, ok := strings.Cut(line, ":"); ok {
						return strings.TrimSpace(v)
					}
				}
			}
		}
	}
	return runtime.GOARCH
}

func detectRAMGiB(ctx context.Context) float64 {
	switch runtime.GOOS {
	case "darwin":
		if res, err := RunCommand(ctx, "", os.Environ(), "sysctl", "-n", "hw.memsize"); err == nil {
			if n, err := strconv.ParseUint(firstLine(res.Stdout), 10, 64); err == nil {
				return float64(n) / (1024 * 1024 * 1024)
			}
		}
	case "linux":
		if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "MemTotal:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if kib, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
							return float64(kib) / (1024 * 1024)
						}
					}
				}
			}
		}
	}
	return 0
}
