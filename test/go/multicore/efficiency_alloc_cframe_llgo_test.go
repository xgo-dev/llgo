//go:build llgo && !wasm && !baremetal && !nogc

package multicore

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname effReadCFrameStats runtime.rtReadCFrameStats
func effReadCFrameStats(inUse, freeSlots, reused, osBytes *uint64)

//go:linkname effReadCoroPoolStats runtime.coroPoolStats
func effReadCoroPoolStats(allocs, frees, reuses, slabs *uint64)

type effCFrameSnap struct {
	inUse      uint64
	freeSlots  uint64
	reused     uint64
	osBytes    uint64
	poolAllocs uint64
	poolFrees  uint64
	poolReuses uint64
	poolSlabs  uint64
	mallocs    uint64
}

// effTakeCFrameSnap populates caller-owned out using caller-owned ms so taking
// a snapshot never introduces a heap allocation into Mallocs deltas.
func effTakeCFrameSnap(ms *runtime.MemStats, out *effCFrameSnap) {
	runtime.ReadMemStats(ms)
	out.mallocs = ms.Mallocs
	effReadCFrameStats(&out.inUse, &out.freeSlots, &out.reused, &out.osBytes)
	effReadCoroPoolStats(&out.poolAllocs, &out.poolFrees, &out.poolReuses, &out.poolSlabs)
}

//go:noinline
func effCFrameRecv(ch chan uint64) uint64 {
	return <-ch
}

//go:noinline
func effCFrameNestedPing(depth int, req, rep chan uint64) uint64 {
	if depth <= 0 {
		v := effCFrameRecv(req)
		rep <- v + 1
		return v
	}
	return effCFrameNestedPing(depth-1, req, rep)
}

//go:noinline
func effCFrameSpawnNested(depth int, armed *atomic.Int32, req, rep chan uint64) uint64 {
	if depth <= 0 {
		armed.Add(1)
		v := effCFrameRecv(req)
		rep <- v + 1
		return v
	}
	return effCFrameSpawnNested(depth-1, armed, req, rep)
}

func effAssertZeroCFrameGrowth(t *testing.T, label string, before, after effCFrameSnap) {
	t.Helper()
	if after.inUse > before.inUse {
		t.Fatalf("%s: cframe inUse grew %d -> %d (leak)", label, before.inUse, after.inUse)
	}
	if after.osBytes != before.osBytes {
		t.Fatalf("%s: cframe osBytes grew %d -> %d (unexpected OS slab growth)", label, before.osBytes, after.osBytes)
	}
	if after.poolSlabs != before.poolSlabs {
		t.Fatalf("%s: cframe poolSlabs grew %d -> %d (unexpected slab allocation)", label, before.poolSlabs, after.poolSlabs)
	}
}

