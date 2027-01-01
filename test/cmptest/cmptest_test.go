package cmptest_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func resolveLLGOBinary(t *testing.T) string {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("LLGO")); env != "" {
		return env
	}
	if bin, err := exec.LookPath("llgo"); err == nil {
		return bin
	}
	t.Skip("LLGO env var not set and llgo binary not found on PATH")
	return ""
}

func runCompiledBinary(dir, bin string) (stdout, stderr string, exitCode int, err error) {
	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return outBuf.String(), errBuf.String(), exitErr.ExitCode(), nil
		}
		return outBuf.String(), errBuf.String(), -1, runErr
	}
	return outBuf.String(), errBuf.String(), 0, nil
}

// TestCmpTestDifferentialMatrix builds and runs every fixture under _cmptest/*
// with both stock `go build` and `llgo build` and compares stdout, stderr, and
// process exit status byte-for-byte.
func TestCmpTestDifferentialMatrix(t *testing.T) {
	llgoBin := resolveLLGOBinary(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go binary not found on PATH")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	cmpRoot := filepath.Join(repoRoot, "_cmptest")
	entries, err := os.ReadDir(cmpRoot)
	if err != nil {
		t.Fatalf("read %s: %v", cmpRoot, err)
	}
	var fixtures []string
	for _, ent := range entries {
		if ent.IsDir() {
			fixtures = append(fixtures, ent.Name())
		}
	}
	sort.Strings(fixtures)
	if len(fixtures) < 41 {
		t.Fatalf("expected at least 41 _cmptest fixtures, found %d", len(fixtures))
	}

	cacheDir := strings.TrimSpace(os.Getenv("LLGO_CACHE"))
	if cacheDir == "" {
		cacheDir = t.TempDir()
	}

	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}

	runFixture := func(t *testing.T, name string) {
		t.Helper()
		dir := filepath.Join(cmpRoot, name)
		work := t.TempDir()
		goOutBin := filepath.Join(work, name+".go"+exeSuffix)
		llgoOutBin := filepath.Join(work, name+".llgo"+exeSuffix)

		goBuild := exec.Command(goBin, "build", "-o", goOutBin, ".")
		goBuild.Dir = dir
		goBuild.Env = append(os.Environ(), "GOWORK=off")
		if out, err := goBuild.CombinedOutput(); err != nil {
			t.Fatalf("go build %s failed: %v\n%s", name, err, out)
		}

		llgoBuild := exec.Command(llgoBin, "build", "-O2", "-cache-dir="+cacheDir, "-o", llgoOutBin, ".")
		llgoBuild.Dir = dir
		llgoBuild.Env = append(os.Environ(), "GOWORK=off")
		if out, err := llgoBuild.CombinedOutput(); err != nil {
			t.Fatalf("llgo build %s failed: %v\n%s", name, err, out)
		}

		runDir := filepath.Join(work, "run")
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", runDir, err)
		}
		goStdout, goStderr, goCode, err := runCompiledBinary(runDir, goOutBin)
		if err != nil {
			t.Fatalf("exec go binary %s failed: %v", name, err)
		}
		llgoStdout, llgoStderr, llgoCode, err := runCompiledBinary(runDir, llgoOutBin)
		if err != nil {
			t.Fatalf("exec llgo binary %s failed: %v", name, err)
		}

		if llgoCode != goCode {
			t.Fatalf("%s exit code mismatch: llgo=%d go=%d\nllgo stderr:\n%s\ngo stderr:\n%s",
				name, llgoCode, goCode, llgoStderr, goStderr)
		}
		if llgoStdout != goStdout {
			t.Fatalf("%s stdout mismatch:\nllgo:\n%q\ngo:\n%q", name, llgoStdout, goStdout)
		}
		if llgoStderr != goStderr {
			t.Fatalf("%s stderr mismatch:\nllgo:\n%q\ngo:\n%q", name, llgoStderr, goStderr)
		}
	}

	// Prime the shared stdlib cache sequentially with the first fixture before
	// fanning out the remaining 40 fixtures in parallel.
	t.Run(fixtures[0], func(t *testing.T) {
		runFixture(t, fixtures[0])
	})
	for _, name := range fixtures[1:] {
		fixtureName := name
		t.Run(fixtureName, func(t *testing.T) {
			t.Parallel()
			runFixture(t, fixtureName)
		})
	}
}
