//go:build llgo && !wasm && !baremetal && !nogc

package gotest

import (
	"runtime"
	"sync"
	"testing"
)

func TestChannelWaiterSteadyStateAllocations(t *testing.T) {
	for _, capacity := range []int{0, 1} {
		jobs := make(chan uint64, capacity)
		replies := make(chan uint64, capacity)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for value := range jobs {
				replies <- value
			}
		}()
		exchange := func(n int) {
			for i := 0; i < n; i++ {
				jobs <- uint64(i)
				if value := <-replies; value != uint64(i) {
					t.Fatalf("received %d, want %d", value, i)
				}
			}
		}
		// Exclude goroutine/channel setup and lazy runtime initialization.
		exchange(2000)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		exchange(10000)
		runtime.ReadMemStats(&after)
		close(jobs)
		<-done
		allocated := after.TotalAlloc - before.TotalAlloc
		t.Logf("capacity %d: %d collector bytes / 10000 exchanges", capacity, allocated)
		// TotalAlloc is collector accounting, not Go's allocation counter.
		// Allow incidental runtime work but reject per-exchange waiter heaps.
		// Each capacity has its own measured delta and bound; the separate
		// allocation-event controls verify MemStats.Mallocs reporting.
		if allocated > 64<<10 {
			t.Errorf("capacity %d: steady-state channel exchanges allocated %d bytes", capacity, allocated)
		}
	}
}

func TestSelectSteadyStateAllocations(t *testing.T) {
	jobs := make(chan uint64)
	replies := make(chan uint64)
	idle1 := make(chan uint64)
	idle2 := make(chan uint64)
	idle3 := make(chan uint64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case v, ok := <-jobs:
				if !ok {
					return
				}
				select {
				case replies <- v:
				case <-idle1:
				}
			case <-idle2:
			case <-idle3:
			}
		}
	}()
	exchange := func(n int) {
		for i := 0; i < n; i++ {
			select {
			case jobs <- uint64(i):
			case <-idle1:
			}
			select {
			case v := <-replies:
				if v != uint64(i) {
					t.Fatalf("received %d, want %d", v, i)
				}
			case <-idle2:
			case <-idle3:
			}
		}
	}
	exchange(2000)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	exchange(10000)
	runtime.ReadMemStats(&after)
	close(jobs)
	<-done
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("steady-state blocking select: %d collector bytes / 10000 exchanges", allocated)
	if allocated > 64<<10 {
		t.Errorf("steady-state blocking select allocated %d bytes", allocated)
	}
}

func TestSelectWithDisabledCasesAllocations(t *testing.T) {
	ready := make(chan struct{})
	close(ready)
	var off chan struct{}
	// Nine cases exceed the inline capacity only if nil channels count.
	poll := func() {
		select {
		case <-off:
		case <-off:
		case <-off:
		case <-off:
		case <-off:
		case <-off:
		case <-off:
		case <-off:
		case <-ready:
			return
		default:
		}
		t.Fatal("missed the ready channel")
	}
	if allocs := testing.AllocsPerRun(1000, poll); allocs != 0 {
		t.Fatalf("select with one active case allocated %v times per poll", allocs)
	}
}

func TestSelectWithNineActiveCasesAllocations(t *testing.T) {
	if allocs := testing.AllocsPerRun(1000, nineChannelPoll()); allocs != 0 {
		t.Fatalf("select with nine active cases allocated %v times per poll", allocs)
	}
}

//go:noinline
func blockingSelectSendNonLoop(stopCh <-chan struct{}, outCh chan<- uint64, v uint64) bool {
	select {
	case <-stopCh:
		return false
	case outCh <- v:
		return true
	}
}

//go:noinline
func blockingSelectRecvNonLoop(stopCh <-chan struct{}, inCh <-chan *uint64) (*uint64, bool) {
	select {
	case <-stopCh:
		return nil, false
	case p := <-inCh:
		return p, true
	}
}

func TestBlockingSelectNonLoopZeroExtraAllocAndConcurrentGC(t *testing.T) {
	stopCh := make(chan struct{})
	bufCh := make(chan uint64, 1)
	allocs := testing.AllocsPerRun(2000, func() {
		if !blockingSelectSendNonLoop(stopCh, bufCh, 42) {
			t.Fatal("unexpected stop")
		}
		if got := <-bufCh; got != 42 {
			t.Fatalf("got %d, want 42", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("non-loop blocking select allocated %v times per op, want 0", allocs)
	}

	// Multi-M blocking suspend/resume stress with pointer payloads and concurrent GC.
	ptrCh := make(chan *uint64)
	done := make(chan struct{})
	const iters = 2000
	go func() {
		defer close(done)
		for i := 0; i < iters; i++ {
			v := uint64(i + 1)
			ptrCh <- &v
			if i%250 == 0 {
				runtime.GC()
			}
		}
	}()
	for i := 0; i < iters; i++ {
		p, ok := blockingSelectRecvNonLoop(stopCh, ptrCh)
		if !ok || p == nil || *p != uint64(i+1) {
			t.Fatalf("iter %d: got (%v, %v), want %d", i, p, ok, i+1)
		}
	}
	<-done
}

func TestSyncCondInlineWaiterAllocations(t *testing.T) {
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	ready := false
	done := make(chan struct{})
	const iters = 2000

	go func() {
		defer close(done)
		mu.Lock()
		for i := 0; i < iters; i++ {
			for !ready {
				cond.Wait()
			}
			ready = false
			cond.Signal()
		}
		mu.Unlock()
	}()

	run := func(n int) {
		mu.Lock()
		for i := 0; i < n; i++ {
			ready = true
			cond.Signal()
			for ready {
				cond.Wait()
			}
		}
		mu.Unlock()
	}

	run(200)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run(iters - 200)
	runtime.ReadMemStats(&after)
	<-done
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("sync.Cond inline waiter: %d collector bytes / %d handoffs", allocated, iters-200)
	if allocated > 64<<10 {
		t.Errorf("sync.Cond inline waiter allocated %d bytes across %d handoffs", allocated, iters-200)
	}
}
