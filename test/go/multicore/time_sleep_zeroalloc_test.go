//go:build !wasm && !baremetal && !nogc

package multicore

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func warmAllPTimerHeaps(procs int) {
	if procs <= 1 {
		return
	}
	var ready atomic.Int32
	release := make(chan struct{})
	var initWG sync.WaitGroup
	for range procs * 2 {
		initWG.Add(1)
		go func() {
			defer initWG.Done()
			ready.Add(1)
			<-release
			// Spin briefly so all Ps stay simultaneously occupied
			// before arming a sleep timer on each P.
			spinUntil := time.Now().Add(time.Millisecond)
			for time.Now().Before(spinUntil) {
			}
			time.Sleep(time.Millisecond)
		}()
	}
	for ready.Load() < int32(procs*2) {
		runtime.Gosched()
	}
	close(release)
	initWG.Wait()
}

// TestTimeSleepZeroAllocSteadyState verifies that repeated time.Sleep calls
// allocate 0 heap objects after the first lazy per-g timer initialization
// across GOMAXPROCS=1, GOMAXPROCS=4, fresh goroutines, and LockOSThread().
func TestTimeSleepZeroAllocSteadyState(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	raceOn := effIsRaceEnabled()

	for _, procs := range []int{1, 4} {
		label := "GOMAXPROCS=1"
		if procs == 4 {
			label = "GOMAXPROCS=4"
		}
		t.Run(label, func(t *testing.T) {
			runtime.GOMAXPROCS(procs)
			// Pre-warm every P's per-P timer heapBuf and the calling G's
			// reusable sleep timer before sampling steady-state MemStats.
			warmAllPTimerHeaps(procs)
			for range 4 {
				time.Sleep(time.Microsecond)
			}
			runtime.GC()
			runtime.Gosched()

			var ms runtime.MemStats
			const runs = 128
			runtime.ReadMemStats(&ms)
			before := ms.Mallocs
			for range runs {
				time.Sleep(time.Microsecond)
			}
			runtime.ReadMemStats(&ms)
			effAssertZeroMallocs(t, "time.Sleep "+label, runs, ms.Mallocs-before, raceOn)
		})
	}

	t.Run("NonPositiveDuration", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		runtime.GC()
		var ms runtime.MemStats
		const runs = 512
		runtime.ReadMemStats(&ms)
		before := ms.Mallocs
		for range runs {
			time.Sleep(0)
			time.Sleep(-time.Millisecond)
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "time.Sleep(<=0)", 2*runs, ms.Mallocs-before, raceOn)
	})

	t.Run("LockOSThread_ZeroAlloc", func(t *testing.T) {
		runtime.GOMAXPROCS(2)
		done := make(chan uint64, 1)
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for range 4 {
				time.Sleep(time.Microsecond)
			}
			runtime.GC()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			before := ms.Mallocs
			for range 64 {
				time.Sleep(time.Microsecond)
			}
			runtime.ReadMemStats(&ms)
			done <- ms.Mallocs - before
		}()
		delta := <-done
		effAssertZeroMallocs(t, "time.Sleep under LockOSThread", 64, delta, raceOn)
	})
}

