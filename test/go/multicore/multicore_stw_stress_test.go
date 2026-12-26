package multicore

import (
	"fmt"
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stwSentinelNode struct {
	tag   uint64
	magic uint64
	buf   [16]uint64
	next  *stwSentinelNode
}

func makeSTWSentinel(id uint64) *stwSentinelNode {
	n := &stwSentinelNode{tag: id, magic: 0x5a5a5a5a00000000 ^ id}
	for i := range n.buf {
		n.buf[i] = id*31 + uint64(i)
	}
	return n
}

func verifySTWSentinel(t *testing.T, n *stwSentinelNode, id uint64) {
	t.Helper()
	if n == nil || n.tag != id || n.magic != (0x5a5a5a5a00000000^id) {
		t.Fatalf("corrupted caller heap object across coroswitch: id=%d got=%+v", id, n)
	}
	for i := range n.buf {
		if n.buf[i] != id*31+uint64(i) {
			t.Fatalf("corrupted payload word %d for id=%d", i, id)
		}
	}
}

func TestMulticoreCoroswitchGCRootsAndFinalizerSpanGrowth(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// 1. iter.Pull coroswitch anchors caller shadow stack roots across producer GC.
	seq := func(yield func(int) bool) {
		for i := range 80 {
			for range 8 {
				_ = make([]uint64, 64)
			}
			runtime.GC()
			if !yield(i) {
				return
			}
		}
	}
	next, stop := iter.Pull(seq)
	defer stop()

	a, b := makeSTWSentinel(101), makeSTWSentinel(202)
	b.next = makeSTWSentinel(303)
	sum := 0
	for {
		v, ok := next()
		if !ok {
			break
		}
		verifySTWSentinel(t, a, 101)
		verifySTWSentinel(t, b, 202)
		verifySTWSentinel(t, b.next, 303)
		c := makeSTWSentinel(uint64(1000 + v))
		v2, ok2 := next()
		verifySTWSentinel(t, c, uint64(1000+v))
		verifySTWSentinel(t, a, 101)
		verifySTWSentinel(t, b, 202)
		verifySTWSentinel(t, b.next, 303)
		sum += v
		if !ok2 {
			break
		}
		sum += v2
	}
	if sum != 79*80/2 {
		t.Fatalf("iter.Pull sum = %d, want %d", sum, 79*80/2)
	}

	// 2. Concurrent SetFinalizer/AddCleanup alongside span-directory growth.
	var finFired, clnFired atomic.Int64
	var stopSpam atomic.Bool
	var wg, regWG sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopSpam.Load() {
				s := make([]byte, 8192)
				s[0], s[len(s)-1] = 1, 2
				runtime.Gosched()
			}
		}()
	}
	for w := range 2 {
		regWG.Add(1)
		go func(id int) {
			defer regWG.Done()
			for i := range 40 {
				obj1 := new([8]uint64)
				obj1[0] = uint64(id*100 + i)
				runtime.SetFinalizer(obj1, func(p *[8]uint64) { _ = p[0]; finFired.Add(1) })
				obj2 := new([8]uint64)
				obj2[0] = uint64(id*100 + i)
				runtime.AddCleanup(obj2, func(v int) { _ = v; clnFired.Add(1) }, i)
				if i%10 == 0 {
					runtime.GC()
				}
			}
		}(w)
	}
	regWG.Wait()
	stopSpam.Store(true)
	wg.Wait()
	for range 8 {
		runtime.GC()
		runtime.Gosched()
		if finFired.Load() > 0 && clnFired.Load() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if finFired.Load() == 0 || clnFired.Load() == 0 {
		t.Fatalf("expected finalizers and cleanups to fire, got fin=%d cln=%d", finFired.Load(), clnFired.Load())
	}
}

