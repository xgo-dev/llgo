package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/target"
)

func envWithoutKeys(base []string, drop ...string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		skip := false
		for _, d := range drop {
			if k == d {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

func TestStandaloneEmbeddedTargetsFallbackCLI(t *testing.T) {
	llgoBin := sharedLLGOBinary(t)
	workDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/standalone\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\n\nfunc main() {\n\tprintln(\"STANDALONE-OK\", 42)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseEnv := append(envWithoutKeys(os.Environ(), "LLGO_ROOT", "LLGO_CACHE", "LLGOENV"),
		"LLGOENV=off",
		"LLGO_CACHE="+cacheDir,
		"GOWORK=off",
	)

	runCmd := func(t *testing.T, extraEnv []string, args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, llgoBin, args...)
		cmd.Dir = workDir
		cmd.Env = append(append([]string(nil), baseEnv...), extraEnv...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Standalone binary outside repo materializes embedded targets into LLGO_CACHE/targets/<hash>.
	out, err := runCmd(t, nil, "env", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo env LLGO_ROOT failed: %v\n%s", err, out)
	}
	gotRoot := strings.TrimSpace(out)
	if !target.IsValidLLGORoot(gotRoot) {
		t.Fatalf("standalone llgo env LLGO_ROOT = %q, want valid root", gotRoot)
	}
	if !strings.HasPrefix(gotRoot, filepath.Join(cacheDir, "targets")+string(filepath.Separator)) {
		t.Fatalf("standalone llgo env LLGO_ROOT = %q, want under %q", gotRoot, filepath.Join(cacheDir, "targets"))
	}

	// 2. Default LLGO_ROOT must not be flagged as user-changed.
	changedOut, err := runCmd(t, nil, "env", "-changed", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo env -changed LLGO_ROOT failed: %v\n%s", err, changedOut)
	}
	if strings.TrimSpace(changedOut) != "" {
		t.Fatalf("llgo env -changed LLGO_ROOT = %q, want empty", changedOut)
	}

	// 3. Target resolution via llgo ir works offline for both ARM Cortex-M and RISC-V32 QEMU targets.
	for _, tc := range []struct {
		targetName string
		wantTriple string
	}{
		{"cortex-m-mps2", "thumbv7m-unknown-unknown-eabi"},
		{"riscv-qemu", "riscv32-unknown-none"},
	} {
		irOut, err := runCmd(t, nil, "ir", "-target="+tc.targetName, "-gc=none", "-scheduler=none", ".")
		if err != nil {
			t.Fatalf("standalone llgo ir -target=%s failed: %v\n%s", tc.targetName, err, irOut)
		}
		if !strings.Contains(irOut, tc.wantTriple) {
			t.Fatalf("standalone llgo ir -target=%s missing triple %q", tc.targetName, tc.wantTriple)
		}
	}

	// 4. Explicit LLGO_ROOT still takes precedence over embedded fallback.
	overrideRoot := filepath.Join(t.TempDir(), "override-root")
	overrideTargets := filepath.Join(overrideRoot, "targets")
	if err := os.MkdirAll(overrideTargets, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(overrideTargets, "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	overOut, err := runCmd(t, []string{"LLGO_ROOT=" + overrideRoot}, "env", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo env LLGO_ROOT with override failed: %v\n%s", err, overOut)
	}
	if strings.TrimSpace(overOut) != overrideRoot {
		t.Fatalf("LLGO_ROOT override = %q, want %q", strings.TrimSpace(overOut), overrideRoot)
	}
}

func TestStandaloneQEMUEmulatorExecution(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping QEMU emulator execution in -short mode")
	}
	if _, err := exec.LookPath("ld.lld"); err != nil {
		t.Skip("ld.lld not available on PATH")
	}
	llgoBin := sharedLLGOBinary(t)

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/qemurun\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "ok", "main.go"), []byte("package main\n\nfunc main() {\n\tprintln(\"QEMU-STANDALONE-OK\", 42)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "exit7"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "exit7", "main.go"), []byte("package main\n\nimport \"syscall\"\n\nfunc main() {\n\tprintln(\"QEMU-EXIT-7\")\n\tsyscall.Exit(7)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Keep LLGO_ROOT unset so embedded targets fallback is exercised end-to-end,
	// while inheriting the user's cache for pre-built bare-metal picolibc/compiler-rt.
	baseEnv := append(envWithoutKeys(os.Environ(), "LLGO_ROOT", "LLGOENV"),
		"LLGOENV=off",
		"GOWORK=off",
	)

	runQEMU := func(t *testing.T, args ...string) (string, int, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, llgoBin, args...)
		cmd.Dir = workDir
		cmd.Env = baseEnv
		out, err := cmd.CombinedOutput()
		if err == nil {
			return string(out), 0, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(out), exitErr.ExitCode(), err
		}
		return string(out), -1, err
	}

	t.Run("cortex_m_mps2", func(t *testing.T) {
		if _, err := exec.LookPath("qemu-system-arm"); err != nil {
			t.Skip("qemu-system-arm not available on PATH")
		}
		out, code, err := runQEMU(t, "run", "-target=cortex-m-mps2", "-gc=none", "-scheduler=none", "-emulator", "./ok")
		if err != nil || code != 0 {
			t.Fatalf("cortex-m-mps2 run exited %d (%v):\n%s", code, err, out)
		}
		if !strings.Contains(out, "QEMU-STANDALONE-OK 42") {
			t.Fatalf("cortex-m-mps2 output missing marker:\n%s", out)
		}
	})

	t.Run("riscv_qemu", func(t *testing.T) {
		if _, err := exec.LookPath("qemu-system-riscv32"); err != nil {
			t.Skip("qemu-system-riscv32 not available on PATH")
		}
		out, code, err := runQEMU(t, "run", "-target=riscv-qemu", "-gc=none", "-scheduler=none", "-emulator", "./ok")
		if err != nil || code != 0 {
			t.Fatalf("riscv-qemu run exited %d (%v):\n%s", code, err, out)
		}
		if !strings.Contains(out, "QEMU-STANDALONE-OK 42") {
			t.Fatalf("riscv-qemu output missing marker:\n%s", out)
		}

		failOut, failCode, _ := runQEMU(t, "run", "-target=riscv-qemu", "-gc=none", "-scheduler=none", "-emulator", "./exit7")
		if failCode != 7 {
			t.Fatalf("riscv-qemu exit7 exited %d, want 7:\n%s", failCode, failOut)
		}
		if !strings.Contains(failOut, "QEMU-EXIT-7") {
			t.Fatalf("riscv-qemu exit7 output missing marker:\n%s", failOut)
		}
	})
}
