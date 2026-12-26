package multicore

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSelectSteadyStateZeroAllocs(t *testing.T) {
	// Drain any pending finalizers or background goroutines from earlier tests
	// in this package before measuring process-wide MemStats.Mallocs.
	runtime.GC()
	runtime.Gosched()

	t.Run("TwoWayReady", func(t *testing.T) {
		orig := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(orig)

		c1 := make(chan uint64, 1)
		c2 := make(chan uint64)
		var acc uint64
		var m0, m1 runtime.MemStats

		for i := 0; i < 10100; i++ {
			if i == 100 {
				runtime.ReadMemStats(&m0)
			}
			select {
			case c1 <- uint64(i + 1):
			case <-c2:
			}
			select {
			case v := <-c1:
				acc += v
			case c2 <- acc:
			}
		}
		runtime.ReadMemStats(&m1)
		if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
			t.Fatalf("steady-state 2-way ready select allocated %d times over 20000 selects, want 0", delta)
		}
		if acc == 0 {
			t.Fatal("unexpected zero accumulator")
		}
	})

	t.Run("TwoWayDefaultUnready", func(t *testing.T) {
		orig := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(orig)

		c1 := make(chan uint64)
		c2 := make(chan uint64, 1)
		c2 <- 1
		hits := 0
		var m0, m1 runtime.MemStats

		for i := 0; i < 10100; i++ {
			if i == 100 {
				runtime.ReadMemStats(&m0)
			}
			select {
			case <-c1:
				t.Fatal("unready recv selected")
			default:
				hits++
			}
			select {
			case c2 <- 2:
				t.Fatal("full buffered send selected")
			default:
				hits++
			}
		}
		runtime.ReadMemStats(&m1)
		if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
			t.Fatalf("steady-state 2-way default select allocated %d times over 20000 selects, want 0", delta)
		}
		if hits != 20200 {
			t.Fatalf("hits=%d, want 20200", hits)
		}
	})

	t.Run("FourWayBlocking", func(t *testing.T) {
		orig := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(orig)

		c0 := make(chan uint64)
		c1 := make(chan uint64)
		c2 := make(chan uint64)
		c3 := make(chan uint64)
		ack := make(chan uint64)
		done := make(chan uint64, 1)
		var armed atomic.Int32
		var parkedCount int

		go func() {
			var acc uint64
			for {
				var v uint64
				armed.Store(1)
				select {
				case v = <-c0:
				case v = <-c1:
				case v = <-c2:
				case v = <-c3:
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

		step := func(n int) {
			for i := 0; i < n; i++ {
				// Under GOMAXPROCS=1, wait until the worker arms right before
				// select, then yield once more so the worker enters select and
				// parks on the four empty channels before we send.
				for armed.Load() != 1 {
					runtime.Gosched()
				}
				runtime.Gosched()
				if armed.Load() != 1 {
					t.Fatalf("worker did not remain parked in 4-way select before send at iter %d", i)
				}
				parkedCount++
				chs := [4]chan uint64{c0, c1, c2, c3}
				chs[i&3] <- uint64(i + 1)
				<-ack
			}
		}

		// Warmup populates gp.cachedSelect once on the worker goroutine.
		step(64)
		parkedCount = 0
		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		step(4000)
		runtime.ReadMemStats(&m1)
		for armed.Load() != 1 {
			runtime.Gosched()
		}
		runtime.Gosched()
		c0 <- 0
		if got := <-done; got == 0 {
			t.Fatal("unexpected zero accumulator")
		}
		if parkedCount != 4000 {
			t.Fatalf("parkedCount=%d, want 4000", parkedCount)
		}
		if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
			t.Fatalf("steady-state 4-way blocking select allocated %d times over 4000 parked round-trips, want 0", delta)
		}
	})
}

func TestSelectPass1HintCloseLinearizability(t *testing.T) {
	orig := runtime.GOMAXPROCS(min(8, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(orig)

	// 1. After close(ch) happens-before select-with-default, recv MUST observe
	// closed zero value and send MUST panic (never silently fall into default).
	for round := 0; round < 200; round++ {
		unbuf := make(chan int)
		bufFull := make(chan int, 1)
		bufFull <- 7
		bufEmpty := make(chan int, 1)

		done := make(chan struct{})
		go func() {
			close(unbuf)
			close(bufFull)
			close(bufEmpty)
			close(done)
		}()
		<-done

		select {
		case v, ok := <-unbuf:
			if v != 0 || ok {
				t.Fatalf("round %d: closed unbuf recv = (%d, %v), want (0, false)", round, v, ok)
			}
		default:
			t.Fatalf("round %d: closed unbuf recv fell through to default", round)
		}

		select {
		case v, ok := <-bufEmpty:
			if v != 0 || ok {
				t.Fatalf("round %d: closed bufEmpty recv = (%d, %v), want (0, false)", round, v, ok)
			}
		default:
			t.Fatalf("round %d: closed bufEmpty recv fell through to default", round)
		}

		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil && strings.Contains(fmt.Sprint(r), "send on closed channel") {
					panicked = true
				}
			}()
			select {
			case bufFull <- 9:
			default:
				t.Errorf("round %d: send on closed full channel fell through to default", round)
			}
		}()
		if !panicked {
			t.Fatalf("round %d: send on closed full channel did not panic", round)
		}
	}

	// 2. Wide 64-bit channel capacity (> uint32 max) must not truncate in
	// chanCanSendHint and falsely fall through to default.
	if ^uint(0)>>63 == 1 {
		cap64 := uint64(1) << 32
		wide := make(chan struct{}, int(cap64))
		select {
		case wide <- struct{}{}:
		default:
			t.Fatal("send on empty 1<<32 buffered channel fell through to default")
		}
		select {
		case <-wide:
		default:
			t.Fatal("recv on 1<<32 buffered channel with 1 item fell through to default")
		}
	}
}

func TestSelectDuplicateCasesAndFairness(t *testing.T) {
	orig := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(orig)

	// Fairness on 2-way ready select.
	c0 := make(chan int, 1)
	c1 := make(chan int, 1)
	c0 <- 1
	c1 <- 2
	var cnt0, cnt1 int
	for i := 0; i < 2000; i++ {
		select {
		case v := <-c0:
			cnt0++
			c0 <- v
		case v := <-c1:
			cnt1++
			c1 <- v
		}
	}
	if cnt0 < 700 || cnt1 < 700 {
		t.Fatalf("2-way ready select unfair: cnt0=%d cnt1=%d", cnt0, cnt1)
	}

	// Fairness on 4-way ready select.
	chs := [4]chan int{make(chan int, 1), make(chan int, 1), make(chan int, 1), make(chan int, 1)}
	for i := range chs {
		chs[i] <- i
	}
	var cnt4 [4]int
	for i := 0; i < 4000; i++ {
		select {
		case v := <-chs[0]:
			cnt4[0]++
			chs[0] <- v
		case v := <-chs[1]:
			cnt4[1]++
			chs[1] <- v
		case v := <-chs[2]:
			cnt4[2]++
			chs[2] <- v
		case v := <-chs[3]:
			cnt4[3]++
			chs[3] <- v
		}
	}
	for i, c := range cnt4 {
		if c < 700 {
			t.Fatalf("4-way ready select unfair at arm %d: counts=%v", i, cnt4)
		}
	}

	// Duplicate channel in blocking select (must not ABBA deadlock and must be fair).
	dup := make(chan int)
	var dupDone sync.WaitGroup
	dupDone.Add(1)
	go func() {
		defer dupDone.Done()
		for i := 0; i < 400; i++ {
			dup <- i
		}
	}()
	var d0, d1 int
	for i := 0; i < 400; i++ {
		select {
		case <-dup:
			d0++
		case <-dup:
			d1++
		}
	}
	dupDone.Wait()
	if d0 == 0 || d1 == 0 {
		t.Fatalf("duplicate-channel blocking select starved one arm: d0=%d d1=%d", d0, d1)
	}
}

func TestSelectSpillMoreThan4AndPanicDeferReuse(t *testing.T) {
	orig := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(orig)

	ch := make([]chan int, 12)
	for i := range ch {
		ch[i] = make(chan int)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for round := 0; round < 48; round++ {
			ch[round%len(ch)] <- round + 1
		}
	}()

	for round := 0; round < 48; round++ {
		var got int
		select {
		case got = <-ch[0]:
		case got = <-ch[1]:
		case got = <-ch[2]:
		case got = <-ch[3]:
		case got = <-ch[4]:
		case got = <-ch[5]:
		case got = <-ch[6]:
		case got = <-ch[7]:
		case got = <-ch[8]:
		case got = <-ch[9]:
		case got = <-ch[10]:
		case got = <-ch[11]:
		}
		if got != round+1 {
			t.Fatalf("round %d: got %d, want %d", round, got, round+1)
		}
	}
	<-done

	// Verify nested blocking select inside defer recovering from a send-on-
	// closed panic cleanly reuses cachedSelect + inlineLeaf (race-free closed
	// channel before select; concurrent blocking send/close lives in !race).
	sendClosed := make(chan int)
	close(sendClosed)
	deferCh := make(chan int)
	idle := make(chan int)
	var gotInDefer int
	var panicRecovered bool
	go func() {
		deferCh <- 77
	}()
	func() {
		defer func() {
			if r := recover(); r != nil && strings.Contains(fmt.Sprint(r), "send on closed channel") {
				panicRecovered = true
				select {
				case gotInDefer = <-deferCh:
				case <-idle:
					t.Errorf("unexpected idle recv in defer")
				}
			}
		}()
		select {
		case sendClosed <- 1:
		case <-idle:
		}
	}()
	if !panicRecovered || gotInDefer != 77 {
		t.Fatalf("panicRecovered=%v gotInDefer=%d, want true and 77", panicRecovered, gotInDefer)
	}
}

func TestSelectMulticoreCleanupAndGCStress(t *testing.T) {
	orig := runtime.GOMAXPROCS(min(8, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(orig)

	const pairs = 8
	const iters = 2000
	var completed atomic.Int64
	var wg sync.WaitGroup

	stopGC := make(chan struct{})
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				runtime.Gosched()
			}
		}
	}()

	for p := 0; p < pairs; p++ {
		wg.Add(2)
		chs := [4]chan *int{make(chan *int), make(chan *int), make(chan *int), make(chan *int)}
		cancel := make(chan struct{})
		var cancelOnce sync.Once
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				v := new(int)
				*v = id*iters + i + 1
				select {
				case chs[i&3] <- v:
				case <-cancel:
					return
				}
			}
		}(p)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				var ptr *int
				select {
				case ptr = <-chs[0]:
				case ptr = <-chs[1]:
				case ptr = <-chs[2]:
				case ptr = <-chs[3]:
				}
				want := id*iters + i + 1
				if ptr == nil || *ptr != want {
					t.Errorf("pair %d iter %d: got %v, want %d", id, i, ptr, want)
					cancelOnce.Do(func() { close(cancel) })
					return
				}
				completed.Add(1)
			}
		}(p)
	}

	wg.Wait()
	close(stopGC)
	gcWG.Wait()
	if got, want := completed.Load(), int64(pairs*iters); got != want {
		t.Fatalf("completed=%d, want %d", got, want)
	}
}