func TestMulticoreTimerStopResetAndABBASelect(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// Multi-M timer completion, Stop/Reset semantics, and per-timer
	// non-premature deadlines under concurrent GC.
	// Note: time.AfterFunc invokes each callback in its own goroutine, so under
	// GOMAXPROCS=4 + concurrent runtime.GC() two timers expiring during a STW/VM
	// pause may acquire mu in either order. Assert exact membership, suppression
	// of the stopped timer past its original deadline, and per-timer non-premature
	// firing deadlines instead of racing callback goroutine lock acquisition order.
	for r := range 4 {
		var mu sync.Mutex
		fired := make(map[int]time.Duration, 3)
		done := make(chan struct{}, 4)
		start := time.Now()
		record := func(id int) {
			elapsed := time.Since(start)
			mu.Lock()
			if _, dup := fired[id]; dup {
				mu.Unlock()
				panic(fmt.Sprintf("duplicate timer %d", id))
			}
			fired[id] = elapsed
			mu.Unlock()
			done <- struct{}{}
		}
		tStop := time.AfterFunc(20*time.Millisecond, func() { record(99) })
		if !tStop.Stop() || tStop.Stop() {
			t.Fatalf("round %d: unexpected Stop result", r)
		}
		t3 := time.AfterFunc(45*time.Millisecond, func() { record(3) })
		t1 := time.AfterFunc(15*time.Millisecond, func() { record(1) })
		t2 := time.AfterFunc(500*time.Millisecond, func() { record(2) })
		resetAt := time.Since(start)
		if !t2.Reset(30 * time.Millisecond) {
			t.Fatalf("round %d: expected Reset to return true", r)
		}
		runtime.GC()
		for range 3 {
			<-done
		}
		_, _ = t1, t3
		// Ensure tStop's original 20ms deadline has elapsed with margin before
		// inspecting fired under mu so a regressed Stop() is observable and
		// cannot race with fired after the round ends.
		if rem := 30*time.Millisecond - time.Since(start); rem > 0 {
			time.Sleep(rem)
		}
		mu.Lock()
		nFired := len(fired)
		_, stopped := fired[99]
		d1, ok1 := fired[1]
		d2, ok2 := fired[2]
		d3, ok3 := fired[3]
		mu.Unlock()
		if stopped {
			t.Fatalf("round %d: stopped timer 99 fired", r)
		}
		if nFired != 3 || !ok1 || !ok2 || !ok3 {
			t.Fatalf("round %d: unexpected fired set count=%d ok=(%v,%v,%v)", r, nFired, ok1, ok2, ok3)
		}
		if d1 < 10*time.Millisecond || d2 < resetAt+25*time.Millisecond || d3 < 40*time.Millisecond {
			t.Fatalf("round %d: premature timer firing d1=%v d2=%v d3=%v (resetAt=%v)", r, d1, d2, d3, resetAt)
		}
	}

	// Opposite-order multi-channel select (ABBA-free locking) + sync.Cond/Pool.
	c1, c2, c3 := make(chan int), make(chan int), make(chan int, 2)
	const msgs = 60
	var swg, rwg sync.WaitGroup
	var sent, recvd atomic.Int64
	for s := range 2 {
		swg.Add(1)
		rev := s == 1
		go func() {
			defer swg.Done()
			for i := 1; i <= msgs; i++ {
				if rev {
					select {
					case c3 <- i:
					case c2 <- i:
					case c1 <- i:
					}
				} else {
					select {
					case c1 <- i:
					case c2 <- i:
					case c3 <- i:
					}
				}
				sent.Add(int64(i))
			}
		}()
	}
	for range 2 {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for range msgs {
				select {
				case v := <-c1:
					recvd.Add(int64(v))
				case v := <-c2:
					recvd.Add(int64(v))
				case v := <-c3:
					recvd.Add(int64(v))
				case <-time.After(5 * time.Second):
					panic("select timeout")
				}
			}
		}()
	}
	swg.Wait()
	rwg.Wait()
	if sent.Load() != recvd.Load() || recvd.Load() != 2*(msgs*(msgs+1)/2) {
		t.Fatalf("ABBA select mismatch sent=%d recvd=%d", sent.Load(), recvd.Load())
	}
}

