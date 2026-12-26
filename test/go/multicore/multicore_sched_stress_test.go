package multicore

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func schedCPUWork(seed uint64, iters int) uint64 {
	x := seed ^ 0x9e3779b97f4a7c15
	var acc uint64
	for i := range iters {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		acc += (x * 0x2545f4914f6cdd1d) ^ uint64(i)
	}
	return acc
}

func runParallelCPURound(procs, iters int) (elapsedNs int64, chk uint64) {
	const workers = 4
	runtime.GOMAXPROCS(procs)
	results := make([]uint64, workers)
	var wg sync.WaitGroup

	t0 := time.Now()
	for w := range workers {
		wg.Add(1)
		id := w
		go func() {
			defer wg.Done()
			results[id] = schedCPUWork(uint64(id+1)*104729, iters)
		}()
	}
	wg.Wait()
	elapsedNs = time.Since(t0).Nanoseconds()

	for _, v := range results {
		chk ^= v
	}
	return elapsedNs, chk
}

func TestMulticoreParallelCPUScaling(t *testing.T) {
	if runtime.NumCPU() < 1 {
		t.Fatalf("runtime.NumCPU() = %d, want >= 1", runtime.NumCPU())
	}
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	const iters = 10_000_000
	var best1, best4 int64
	var chk1, chk4 uint64
	for i := range 2 {
		ns1, c1 := runParallelCPURound(1, iters)
		if runtime.GOMAXPROCS(0) != 1 {
			t.Fatalf("GOMAXPROCS(1) reported %d", runtime.GOMAXPROCS(0))
		}
		if i > 0 && c1 != chk1 {
			t.Fatalf("GOMAXPROCS=1 checksum mismatch: got %d, want %d", c1, chk1)
		}
		chk1 = c1
		if best1 == 0 || ns1 < best1 {
			best1 = ns1
		}

		ns4, c4 := runParallelCPURound(4, iters)
		if runtime.GOMAXPROCS(0) != 4 {
			t.Fatalf("GOMAXPROCS(4) reported %d", runtime.GOMAXPROCS(0))
		}
		if c4 != chk1 {
			t.Fatalf("GOMAXPROCS=4 checksum mismatch: got %d, want %d", c4, chk1)
		}
		chk4 = c4
		if best4 == 0 || ns4 < best4 {
			best4 = ns4
		}
	}

	speedup := float64(best1) / float64(best4)
	t.Logf("parallel CPU scaling (host NumCPU=%d): GOMAXPROCS=1 %.2fms, GOMAXPROCS=4 %.2fms, speedup=%.2fx (chk=%d)",
		runtime.NumCPU(), float64(best1)/1e6, float64(best4)/1e6, speedup, chk4)

	if runtime.NumCPU() >= 4 && speedup <= 1.5 {
		t.Fatalf("expected GOMAXPROCS=4 speedup > 1.5x over GOMAXPROCS=1 on %d-CPU host, got %.2fx (1c=%.2fms, 4c=%.2fms)",
			runtime.NumCPU(), speedup, float64(best1)/1e6, float64(best4)/1e6)
	}
}

type schedGCNode struct {
	id   int
	tag  string
	buf  []byte
	next *schedGCNode
}

func schedMutexAndWG() int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sum := 0
	const workers = 8
	const perWorker = 1000
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				mu.Lock()
				sum++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return sum
}

func schedCondAndPool(iter int) int {
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	ready := false
	var woke atomic.Int64
	var wg sync.WaitGroup

	pool := sync.Pool{
		New: func() any {
			b := make([]byte, 64)
			return &b
		},
	}

	const waiters = 4
	for w := range waiters {
		wg.Add(1)
		id := w
		go func() {
			defer wg.Done()
			for k := range 40 {
				bp := pool.Get().(*[]byte)
				(*bp)[0] = byte(id + k + iter)
				pool.Put(bp)
			}
			mu.Lock()
			for !ready {
				cond.Wait()
			}
			mu.Unlock()
			woke.Add(1)
		}()
	}
	time.Sleep(1 * time.Millisecond)
	mu.Lock()
	ready = true
	cond.Broadcast()
	mu.Unlock()
	wg.Wait()
	return int(woke.Load())
}

func schedChanFanInAndPingPong() (int64, int64) {
	ch := make(chan int, 16)
	var prodWG, consWG sync.WaitGroup
	var consSum atomic.Int64

	for p := range 4 {
		prodWG.Add(1)
		base := p * 200
		go func() {
			defer prodWG.Done()
			for i := range 200 {
				ch <- base + i + 1
			}
		}()
	}
	go func() {
		prodWG.Wait()
		close(ch)
	}()
	for range 4 {
		consWG.Add(1)
		go func() {
			defer consWG.Done()
			var local int64
			for v := range ch {
				local += int64(v)
			}
			consSum.Add(local)
		}()
	}
	consWG.Wait()

	var ppWG sync.WaitGroup
	var ppSum atomic.Int64
	for range 2 {
		ppWG.Add(1)
		go func() {
			defer ppWG.Done()
			ping := make(chan int)
			pong := make(chan int)
			const rounds = 300
			go func() {
				for range rounds {
					v := <-ping
					pong <- v + 1
				}
			}()
			var local int64
			for i := range rounds {
				ping <- i
				local += int64(<-pong)
			}
			ppSum.Add(local)
		}()
	}
	ppWG.Wait()
	return consSum.Load(), ppSum.Load()
}

