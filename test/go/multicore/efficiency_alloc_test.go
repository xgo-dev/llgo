//go:build !wasm && !baremetal && !nogc

package multicore

import (
	"iter"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// effAssertZeroMallocs enforces exact 0 total heap allocations in standard
// runs (including all LLGo runs and non-race Stock Go runs). Under Stock Go
// -race, process-wide MemStats can occasionally observe a single background
// runtime/detector allocation; requiring both average 0/op and <= 4 total
// keeps -race non-flaky while still failing any per-op regression immediately.
func effAssertZeroMallocs(t *testing.T, label string, ops int, delta uint64, raceOn bool) {
	t.Helper()
	if !raceOn {
		if delta != 0 {
			t.Fatalf("%s allocated %d times across %d ops, want exact 0", label, delta, ops)
		}
		return
	}
	if delta/uint64(ops) != 0 || delta > 4 {
		t.Fatalf("%s allocated %d times across %d ops under -race (%.3f/op), want 0/op (<=4 background noise)",
			label, delta, ops, float64(delta)/float64(ops))
	}
}

func effIsRaceEnabled() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

type effAllocItem struct {
	a, b uint64
	tag  uint32
}

type effValAdder interface {
	AddVal(int) int
}

type effPtrAdder interface {
	AddPtr(int) int
}

type effAdderImpl struct {
	base int
}

func (a effAdderImpl) AddVal(x int) int  { return a.base + x }
func (a *effAdderImpl) AddPtr(x int) int { return a.base + x }

func effCountSeq(limit int) iter.Seq[int] {
	return func(yield func(int) bool) {
		for i := 0; i < limit; i++ {
			if !yield(i) {
				return
			}
		}
	}
}

//go:noinline
func effNonCapturingClosure(x int) int {
	fn := func(a, b int) int { return a*3 + b }
	return fn(x, 7)
}

//go:noinline
func effCapturingClosure(x int) int {
	fn := func(y int) int { return x + y }
	return fn(5)
}

//go:noinline
func effStackSliceAppend(seed int) int {
	s := make([]int, 0, 16)
	for i := 0; i < 16; i++ {
		s = append(s, seed+i)
	}
	return s[0] + s[15]
}

//go:noinline
func effStackSmallMap(seed int) int {
	m := make(map[int]int, 4)
	m[1] = seed + 1
	m[2] = seed + 2
	m[3] = seed + 3
	return m[1] + m[2] + m[3]
}

//go:noinline
func effIterSeqLoop(limit int) int {
	acc := 0
	for v := range effCountSeq(limit) {
		acc += v
	}
	return acc
}

//go:noinline
func effIterLiteralLoop(limit int) int {
	acc := 0
	for v := range func(yield func(int) bool) {
		for i := 0; i < limit; i++ {
			if !yield(i) {
				return
			}
		}
	} {
		acc += v
	}
	return acc
}

//go:noinline
func effIfaceValCall(seed int) int {
	var a effValAdder = effAdderImpl{base: seed}
	return a.AddVal(11)
}

//go:noinline
func effIfacePtrCall(seed int) int {
	v := effAdderImpl{base: seed}
	var a effPtrAdder = &v
	return a.AddPtr(11)
}

func effDirectJoinWorker(ch chan uint64, v uint64) {
	ch <- v + 1
}

// TestEfficiencyExactAllocGates verifies exact heap allocation counts across
// core synchronization, channel, select, timer, goroutine, and Go language
// idiom hot paths. Every subtest runs on both Stock Go and LLGo.
//
// Each subtest reuses a single runtime.MemStats buffer for both before/after
// samples so lazy post-suspend allocation sinking cannot allocate a second
// MemStats struct inside the measured window.
func TestEfficiencyExactAllocGates(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	// Quiesce background runtime state from earlier package tests before
	// sampling process-wide runtime.MemStats.Mallocs.
	runtime.GC()
	runtime.Gosched()

	raceOn := effIsRaceEnabled()

	t.Run("SyncMutexUncontended", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		var mu sync.Mutex
		var sink int
		var ms runtime.MemStats
		var before uint64
		const runs = 2000
		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			mu.Lock()
			sink++
			mu.Unlock()
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "uncontended sync.Mutex.Lock/Unlock", runs, ms.Mallocs-before, raceOn)
		if sink != runs+32 {
			t.Fatalf("sink=%d, want %d", sink, runs+32)
		}
	})

	t.Run("SyncRWMutexUncontended", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		var rw sync.RWMutex
		var sink int
		var ms runtime.MemStats
		var before uint64
		const runs = 2000
		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			rw.RLock()
			sink++
			rw.RUnlock()
			rw.Lock()
			sink++
			rw.Unlock()
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "uncontended sync.RWMutex RLock+Lock", runs, ms.Mallocs-before, raceOn)
		if sink != 2*(runs+32) {
			t.Fatalf("sink=%d, want %d", sink, 2*(runs+32))
		}
	})

	t.Run("SyncPoolSteadyState", func(t *testing.T) {
		if raceOn {
			t.Skip("Stock Go -race intentionally drops random sync.Pool.Put items")
		}
		for _, procs := range []int{1, 4} {
			runtime.GOMAXPROCS(procs)
			// Run GC before populating the pool so no pending GC sweep clears
			// cached per-P entries mid-measurement.
			runtime.GC()
			var pool sync.Pool
			pool.New = func() any { return new(effAllocItem) }
			// Pre-populate across workers so every P initializes its per-P pool
			// slot and shared chain before steady-state measurement starts.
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
			var ms runtime.MemStats
			var before uint64
			const runs = 1000
			for i := 0; i < runs+32; i++ {
				if i == 32 {
					runtime.ReadMemStats(&ms)
					before = ms.Mallocs
				}
				it := pool.Get().(*effAllocItem)
				it.a++
				sink += it.a
				pool.Put(it)
			}
			runtime.ReadMemStats(&ms)
			if got := ms.Mallocs - before; got != 0 {
				t.Fatalf("sync.Pool.Get/Put (GOMAXPROCS=%d) allocated %d times across %d ops, want exact 0", procs, got, runs)
			}
			if sink == 0 {
				t.Fatal("unexpected zero sink")
			}
		}
		runtime.GOMAXPROCS(1)
	})

	t.Run("BufferedChanSendRecv", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		chInt := make(chan int, 4)
		chStruct := make(chan effAllocItem, 4)
		chPtr := make(chan *effAllocItem, 4)
		sample := &effAllocItem{a: 7, b: 9, tag: 1}
		var sink uint64
		var ms runtime.MemStats
		var before uint64
		const runs = 2000
		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			chInt <- i
			sink += uint64(<-chInt)
			chStruct <- effAllocItem{a: uint64(i), b: 2, tag: 3}
			st := <-chStruct
			sink += st.a + st.b
			chPtr <- sample
			rp := <-chPtr
			sink += rp.a
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "buffered chan send+recv (scalar+struct+ptr)", runs, ms.Mallocs-before, raceOn)
		if sink == 0 {
			t.Fatal("unexpected zero sink")
		}
	})

	t.Run("UnbufferedPingPongSteadyState", func(t *testing.T) {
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
		var before uint64
		const hops = 500
		for i := 0; i < hops+16; i++ {
			if i == 16 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			req <- sink + 1
			sink = <-rep
		}
		runtime.ReadMemStats(&ms)
		delta := ms.Mallocs - before
		close(req)
		<-done
		effAssertZeroMallocs(t, "unbuffered ping-pong", hops, delta, raceOn)
		if sink == 0 {
			t.Fatal("unexpected zero sink")
		}
	})

	t.Run("SelectReadyAndDefault", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		cA := make(chan uint64, 1)
		cB := make(chan uint64, 1)
		cC := make(chan uint64, 1)
		cD := make(chan uint64, 1)
		unready := make(chan uint64)
		cA <- 1
		cB <- 2
		cC <- 3
		cD <- 4
		var sink uint64
		var ms runtime.MemStats
		var before uint64
		const runs = 1000

		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			select {
			case v := <-cA:
				sink += v
				cA <- v + 1
			case v := <-cB:
				sink += v
				cB <- v + 1
			}
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "2-way ready select", runs, ms.Mallocs-before, raceOn)

		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			select {
			case v := <-cA:
				sink += v
				cA <- v + 1
			case v := <-cB:
				sink += v
				cB <- v + 1
			case v := <-cC:
				sink += v
				cC <- v + 1
			case v := <-cD:
				sink += v
				cD <- v + 1
			}
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "4-way ready select", runs, ms.Mallocs-before, raceOn)

		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			select {
			case v := <-unready:
				sink += v
			default:
				sink++
			}
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "non-blocking default select", runs, ms.Mallocs-before, raceOn)
		if sink == 0 {
			t.Fatal("unexpected zero sink")
		}
	})

	t.Run("Select4WayBlockingSteadyState", func(t *testing.T) {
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
		runSteps(0, 32)
		var ms runtime.MemStats
		const hops = 500
		runtime.ReadMemStats(&ms)
		before := ms.Mallocs
		runSteps(32, hops)
		runtime.ReadMemStats(&ms)
		delta := ms.Mallocs - before
		for armed.Load() != 1 {
			runtime.Gosched()
		}
		runtime.Gosched()
		cA <- 0
		if got := <-done; got == 0 {
			t.Fatal("unexpected zero accumulator")
		}
		effAssertZeroMallocs(t, "4-way blocking select", hops, delta, raceOn)
	})

	t.Run("TimerResetStopSteadyState", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		tm := time.NewTimer(time.Hour)
		defer tm.Stop()
		var ms runtime.MemStats
		var before uint64
		const runs = 1000
		for i := 0; i < runs+16; i++ {
			if i == 16 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			tm.Reset(time.Hour)
			tm.Stop()
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "time.Timer Reset+Stop", runs, ms.Mallocs-before, raceOn)
	})

	t.Run("WaitGroupFastPath", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		var wg sync.WaitGroup
		var ms runtime.MemStats
		var before uint64
		const runs = 2000
		for i := 0; i < runs+32; i++ {
			if i == 32 {
				runtime.ReadMemStats(&ms)
				before = ms.Mallocs
			}
			wg.Add(1)
			wg.Done()
			wg.Wait()
		}
		runtime.ReadMemStats(&ms)
		effAssertZeroMallocs(t, "sync.WaitGroup Add/Done/Wait fast path", runs, ms.Mallocs-before, raceOn)
	})

	t.Run("GoSpawnJoinSteadyState", func(t *testing.T) {
		const spawns = 600
		const warmup = 256
		var ms runtime.MemStats
		for _, procs := range []int{1, 4} {
			runtime.GOMAXPROCS(procs)
			joinCh := make(chan uint64, 1)
			var sink uint64
			for range warmup {
				go effDirectJoinWorker(joinCh, sink)
				sink = <-joinCh
			}
			runtime.ReadMemStats(&ms)
			before := ms.Mallocs
			for range spawns {
				go effDirectJoinWorker(joinCh, sink)
				sink = <-joinCh
			}
			runtime.ReadMemStats(&ms)
			delta := ms.Mallocs - before
			t.Logf("DirectGoSpawn(GOMAXPROCS=%d, %d): mallocs=%d (%.2f/op)", procs, spawns, delta, float64(delta)/float64(spawns))
			// Tight ceiling: direct goroutine spawn allocates <= 1 arg/closure
			// object per spawn. On multi-P, up to (procs-1)*(pGFreeCap-1) = 189
			// freed *g structs can sit un-flushed in remote P gFree lists before
			// returning to rtSched.freeG; a +1 alloc/spawn regression jumps to
			// ~1200 and fails immediately.
			maxAllowed := uint64(spawns + 4)
			if procs > 1 {
				maxAllowed = uint64(spawns + 192)
			}
			if delta > maxAllowed {
				t.Fatalf("DirectGoSpawn(GOMAXPROCS=%d) allocated %d times across %d spawns (%.2f/op), ceiling <= %d",
					procs, delta, spawns, float64(delta)/float64(spawns), maxAllowed)
			}
			if sink == 0 {
				t.Fatal("unexpected zero sink")
			}
		}
		runtime.GOMAXPROCS(1)
	})

	t.Run("LanguageIdioms", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		const runs = 500
		var sink int
		var ms runtime.MemStats

		checkMax := func(name string, maxTotal uint64, fn func(int) int) uint64 {
			t.Helper()
			for i := range 32 {
				sink += fn(i)
			}
			runtime.ReadMemStats(&ms)
			before := ms.Mallocs
			for i := range runs {
				sink += fn(i)
			}
			runtime.ReadMemStats(&ms)
			delta := ms.Mallocs - before
			t.Logf("%-24s (%d): mallocs=%d (%.2f/op, ceiling<=%d)", name, runs, delta, float64(delta)/float64(runs), maxTotal)
			if maxTotal == 0 {
				effAssertZeroMallocs(t, name, runs, delta, raceOn)
			} else if delta > maxTotal {
				t.Fatalf("%s allocated %d times across %d runs (%.2f/op), want <= %d",
					name, delta, runs, float64(delta)/float64(runs), maxTotal)
			}
			return delta
		}

		// Exact 0 allocs/op invariants on both Stock Go and LLGo (including
		// capturing closures and Go 1.23+ iter.Seq factory/literal loops).
		checkMax("NonCapturingClosure", 0, effNonCapturingClosure)
		checkMax("StackSliceAppend", 0, effStackSliceAppend)
		checkMax("StackSmallMap", 0, effStackSmallMap)
		checkMax("IfaceValLocal", 0, effIfaceValCall)
		checkMax("IfacePtrLocal", 0, effIfacePtrCall)
		checkMax("CapturingClosure", 0, effCapturingClosure)

		iter16 := checkMax("IterSeq16", 0, func(i int) int { return effIterSeqLoop(16 + (i & 1)) })
		iter64 := checkMax("IterSeq64", 0, func(i int) int { return effIterSeqLoop(64 + (i & 1)) })
		// Iterating 4x more elements must not allocate more objects (proves 0 allocs/element).
		if !raceOn && iter64 != iter16 {
			t.Fatalf("IterSeq allocs grew with element count: len16=%d vs len64=%d (want O(1) per loop, 0 per element)", iter16, iter64)
		}

		lit16 := checkMax("IterLiteral16", 0, func(i int) int { return effIterLiteralLoop(16 + (i & 1)) })
		lit64 := checkMax("IterLiteral64", 0, func(i int) int { return effIterLiteralLoop(64 + (i & 1)) })
		if !raceOn && lit64 != lit16 {
			t.Fatalf("IterLiteral allocs grew with element count: len16=%d vs len64=%d (want O(1) per loop, 0 per element)", lit16, lit64)
		}

		if sink == 0 {
			t.Fatal("unexpected zero sink")
		}
	})
}
