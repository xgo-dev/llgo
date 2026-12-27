package multicore

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitWGBounded waits for wg up to timeout and reports whether it drained.
// Timeout failure arms use this instead of an unbounded wg.Wait() so wedged
// spinners still fail promptly with the primary diagnostic.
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

//go:noinline
func schedTightSpinLoop(seed uint64, stop *atomic.Bool, started *atomic.Int32) (uint64, uint64) {
	started.Add(1)
	x := seed ^ 0x9e3779b97f4a7c15
	var iters uint64
	for !stop.Load() {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		iters++
	}
	return x, iters
}

func TestSchedTightLoopPreemption(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)

			var stop atomic.Bool
			var started atomic.Int32
			var spinWG sync.WaitGroup
			var totalIters atomic.Uint64

			// Saturate every P with pure-CPU tight loops containing only
			// integer arithmetic and an atomic stop check.
			for i := range procs {
				spinWG.Add(1)
				seed := uint64(i + 1)
				go func() {
					defer spinWG.Done()
					x, iters := schedTightSpinLoop(seed, &stop, &started)
					if x == 0 && iters == 0 {
						return
					}
					totalIters.Add(iters)
				}()
			}

			waitStart := time.Now().Add(5 * time.Second)
			for started.Load() < int32(procs) {
				if time.Now().After(waitStart) {
					stop.Store(true)
					drained := waitWGBounded(&spinWG, 500*time.Millisecond)
					t.Fatalf("spinners did not start: %d/%d (drained=%v)", started.Load(), procs, drained)
				}
				runtime.Gosched()
			}

			// Spawn fresh goroutines while all Ps are saturated; cooperative
			// loop preemption MUST schedule them to completion before stop.
			probeCount := procs * 4
			probeDone := make(chan int, probeCount)
			for i := 1; i <= probeCount; i++ {
				id := i
				go func() {
					probeDone <- id * id
				}()
			}

			timer := time.NewTimer(10 * time.Second)
			gotSum := 0
			for range probeCount {
				select {
				case v := <-probeDone:
					gotSum += v
				case <-timer.C:
					stop.Store(true)
					drained := waitWGBounded(&spinWG, 500*time.Millisecond)
					t.Fatalf("GOMAXPROCS=%d: tight-loop spinners starved freshly spawned goroutines (drained=%v)", procs, drained)
				}
			}
			timer.Stop()

			stop.Store(true)
			waitWGTimeout(t, &spinWG, 5*time.Second, fmt.Sprintf("GOMAXPROCS=%d spinners", procs))

			wantSum := 0
			for i := 1; i <= probeCount; i++ {
				wantSum += i * i
			}
			if gotSum != wantSum {
				t.Fatalf("probe sum=%d, want %d", gotSum, wantSum)
			}
			if totalIters.Load() == 0 {
				t.Fatal("spinners recorded zero iterations")
			}
		})
	}
}

func TestSchedTightLoopSTWGCLiveness(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)

			var stop atomic.Bool
			var started atomic.Int32
			var spinWG sync.WaitGroup

			for i := range procs {
				spinWG.Add(1)
				seed := uint64(i + 101)
				go func() {
					defer spinWG.Done()
					_, _ = schedTightSpinLoop(seed, &stop, &started)
				}()
			}

			waitStart := time.Now().Add(5 * time.Second)
			for started.Load() < int32(procs) {
				if time.Now().After(waitStart) {
					stop.Store(true)
					drained := waitWGBounded(&spinWG, 500*time.Millisecond)
					t.Fatalf("spinners did not start: %d/%d (drained=%v)", started.Load(), procs, drained)
				}
				runtime.Gosched()
			}

			// Trigger STW GC cycles while all Ps are saturated by tight loops.
			gcDone := make(chan struct{})
			go func() {
				for i := range 3 {
					buf := make([]byte, 1024)
					buf[0] = byte(i)
					runtime.GC()
					runtime.KeepAlive(buf)
				}
				close(gcDone)
			}()

			timer := time.NewTimer(10 * time.Second)
			select {
			case <-gcDone:
				timer.Stop()
			case <-timer.C:
				stop.Store(true)
				drained := waitWGBounded(&spinWG, 500*time.Millisecond)
				t.Fatalf("GOMAXPROCS=%d: runtime.GC() stalled while tight-loop spinners saturated all Ps (drained=%v)", procs, drained)
			}

			stop.Store(true)
			waitWGTimeout(t, &spinWG, 5*time.Second, fmt.Sprintf("GOMAXPROCS=%d GC spinners", procs))
		})
	}
}

