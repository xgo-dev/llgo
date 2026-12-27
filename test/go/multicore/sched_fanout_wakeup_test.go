package multicore

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runChanCloseFanout(t *testing.T, procs, count int) {
	t.Helper()
	runtime.GOMAXPROCS(procs)
	for round := range 3 {
		gate := make(chan struct{})
		var ready atomic.Int32
		var sum atomic.Int64
		var wg sync.WaitGroup

		for i := 1; i <= count; i++ {
			wg.Add(1)
			id := int64(i)
			go func() {
				defer wg.Done()
				ready.Add(1)
				<-gate
				sum.Add(id)
			}()
		}

		deadline := time.Now().Add(5 * time.Second)
		for ready.Load() < int32(count) {
			if time.Now().After(deadline) {
				t.Fatalf("chan close procs=%d n=%d round=%d: ready=%d", procs, count, round, ready.Load())
			}
			runtime.Gosched()
		}
		for range 4 {
			runtime.Gosched()
		}

		close(gate)
		waitWGTimeout(t, &wg, 5*time.Second, fmt.Sprintf("chan close procs=%d n=%d round=%d", procs, count, round))

		want := int64(count) * int64(count+1) / 2
		if got := sum.Load(); got != want {
			t.Fatalf("chan close procs=%d n=%d round=%d: sum=%d want %d", procs, count, round, got, want)
		}
	}
}

func runCondBroadcastFanout(t *testing.T, procs, count int) {
	t.Helper()
	runtime.GOMAXPROCS(procs)
	for round := range 3 {
		var mu sync.Mutex
		cond := sync.NewCond(&mu)
		waiting := 0
		released := false
		var sum atomic.Int64
		var wg sync.WaitGroup

		for i := 1; i <= count; i++ {
			wg.Add(1)
			id := int64(i)
			go func() {
				defer wg.Done()
				mu.Lock()
				waiting++
				for !released {
					cond.Wait()
				}
				mu.Unlock()
				sum.Add(id)
			}()
		}

		deadline := time.Now().Add(5 * time.Second)
		for {
			mu.Lock()
			w := waiting
			if w == count {
				released = true
				cond.Broadcast()
				mu.Unlock()
				break
			}
			mu.Unlock()
			if time.Now().After(deadline) {
				t.Fatalf("cond broadcast procs=%d n=%d round=%d: waiting=%d", procs, count, round, w)
			}
			runtime.Gosched()
		}

		waitWGTimeout(t, &wg, 5*time.Second, fmt.Sprintf("cond broadcast procs=%d n=%d round=%d", procs, count, round))

		want := int64(count) * int64(count+1) / 2
		if got := sum.Load(); got != want {
			t.Fatalf("cond broadcast procs=%d n=%d round=%d: sum=%d want %d", procs, count, round, got, want)
		}
	}
}

func runWaitGroupFanout(t *testing.T, procs, count int) {
	t.Helper()
	runtime.GOMAXPROCS(procs)
	for round := range 3 {
		var gateWG sync.WaitGroup
		gateWG.Add(1)
		var ready atomic.Int32
		var sum atomic.Int64
		var doneWG sync.WaitGroup

		for i := 1; i <= count; i++ {
			doneWG.Add(1)
			id := int64(i)
			go func() {
				defer doneWG.Done()
				ready.Add(1)
				gateWG.Wait()
				sum.Add(id)
			}()
		}

		deadline := time.Now().Add(5 * time.Second)
		for ready.Load() < int32(count) {
			if time.Now().After(deadline) {
				t.Fatalf("WaitGroup fanout procs=%d n=%d round=%d: ready=%d", procs, count, round, ready.Load())
			}
			runtime.Gosched()
		}
		for range 4 {
			runtime.Gosched()
		}

		gateWG.Done()
		waitWGTimeout(t, &doneWG, 5*time.Second, fmt.Sprintf("WaitGroup fanout procs=%d n=%d round=%d", procs, count, round))

		want := int64(count) * int64(count+1) / 2
		if got := sum.Load(); got != want {
			t.Fatalf("WaitGroup fanout procs=%d n=%d round=%d: sum=%d want %d", procs, count, round, got, want)
		}
	}
}

func TestSchedBurstWakeupFanout(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 4, 8} {
		for _, n := range []int{64, 256} {
			t.Run(fmt.Sprintf("P%d_N%d", procs, n), func(t *testing.T) {
				runChanCloseFanout(t, procs, n)
				runCondBroadcastFanout(t, procs, n)
				runWaitGroupFanout(t, procs, n)
			})
		}
	}
}

