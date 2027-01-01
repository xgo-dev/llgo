package concurrency_test

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"testing"
	"time"
)

// TestL1_StrictOverlappingMultiMProgress verifies true multi-M parallelism:
// goroutine A pins to one OS thread and holds CPU without calling Gosched or
// blocking until goroutine B makes confirmed progress on a distinct OS thread.
func TestL1_StrictOverlappingMultiMProgress(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("multi-M OS thread parallelism not applicable on wasm")
	}
	if runtime.NumCPU() < 2 {
		t.Skipf("requires >= 2 CPUs, got %d", runtime.NumCPU())
	}

	origProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(origProcs)
	// Disable background GC during the non-yielding spin handshake so a
	// surprise STW cannot stall goroutine A while it holds CPU.
	origGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(origGC)
	runtime.GC()

	rounds := stressScale(6, 4, 24)
	timeout := deadlineScale(5 * time.Second)
	var spinSink atomic.Uint64

	for round := 0; round < rounds; round++ {
		var (
			aHolding    atomic.Int32
			bProgressed atomic.Int32
			abort       atomic.Int32
			tidA        atomic.Uint64
			tidB        atomic.Uint64
			aSpins      atomic.Int64
			bSteps      atomic.Int64
		)
		doneA := make(chan struct{})
		doneB := make(chan struct{})

		diag := func() string {
			return fmt.Sprintf("round=%d/%d tidA=%d tidB=%d aHolding=%d bProgressed=%d aSpins=%d bSteps=%d",
				round, rounds, tidA.Load(), tidB.Load(), aHolding.Load(), bProgressed.Load(), aSpins.Load(), bSteps.Load())
		}

		go func(r int) {
			defer close(doneA)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			tidA.Store(osThreadID())
			aHolding.Store(1)
			acc := uint64(r + 1)
			for bProgressed.Load() == 0 && abort.Load() == 0 {
				acc = spinMix(acc, 128)
				aSpins.Add(1)
			}
			aHolding.Store(0)
			spinSink.Add(acc)
		}(round)

		go func(r int) {
			defer close(doneB)
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			acc := uint64(r + 1001)
			for aHolding.Load() == 0 && abort.Load() == 0 {
				acc = spinMix(acc, 64)
				runtime.Gosched()
			}
			if abort.Load() != 0 {
				return
			}
			tidB.Store(osThreadID())
			for step := 0; step < 64; step++ {
				if aHolding.Load() != 1 {
					return
				}
				acc = spinMix(acc, 32)
				bSteps.Add(1)
			}
			bProgressed.Store(1)
			spinSink.Add(acc)
		}(round)

		timer := time.NewTimer(timeout)
		select {
		case <-doneB:
			timer.Stop()
		case <-timer.C:
			abort.Store(1)
			t.Fatalf("goroutine B made no overlapping progress (%s)", diagSummary("L1_overlap_wait_B", diag))
		}
		requireChanReady(t, doneA, timeout, "L1_overlap_wait_A", diag)

		if bProgressed.Load() != 1 || bSteps.Load() != 64 {
			t.Fatalf("overlap protocol incomplete (%s)", diagSummary("L1_overlap_verify", diag))
		}
		ta, tb := tidA.Load(), tidB.Load()
		if hasStrictOSThreadID() && (ta == 0 || tb == 0) {
			t.Fatalf("expected non-zero OS thread IDs on %s (%s)", runtime.GOOS, diagSummary("L1_overlap_tid_nonzero", diag))
		}
		if ta != 0 && tb != 0 && ta == tb {
			t.Fatalf("expected distinct OS threads for simultaneous progress (%s)", diagSummary("L1_overlap_distinct_tid", diag))
		}
	}
}