func TestSelectGoroutineRecycleGoexitSafety(t *testing.T) {
	orig := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(orig)

	// Spawn short-lived goroutines that block in select, exit via Goexit, and
	// get recycled through rtFreeG -> rtAllocG.
	for round := 0; round < 64; round++ {
		c0 := make(chan int)
		c1 := make(chan int)
		done := make(chan struct{})
		go func() {
			defer close(done)
			select {
			case v := <-c0:
				if v != round {
					t.Errorf("round %d: got %d", round, v)
				}
			case <-c1:
				t.Errorf("round %d: unexpected c1", round)
			}
			runtime.Goexit()
		}()
		c0 <- round
		<-done
	}
}

func TestSelectDefaultMultiChannelAtomicity(t *testing.T) {
	orig := runtime.GOMAXPROCS(min(8, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(orig)

	// 1. Single cap-1 channel with send+recv+default (3 cases -> small path):
	// either send or recv is always possible simultaneously under ch.lock.
	ch := make(chan int, 1)
	const trials = 4000
	var failed atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < trials; i++ {
			select {
			case ch <- 1:
			case <-ch:
			default:
				failed.Store(true)
				return
			}
		}
	}()
	for i := 0; i < trials; i++ {
		select {
		case ch <- 1:
		case <-ch:
		default:
			failed.Store(true)
			break
		}
	}
	<-done
	if failed.Load() {
		t.Fatal("3-case send/recv/default observed default on cap-1 channel")
	}

	// 2. Four-channel token handoff + default (5 cases -> large path):
	// producer publishes on the next channel before draining the previous one,
	// so at least one channel is always ready simultaneously.
	var chs [4]chan int
	for i := range chs {
		chs[i] = make(chan int, 1)
	}
	chs[0] <- 1
	doneH := make(chan struct{})
	go func() {
		defer close(doneH)
		for i := 0; i < trials; i++ {
			chs[(i+1)&3] <- 1
			<-chs[i&3]
		}
	}()
	for i := 0; i < trials; i++ {
		var idx int
		select {
		case <-chs[0]:
			idx = 0
		case <-chs[1]:
			idx = 1
		case <-chs[2]:
			idx = 2
		case <-chs[3]:
			idx = 3
		default:
			t.Fatalf("5-case handoff select chose default at iter %d", i)
		}
		chs[idx] <- 1
	}
	<-doneH
}

func selectZeroIterLargePayload(ch chan [32768]byte, payload *[32768]byte, n int) int {
	hits := 0
	for i := 0; i < n; i++ {
		select {
		case ch <- *payload:
			hits++
		default:
		}
	}
	return hits
}

func TestSelectLoopLazyZeroIterNoAlloc(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	ch := make(chan [32768]byte)
	payload := new([32768]byte)
	// Warmup call with n=0.
	if got := selectZeroIterLargePayload(ch, payload, 0); got != 0 {
		t.Fatalf("warmup got %d, want 0", got)
	}
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	sum := 0
	for i := 0; i < 200; i++ {
		sum += selectZeroIterLargePayload(ch, payload, 0)
	}
	runtime.ReadMemStats(&m1)
	if sum != 0 {
		t.Fatalf("sum=%d, want 0", sum)
	}
	if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
		t.Fatalf("zero-iteration select loop allocated %d times (%d bytes), want 0", delta, m1.TotalAlloc-m0.TotalAlloc)
	}
}