// TestTimeSleepConcurrentGCAndRecycle stresses concurrent time.Sleep reuse,
// goroutine exit/recycling (rtDetachGTimer), GC cycles, and GOMAXPROCS churn
// under GOMAXPROCS>1 to confirm race-freedom and zero stale wakes.
func TestTimeSleepConcurrentGCAndRecycle(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var completed atomic.Int64
	var stopGC atomic.Bool
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		procsSeq := []int{4, 2, 1, 4, 3, 2}
		for i := 0; !stopGC.Load(); i++ {
			runtime.GOMAXPROCS(procsSeq[i%len(procsSeq)])
			runtime.GC()
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Wave 1: persistent workers reusing their per-g timer across many sleeps.
	var persistWG sync.WaitGroup
	const persistWorkers = 8
	const persistSleeps = 40
	for range persistWorkers {
		persistWG.Add(1)
		go func() {
			defer persistWG.Done()
			for i := range persistSleeps {
				d := time.Duration(10+(i%5)*10) * time.Microsecond
				start := time.Now()
				time.Sleep(d)
				if time.Since(start) <= 0 {
					t.Errorf("monotonic clock went backwards across time.Sleep(%v)", d)
					return
				}
				completed.Add(1)
			}
		}()
	}

	// Wave 2: short-lived goroutines allocating gp.timer, sleeping, and exiting
	// so recycled g structs exercise rtDetachGTimer and fresh timer creation.
	const waves = 16
	const perWave = 32
	for range waves {
		var waveWG sync.WaitGroup
		waveWG.Add(perWave)
		for range perWave {
			go func() {
				defer waveWG.Done()
				time.Sleep(10 * time.Microsecond)
				time.Sleep(10 * time.Microsecond)
				completed.Add(1)
			}()
		}
		waveWG.Wait()
	}

	persistWG.Wait()
	stopGC.Store(true)
	gcWG.Wait()

	want := int64(persistWorkers*persistSleeps + waves*perWave)
	if got := completed.Load(); got != want {
		t.Fatalf("completed=%d, want %d", got, want)
	}
}

// TestSchedCoroChainFairness verifies that bounded 64-hop rtRunCoroChain
// direct handoffs never starve a 3rd queued goroutine, a 5ms timer, or STW GC
// while an unbuffered ping-pong pair runs continuously on GOMAXPROCS=1 and 2.
func TestSchedCoroChainFairness(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2} {
		label := "P1"
		if procs == 2 {
			label = "P2"
		}
		t.Run(label, func(t *testing.T) {
			runtime.GOMAXPROCS(procs)
			ping := make(chan uint64)
			pong := make(chan uint64)
			var stop atomic.Bool
			var hops atomic.Uint64
			var pairWG sync.WaitGroup
			pairWG.Add(2)

			go func() {
				defer pairWG.Done()
				for v := range ping {
					pong <- v + 1
				}
			}()
			go func() {
				defer pairWG.Done()
				var v uint64 = 1
				for !stop.Load() {
					ping <- v
					v = <-pong
					hops.Add(1)
				}
				close(ping)
			}()

			// Wait until ping-pong is actively chaining hops.
			startWait := time.Now()
			for hops.Load() < 64 {
				if time.Since(startWait) > 3*time.Second {
					stop.Store(true)
					pairWG.Wait()
					t.Fatal("ping-pong failed to start")
				}
				runtime.Gosched()
			}

			// 1. Third goroutine must not starve behind direct runnext chains.
			thirdDone := make(chan struct{})
			go func() {
				for range 32 {
					runtime.Gosched()
				}
				close(thirdDone)
			}()
			tm := time.NewTimer(2 * time.Second)
			select {
			case <-thirdDone:
				tm.Stop()
			case <-tm.C:
				stop.Store(true)
				pairWG.Wait()
				t.Fatal("third runnable goroutine starved during continuous ping-pong")
			}

			// 2. Short timer must fire promptly during continuous ping-pong.
			timerStart := time.Now()
			time.Sleep(5 * time.Millisecond)
			if elapsed := time.Since(timerStart); elapsed > 2*time.Second {
				stop.Store(true)
				pairWG.Wait()
				t.Fatalf("5ms sleep took %v during continuous ping-pong", elapsed)
			}

			// 3. STW GC must complete promptly without deadlock or starvation.
			gcDone := make(chan struct{})
			go func() {
				runtime.GC()
				close(gcDone)
			}()
			gcTimer := time.NewTimer(2 * time.Second)
			select {
			case <-gcDone:
				gcTimer.Stop()
			case <-gcTimer.C:
				stop.Store(true)
				pairWG.Wait()
				t.Fatal("runtime.GC() starved during continuous ping-pong")
			}

			stop.Store(true)
			pairWG.Wait()
			if hops.Load() < 128 {
				t.Fatalf("unexpectedly low ping-pong progress: hops=%d", hops.Load())
			}
		})
	}
}

func runBenchmarkSchedTimeSleep(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	b.ReportAllocs()
	// Warm up per-P timer heapBufs and the calling G's reusable timer before timing.
	warmAllPTimerHeaps(procs)
	for range 4 {
		time.Sleep(time.Microsecond)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		time.Sleep(time.Microsecond)
	}
	b.StopTimer()
}

func BenchmarkSchedTimeSleep_Procs1(b *testing.B) { runBenchmarkSchedTimeSleep(b, 1) }
func BenchmarkSchedTimeSleep_Procs4(b *testing.B) { runBenchmarkSchedTimeSleep(b, 4) }
