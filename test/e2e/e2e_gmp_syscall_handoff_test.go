package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runGMPBinaryWithEnv(t *testing.T, binPath string, extraEnv ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := make([]string, 0, len(os.Environ())+len(extraEnv))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMAXPROCS=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, extraEnv...)
	var stdout, stderr bytes.Buffer
	err := runWithETXTBSYRetry(ctx, func() error {
		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(ctx, binPath)
		cmd.Env = env
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		return cmd.Run()
	})
	if err != nil {
		t.Fatalf("native binary %s (env=%v) failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, extraEnv, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("native binary %s (env=%v) produced unexpected stderr:\n%s",
			binPath, extraEnv, stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_GMP_MainGPingPongAndSingleM verifies standalone package-main single-M
// thread count under GOMAXPROCS=1, userspace mainG ping-pong under GOMAXPROCS=4,
// and runtime.Goexit() from main.main.
func TestE2E_GMP_MainGPingPongAndSingleM(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("GMP mainG ping-pong E2E runs on darwin/linux, got %s", runtime.GOOS)
	}
	requireClang(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/maingpingpong\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/metrics"
	"time"
)

func runPingPong(n int) uint64 {
	ch1 := make(chan uint64)
	ch2 := make(chan uint64)
	done := make(chan uint64, 1)
	go func() {
		var acc uint64
		for i := 0; i < n; i++ {
			v := <-ch1
			acc += v
			ch2 <- v + 1
		}
		done <- acc
	}()
	var sum uint64
	for i := 0; i < n; i++ {
		ch1 <- uint64(i + 1)
		sum += <-ch2
	}
	return sum ^ <-done
}

func totalThreads() uint64 {
	s := []metrics.Sample{{Name: "/sched/threads/total:threads"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

func main() {
	if os.Getenv("TEST_MAIN_GOEXIT") == "1" {
		go func() {
			time.Sleep(5 * time.Millisecond)
			fmt.Println("PASS main_goexit_sibling")
		}()
		runtime.Goexit()
	}
	const n = 20000
	t0 := time.Now()
	chk := runPingPong(n)
	elapsedMs := time.Since(t0).Milliseconds()
	fmt.Printf("PASS maing_pingpong procs=%d threads=%d chk=%x elapsed_ms=%d\n",
		runtime.GOMAXPROCS(0), totalThreads(), chk, elapsedMs)
}
`)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), "maing_pingpong"),
		Opt:    "-O2",
		GC:     "precise",
		Coro:   "stackless",
	})

	// Compute expected checksum: sum(i+2) ^ sum(i+1) for i=0..19999.
	const n = uint64(20000)
	wantChk := (n * (n + 3) / 2) ^ (n * (n + 1) / 2)

	// 1. GOMAXPROCS=1 pure-Go ping-pong stays strictly single-M (threads == 1).
	t.Run("GOMAXPROCS=1_SingleM", func(t *testing.T) {
		out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, "GOMAXPROCS=1")))
		var procs, threads int
		var chk uint64
		var elapsedMs int64
		if _, err := fmt.Sscanf(out, "PASS maing_pingpong procs=%d threads=%d chk=%x elapsed_ms=%d",
			&procs, &threads, &chk, &elapsedMs); err != nil {
			t.Fatalf("unexpected output: %q (%v)", out, err)
		}
		if procs != 1 || threads != 1 || chk != wantChk {
			t.Fatalf("GOMAXPROCS=1 mismatch: procs=%d threads=%d chk=%x wantChk=%x (raw=%q)",
				procs, threads, chk, wantChk, out)
		}
		t.Logf("GOMAXPROCS=1: %s", out)
	})

	// 2. GOMAXPROCS=4 mainG <-> childG ping-pong stays in userspace (no per-op futex stall).
	t.Run("GOMAXPROCS=4_NoFutexThrash", func(t *testing.T) {
		out := strings.TrimSpace(string(runGMPBinaryWithEnv(t, binPath, "GOMAXPROCS=4")))
		var procs, threads int
		var chk uint64
		var elapsedMs int64
		if _, err := fmt.Sscanf(out, "PASS maing_pingpong procs=%d threads=%d chk=%x elapsed_ms=%d",
			&procs, &threads, &chk, &elapsedMs); err != nil {
			t.Fatalf("unexpected output: %q (%v)", out, err)
		}
		if procs != 4 || chk != wantChk {
			t.Fatalf("GOMAXPROCS=4 mismatch: procs=%d chk=%x wantChk=%x (raw=%q)", procs, chk, wantChk, out)
		}
		if elapsedMs > 500 {
			t.Fatalf("GOMAXPROCS=4 mainG ping-pong regressed: elapsed_ms=%d > 500ms (%q)", elapsedMs, out)
		}
		t.Logf("GOMAXPROCS=4: %s", out)
	})

	// 3. runtime.Goexit() in main.main allows sibling goroutines to finish before exit.
	t.Run("MainGoexit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out []byte
		err := runWithETXTBSYRetry(ctx, func() error {
			cmd := exec.CommandContext(ctx, binPath)
			cmd.Env = append(os.Environ(), "GOMAXPROCS=4", "TEST_MAIN_GOEXIT=1")
			var runErr error
			out, runErr = cmd.CombinedOutput()
			return runErr
		})
		if err == nil {
			t.Fatalf("expected non-zero exit after main Goexit deadlock, got rc=0 out=%q", string(out))
		}
		if !strings.Contains(string(out), "PASS main_goexit_sibling") {
			t.Fatalf("sibling goroutine did not complete after main Goexit: %q", string(out))
		}
	})
}