func TestMulticoreNonParkingHandoffAndInlineChanGC(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// 1. Hot ping-pong handoff streak followed by non-parking atomic spin producer.
	if runtime.GOMAXPROCS(0) >= 2 {
		ch1, ch2 := make(chan int), make(chan int)
		var flag int32
		done := make(chan int, 1)
		go func() {
			for range 200 {
				v := <-ch1
				ch2 <- v + 1
			}
			v := <-ch1
			atomic.StoreInt32(&flag, int32(v))
			done <- v
		}()
		acc := 0
		for i := range 200 {
			ch1 <- i
			acc += <-ch2
		}
		ch1 <- 42
		for atomic.LoadInt32(&flag) == 0 {
		}
		if got := <-done; got != 42 || acc != 200*199/2+200 {
			t.Fatalf("non-parking handoff got=%d acc=%d", got, acc)
		}
	}

	// 2. Parked inline sender/receiver GC rooting for 8B ptr, 16B pair, 80B slow fallback, close(ch).
	type box struct {
		id  int
		tag string
	}
	type pair16 struct {
		p *int
		v int
	}
	type big80 struct{ words [10]uint64 }

	chSend := make(chan *box)
	sendDone := make(chan struct{}, 1)
	go func() {
		chSend <- &box{id: 202, tag: "send-inline"}
		sendDone <- struct{}{}
	}()
	for range 4 {
		runtime.Gosched()
		runtime.GC()
	}
	gotSend := <-chSend
	<-sendDone
	runtime.GC()
	if gotSend == nil || gotSend.id != 202 || gotSend.tag != "send-inline" {
		t.Fatalf("chSend corrupted: %+v", gotSend)
	}

	ch16, done16 := make(chan pair16), make(chan int, 1)
	go func() {
		p := <-ch16
		runtime.GC()
		done16 <- *p.p + p.v
	}()
	v := 700
	ch16 <- pair16{p: &v, v: 77}
	if got16 := <-done16; got16 != 777 {
		t.Fatalf("pair16 = %d, want 777", got16)
	}

	chBig, doneBig := make(chan big80), make(chan uint64, 1)
	go func() {
		b := <-chBig
		doneBig <- b.words[0] + b.words[9]
	}()
	var wb big80
	wb.words[0], wb.words[9] = 11, 89
	chBig <- wb
	if gotBig := <-doneBig; gotBig != 100 {
		t.Fatalf("big80 = %d, want 100", gotBig)
	}

	// 3. Dynamic GOMAXPROCS shrink/grow (4 -> 1 -> 4 -> 2 -> 4) under concurrent allocs.
	var stopGC atomic.Bool
	var gcWG, allocWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		cycle := [4]int{4, 1, 4, 2}
		for step := 0; !stopGC.Load(); step++ {
			runtime.GC()
			if step%3 == 0 {
				runtime.GOMAXPROCS(cycle[(step/3)%len(cycle)])
			}
			runtime.Gosched()
		}
		runtime.GOMAXPROCS(4)
	}()
	for w := range 4 {
		allocWG.Add(1)
		id := byte(w + 1)
		go func() {
			defer allocWG.Done()
			win := make([][]byte, 16)
			for i := range 300 {
				sz := 16 << (i & 5)
				buf := make([]byte, sz)
				if buf[0] != 0 || buf[sz-1] != 0 {
					panic("fresh slice not zeroed")
				}
				buf[0], buf[sz-1] = id, byte(i)
				win[i&15] = buf
				if i%32 == 31 {
					for _, b := range win {
						if b != nil && b[0] != id {
							panic("live slice corrupted")
						}
					}
				}
			}
		}()
	}
	allocWG.Wait()
	stopGC.Store(true)
	gcWG.Wait()
}

var memStatsAllocSink []byte

//go:noinline
func memStatsOneAlloc() {
	memStatsAllocSink = make([]byte, 48)
}

//go:noinline
func memStatsZeroAlloc(p *int) int {
	*p++
	return *p
}