func TestSchedWorkStealingAndConcurrency(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	t.Run("SingleProducerOverflowSteal", func(t *testing.T) {
		runtime.GOMAXPROCS(4)
		// Spawn 320 tasks (> 256 local ring capacity) from one producer so
		// both local work-stealing and global overflow draining execute.
		const tasks = 320
		const iters = 4000
		results := make([]uint64, tasks)
		var wg sync.WaitGroup

		for i := range tasks {
			wg.Add(1)
			idx := i
			go func() {
				defer wg.Done()
				x := uint64(idx+1) * 0x9e3779b97f4a7c15
				var acc uint64
				for k := range iters {
					x ^= x << 13
					x ^= x >> 7
					x ^= x << 17
					acc += x ^ uint64(k)
				}
				results[idx] = acc
			}()
		}
		waitWGTimeout(t, &wg, 5*time.Second, "single-producer work-stealing tasks")

		var gotXor, wantXor uint64
		for i := range tasks {
			gotXor ^= results[i]
			x := uint64(i+1) * 0x9e3779b97f4a7c15
			var acc uint64
			for k := range iters {
				x ^= x << 13
				x ^= x >> 7
				x ^= x << 17
				acc += x ^ uint64(k)
			}
			wantXor ^= acc
		}
		if gotXor != wantXor {
			t.Fatalf("work-stealing checksum mismatch: got %x want %x", gotXor, wantXor)
		}
	})

	t.Run("TwoWorkerAtomicBarrier", func(t *testing.T) {
		runtime.GOMAXPROCS(2)
		const turns = 32
		var turn atomic.Int32
		var arrived atomic.Int32
		var wg sync.WaitGroup

		// Two workers perform a pure-atomic barrier + turn handshake; both must
		// execute concurrently (or preempt cleanly) to release each step.
		for w := range 2 {
			wg.Add(1)
			id := int32(w)
			go func() {
				defer wg.Done()
				arrived.Add(1)
				for arrived.Load() < 2 {
				}
				for step := int32(0); step < turns; step++ {
					want := step*2 + id
					for turn.Load() != want {
					}
					turn.Store(want + 1)
				}
			}()
		}

		waitWGTimeout(t, &wg, 5*time.Second, "two-worker atomic barrier handshake")
		if got := turn.Load(); got != turns*2 {
			t.Fatalf("atomic barrier final turn=%d, want %d", got, turns*2)
		}
	})
}

//go:noinline
func schedGoexitWorkerChain(depth int, hopCh, deferCh chan int, log *[]int, recVals *[]any, pool *sync.Pool) {
	if depth == 4 || depth == 3 || depth == 2 || depth == 1 {
		d := depth
		defer func() {
			r := recover()
			*recVals = append(*recVals, r)
			if d == 2 {
				<-deferCh
			}
			if d == 3 {
				b := pool.Get().(*[]byte)
				(*b)[0] = byte(d)
				pool.Put(b)
			}
			*log = append(*log, d)
		}()
	}
	if depth <= 0 {
		<-hopCh
		<-hopCh
		runtime.Goexit()
	}
	schedGoexitWorkerChain(depth-1, hopCh, deferCh, log, recVals, pool)
}

func TestSchedGoexitDeferRecoverUnderMigration(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var pool sync.Pool
	pool.New = func() any {
		b := make([]byte, 32)
		return &b
	}

	t.Run("MigratedGoexitLIFOAndNilRecover", func(t *testing.T) {
		const count = 48
		var wg sync.WaitGroup
		var errMsg atomic.Pointer[string]
		recordErr := func(msg string) {
			s := msg
			errMsg.CompareAndSwap(nil, &s)
		}

		for i := range count {
			wg.Add(1)
			id := i
			hopCh := make(chan int)
			deferCh := make(chan int)
			go func() {
				var log []int
				var recVals []any
				defer func() {
					defer wg.Done()
					if len(log) != 4 || log[0] != 1 || log[1] != 2 || log[2] != 3 || log[3] != 4 {
						recordErr(fmt.Sprintf("worker %d defer order=%v, want [1 2 3 4]", id, log))
						return
					}
					for idx, rv := range recVals {
						if rv != nil {
							recordErr(fmt.Sprintf("worker %d defer %d saw non-nil recover during Goexit: %v", id, idx, rv))
							return
						}
					}
				}()
				schedGoexitWorkerChain(4, hopCh, deferCh, &log, &recVals, &pool)
				recordErr(fmt.Sprintf("worker %d returned past Goexit", id))
			}()

			// Drive channel hops and suspending defer from sibling goroutine.
			go func() {
				hopCh <- id
				runtime.Gosched()
				hopCh <- id + 1
				deferCh <- id + 2
			}()
		}

		waitWGTimeout(t, &wg, 5*time.Second, "migrated Goexit workers")
		if p := errMsg.Load(); p != nil {
			t.Fatal(*p)
		}

		// Sibling channel and pool traffic must continue cleanly after all Goexits.
		ch := make(chan int)
		go func() { ch <- 12345 }()
		if got := <-ch; got != 12345 {
			t.Fatalf("post-Goexit channel got %d, want 12345", got)
		}
		bp := pool.Get().(*[]byte)
		pool.Put(bp)
	})

	t.Run("GoexitDeferPanicRecovered", func(t *testing.T) {
		const count = 16
		var wg sync.WaitGroup
		var errMsg atomic.Pointer[string]
		recordErr := func(msg string) {
			s := msg
			errMsg.CompareAndSwap(nil, &s)
		}

		for i := range count {
			wg.Add(1)
			id := i
			hop := make(chan int)
			go func() {
				var order []int
				var caught any
				defer func() {
					order = append(order, 3)
					if len(order) != 3 || order[0] != 1 || order[1] != 2 || order[2] != 3 {
						recordErr(fmt.Sprintf("worker %d order=%v want [1 2 3]", id, order))
					}
					if caught != "defer-panic-in-goexit" {
						recordErr(fmt.Sprintf("worker %d caught=%v want defer-panic-in-goexit", id, caught))
					}
					wg.Done()
				}()
				defer func() {
					caught = recover()
					order = append(order, 2)
				}()
				defer func() {
					order = append(order, 1)
					panic("defer-panic-in-goexit")
				}()
				<-hop
				runtime.Goexit()
				recordErr(fmt.Sprintf("worker %d continued after Goexit", id))
			}()
			hop <- id
		}

		waitWGTimeout(t, &wg, 5*time.Second, "Goexit defer-panic recover workers")
		if p := errMsg.Load(); p != nil {
			t.Fatal(*p)
		}
	})
}
