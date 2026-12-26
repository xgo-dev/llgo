package multicore

import (
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"
)

// TestSelectLargeDefaultNonQuadratic measures scaling across 16x distinct
// reverse-ordered unready channels (n=512 vs n=8192) so an O(n^2) insertion
// sort (~256x ratio) is cleanly rejected independently of CPU speed while
// O(n log n) heapsort (~16-25x ratio) passes reliably.
func TestSelectLargeDefaultNonQuadratic(t *testing.T) {
	orig := runtime.GOMAXPROCS(min(4, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(orig)

	measure := func(n int) time.Duration {
		chans := make([]chan int, n)
		for i := range chans {
			chans[i] = make(chan int)
		}
		cases := make([]reflect.SelectCase, n+1)
		// Reverse order is worst-case adversarial for insertion sort.
		for i := 0; i < n; i++ {
			cases[i] = reflect.SelectCase{
				Dir:  reflect.SelectRecv,
				Chan: reflect.ValueOf(chans[n-1-i]),
			}
		}
		cases[n] = reflect.SelectCase{Dir: reflect.SelectDefault}

		// Warmup once, then take median of 5 polls.
		if chosen, _, _ := reflect.Select(cases); chosen != n {
			t.Fatalf("n=%d warmup chosen=%d, want %d", n, chosen, n)
		}
		durs := make([]time.Duration, 5)
		for r := range durs {
			t0 := time.Now()
			chosen, _, _ := reflect.Select(cases)
			durs[r] = time.Since(t0)
			if chosen != n {
				t.Fatalf("n=%d chosen=%d, want %d", n, chosen, n)
			}
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		return durs[len(durs)/2]
	}

	small := measure(512)
	large := measure(8192)
	// Floor small at 20us to avoid timer-granularity division artifacts.
	base := small
	if base < 20*time.Microsecond {
		base = 20 * time.Microsecond
	}
	ratio := float64(large) / float64(base)
	if ratio > 80 {
		t.Fatalf("large default select scaling ratio (8192/512) = %.1fx (512=%v, 8192=%v), looks quadratic", ratio, small, large)
	}
}

// TestSelectAlternating68And69SpillZeroAllocs verifies that alternating
// between 68-case (bounded per-G smallExtra <= 64) and 69-case (oversized
// OS-backed spill > 64) blocking selects on one goroutine does not overwrite
// smallExtra and produces zero steady-state GC heap allocations.
func TestSelectAlternating68And69SpillZeroAllocs(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	const total = 410
	var m0, m1 runtime.MemStats
	// Loop-inlined alternating 68-case & 69-case selects: strictly 0 GC Mallocs.
	ch2 := make(chan int)
	arm2 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		for i := 0; i < total; i++ {
			<-arm2
			runtime.Gosched()
			ch2 <- 1
			<-arm2
			runtime.Gosched()
			ch2 <- 2
		}
	}()
	for i := 0; i < total; i++ {
		if i == 10 {
			runtime.ReadMemStats(&m0)
		}
		arm2 <- struct{}{}
		var v1 int
		select {
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		case v1 = <-ch2:
		}
		if v1 != 1 {
			t.Fatalf("iter %d: loop 68-case got %d", i, v1)
		}
		arm2 <- struct{}{}
		var v2 int
		select {
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		case v2 = <-ch2:
		}
		if v2 != 2 {
			t.Fatalf("iter %d: loop 69-case got %d", i, v2)
		}
	}
	runtime.ReadMemStats(&m1)
	<-done2
	if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
		t.Fatalf("alternating 68/69-case blocking select loop allocated %d times over 400 pairs, want 0", delta)
	}
}

// TestSelectConcurrent69CaseSpillZeroAllocs verifies that 5 concurrent
// goroutines simultaneously parking in 69-case blocking selects (exceeding any
// small fixed-slot cache) produce zero steady-state GC heap allocations.
func TestSelectConcurrent69CaseSpillZeroAllocs(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	runtime.GC()
	runtime.Gosched()

	const workers = 5
	const rounds = 210
	chs := [workers]chan int{}
	ready := [workers]chan struct{}{}
	doneCh := [workers]chan struct{}{}
	for w := 0; w < workers; w++ {
		chs[w] = make(chan int)
		ready[w] = make(chan struct{})
		doneCh[w] = make(chan struct{})
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			c := chs[id]
			for r := 0; r < rounds; r++ {
				ready[id] <- struct{}{}
				var v int
				select {
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				case v = <-c:
				}
				if v != r+1 {
					t.Errorf("worker %d round %d: got %d", id, r, v)
				}
				doneCh[id] <- struct{}{}
			}
		}(w)
	}

	var m0, m1 runtime.MemStats
	for r := 0; r < rounds; r++ {
		if r == 10 {
			runtime.ReadMemStats(&m0)
		}
		for w := 0; w < workers; w++ {
			<-ready[w]
		}
		// Yield so all 5 workers enter and park simultaneously in 69-case select.
		for k := 0; k < workers*2; k++ {
			runtime.Gosched()
		}
		for w := 0; w < workers; w++ {
			chs[w] <- r + 1
		}
		for w := 0; w < workers; w++ {
			<-doneCh[w]
		}
	}
	runtime.ReadMemStats(&m1)
	wg.Wait()
	if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
		t.Fatalf("5 concurrent 69-case blocking selects allocated %d times over 200 rounds, want 0", delta)
	}
}