// TestEfficiencyLLGoAllocAndCFrameGates verifies LLGo-exact heap allocation
// counts together with unified cframe pool invariants (zero inUse leak, zero
// OS slab growth, and proportional cframe reuse) across steady-state channel,
// select, sync.Pool, and goroutine spawn workloads.
func TestEfficiencyLLGoAllocAndCFrameGates(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)
	runtime.GC()
	runtime.Gosched()

	t.Run("UnbufferedPingPongZeroAllocZeroCFrameGrowth", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		req := make(chan uint64)
		rep := make(chan uint64)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for v := range req {
				rep <- v + 1
			}
		}()
		var sink uint64
		var ms runtime.MemStats
		var before, after effCFrameSnap
		for range 16 {
			req <- sink + 1
			sink = <-rep
		}
		effTakeCFrameSnap(&ms, &before)
		const hops = 500
		for range hops {
			req <- sink + 1
			sink = <-rep
		}
		effTakeCFrameSnap(&ms, &after)
		close(req)
		<-done

		if got := after.mallocs - before.mallocs; got != 0 {
			t.Fatalf("ping-pong allocated %d times across %d hops, want exact 0", got, hops)
		}
		effAssertZeroCFrameGrowth(t, "UnbufferedPingPong", before, after)
		t.Logf("UnbufferedPingPong(%d): mallocs=0 inUse=(%d->%d) osBytes=%d slabs=%d",
			hops, before.inUse, after.inUse, after.osBytes, after.poolSlabs)
	})

	t.Run("NestedCoroPingPong100PctCFrameReuse", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		req := make(chan uint64)
		rep := make(chan uint64)
		done := make(chan uint64, 1)
		const warmup = 16
		const hops = 500
		go func() {
			var acc uint64
			for range warmup + hops {
				acc += effCFrameNestedPing(4, req, rep)
			}
			done <- acc
		}()
		var sink uint64
		var ms runtime.MemStats
		var before, after effCFrameSnap
		for range warmup {
			req <- sink + 1
			sink = <-rep
		}
		effTakeCFrameSnap(&ms, &before)
		for range hops {
			req <- sink + 1
			sink = <-rep
		}
		effTakeCFrameSnap(&ms, &after)
		if acc := <-done; acc == 0 {
			t.Fatal("unexpected zero accumulator")
		}

		if got := after.mallocs - before.mallocs; got != 0 {
			t.Fatalf("nested coro ping-pong allocated %d times across %d hops, want exact 0", got, hops)
		}
		effAssertZeroCFrameGrowth(t, "NestedCoroPingPong", before, after)
		reusedDelta := after.reused - before.reused
		if reusedDelta < uint64(hops*4) {
			t.Fatalf("nested coro ping-pong cframe reusedDelta=%d across %d depth-4 hops, want >= %d",
				reusedDelta, hops, hops*4)
		}
		t.Logf("NestedCoroPingPong(depth=4,%d): mallocs=0 inUse=(%d->%d) osBytes=%d reusedDelta=%d",
			hops, before.inUse, after.inUse, after.osBytes, reusedDelta)
	})

	t.Run("Select4WayBlockingZeroAllocZeroCFrameGrowth", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		cA := make(chan uint64)
		cB := make(chan uint64)
		cC := make(chan uint64)
		cD := make(chan uint64)
		ack := make(chan uint64)
		done := make(chan uint64, 1)
		var armed atomic.Int32
		go func() {
			var acc uint64
			for {
				var v uint64
				armed.Store(1)
				select {
				case v = <-cA:
				case v = <-cB:
				case v = <-cC:
				case v = <-cD:
				}
				armed.Store(2)
				if v == 0 {
					done <- acc
					return
				}
				acc += v
				ack <- v + 1
			}
		}()
		chs := [4]chan uint64{cA, cB, cC, cD}
		runSteps := func(start, n int) {
			for i := 0; i < n; i++ {
				for armed.Load() != 1 {
					runtime.Gosched()
				}
				runtime.Gosched()
				chs[(start+i)&3] <- uint64(start + i + 1)
				<-ack
			}
		}
		var ms runtime.MemStats
		var before, after effCFrameSnap
		runSteps(0, 32)
		effTakeCFrameSnap(&ms, &before)
		const hops = 500
		runSteps(32, hops)
		effTakeCFrameSnap(&ms, &after)
		for armed.Load() != 1 {
			runtime.Gosched()
		}
		runtime.Gosched()
		cA <- 0
		if acc := <-done; acc == 0 {
			t.Fatal("unexpected zero accumulator")
		}

		if got := after.mallocs - before.mallocs; got != 0 {
			t.Fatalf("4-way blocking select allocated %d times across %d hops, want exact 0", got, hops)
		}
		effAssertZeroCFrameGrowth(t, "Select4WayBlocking", before, after)
		if allocDelta := after.poolAllocs - before.poolAllocs; allocDelta != 0 {
			t.Fatalf("4-way blocking select cframe poolAllocs=%d across %d hops, want exact 0 (inline leaf)",
				allocDelta, hops)
		}
		t.Logf("Select4WayBlocking(%d): mallocs=0 inUse=(%d->%d) osBytes=%d poolAllocs=0",
			hops, before.inUse, after.inUse, after.osBytes)
	})

	t.Run("SyncPoolSteadyStateZeroAllocZeroCFrameGrowth", func(t *testing.T) {
		var ms runtime.MemStats
		var before, after effCFrameSnap
		for _, procs := range []int{1, 4} {
			runtime.GOMAXPROCS(procs)
			runtime.GC()
			var pool sync.Pool
			pool.New = func() any { return new(effAllocItem) }
			var initWG sync.WaitGroup
			for w := 0; w < procs*2; w++ {
				initWG.Add(1)
				go func(id int) {
					defer initWG.Done()
					items := make([]*effAllocItem, 8)
					for i := range items {
						items[i] = &effAllocItem{a: uint64(id*16 + i + 1)}
					}
					for _, it := range items {
						pool.Put(it)
					}
					for range 16 {
						it := pool.Get().(*effAllocItem)
						pool.Put(it)
					}
				}(w)
			}
			initWG.Wait()
			var sink uint64
			for range 32 {
				it := pool.Get().(*effAllocItem)
				it.a++
				sink += it.a
				pool.Put(it)
			}
			effTakeCFrameSnap(&ms, &before)
			const runs = 1000
			for range runs {
				it := pool.Get().(*effAllocItem)
				it.a++
				sink += it.a
				pool.Put(it)
			}
			effTakeCFrameSnap(&ms, &after)
			if got := after.mallocs - before.mallocs; got != 0 {
				t.Fatalf("sync.Pool(GOMAXPROCS=%d) allocated %d times across %d ops, want exact 0", procs, got, runs)
			}
			effAssertZeroCFrameGrowth(t, "SyncPool", before, after)
			if sink == 0 {
				t.Fatal("unexpected zero sink")
			}
		}
		runtime.GOMAXPROCS(1)
	})

	t.Run("GoSpawnSuspendingReuseAndTightAllocCeiling", func(t *testing.T) {
		var ms runtime.MemStats
		var before, after effCFrameSnap
		const spawns = 400
		for _, procs := range []int{1, 4} {
			runtime.GOMAXPROCS(procs)
			req := make(chan uint64)
			rep := make(chan uint64, 1)
			var armed atomic.Int32
			// Suspend once before recording baseSnap so this subtest is already
			// at its steady-state coroutine frame depth across baseSnap/before/after.
			runtime.Gosched()
			baseG := runtime.NumGoroutine()
			var baseSnap effCFrameSnap
			effTakeCFrameSnap(&ms, &baseSnap)
			var sink uint64

			runOne := func() {
				armed.Store(0)
				go effCFrameSpawnNested(2, &armed, req, rep)
				for armed.Load() == 0 {
					runtime.Gosched()
				}
				// Yield once more so the spawned goroutine enters <-req and
				// parks its depth-2 coroutine frame chain before we send.
				runtime.Gosched()
				req <- sink + 1
				sink = <-rep
			}

			if procs > 1 {
				// Park a burst of concurrent depth-2 workers so all worker Ms
				// and the shared freelist hold enough pre-carved cframe slots
				// for steady-state multi-M cache churn without new OS slabs.
				const burst = 64
				wReq := make(chan uint64)
				wRep := make(chan uint64, burst)
				var wArmed atomic.Int32
				var warmWG sync.WaitGroup
				for range burst {
					warmWG.Add(1)
					go func() {
						defer warmWG.Done()
						effCFrameSpawnNested(2, &wArmed, wReq, wRep)
					}()
				}
				for wArmed.Load() < burst {
					runtime.Gosched()
				}
				runtime.Gosched()
				for i := range burst {
					wReq <- uint64(i + 1)
				}
				for range burst {
					<-wRep
				}
				warmWG.Wait()
			}
			for range 128 {
				runOne()
			}
			// Quiesce warmup directly at steady-state frame depth using strictly
			// allocation-free Gosched yields (no extra helper frame, no time.Sleep).
			for deadline, i := time.Now().Add(2*time.Second), 0; ; i++ {
				effTakeCFrameSnap(&ms, &before)
				if before.inUse <= baseSnap.inUse && runtime.NumGoroutine() <= baseG {
					break
				}
				if (i&63) == 63 && !time.Now().Before(deadline) {
					break
				}
				runtime.Gosched()
			}
			for range spawns {
				runOne()
			}
			for deadline, i := time.Now().Add(2*time.Second), 0; ; i++ {
				effTakeCFrameSnap(&ms, &after)
				if after.inUse <= before.inUse && runtime.NumGoroutine() <= baseG {
					break
				}
				if (i&63) == 63 && !time.Now().Before(deadline) {
					break
				}
				runtime.Gosched()
			}

			mallocDelta := after.mallocs - before.mallocs
			reusedDelta := after.reused - before.reused
			t.Logf("GoSpawnSuspending(GOMAXPROCS=%d,%d): mallocs=%d (%.2f/op) inUse=(%d->%d) osBytes=%d slabs=%d reusedDelta=%d",
				procs, spawns, mallocDelta, float64(mallocDelta)/float64(spawns),
				before.inUse, after.inUse, after.osBytes, after.poolSlabs, reusedDelta)

			// Exact verified baseline is 1.00 alloc/spawn (400 across 400 spawns).
			// With GOMAXPROCS=4, up to 3 remote Ps * 64 gFree cache slots = 192
			// freed *g structs can sit un-flushed in remote P gFree lists before
			// returning to rtSched.freeG; a +1 alloc/spawn regression jumps to
			// ~800 and fails immediately.
			maxMallocs := uint64(spawns + 4)
			if procs > 1 {
				maxMallocs = uint64(spawns + 192)
			}
			if mallocDelta > maxMallocs {
				t.Fatalf("GoSpawnSuspending(GOMAXPROCS=%d) allocated %d times across %d spawns (%.2f/op), ceiling <= %d",
					procs, mallocDelta, spawns, float64(mallocDelta)/float64(spawns), maxMallocs)
			}
			effAssertZeroCFrameGrowth(t, "GoSpawnSuspending", before, after)
			if reusedDelta < uint64(spawns) {
				t.Fatalf("GoSpawnSuspending(GOMAXPROCS=%d) cframe reusedDelta=%d across %d spawns, want >= %d",
					procs, reusedDelta, spawns, spawns)
			}
			if sink == 0 {
				t.Fatal("unexpected zero sink")
			}
		}
		runtime.GOMAXPROCS(1)
	})
}
