//go:build llgo && !wasm && !baremetal && !nogc

package sched_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname schedReadGPoolStats runtime.rtReadGPoolStats
func schedReadGPoolStats(allGLen, freeGCnt *uint64)

//go:linkname schedCurrentM runtime.rtCurrentM
func schedCurrentM() uintptr

// TestSchedBatchGPoolSpillAndTrimStats gates a simultaneous burst of goroutines
// so exiting goroutines spill pre-linked batches above rtSchedFreeGGCKeep (64)
// into rtGFreeBatchPool, verifies the elevated global freeG count before GC,
// and confirms rtTrimGPoolSTW trims both freeG and rtAllG back to steady-state
// bounds after runtime.GC().
func TestSchedBatchGPoolSpillAndTrimStats(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	runtime.GC()
	runtime.GC()

	const burst = 1500
	baseG := runtime.NumGoroutine()
	gate := make(chan struct{})
	var armed atomic.Int64
	var wg sync.WaitGroup
	wg.Add(burst)
	for range burst {
		go func() {
			armed.Add(1)
			<-gate
			wg.Done()
		}()
	}

	armDeadline := time.Now().Add(5 * time.Second)
	for armed.Load() < burst {
		if time.Now().After(armDeadline) {
			close(gate)
			t.Fatalf("burst failed to arm: %d/%d", armed.Load(), burst)
		}
		runtime.Gosched()
	}

	close(gate)
	wg.Wait()

	exitDeadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseG+4 && time.Now().Before(exitDeadline) {
		runtime.Gosched()
	}

	var preAllG, preFreeG uint64
	schedReadGPoolStats(&preAllG, &preFreeG)
	if preFreeG <= 64 {
		t.Fatalf("expected burst exit to spill batches above rtSchedFreeGGCKeep (64) before GC: allG=%d freeG=%d", preAllG, preFreeG)
	}

	runtime.GC()
	runtime.GC()

	var postAllG, postFreeG uint64
	schedReadGPoolStats(&postAllG, &postFreeG)
	if postFreeG > 64 {
		t.Fatalf("expected rtTrimGPoolSTW to trim freeG <= 64 after GC, got %d (pre=%d)", postFreeG, preFreeG)
	}
	if postAllG >= preAllG || postAllG > 320 {
		t.Fatalf("expected rtAllG to shrink after GC trim: pre=%d post=%d (freeG=%d)", preAllG, postAllG, postFreeG)
	}
}

// TestSchedSmallFanoutStolenByWorkerWhileProducerBusy locks the producer on its
// OS thread and spins purely in user space without yielding, proving a distinct
// worker M actually steals and executes 1..3 spawned goroutines under
// batch-steal hysteresis (minBatch 8 -> 4 -> 1).
func TestSchedSmallFanoutStolenByWorkerWhileProducerBusy(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("requires >= 2 CPUs")
	}
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// Warm up worker pool before locking the producer thread.
	var warmWG sync.WaitGroup
	warmWG.Add(4)
	for range 4 {
		go func() {
			defer warmWG.Done()
			runtime.Gosched()
		}()
	}
	warmWG.Wait()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	parentM := schedCurrentM()

	for _, n := range []int{1, 2, 3} {
		var stolenTotal atomic.Int32
		const rounds = 16
		for round := 0; round < rounds; round++ {
			var rem atomic.Int32
			rem.Store(int32(n))
			for i := 0; i < n; i++ {
				go func() {
					if schedCurrentM() != parentM {
						stolenTotal.Add(1)
					}
					rem.Add(-1)
				}()
			}
			// Pure atomic busy-wait without yielding; check deadline sparsely.
			deadline := time.Now().Add(2 * time.Second)
			for spins := 0; rem.Load() != 0; spins++ {
				if (spins&0x3fff) == 0x3fff && time.Now().After(deadline) {
					t.Fatalf("n=%d round=%d: starved child goroutine while producer busy (rem=%d)", n, round, rem.Load())
				}
			}
		}
		if got := stolenTotal.Load(); got != int32(n*rounds) {
			t.Fatalf("n=%d: expected all %d small-fanout goroutines stolen by worker Ms while producer busy, got %d", n, n*rounds, got)
		}
	}
}