func TestSelectLoopPostSelectReleasesPayload(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	type sentinel struct {
		buf [1024]byte
	}
	var freed atomic.Bool
	var nilCh chan *sentinel

	for iter := 0; iter < 2; iter++ {
		if iter == 0 {
			obj := new(sentinel)
			runtime.SetFinalizer(obj, func(*sentinel) {
				freed.Store(true)
			})
			select {
			case nilCh <- obj:
				t.Fatal("nil channel send selected")
			default:
			}
			obj = nil
		} else {
			for k := 0; k < 5 && !freed.Load(); k++ {
				runtime.GC()
				runtime.Gosched()
				time.Sleep(time.Millisecond)
			}
		}
	}
	if !freed.Load() {
		t.Fatal("loop-local select retained send payload pointer after taking default")
	}

	// Also verify losing send payloads are cleared BEFORE evaluating a blocking
	// receive LHS target (dst[<-gate] = <-ready).
	ready := make(chan int, 1)
	ready <- 42
	gate := make(chan int)
	var dst [1]int
	var freedTarget atomic.Bool
	go func() {
		for k := 0; k < 10 && !freedTarget.Load(); k++ {
			runtime.GC()
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
		gate <- 0
	}()
	for iter := 0; iter < 1; iter++ {
		loser := new(sentinel)
		runtime.SetFinalizer(loser, func(*sentinel) {
			freedTarget.Store(true)
		})
		select {
		case dst[<-gate] = <-ready:
		case nilCh <- loser:
			t.Fatal("nil channel send selected")
		}
	}
	if dst[0] != 42 || !freedTarget.Load() {
		t.Fatalf("dst[0]=%d freedTarget=%v, want 42 and true", dst[0], freedTarget.Load())
	}
}

func TestSelect20CaseLoopZeroAllocs(t *testing.T) {
	orig := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(orig)

	// 20-case closed-channel select loop uses inline [64] stack scratch and
	// reused loop descriptor -> 0 heap allocations in steady state.
	runtime.GC()
	runtime.Gosched()
	ch := make(chan int)
	close(ch)
	var m0, m1 runtime.MemStats
	for i := 0; i < 20100; i++ {
		if i == 100 {
			runtime.ReadMemStats(&m0)
		}
		select {
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		}
	}
	runtime.ReadMemStats(&m1)
	if delta := m1.Mallocs - m0.Mallocs; delta != 0 {
		t.Fatalf("20-case closed-channel select loop allocated %d times over 20000 iters, want 0", delta)
	}
}
