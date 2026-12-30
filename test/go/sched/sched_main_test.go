// Package sched_test ports Go's standard library runtime scheduler tests
// (GOROOT/src/runtime/proc_test.go and related concurrency/channel/GC/signal
// tests from chan_test.go, chanbarrier_test.go, gc_test.go, sema_test.go,
// signal_test.go) using public Go APIs and self-exec subprocess helpers,
// alongside an LLGo scheduler interaction matrix.
//
// Audit of GOROOT/src/runtime/proc_test.go (33 tests total):
//   - Ported (28 tests across proc_*_test.go):
//     TestStopTheWorldDeadlock, TestYieldProgress, TestYieldLockedProgress,
//     TestYieldLocked, TestGoroutineParallelism, TestGoroutineParallelism2,
//     TestBlockLocked, TestTimerFairness, TestTimerFairness2, TestPreemption,
//     TestPreemptionGC, TestAsyncPreempt, TestGCFairness, TestGCFairness2,
//     TestNumGoroutine, TestPingPongHog, TestPreemptSplitBig,
//     TestLockOSThreadNesting, TestLockOSThreadExit,
//     TestLockOSThreadAvoidsStatePropagation, TestLockOSThreadTemplateThreadRace,
//     TestLockOSThreadVgetrandom, TestPreemptionAfterSyscall, TestNetpollBreak,
//     TestBigGOMAXPROCS, TestTraceSTW, TestTraceGCSTW, TestMexitSTW.
//   - Intentionally excluded internal-whitebox Go-struct tests (5 tests in 3
//     families requiring unexported runtime.export_test.go hooks into Go's
//     internal p/g/randomOrder structs):
//     1. TestSchedLocalQueue       (runtime.RunSchedLocalQueueTest)
//     2. TestSchedLocalQueueSteal  (runtime.RunSchedLocalQueueStealTest)
//     3. TestSchedLocalQueueEmpty  (runtime.RunSchedLocalQueueEmptyTest)
//     4. TestStealOrder            (runtime.RunStealOrderTest)
//     5. TestGetgThreadSwitch      (runtime.RunGetgThreadSwitchTest)
package sched_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const schedSubprocEnv = "LLGO_SCHED_SUBPROC_MODE"

var (
	errNotPermitted = errors.New("operation not permitted")
	subprocModes    = map[string]func(){}
)

func registerSubproc(name string, fn func()) {
	if _, exists := subprocModes[name]; exists {
		panic("duplicate subproc mode: " + name)
	}
	subprocModes[name] = fn
}

func TestMain(m *testing.M) {
	if mode := os.Getenv(schedSubprocEnv); mode != "" {
		fn, ok := subprocModes[mode]
		if !ok {
			println("unknown subproc mode:", mode)
			os.Exit(2)
		}
		fn()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runSubproc re-executes the current test binary in an isolated subprocess
// running the registered mode with a bounded timeout. Extra environment
// entries (e.g. "GOMAXPROCS=1") override matching keys from os.Environ().
func runSubproc(t *testing.T, mode string, timeout time.Duration, extraEnv ...string) (string, error) {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("subprocess exec unsupported on wasm")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	overrideKeys := make(map[string]bool, len(extraEnv)+1)
	overrideKeys[schedSubprocEnv] = true
	for _, kv := range extraEnv {
		if k, _, ok := strings.Cut(kv, "="); ok {
			overrideKeys[k] = true
		}
	}
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+1)
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && overrideKeys[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, extraEnv...)
	env = append(env, schedSubprocEnv+"="+mode)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), ctx.Err()
	}
	return string(out), err
}

func waitWGTimeout(t *testing.T, wg *sync.WaitGroup, timeout time.Duration, label string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("timed out after %v waiting for %s", timeout, label)
	}
}

func waitWGBounded(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

var padData [128]uint64

//go:noinline
func stackGrowthRecursive(i int) {
	var pad [128]uint64
	pad = padData
	for j := range pad {
		if pad[j] != 0 {
			return
		}
	}
	if i != 0 {
		stackGrowthRecursive(i - 1)
	}
}