func TestMulticoreReadMemStatsMonotonicityAndAllocsPerRun(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// 1. Concurrent goroutine bursts immediately followed by testing.AllocsPerRun
	// (which shrinks GOMAXPROCS to 1, triggering concurrent worker mcache flush
	// and counter rollback alongside ReadMemStats).
	for iter := range 32 {
		var burstWG sync.WaitGroup
		for w := range 3 {
			burstWG.Add(1)
			go func(id int) {
				defer burstWG.Done()
				var keep [][]byte
				for i := range 64 {
					b := make([]byte, 16+(i&7)*32)
					b[0] = byte(id)
					keep = append(keep, b)
				}
				runtime.KeepAlive(keep)
			}(w)
		}
		burstWG.Wait()

		n := 0
		if got := testing.AllocsPerRun(128, func() { _ = memStatsZeroAlloc(&n) }); got != 0 {
			t.Fatalf("iter %d: zero-alloc AllocsPerRun = %v, want 0", iter, got)
		}
		if got := testing.AllocsPerRun(128, memStatsOneAlloc); got != 1 {
			t.Fatalf("iter %d: one-alloc AllocsPerRun = %v, want 1", iter, got)
		}
	}

	// 2. Concurrent ReadMemStats readers under active small/large allocations,
	// GC cycles, and dynamic GOMAXPROCS transitions must remain strictly
	// monotonic in cumulative counters (zero wraparound/underflow).
	var stop atomic.Bool
	var allocWG, gcWG, readWG sync.WaitGroup
	for w := range 3 {
		allocWG.Add(1)
		go func(id int) {
			defer allocWG.Done()
			for !stop.Load() {
				for i := range 64 {
					b := make([]byte, 16+(i&15)*24)
					b[0] = byte(id)
					if i == 63 {
						big := make([]byte, 65536)
						big[0] = byte(id)
					}
				}
				runtime.Gosched()
			}
		}(w)
	}
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		procs := [4]int{4, 1, 4, 2}
		for step := 0; !stop.Load(); step++ {
			if step%6 == 0 {
				runtime.GC()
			}
			runtime.GOMAXPROCS(procs[step&3])
			runtime.Gosched()
		}
		runtime.GOMAXPROCS(4)
	}()

	var errMsg atomic.Pointer[string]
	recordErr := func(msg string) {
		s := msg
		errMsg.CompareAndSwap(nil, &s)
	}
	for r := range 3 {
		readWG.Add(1)
		go func(rid int) {
			defer readWG.Done()
			var prev runtime.MemStats
			runtime.ReadMemStats(&prev)
			for i := range 1500 {
				var cur runtime.MemStats
				runtime.ReadMemStats(&cur)
				if cur.Mallocs < prev.Mallocs {
					recordErr(fmt.Sprintf("reader %d iter %d: Mallocs regressed %d -> %d", rid, i, prev.Mallocs, cur.Mallocs))
					return
				}
				if cur.TotalAlloc < prev.TotalAlloc {
					recordErr(fmt.Sprintf("reader %d iter %d: TotalAlloc regressed %d -> %d", rid, i, prev.TotalAlloc, cur.TotalAlloc))
					return
				}
				if cur.Frees < prev.Frees {
					recordErr(fmt.Sprintf("reader %d iter %d: Frees regressed %d -> %d", rid, i, prev.Frees, cur.Frees))
					return
				}
				if cur.NumGC < prev.NumGC {
					recordErr(fmt.Sprintf("reader %d iter %d: NumGC regressed %d -> %d", rid, i, prev.NumGC, cur.NumGC))
					return
				}
				if cur.TotalAlloc < cur.Alloc {
					recordErr(fmt.Sprintf("reader %d iter %d: TotalAlloc %d < Alloc %d", rid, i, cur.TotalAlloc, cur.Alloc))
					return
				}
				prev = cur
			}
		}(r)
	}
	readWG.Wait()
	stop.Store(true)
	gcWG.Wait()
	allocWG.Wait()
	if p := errMsg.Load(); p != nil {
		t.Fatal(*p)
	}
}