func schedParallelAllocAndSTWGC(iter int) int64 {
	var wg sync.WaitGroup
	var chk atomic.Int64
	const workers = 4
	for w := range workers {
		wg.Add(1)
		id := w
		go func() {
			defer wg.Done()
			var head *schedGCNode
			for i := range 400 {
				b := make([]byte, 512)
				b[0] = byte(i + id + iter)
				head = &schedGCNode{
					id:   i + 1,
					tag:  fmt.Sprintf("w%d-i%d", id, i),
					buf:  b,
					next: head,
				}
				if i%100 == 99 {
					var s int64
					cur := head
					for j := 0; j < 20 && cur != nil; j++ {
						s += int64(cur.id + len(cur.tag) + int(cur.buf[0]))
						cur = cur.next
					}
					chk.Add(s)
					head = head.next
				}
			}
			if id == 0 {
				runtime.GC()
			}
			var tailSum int64
			for cur := head; cur != nil; cur = cur.next {
				tailSum += int64(cur.id)
			}
			if tailSum == 0 {
				panic("live GC chain lost")
			}
			chk.Add(1)
		}()
	}
	wg.Wait()
	return chk.Load()
}

func schedDynamicProcsSwitch() int {
	prev := runtime.GOMAXPROCS(1)
	done := make(chan int, 16)
	for i := range 16 {
		v := i + 1
		go func() {
			if v == 8 {
				runtime.GOMAXPROCS(4)
			}
			done <- v
		}()
	}
	sum := 0
	for range 16 {
		sum += <-done
	}
	runtime.GOMAXPROCS(prev)
	return sum
}

func TestMulticoreConcurrencyAndSTWGCStress(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	const iters = 6
	var totalMutex, totalWoke, totalDyn int
	var totalFanIn, totalPP int64
	for it := range iters {
		totalMutex += schedMutexAndWG()
		totalWoke += schedCondAndPool(it)
		fi, pp := schedChanFanInAndPingPong()
		totalFanIn += fi
		totalPP += pp
		if schedParallelAllocAndSTWGC(it) <= 0 {
			t.Fatalf("iter %d: bad GC checksum", it)
		}
		if it%3 == 0 {
			totalDyn += schedDynamicProcsSwitch()
		}
	}
	if runtime.NumGoroutine() < 1 {
		t.Fatal("bad NumGoroutine")
	}

	const (
		wantMutex = iters * 8 * 1000
		wantWoke  = iters * 4
		wantFanIn = iters * (800 * 801 / 2)
		wantPP    = iters * 2 * (300 * 301 / 2)
		wantDyn   = 2 * (16 * 17 / 2)
	)
	if totalMutex != wantMutex || totalWoke != wantWoke || totalFanIn != wantFanIn || totalPP != wantPP || totalDyn != wantDyn {
		t.Fatalf("totals mismatch: mutex=%d/%d woke=%d/%d fanin=%d/%d pp=%d/%d dyn=%d/%d",
			totalMutex, wantMutex, totalWoke, wantWoke, totalFanIn, wantFanIn, totalPP, wantPP, totalDyn, wantDyn)
	}
}

func TestMulticoreSyncPoolDynamicGOMAXPROCSShrink(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var pools [4]sync.Pool
	for i := range pools {
		pools[i].New = func() any { return make([]byte, 32) }
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := range 6 {
		id := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p := &pools[(id+i)%len(pools)]
				buf := p.Get().([]byte)
				buf[0] = byte(id + i)
				p.Put(buf)
				if i&63 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}

	seq := []int{4, 3, 2, 1, 4, 3, 1, 2, 4, 3}
	for round := range 20 {
		runtime.GOMAXPROCS(seq[round%len(seq)])
		runtime.Gosched()
		// Trigger GC so sync.poolCleanup clears p.local and forces pinSlow()
		// under active concurrent GOMAXPROCS shrink transitions.
		if round%2 == 0 {
			runtime.GC()
		}
	}
	close(stop)
	wg.Wait()
}

func TestMulticoreChanPingPongAndNumCPU(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	ncpu := runtime.NumCPU()
	if ncpu < 1 || runtime.NumCPU() != ncpu {
		t.Fatalf("inconsistent cached NumCPU: %d", ncpu)
	}

	const n = 20000
	ch1 := make(chan uint64)
	ch2 := make(chan uint64)
	done := make(chan uint64, 1)
	go func() {
		var acc uint64
		for i := 0; i < n; i++ {
			v := <-ch1
			acc += v
			ch2 <- v + 1
		}
		done <- acc
	}()
	start := time.Now()
	var sum uint64
	for i := 0; i < n; i++ {
		ch1 <- uint64(i + 1)
		sum += <-ch2
	}
	got := sum ^ <-done
	elapsed := time.Since(start)
	want := (uint64(n) * (uint64(n) + 3) / 2) ^ (uint64(n) * (uint64(n) + 1) / 2)
	if got != want {
		t.Fatalf("ping-pong checksum mismatch: got %x want %x", got, want)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("unbuffered ping-pong regressed: %d ops took %v (> 500ms)", n, elapsed)
	}
}
