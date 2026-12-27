//go:build llgo && (!wasm || (wasip1 && llgo.wasi_threads))

package syncpool

import (
	"runtime"
	"runtime/debug"
	"sync"
	"testing"
)

// Verify concurrent Put/Get across many independent sync.Pools under LLGo's
// scheduler: with GC paused during the check, every retrieved item must belong
// strictly to its owning pool with zero cross-pool corruption and zero
// duplicates across all concurrent workers. Because Go's sync.Pool does not
// steal another P's single private slot, at most GOMAXPROCS-1 items per pool
// may remain unretrieved in idle Ps' private slots while all shared-deque
// items are stealable.
func TestSharedPoolsConcurrentThreadIsolation(t *testing.T) {
	const (
		workers  = 32
		numPools = 64
	)
	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)
	runtime.GC()

	pools := make([]sync.Pool, numPools)
	var ready, done sync.WaitGroup
	ready.Add(workers)
	done.Add(workers)
	release := make(chan struct{})

	var mu sync.Mutex
	seen := make([][workers]bool, numPools)
	counts := make([]int, numPools)

	for worker := 0; worker < workers; worker++ {
		go func(worker int) {
			defer done.Done()
			for i := range pools {
				pools[i].Put(worker*numPools + i)
			}
			// Wait until every worker has populated all pools before any Get.
			ready.Done()
			<-release
			for i := range pools {
				got := pools[i].Get()
				if got == nil {
					continue
				}
				val, ok := got.(int)
				if !ok {
					t.Errorf("worker %d, pool %d: got %v (%T), want int", worker, i, got, got)
					continue
				}
				gotPool := val % numPools
				gotWorker := val / numPools
				if gotPool != i || gotWorker < 0 || gotWorker >= workers {
					t.Errorf("worker %d, pool %d: cross-pool or out-of-range value %d (pool=%d, worker=%d)",
						worker, i, val, gotPool, gotWorker)
					continue
				}
				mu.Lock()
				if seen[i][gotWorker] {
					t.Errorf("worker %d, pool %d: duplicate value %d", worker, i, val)
				}
				seen[i][gotWorker] = true
				counts[i]++
				mu.Unlock()
			}
		}(worker)
	}
	ready.Wait()
	close(release)
	done.Wait()

	// Each P holds at most 1 unstealable private item per pool; every remaining
	// item lands in a stealable per-P shared deque.
	procs := runtime.GOMAXPROCS(0)
	minExpected := workers - procs
	if minExpected < 1 {
		minExpected = 1
	}
	for i := 0; i < numPools; i++ {
		if counts[i] < minExpected {
			t.Errorf("pool %d: recovered %d/%d items (min expected %d with GOMAXPROCS=%d)",
				i, counts[i], workers, minExpected, procs)
		}
	}
}
