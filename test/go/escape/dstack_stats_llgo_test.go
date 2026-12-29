//go:build llgo

package escape_test

import (
	"runtime"
	"sync"
	"testing"
	_ "unsafe"
)

//go:linkname rtDStackStats runtime.rtDStackStats
func rtDStackStats(activeChunks, allocs, frees, reuses *uint64)

func TestDStackZeroSlabLeakOnGExit(t *testing.T) {
	// Warm up current goroutine's dstack so baseline activeChunks is stable.
	_ = dstackCrossSuspendLocal(1)

	var activeBefore, allocsBefore, freesBefore, reusesBefore uint64
	rtDStackStats(&activeBefore, &allocsBefore, &freesBefore, &reusesBefore)

	const nGoroutines = 64
	for round := 0; round < 2; round++ {
		var wg sync.WaitGroup
		for i := 0; i < nGoroutines; i++ {
			wg.Add(1)
			go func(id int64) {
				defer wg.Done()
				_ = dstackCrossSuspendLocal(id)
				_ = dstackCrossSuspendSlice(id)
				_ = dstackCrossSuspendIface(id)
				_ = dstackCrossSuspendClosure(id)
				if id%4 == 0 {
					runtime.Goexit()
				}
			}(int64(round*nGoroutines + i))
		}
		wg.Wait()
		// Allow goroutines returning from wg.Done() to complete rtFinishGOnM.
		for j := 0; j < 8; j++ {
			runtime.Gosched()
		}
	}
	runtime.GC()
	runtime.Gosched()

	var activeAfter, allocsAfter, freesAfter, reusesAfter uint64
	rtDStackStats(&activeAfter, &allocsAfter, &freesAfter, &reusesAfter)
	t.Logf("dstack stats: active=%d->%d allocs=%d->%d frees=%d->%d reuses=%d->%d",
		activeBefore, activeAfter, allocsBefore, allocsAfter, freesBefore, freesAfter, reusesBefore, reusesAfter)

	if activeAfter > activeBefore {
		t.Fatalf("dstack slab leak: activeChunks before=%d after=%d (allocs=%d->%d frees=%d->%d reuses=%d->%d)",
			activeBefore, activeAfter, allocsBefore, allocsAfter, freesBefore, freesAfter, reusesBefore, reusesAfter)
	}
	if allocsAfter <= allocsBefore || freesAfter <= freesBefore {
		t.Fatalf("expected spawned goroutines to allocate and release dstack chunks: allocs=%d->%d frees=%d->%d",
			allocsBefore, allocsAfter, freesBefore, freesAfter)
	}
	if reusesAfter <= reusesBefore {
		t.Fatalf("expected dstack slab pool reuse across goroutines: reuses=%d->%d", reusesBefore, reusesAfter)
	}
}
