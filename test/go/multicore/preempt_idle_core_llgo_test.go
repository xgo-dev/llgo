//go:build llgo && !wasm && !baremetal

package multicore

import (
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname readPreemptStats runtime.rtReadPreemptStats
func readPreemptStats(arms, checks, suspends, polls, stws *uint64)

type preemptStatsSnapshot struct {
	arms     uint64
	checks   uint64
	suspends uint64
	polls    uint64
	stws     uint64
}

func snapshotPreemptStats() preemptStatsSnapshot {
	var s preemptStatsSnapshot
	readPreemptStats(&s.arms, &s.checks, &s.suspends, &s.polls, &s.stws)
	return s
}

func (a preemptStatsSnapshot) sub(b preemptStatsSnapshot) preemptStatsSnapshot {
	return preemptStatsSnapshot{
		arms:     a.arms - b.arms,
		checks:   a.checks - b.checks,
		suspends: a.suspends - b.suspends,
		polls:    a.polls - b.polls,
		stws:     a.stws - b.stws,
	}
}

// computeBurnChunk runs a deterministic pure-CPU non-allocating mixing loop
// whose trip count is not closed-form foldable, keeping the loop preemption
// poll live so saturated tests prove the loop is genuinely preemptible while
// idle-core tests prove zero spurious preemptions occur.
//
//go:noinline
func computeBurnChunk(seed uint64, iters uint64) uint64 {
	x := seed ^ 0x9e3779b97f4a7c15
	for i := uint64(0); i < iters; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		x += i + 0x517cc1b727220a95
	}
	return x
}

