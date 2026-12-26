package coro

import (
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

//go:noinline
func coroNamedRecoverSingleNoSuspend(depth int, ch chan int) (res int) {
	if depth == 16 {
		defer func() {
			if recover() != nil {
				res = 42
			}
		}()
	}
	if depth <= 0 {
		<-ch
		panic("named-single-no-sus")
	}
	return coroNamedRecoverSingleNoSuspend(depth-1, ch) + 1
}

func runMultiMCFrameChurn(t *testing.T, procs int) {
	t.Helper()
	origProcs := runtime.GOMAXPROCS(procs)
	defer runtime.GOMAXPROCS(origProcs)

	// Self-recover at leaf (depth 0) across resumed stack.
	{
		ch, done := make(chan int), make(chan int)
		var mu sync.Mutex
		var log []int
		go func() { done <- coroPanicChain(24, ch, &log, &mu, 0, -1) }()
		ch <- -5
		ch <- -1
		if res := <-done; res != 24 || len(log) != 4 || log[0] != 0 || log[1] != 8 || log[2] != 16 || log[3] != 24 {
			t.Fatalf("self recover (procs=%d): res=%d log=%v", procs, res, log)
		}
	}

	// Single named result set by recovering defer across resumed stack without defer suspend.
	{
		ch, done := make(chan int), make(chan int)
		go func() { done <- coroNamedRecoverSingleNoSuspend(32, ch) }()
		ch <- 1
		if got := <-done; got != 58 {
			t.Fatalf("namedRecoverSingleNoSuspend (procs=%d) = %d, want 58", procs, got)
		}
	}

	// Multi-M cframe churn + dynamic GOMAXPROCS shrink/grow (worker cache flush).
	for range 3 {
		if procs >= 2 {
			runtime.GOMAXPROCS(procs)
		}
		var wg sync.WaitGroup
		var total atomic.Int64
		for w := range 16 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ch := make(chan int, 1)
				done := make(chan int)
				go func() {
					done <- coroDeepScalar(24, 4, ch)
				}()
				for i := range 4 {
					ch <- id + i
					runtime.Gosched()
				}
				total.Add(int64(<-done))
			}(w)
		}
		wg.Wait()
		if total.Load() <= 0 {
			t.Fatalf("unexpected zero total (procs=%d)", procs)
		}
		runtime.GC()
		if procs >= 2 {
			runtime.GOMAXPROCS(1)
			runtime.Gosched()
		}
	}
}

func TestCoroCursorAndUnifiedPoolModes(t *testing.T) {
	baseG := runtime.NumGoroutine()

	t.Run("GOMAXPROCS=1", func(t *testing.T) {
		runMultiMCFrameChurn(t, 1)
	})
	t.Run("GOMAXPROCS=4", func(t *testing.T) {
		runMultiMCFrameChurn(t, 4)
	})
	t.Run("GOMAXPROCS=4_GOGC=0", func(t *testing.T) {
		prevGC := debug.SetGCPercent(0)
		defer debug.SetGCPercent(prevGC)
		runMultiMCFrameChurn(t, 4)
	})

	// Wait for exiting subtest/worker goroutines on other Ms to complete their
	// post-signal epilogue (rtFinishG -> rtDecNumG). A pure Gosched loop finishes
	// in ~10-35us and can beat an OS-preempted worker M under CI CPU load.
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; runtime.NumGoroutine() > baseG && time.Now().Before(deadline); i++ {
		if i < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	if n := runtime.NumGoroutine(); n > baseG {
		t.Fatalf("leaked goroutines: NumGoroutine=%d want <= %d", n, baseG)
	}
}