func TestSchedRunnextAntiStarvation(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	stop := make(chan struct{})
	var stopOnce sync.Once
	closeStop := func() {
		stopOnce.Do(func() { close(stop) })
	}
	var ppWG sync.WaitGroup
	defer func() {
		closeStop()
		waitWGBounded(&ppWG, 500*time.Millisecond)
	}()
	var ppRounds atomic.Int64

	// Start ready peer goroutines so they are already cycling on the ready
	// queue, but keep measuring=false until the ping-pong pair is hot so 100%
	// of recorded steps occur strictly under active LIFO runnext pressure.
	const peers = 2
	const targetSteps = 50
	var measuring atomic.Bool
	var peerStop atomic.Bool
	var peersReady atomic.Int32
	var peersDoneCount atomic.Int32
	peersDone := make(chan struct{})
	var peerWG sync.WaitGroup
	var counts [peers]atomic.Int32
	defer func() {
		peerStop.Store(true)
		waitWGBounded(&peerWG, 500*time.Millisecond)
	}()
	for i := range peers {
		peerWG.Add(1)
		idx := i
		go func() {
			defer peerWG.Done()
			peersReady.Add(1)
			reached := false
			for !peerStop.Load() {
				if measuring.Load() {
					n := counts[idx].Add(1)
					if !reached && n >= targetSteps {
						reached = true
						if peersDoneCount.Add(1) == peers {
							close(peersDone)
						}
					}
				}
				runtime.Gosched()
			}
		}()
	}

	readyDeadline := time.Now().Add(5 * time.Second)
	for peersReady.Load() < peers {
		if time.Now().After(readyDeadline) {
			t.Fatalf("peers failed to start on GOMAXPROCS=1 (%d/%d)", peersReady.Load(), peers)
		}
		runtime.Gosched()
	}

	ping := make(chan int)
	pong := make(chan int)

	// Two tight ping-ponging goroutines on GOMAXPROCS=1 heavily exercise
	// direct LIFO runnext handoffs.
	ppWG.Add(2)
	go func() {
		defer ppWG.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			case ping <- i:
			}
			select {
			case <-stop:
				return
			case <-pong:
				ppRounds.Add(1)
			}
		}
	}()
	go func() {
		defer ppWG.Done()
		for {
			var v int
			select {
			case <-stop:
				return
			case v = <-ping:
			}
			select {
			case <-stop:
				return
			case pong <- v + 1:
			}
		}
	}()

	// Ensure the ping-pong pair is actively running and hitting LIFO runnext
	// handoffs before enabling peer step counting.
	warmDeadline := time.Now().Add(5 * time.Second)
	for ppRounds.Load() < 20 {
		if time.Now().After(warmDeadline) {
			closeStop()
			drained := waitWGBounded(&ppWG, 500*time.Millisecond)
			t.Fatalf("ping-pong pair failed to warm up on GOMAXPROCS=1 (drained=%v)", drained)
		}
		runtime.Gosched()
	}

	// Block main on peersDone (instead of busy-spinning Gosched) while both
	// peers accumulate targetSteps strictly under hot LIFO ping-pong pressure.
	ppAtStart := ppRounds.Load()
	measuring.Store(true)

	timer := time.NewTimer(10 * time.Second)
	select {
	case <-peersDone:
		timer.Stop()
	case <-timer.C:
		t.Fatalf("ready peers starved under LIFO ping-pong on GOMAXPROCS=1 (counts=[%d %d], ppDelta=%d)",
			counts[0].Load(), counts[1].Load(), ppRounds.Load()-ppAtStart)
	}
	ppDelta := ppRounds.Load() - ppAtStart

	peerStop.Store(true)
	waitWGTimeout(t, &peerWG, 5*time.Second, "ready peers shutdown")
	closeStop()
	waitWGTimeout(t, &ppWG, 5*time.Second, "ping-pong pair shutdown")

	for i := range peers {
		if got := counts[i].Load(); got < targetSteps {
			t.Fatalf("peer %d advanced %d steps under LIFO ping-pong, want >= %d", i, got, targetSteps)
		}
	}
	if ppDelta == 0 {
		t.Fatal("ping-pong pair recorded zero rounds during peer measurement window")
	}
}

func TestSchedGoschedFairness(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)

			const workers = 8
			const target = 60
			var stop atomic.Bool
			var reached atomic.Int32
			var steps [workers]atomic.Int32
			var wg sync.WaitGroup

			for i := range workers {
				wg.Add(1)
				idx := i
				go func() {
					defer wg.Done()
					hitTarget := false
					for !stop.Load() {
						n := steps[idx].Add(1)
						if !hitTarget && n >= target {
							hitTarget = true
							if reached.Add(1) == workers {
								stop.Store(true)
								return
							}
						}
						runtime.Gosched()
					}
				}()
			}

			waitWGTimeout(t, &wg, 5*time.Second, fmt.Sprintf("GOMAXPROCS=%d Gosched fairness", procs))

			for i := range workers {
				if got := steps[i].Load(); got < target {
					t.Fatalf("GOMAXPROCS=%d: worker %d starved at %d < %d steps", procs, i, got, target)
				}
			}
		})
	}
}
