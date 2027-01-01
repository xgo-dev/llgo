package concurrency_test

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func stressEnabled() bool {
	v := strings.TrimSpace(os.Getenv("LLGO_STRESS"))
	return v == "1" || strings.EqualFold(v, "true")
}

// stressScale returns an iteration or worker count tuned for normal CI,
// ThreadSanitizer (-race), or local LLGO_STRESS=1 stress execution.
func stressScale(normal, tsan, heavy int) int {
	if isRaceEnabled() {
		if stressEnabled() && normal > tsan {
			return normal
		}
		return tsan
	}
	if stressEnabled() {
		return heavy
	}
	return normal
}

func deadlineScale(base time.Duration) time.Duration {
	if isRaceEnabled() || stressEnabled() {
		return base * 2
	}
	return base
}

func diagSummary(step string, diagFn func() string) string {
	extra := ""
	if diagFn != nil {
		extra = diagFn()
	}
	if extra != "" {
		return fmt.Sprintf("step=%s tid=%d gomaxprocs=%d numg=%d race=%t %s",
			step, osThreadID(), runtime.GOMAXPROCS(0), runtime.NumGoroutine(), isRaceEnabled(), extra)
	}
	return fmt.Sprintf("step=%s tid=%d gomaxprocs=%d numg=%d race=%t",
		step, osThreadID(), runtime.GOMAXPROCS(0), runtime.NumGoroutine(), isRaceEnabled())
}

// requireDeadline starts a bounded watchdog goroutine that panics with rich
// runtime diagnostics if the returned cancel function is not invoked before
// timeout. Calling cancel blocks until the watchdog goroutine has exited so it
// never leaks into NumGoroutine checks.
func requireDeadline(t *testing.T, timeout time.Duration, step string, diagFn func() string) func() {
	t.Helper()
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			panic(fmt.Sprintf("deadline exceeded after %v (%s)", timeout, diagSummary(step, diagFn)))
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			<-exited
		})
	}
}

func requireChanReady(t *testing.T, done <-chan struct{}, timeout time.Duration, step string, diagFn func() string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		t.Fatalf("timeout after %v (%s)", timeout, diagSummary(step, diagFn))
	}
}

func waitWGTimeout(t *testing.T, wg *sync.WaitGroup, timeout time.Duration, step string, diagFn func() string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	requireChanReady(t, done, timeout, step, diagFn)
}

func recordFirstErr(slot *atomic.Pointer[string], format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	slot.CompareAndSwap(nil, &msg)
}

func checkFirstErr(t *testing.T, slot *atomic.Pointer[string]) {
	t.Helper()
	if p := slot.Load(); p != nil {
		t.Fatal(*p)
	}
}

// spinMix performs pure-register ALU mixing with zero memory events so tight
// atomic handshake loops stay CPU-bound without exhausting TSan shadow epochs.
//
//go:noinline
func spinMix(seed uint64, rounds int) uint64 {
	x := seed ^ 0x9e3779b97f4a7c15
	for i := 0; i < rounds; i++ {
		x = x*6364136223846793005 + 1442695040888963407
		x ^= x >> 17
	}
	return x
}

func hasStrictOSThreadID() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

// waitGoroutineCountConverge waits up to maxWait for runtime.NumGoroutine() to
// drop to or below target, using Gosched and bounded timer polling.
func waitGoroutineCountConverge(maxWait time.Duration, target int) int {
	deadline := time.Now().Add(maxWait)
	for attempt := 0; ; attempt++ {
		n := runtime.NumGoroutine()
		if n <= target || time.Now().After(deadline) {
			return n
		}
		if attempt < 16 {
			runtime.Gosched()
		} else {
			runtime.GC()
			timer := time.NewTimer(2 * time.Millisecond)
			<-timer.C
		}
	}
}
