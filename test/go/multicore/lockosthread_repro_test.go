package multicore

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const lockOSThreadReproEnv = "LLGO_LOCKOSTHREAD_REPRO_MODE"

var multicoreSubprocessModes = map[string]func(){}

func TestMain(m *testing.M) {
	mode := os.Getenv(lockOSThreadReproEnv)
	switch mode {
	case "main_lock_chan":
		runMainLockChanRepro()
		os.Exit(0)
	case "main_lock_genuine_deadlock":
		runMainLockGenuineDeadlockRepro()
		os.Exit(0)
	case "single_p_lock_sleep":
		runSinglePLockSleepRepro()
		os.Exit(0)
	case "single_p_worker_lock_sleep_chan":
		runSinglePWorkerLockSleepChanRepro()
		os.Exit(0)
	}
	if fn := multicoreSubprocessModes[mode]; fn != nil {
		fn()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runMainLockChanRepro() {
	runtime.GOMAXPROCS(2)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ch := make(chan int)
	var ready atomic.Uint32
	go func() {
		ready.Store(1)
		// Keep the worker M actively busy in pure Go while main parks on <-ch
		// so all timers/pollers/queues are empty and rtTotalParkedWorkers is
		// directly tested against rtActiveWorkers.
		var acc uint64
		for i := uint64(0); i < 8_000_000; i++ {
			acc += (i * 0x9e3779b97f4a7c15) ^ (acc >> 13)
		}
		if acc == 0 {
			ch <- 0
			return
		}
		ch <- 42
	}()
	for ready.Load() == 0 {
		runtime.Gosched()
	}
	if got := <-ch; got != 42 {
		os.Exit(3)
	}
}

func runMainLockGenuineDeadlockRepro() {
	runtime.GOMAXPROCS(2)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ch := make(chan int)
	var ready atomic.Uint32
	go func() {
		ready.Store(1)
		// Stay busy long enough for pinned main to park on gp.mParkFutex,
		// then exit without sending so the last worker's all-idle wakeup must
		// wake pinned main to report the genuine deadlock.
		var acc uint64
		for i := uint64(0); i < 8_000_000; i++ {
			acc += (i * 0x9e3779b97f4a7c15) ^ (acc >> 13)
		}
		if acc == 0 {
			os.Exit(4)
		}
	}()
	for ready.Load() == 0 {
		runtime.Gosched()
	}
	<-ch
}

func runSinglePLockSleepRepro() {
	runtime.GOMAXPROCS(1)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	time.Sleep(15 * time.Millisecond)
}

func runSinglePWorkerLockSleepChanRepro() {
	runtime.GOMAXPROCS(1)

	done := make(chan int, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		time.Sleep(15 * time.Millisecond)
		ch := make(chan int)
		go func() {
			var acc uint64
			for i := uint64(0); i < 1_000_000; i++ {
				acc += i ^ (acc >> 7)
			}
			if acc == 0 {
				ch <- 0
				return
			}
			ch <- 77
		}()
		done <- <-ch
	}()
	if got := <-done; got != 77 {
		os.Exit(5)
	}
}

func runLockOSThreadSubprocess(t *testing.T, mode string, timeout time.Duration) (string, error) {
	t.Helper()
	return runMulticoreSubprocessWithEnv(t, mode, timeout)
}

func runMulticoreSubprocessWithEnv(t *testing.T, mode string, timeout time.Duration, extraEnv ...string) (string, error) {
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
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMAXPROCS=") || strings.HasPrefix(kv, lockOSThreadReproEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, extraEnv...)
	env = append(env, lockOSThreadReproEnv+"="+mode)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), ctx.Err()
	}
	return string(out), err
}

// TestLockOSThreadMainChannelNoFalseDeadlock verifies that locking the main
// goroutine to gMainM and blocking on a channel while a worker M is actively
// executing a child goroutine never triggers a false deadlock crash.
func TestLockOSThreadMainChannelNoFalseDeadlock(t *testing.T) {
	out, err := runLockOSThreadSubprocess(t, "main_lock_chan", 5*time.Second)
	if err != nil {
		t.Fatalf("main LockOSThread + worker channel failed: %v\noutput:\n%s", err, strings.TrimSpace(out))
	}
}

// TestLockOSThreadGOMAXPROCS1SleepNoDeadlock verifies that GOMAXPROCS(1) +
// LockOSThread() + time.Sleep() on main spawns a replacement worker M to poll
// the pending timer and completes promptly instead of deadlocking forever.
func TestLockOSThreadGOMAXPROCS1SleepNoDeadlock(t *testing.T) {
	out, err := runLockOSThreadSubprocess(t, "single_p_lock_sleep", 2*time.Second)
	if err != nil {
		t.Fatalf("GOMAXPROCS=1 + LockOSThread + time.Sleep failed: %v\noutput:\n%s", err, strings.TrimSpace(out))
	}
}

// TestLockOSThreadWorkerSinglePSleepAndChan verifies in an isolated subprocess
// (without an in-process timeout timer masking timer-count or deadlock bugs)
// that a worker goroutine pinned via LockOSThread under GOMAXPROCS(1) can
// sleep and synchronize over a channel cleanly.
func TestLockOSThreadWorkerSinglePSleepAndChan(t *testing.T) {
	out, err := runLockOSThreadSubprocess(t, "single_p_worker_lock_sleep_chan", 3*time.Second)
	if err != nil {
		t.Fatalf("GOMAXPROCS=1 + locked worker sleep/chan failed: %v\noutput:\n%s", err, strings.TrimSpace(out))
	}
}
