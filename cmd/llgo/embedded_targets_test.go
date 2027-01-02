package main

import (
	"context"
	"debug/elf"
	"errors"
	"io"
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

	runInDir := func(t *testing.T, dir string, env []string, args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, llgoBin, args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. Standalone binary outside repo materializes embedded targets into LLGO_CACHE/targets/<hash>.
	out, err := runInDir(t, workDir, baseEnv, "env", "LLGO_ROOT")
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
	changedOut, err := runInDir(t, workDir, baseEnv, "env", "-changed", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo env -changed LLGO_ROOT failed: %v\n%s", err, changedOut)
	}
	if strings.TrimSpace(changedOut) != "" {
		t.Fatalf("llgo env -changed LLGO_ROOT = %q, want empty", changedOut)
	}

	// 3. Launching from an LLGo checkout with -C pointing outside preserves
	//    checkout discovery instead of prematurely falling back to embedded targets.
	checkoutRoot := filepath.Join(t.TempDir(), "checkout")
	if err := os.MkdirAll(filepath.Join(checkoutRoot, "targets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkoutRoot, "targets", "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cOut, err := runInDir(t, checkoutRoot, baseEnv, "-C", workDir, "env", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo -C workDir env LLGO_ROOT from checkout failed: %v\n%s", err, cOut)
	}
	gotCheckout, _ := filepath.EvalSymlinks(strings.TrimSpace(cOut))
	wantCheckout, _ := filepath.EvalSymlinks(checkoutRoot)
	if gotCheckout != wantCheckout {
		t.Fatalf("llgo -C external env LLGO_ROOT = %q, want checkout %q", gotCheckout, wantCheckout)
	}

	// 4. Target resolution via llgo ir works offline for both ARM Cortex-M and RISC-V32 QEMU targets.
	for _, tc := range []struct {
		targetName string
		wantTriple string
	}{
		{"cortex-m-mps2", "thumbv7m-unknown-unknown-eabi"},
		{"riscv-qemu", "riscv32-unknown-none"},
	} {
		irOut, err := runInDir(t, workDir, baseEnv, "ir", "-target="+tc.targetName, "-gc=none", "-scheduler=none", ".")
		if err != nil {
			t.Fatalf("standalone llgo ir -target=%s failed: %v\n%s", tc.targetName, err, irOut)
		}
		if !strings.Contains(irOut, tc.wantTriple) {
			t.Fatalf("standalone llgo ir -target=%s missing triple %q", tc.targetName, tc.wantTriple)
		}
	}

	// 5. Effective CLI cache from `llgo env -w LLGO_CACHE=...` and `-cache-dir`
	//    receives embedded targets (and `llgo clean -cache` cleans it).
	envFile := filepath.Join(t.TempDir(), "llgo-env")
	persistedCache := filepath.Join(t.TempDir(), "persisted-cache")
	envFileBase := append(envWithoutKeys(os.Environ(), "LLGO_ROOT", "LLGO_CACHE", "LLGOENV"),
		"LLGOENV="+envFile,
		"GOWORK=off",
	)
	if out, err := runInDir(t, workDir, envFileBase, "env", "-w", "LLGO_CACHE="+persistedCache); err != nil {
		t.Fatalf("llgo env -w LLGO_CACHE failed: %v\n%s", err, out)
	}
	pRootOut, err := runInDir(t, workDir, envFileBase, "env", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo env LLGO_ROOT with persisted LLGO_CACHE failed: %v\n%s", err, pRootOut)
	}
	pRoot := strings.TrimSpace(pRootOut)
	if !strings.HasPrefix(pRoot, filepath.Join(persistedCache, "targets")+string(filepath.Separator)) {
		t.Fatalf("persisted LLGO_CACHE root = %q, want under %q", pRoot, filepath.Join(persistedCache, "targets"))
	}
	if out, err := runInDir(t, workDir, envFileBase, "ir", "-target=riscv-qemu", "-gc=none", "-scheduler=none", "."); err != nil {
		t.Fatalf("llgo ir with persisted LLGO_CACHE failed: %v\n%s", err, out)
	}
	if out, err := runInDir(t, workDir, envFileBase, "clean", "-cache"); err != nil {
		t.Fatalf("llgo clean -cache failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(persistedCache); !os.IsNotExist(err) {
		t.Fatalf("expected llgo clean -cache to remove %q, stat err=%v", persistedCache, err)
	}

	flagCache := filepath.Join(t.TempDir(), "flag-cache")
	if out, err := runInDir(t, workDir, append(envWithoutKeys(os.Environ(), "LLGO_ROOT", "LLGO_CACHE", "LLGOENV"), "LLGOENV=off", "GOWORK=off"),
		"ir", "-cache-dir="+flagCache, "-target=riscv-qemu", "-gc=none", "-scheduler=none", "."); err != nil {
		t.Fatalf("llgo ir -cache-dir failed: %v\n%s", err, out)
	}
	if entries, err := os.ReadDir(filepath.Join(flagCache, "targets")); err != nil || len(entries) == 0 {
		t.Fatalf("expected -cache-dir %q to hold materialized targets/, err=%v entries=%d", flagCache, err, len(entries))
	}

	// 6. Custom JSON target inherits named parents from effective CLI LLGO_ROOT (LLGOENV / -C).
	customRoot := filepath.Join(t.TempDir(), "custom-root")
	if err := os.MkdirAll(filepath.Join(customRoot, "targets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customRoot, "targets", "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customRoot, "targets", "my-parent.json"), []byte(`{"goos":"none","goarch":"riscv32","llvm-target":"riscv32-unknown-none","cpu":"generic-rv32","build-tags":["baremetal","parent_from_env_root"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	customChild := filepath.Join(t.TempDir(), "child-target.json")
	if err := os.WriteFile(customChild, []byte(`{"inherits":["my-parent"],"build-tags":["child_only"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runInDir(t, workDir, envFileBase, "env", "-w", "LLGO_ROOT="+customRoot); err != nil {
		t.Fatalf("llgo env -w LLGO_ROOT failed: %v\n%s", err, out)
	}
	tripleOut, err := runInDir(t, workDir, envFileBase, "env", "-target="+customChild, "LLGO_TRIPLE")
	if err != nil {
		t.Fatalf("llgo env -target=child-target.json failed: %v\n%s", err, tripleOut)
	}
	if strings.TrimSpace(tripleOut) != "riscv32-unknown-none" {
		t.Fatalf("custom target LLGO_TRIPLE = %q, want riscv32-unknown-none", strings.TrimSpace(tripleOut))
	}

	// 7. Explicit LLGO_ROOT env var takes precedence over embedded fallback.
	overOut, err := runInDir(t, workDir, append(append([]string(nil), baseEnv...), "LLGO_ROOT="+customRoot), "env", "LLGO_ROOT")
	if err != nil {
		t.Fatalf("llgo env LLGO_ROOT with override failed: %v\n%s", err, overOut)
	}
	if strings.TrimSpace(overOut) != customRoot {
		t.Fatalf("LLGO_ROOT override = %q, want %q", strings.TrimSpace(overOut), customRoot)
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
	writePkg := func(sub, src string) {
		t.Helper()
		dir := filepath.Join(workDir, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(workDir, "go.mod"), []byte("module example.com/qemurun\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePkg("ok", "package main\n\nfunc main() {\n\tprintln(\"QEMU-STANDALONE-OK\", 42)\n}\n")
	writePkg("exit7", "package main\n\nimport \"syscall\"\n\nfunc main() {\n\tprintln(\"QEMU-EXIT-7\")\n\tsyscall.Exit(7)\n}\n")
	writePkg("timer", `package main

import (
	"fmt"
	"time"
)

func main() {
	start := time.Now()
	tm := time.NewTimer(10 * time.Millisecond)
	<-tm.C
	time.Sleep(5 * time.Millisecond)
	elapsed := time.Since(start)
	fmt.Printf("QEMU-TIMER-OK elapsed_ms=%d\n", elapsed.Milliseconds())
}
`)
	writePkg("stdin", `package main

import (
	"unsafe"
)

//llgo:link cRead C.read
func cRead(fd int32, buf unsafe.Pointer, n uintptr) int32 { return 0 }

func main() {
	var b byte
	n := cRead(0, unsafe.Pointer(&b), 1)
	println("QEMU-STDIN-OK", n, int(b))
}
`)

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

		// Default scheduler (tasks) with time.NewTimer + time.Sleep wired to CLINT clock.
		timerOut, timerCode, timerErr := runQEMU(t, "run", "-target=riscv-qemu", "-emulator", "./timer")
		if timerErr != nil || timerCode != 0 {
			t.Fatalf("riscv-qemu timer run exited %d (%v):\n%s", timerCode, timerErr, timerOut)
		}
		if !strings.Contains(timerOut, "QEMU-TIMER-OK") {
			t.Fatalf("riscv-qemu timer output missing marker:\n%s", timerOut)
		}

		// Non-zero exit code propagation via SiFive test finisher.
		failOut, failCode, _ := runQEMU(t, "run", "-target=riscv-qemu", "-gc=none", "-scheduler=none", "-emulator", "./exit7")
		if failCode != 7 {
			t.Fatalf("riscv-qemu exit7 exited %d, want 7:\n%s", failCode, failOut)
		}
		if !strings.Contains(failOut, "QEMU-EXIT-7") {
			t.Fatalf("riscv-qemu exit7 output missing marker:\n%s", failOut)
		}

		// Blocking UART stdin waits for delayed byte rather than returning EOF.
		stdinELF := filepath.Join(workDir, "stdin.elf")
		if buildOut, bCode, bErr := runQEMU(t, "build", "-target=riscv-qemu", "-gc=none", "-scheduler=none", "-o", stdinELF, "./stdin"); bErr != nil || bCode != 0 {
			t.Fatalf("build riscv-qemu stdin.elf failed (%d, %v):\n%s", bCode, bErr, buildOut)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		qCmd := exec.CommandContext(ctx, "qemu-system-riscv32", "-machine", "virt", "-nographic", "-bios", "none", "-kernel", stdinELF)
		inPipe, err := qCmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var qOut strings.Builder
		qCmd.Stdout = &qOut
		qCmd.Stderr = &qOut
		if err := qCmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(inPipe, "Z")
			_ = inPipe.Close()
		}()
		if err := qCmd.Wait(); err != nil {
			t.Fatalf("riscv-qemu blocking stdin failed: %v\n%s", err, qOut.String())
		}
		if !strings.Contains(qOut.String(), "QEMU-STDIN-OK 1 90") {
			t.Fatalf("riscv-qemu blocking stdin output = %q, want QEMU-STDIN-OK 1 90", qOut.String())
		}

		// Inherited default-stack-size override applies to the linked .stack0 section.
		checkStackSize := func(targetArg string, want uint64) uint64 {
			t.Helper()
			elfPath := filepath.Join(workDir, filepath.Base(targetArg)+".elf")
			if out, code, err := runQEMU(t, "build", "-target="+targetArg, "-gc=none", "-scheduler=none", "-o", elfPath, "./ok"); err != nil || code != 0 {
				t.Fatalf("build %s failed (%d, %v):\n%s", targetArg, code, err, out)
			}
			ef, err := elf.Open(elfPath)
			if err != nil {
				t.Fatalf("open ELF %s: %v", elfPath, err)
			}
			defer ef.Close()
			sec := ef.Section(".stack0")
			if sec == nil {
				t.Fatalf("ELF %s missing .stack0 section", elfPath)
			}
			// .stack0 begins with ALIGN(16), so section size is _stack_size + [0..15] padding.
			if sec.Size < want || sec.Size >= want+16 {
				t.Fatalf("ELF %s .stack0 size = %d, want [%d, %d)", targetArg, sec.Size, want, want+16)
			}
			syms, err := ef.Symbols()
			if err != nil {
				t.Fatalf("read symbols from %s: %v", elfPath, err)
			}
			foundSym := false
			for _, sym := range syms {
				if sym.Name == "_stack_size" {
					foundSym = true
					if sym.Value != want {
						t.Fatalf("ELF %s symbol _stack_size = %d, want %d", targetArg, sym.Value, want)
					}
					break
				}
			}
			if !foundSym {
				t.Fatalf("ELF %s missing _stack_size symbol", elfPath)
			}
			return sec.Size
		}
		defStack := checkStackSize("riscv-qemu", 16384)
		bigStackJSON := filepath.Join(workDir, "big-stack.json")
		if err := os.WriteFile(bigStackJSON, []byte(`{"inherits":["riscv-qemu"],"default-stack-size":32768}`), 0o644); err != nil {
			t.Fatal(err)
		}
		bigStack := checkStackSize(bigStackJSON, 32768)
		if bigStack-defStack != 16384 {
			t.Fatalf("inherited .stack0 delta = %d (big=%d default=%d), want 16384", bigStack-defStack, bigStack, defStack)
		}
	})
}
