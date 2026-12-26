package multicore

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

type poolItem struct {
	owner atomic.Int64
	seq   int64
	buf   [48]byte
}

func TestMulticoreSyncPoolParallelContention(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(min(8, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(origProcs)

	var created atomic.Int64
	var pool sync.Pool
	pool.New = func() any {
		created.Add(1)
		return &poolItem{}
	}

	const workers = 8
	const iters = 25000
	var wg sync.WaitGroup
	var ops atomic.Int64

	for w := range workers {
		id := int64(w + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := int64(1); i <= iters; i++ {
				it := pool.Get().(*poolItem)
				if !it.owner.CompareAndSwap(0, id) {
					t.Errorf("concurrent pool item aliasing: owner=%d while acquired by worker %d", it.owner.Load(), id)
					return
				}
				it.seq = i
				it.buf[0] = byte(id ^ i)
				it.buf[len(it.buf)-1] = byte(i)
				if it.seq != i || it.buf[0] != byte(id^i) || !it.owner.CompareAndSwap(id, 0) {
					t.Errorf("pool item mutated while owned by worker %d (owner=%d)", id, it.owner.Load())
					return
				}
				pool.Put(it)
				ops.Add(1)
			}
		}()
	}
	wg.Wait()

	if got, want := ops.Load(), int64(workers*iters); got != want {
		t.Fatalf("ops=%d, want %d", got, want)
	}
	if created.Load() <= 0 {
		t.Fatalf("expected at least 1 pool allocation, got %d", created.Load())
	}
}

func TestMulticoreSyncPoolCleanupReclaimsAfterGC(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var created atomic.Int64
	var pool sync.Pool
	pool.New = func() any {
		id := created.Add(1)
		return &poolItem{seq: id}
	}

	// Populate primary per-P caches across multiple goroutines.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			items := make([]*poolItem, 8)
			for i := range items {
				items[i] = pool.Get().(*poolItem)
			}
			for _, it := range items {
				pool.Put(it)
			}
		}()
	}
	wg.Wait()

	// Two GC cycles move primary -> victim -> dropped via gcPoolCleanup.
	runtime.GC()
	runtime.GC()

	before := created.Load()
	it := pool.Get().(*poolItem)
	if it.seq <= before {
		t.Fatalf("expected pool cleanup to reclaim cached objects after 2 GCs (got reused seq=%d, created before=%d)", it.seq, before)
	}
}

func TestMulticoreSyncPoolConcurrentGOMAXPROCSWriters(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var pools [4]sync.Pool
	for i := range pools {
		pools[i].New = func() any { return &poolItem{} }
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Pool workers pounding Get/Put continuously while GOMAXPROCS fluctuates.
	for w := range 6 {
		id := int64(w + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p := &pools[(int(id)+i)%len(pools)]
				it := p.Get().(*poolItem)
				if !it.owner.CompareAndSwap(0, id) {
					t.Errorf("concurrent aliasing during GOMAXPROCS churn: owner=%d", it.owner.Load())
					return
				}
				it.seq = int64(i)
				if it.seq != int64(i) || !it.owner.CompareAndSwap(id, 0) {
					t.Errorf("pool item clobbered during GOMAXPROCS churn")
					return
				}
				p.Put(it)
				if i&63 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}

	// Two concurrent GOMAXPROCS writers racing shrinks, grows, and STW GC.
	var writerWG sync.WaitGroup
	for w := range 2 {
		seq := []int{4, 1, 3, 2, 4, 2, 1, 3}
		if w == 1 {
			seq = []int{2, 4, 1, 3, 1, 4, 2, 1}
		}
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			for r := range 16 {
				runtime.GOMAXPROCS(seq[r%len(seq)])
				if r%3 == 0 {
					runtime.GC()
				}
				runtime.Gosched()
			}
		}()
	}
	writerWG.Wait()
	close(stop)
	wg.Wait()
}

func BenchmarkSyncPoolParallel(b *testing.B) {
	var pool sync.Pool
	pool.New = func() any {
		buf := make([]byte, 64)
		return &buf
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			p := pool.Get().(*[]byte)
			(*p)[0]++
			pool.Put(p)
		}
	})
}