func TestPreemptIdleCore(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	t.Run("IdleCores_ComputeWithTimerAndNetpoll_ZeroPreemptions", func(t *testing.T) {
		runtime.GOMAXPROCS(4)

		// Active distant future timer (must NOT trigger preemption).
		futureTimer := time.NewTimer(10 * time.Second)
		defer futureTimer.Stop()

		// Idle loopback TCP listener with a goroutine blocked in Accept
		// (covered by netpoll on an idle worker, must NOT trigger preemption).
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		var acceptWG sync.WaitGroup
		acceptWG.Add(1)
		go func() {
			defer acceptWG.Done()
			conn, aerr := ln.Accept()
			if aerr == nil && conn != nil {
				_ = conn.Close()
			}
		}()
		defer func() {
			_ = ln.Close()
			acceptWG.Wait()
		}()

		// Let the accept goroutine park in netpoll and an idle worker claim
		// netpoll ownership before taking the baseline snapshot.
		time.Sleep(25 * time.Millisecond)
		runtime.Gosched()

		before := snapshotPreemptStats()

		start := time.Now()
		var acc uint64 = 1
		var chunks uint64
		for time.Since(start) < 65*time.Millisecond {
			acc = computeBurnChunk(acc, 50_000)
			chunks++
		}
		elapsed := time.Since(start)

		after := snapshotPreemptStats()
		delta := after.sub(before)

		if chunks == 0 || acc == 0 {
			t.Fatalf("unexpected compute result: chunks=%d acc=%d", chunks, acc)
		}
		if delta.arms != 0 || delta.suspends != 0 || delta.polls != 0 || (delta.stws == 0 && delta.checks != 0) {
			t.Fatalf("spurious preemption during %v idle-core compute (chunks=%d): arms=%d checks=%d suspends=%d polls=%d stws=%d",
				elapsed, chunks, delta.arms, delta.checks, delta.suspends, delta.polls, delta.stws)
		}
		t.Logf("idle-core 65ms compute (%v, %d chunks, checksum=0x%x): arms=%d checks=%d suspends=%d polls=%d stws=%d",
			elapsed, chunks, acc, delta.arms, delta.checks, delta.suspends, delta.polls, delta.stws)

		// Confirm the idle TCP listener remained live and responsive.
		c, derr := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if derr != nil {
			t.Fatalf("net.Dial after idle-core compute: %v", derr)
		}
		_ = c.Close()
	})

	t.Run("SaturatedSingleP_WaitingSibling_PreemptsPromptly", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		runtime.Gosched()

		started := make(chan struct{}, 1)
		var stop atomic.Bool
		var sink atomic.Uint64
		var wg sync.WaitGroup

		before := snapshotPreemptStats()

		wg.Add(1)
		go func() {
			defer wg.Done()
			started <- struct{}{}
			acc := uint64(3)
			for !stop.Load() {
				acc = computeBurnChunk(acc, 4096)
			}
			sink.Store(acc)
		}()

		// Main goroutine blocks until the spinner sends on started, then becomes
		// runnable behind the tight loop on the sole P. Progress requires
		// cooperative preemption of the spinner.
		<-started
		stop.Store(true)
		wg.Wait()

		after := snapshotPreemptStats()
		delta := after.sub(before)

		if sink.Load() == 0 {
			t.Fatal("spinner returned zero checksum")
		}
		if delta.arms < 1 || delta.suspends < 1 {
			t.Fatalf("expected >= 1 preemption arm and suspend on saturated GOMAXPROCS(1): arms=%d checks=%d suspends=%d polls=%d stws=%d",
				delta.arms, delta.checks, delta.suspends, delta.polls, delta.stws)
		}
		if delta.arms > 8 || delta.checks > 64 {
			t.Fatalf("excessive preemption overhead on saturated GOMAXPROCS(1): arms=%d checks=%d suspends=%d (want arms<=8, checks<=64)",
				delta.arms, delta.checks, delta.suspends)
		}
		t.Logf("saturated GOMAXPROCS(1) sibling fairness: arms=%d checks=%d suspends=%d",
			delta.arms, delta.checks, delta.suspends)
	})

	t.Run("SaturatedMultiP_ExtraRunnable_PreemptsPromptly", func(t *testing.T) {
		runtime.GOMAXPROCS(2)
		runtime.Gosched()

		var entered atomic.Int32
		var stop atomic.Bool
		var sink atomic.Uint64
		var wg sync.WaitGroup

		before := snapshotPreemptStats()

		for id := range 2 {
			wg.Add(1)
			seed := uint64(id + 7)
			go func() {
				defer wg.Done()
				entered.Add(1)
				acc := seed
				for !stop.Load() {
					acc = computeBurnChunk(acc, 4096)
				}
				sink.Add(acc)
			}()
		}

		// Sleep long enough for both spinners to saturate both Ps; waking up
		// and running an extra goroutine requires preempting a saturated P.
		time.Sleep(25 * time.Millisecond)

		extraDone := make(chan struct{})
		go func() {
			close(extraDone)
		}()
		extraTimer := time.NewTimer(2 * time.Second)
		select {
		case <-extraDone:
			extraTimer.Stop()
		case <-extraTimer.C:
			stop.Store(true)
			wg.Wait()
			t.Fatal("extra goroutine starved under saturated GOMAXPROCS(2)")
		}

		stop.Store(true)
		wg.Wait()

		after := snapshotPreemptStats()
		delta := after.sub(before)

		if entered.Load() != 2 || sink.Load() == 0 {
			t.Fatalf("spinners did not run cleanly: entered=%d sink=%d", entered.Load(), sink.Load())
		}
		if delta.arms < 1 || delta.suspends < 1 {
			t.Fatalf("expected >= 1 preemption arm and suspend on saturated GOMAXPROCS(2): arms=%d checks=%d suspends=%d polls=%d stws=%d",
				delta.arms, delta.checks, delta.suspends, delta.polls, delta.stws)
		}
		if delta.arms > 16 || delta.checks > 4096 {
			t.Fatalf("excessive preemption overhead on saturated GOMAXPROCS(2): arms=%d checks=%d suspends=%d (want arms<=16, checks<=4096)",
				delta.arms, delta.checks, delta.suspends)
		}
		t.Logf("saturated GOMAXPROCS(2) extra runnable fairness: arms=%d checks=%d suspends=%d",
			delta.arms, delta.checks, delta.suspends)
	})

	t.Run("SingleP_DueTimer_PreemptsTightLoop", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		runtime.Gosched()

		var fired atomic.Bool
		cbDone := make(chan struct{})
		before := snapshotPreemptStats()

		tm := time.AfterFunc(20*time.Millisecond, func() {
			fired.Store(true)
			close(cbDone)
		})
		defer tm.Stop()

		deadline := time.Now().Add(2 * time.Second)
		acc := uint64(11)
		for i := 0; !fired.Load(); i++ {
			acc = computeBurnChunk(acc, 4096)
			if (i&255) == 255 && time.Now().After(deadline) {
				t.Fatal("20ms AfterFunc timer starved under single-P tight loop")
			}
		}
		<-cbDone

		after := snapshotPreemptStats()
		delta := after.sub(before)

		if acc == 0 {
			t.Fatal("unexpected zero checksum")
		}
		if delta.arms < 1 || delta.suspends < 1 {
			t.Fatalf("expected >= 1 preemption arm and suspend for due timer on GOMAXPROCS(1): arms=%d checks=%d suspends=%d polls=%d stws=%d",
				delta.arms, delta.checks, delta.suspends, delta.polls, delta.stws)
		}
		if delta.arms > 8 || delta.checks > 64 {
			t.Fatalf("excessive preemption overhead for due timer on GOMAXPROCS(1): arms=%d checks=%d suspends=%d (want arms<=8, checks<=64)",
				delta.arms, delta.checks, delta.suspends)
		}
		t.Logf("single-P due timer preemption: arms=%d checks=%d suspends=%d",
			delta.arms, delta.checks, delta.suspends)
	})

	t.Run("IdleCores_AfterFuncDueTimer_CompletesPromptly", func(t *testing.T) {
		runtime.GOMAXPROCS(4)
		runtime.Gosched()

		var fired atomic.Bool
		cbDone := make(chan struct{})
		tm := time.AfterFunc(20*time.Millisecond, func() {
			fired.Store(true)
			close(cbDone)
		})
		defer tm.Stop()

		deadline := time.Now().Add(2 * time.Second)
		acc := uint64(19)
		for i := 0; !fired.Load(); i++ {
			acc = computeBurnChunk(acc, 4096)
			if (i&255) == 255 && time.Now().After(deadline) {
				t.Fatal("20ms AfterFunc timer starved under GOMAXPROCS(4) tight loop")
			}
		}
		<-cbDone
		if acc == 0 {
			t.Fatal("unexpected zero checksum")
		}
	})
}
