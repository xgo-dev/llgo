package sched_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSchedFanoutBatchPoolAndGCTrim exercises burst goroutine fanout across
// GOMAXPROCS=1,2,4, verifying exact completion, batch G-pool recycling across
// waves exceeding the global spill cap, and clean GC trimming without leaks.
func TestSchedFanoutBatchPoolAndGCTrim(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	baseG := runtime.NumGoroutine()
	for _, procs := range []int{1, 2, 4} {
		runtime.GOMAXPROCS(procs)
		for _, n := range []int{1, 2, 3, 7, 8, 9, 32, 64, 1500} {
			var wg sync.WaitGroup
			var sum atomic.Uint64
			wg.Add(n)
			for i := 0; i < n; i++ {
				v := uint64(i + 1)
				go func(x uint64) {
					defer wg.Done()
					sum.Add(x*3 + 1)
				}(v)
			}
			wg.Wait()
			want := 3*(uint64(n)*uint64(n+1)/2) + uint64(n)
			if got := sum.Load(); got != want {
				t.Fatalf("GOMAXPROCS=%d n=%d: sum=%d, want %d", procs, n, got, want)
			}
		}
		// Trigger STW pool trimming after burst waves and run another wave to
		// verify batch/single-list G-pool invariants remain exact after trim.
		runtime.GC()
		var wg sync.WaitGroup
		var count atomic.Int64
		const postGC = 256
		wg.Add(postGC)
		for i := 0; i < postGC; i++ {
			go func() {
				defer wg.Done()
				count.Add(1)
			}()
		}
		wg.Wait()
		if got := count.Load(); got != postGC {
			t.Fatalf("GOMAXPROCS=%d post-GC fanout count=%d, want %d", procs, got, postGC)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseG && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseG {
		t.Fatalf("NumGoroutine() = %d after fanout waves, want <= %d", got, baseG)
	}
}

// TestSchedSingleChildNoStarvationUnderBatchHysteresis proves that batch-steal
// hysteresis (minBatch 8 -> 4 -> 1) never starves a single spawned goroutine
// or small-batch work when the parent does not cooperatively yield.
func TestSchedSingleChildNoStarvationUnderBatchHysteresis(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("requires >= 2 CPUs")
	}
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// Test both 1 child (runnext only) and 2-3 children (runq len 1..2 < minBatch=8)
	// while parent busy-spins without yielding.
	for _, n := range []int{1, 2, 3} {
		for round := 0; round < 32; round++ {
			var rem atomic.Int32
			rem.Store(int32(n))
			for i := 0; i < n; i++ {
				go func() {
					rem.Add(-1)
				}()
			}
			deadline := time.Now().Add(2 * time.Second)
			for spins := 0; rem.Load() != 0; spins++ {
				if (spins&0x3fff) == 0x3fff && time.Now().After(deadline) {
					t.Fatalf("n=%d round=%d: starved child goroutine (rem=%d)", n, round, rem.Load())
				}
			}
		}
	}
}
