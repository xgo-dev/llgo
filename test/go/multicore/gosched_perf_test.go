package multicore

import (
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func runGoschedSolo(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runtime.Gosched()
	}
	b.StopTimer()
}

func BenchmarkGoschedSolo_P1(b *testing.B) { runGoschedSolo(b, 1) }
func BenchmarkGoschedSolo_P4(b *testing.B) { runGoschedSolo(b, 4) }

//go:noinline
func gosched2GWorker(turn, stop *atomic.Uint64, done chan uint64) {
	var hops uint64
	for stop.Load() == 0 {
		if turn.Load() == 1 {
			hops++
			turn.Store(0)
		}
		runtime.Gosched()
	}
	done <- hops
}

func runGosched2G(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	var turn, stop atomic.Uint64
	done := make(chan uint64, 1)
	go gosched2GWorker(&turn, &stop, done)

	// Warm up until the peer goroutine completes at least one turn.
	for range 8 {
		turn.Store(1)
		for turn.Load() != 0 {
			runtime.Gosched()
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		turn.Store(1)
		for turn.Load() != 0 {
			runtime.Gosched()
		}
	}
	b.StopTimer()
	stop.Store(1)
	schedBenchSink.Add(<-done)
}

func BenchmarkGosched2G_P1(b *testing.B) { runGosched2G(b, 1) }
func BenchmarkGosched2G_P4(b *testing.B) { runGosched2G(b, 4) }

//go:noinline
func goschedRingWorker(id, n uint64, turn, stop *atomic.Uint64, wg *sync.WaitGroup) {
	defer wg.Done()
	var hops uint64
	for stop.Load() == 0 {
		if turn.Load() == id {
			hops++
			next := id + 1
			if next == n {
				next = 0
			}
			turn.Store(next)
		}
		runtime.Gosched()
	}
	schedBenchSink.Add(hops)
}

func runGoschedRing8(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	const n = 8
	var turn, stop atomic.Uint64
	var wg sync.WaitGroup
	for id := uint64(1); id < n; id++ {
		wg.Add(1)
		go goschedRingWorker(id, n, &turn, &stop, &wg)
	}
	for range 4 {
		turn.Store(1)
		for turn.Load() != 0 {
			runtime.Gosched()
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		turn.Store(1)
		for turn.Load() != 0 {
			runtime.Gosched()
		}
	}
	b.StopTimer()
	stop.Store(1)
	wg.Wait()
}

func BenchmarkGoschedRing8_P1(b *testing.B) { runGoschedRing8(b, 1) }
func BenchmarkGoschedRing8_P4(b *testing.B) { runGoschedRing8(b, 4) }

//go:noinline
func outerWrapGoschedPeer(depth int, turn, stop *atomic.Uint64) uint64 {
	if depth > 0 {
		return outerWrapGoschedPeer(depth-1, turn, stop) + 1
	}
	var hops uint64
	for stop.Load() == 0 {
		if turn.Load() == 1 {
			hops++
			turn.Store(0)
		}
		runtime.Gosched()
	}
	return hops
}

//go:noinline
func outerWrapGoschedDriver(depth int, turn *atomic.Uint64, n int) uint64 {
	if depth > 0 {
		return outerWrapGoschedDriver(depth-1, turn, n) + 1
	}
	var acc uint64
	for i := 0; i < n; i++ {
		turn.Store(1)
		for turn.Load() != 0 {
			runtime.Gosched()
		}
		acc++
	}
	return acc
}

func runGoschedDeep128(b *testing.B, procs int) {
	defer withGOMAXPROCS(procs)()
	var turn, stop atomic.Uint64
	done := make(chan uint64, 1)
	go func() {
		done <- outerWrapGoschedPeer(128, &turn, &stop)
	}()

	// Warm up both 128-deep stacks.
	_ = outerWrapGoschedDriver(128, &turn, 8)

	b.ReportAllocs()
	b.ResetTimer()
	acc := outerWrapGoschedDriver(128, &turn, b.N)
	b.StopTimer()
	stop.Store(1)
	schedBenchSink.Add(acc + <-done)
}

func BenchmarkGoschedDeep128_P1(b *testing.B) { runGoschedDeep128(b, 1) }
func BenchmarkGoschedDeep128_P4(b *testing.B) { runGoschedDeep128(b, 4) }

func BenchmarkPingPong_P1(b *testing.B) { runSchedPingPong(b, 1) }
func BenchmarkPingPong_P4(b *testing.B) { runSchedPingPong(b, 4) }

// TestGoschedSoloTimerWake verifies that the solo Gosched fast path still
// delivers due timers promptly on both P=1 and P=4 without starvation.
func TestGoschedSoloTimerWake(t *testing.T) {
	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("P%d", procs), func(t *testing.T) {
			defer withGOMAXPROCS(procs)()
			var fired atomic.Bool
			tm := time.AfterFunc(3*time.Millisecond, func() {
				fired.Store(true)
			})
			defer tm.Stop()

			deadline := time.Now().Add(3 * time.Second)
			for !fired.Load() {
				if time.Now().After(deadline) {
					t.Fatalf("P=%d: AfterFunc timer starved during solo Gosched loop", procs)
				}
				runtime.Gosched()
			}
		})
	}
}

// TestGoschedSoloNetpollWake verifies that a solo goroutine calling Gosched in
// a tight loop does not starve a TCP netpoll-blocked peer on P=1 or P=4.
func TestGoschedSoloNetpollWake(t *testing.T) {
	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("P%d", procs), func(t *testing.T) {
			defer withGOMAXPROCS(procs)()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.Listen: %v", err)
			}
			defer ln.Close()

			var serverRead atomic.Bool
			var acceptErr atomic.Value
			go func() {
				c, aerr := ln.Accept()
				if aerr != nil {
					acceptErr.Store(aerr)
					return
				}
				defer c.Close()
				var buf [4]byte
				if _, rerr := c.Read(buf[:]); rerr == nil {
					serverRead.Store(true)
				}
			}()

			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatalf("net.Dial: %v", err)
			}
			defer conn.Close()
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Fatalf("Write: %v", err)
			}

			deadline := time.Now().Add(3 * time.Second)
			for !serverRead.Load() {
				if v := acceptErr.Load(); v != nil {
					t.Fatalf("Accept: %v", v)
				}
				if time.Now().After(deadline) {
					t.Fatalf("P=%d: TCP netpoll reader starved during Gosched loop", procs)
				}
				runtime.Gosched()
			}
		})
	}
}

// TestGoschedStealFromBusyPeerP verifies that a goroutine calling Gosched on an
// otherwise empty P periodically checks sibling active Ps and steals runnable
// work queued on a busy peer P.
func TestGoschedStealFromBusyPeerP(t *testing.T) {
	defer withGOMAXPROCS(2)()

	var stopBusy, childRan atomic.Bool
	busyEntered := make(chan struct{})
	busyDone := make(chan struct{})

	go func() {
		defer close(busyDone)
		close(busyEntered)
		go func() {
			childRan.Store(true)
		}()
		var sink uint64
		for !stopBusy.Load() {
			sink += 1
		}
		schedBenchSink.Add(sink)
	}()

	<-busyEntered
	deadline := time.Now().Add(3 * time.Second)
	for !childRan.Load() {
		if time.Now().After(deadline) {
			stopBusy.Store(true)
			<-busyDone
			t.Fatal("child goroutine queued on busy peer P was starved during Gosched loop")
		}
		runtime.Gosched()
	}
	stopBusy.Store(true)
	<-busyDone
}

// TestGoschedLockOSThread verifies that LockOSThread goroutines yield cleanly
// without deadlocking peers on both P=1 and P=4.
func TestGoschedLockOSThread(t *testing.T) {
	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("P%d", procs), func(t *testing.T) {
			defer withGOMAXPROCS(procs)()
			var peerSteps atomic.Uint64
			var stop atomic.Bool
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				for !stop.Load() {
					peerSteps.Add(1)
					runtime.Gosched()
				}
			}()

			lockedDone := make(chan struct{})
			go func() {
				defer close(lockedDone)
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				for range 64 {
					runtime.Gosched()
				}
			}()

			deadline := time.Now().Add(3 * time.Second)
			for peerSteps.Load() < 32 {
				if time.Now().After(deadline) {
					stop.Store(true)
					t.Fatalf("P=%d: peer goroutine made only %d steps while locked goroutine yielded", procs, peerSteps.Load())
				}
				runtime.Gosched()
			}
			<-lockedDone
			stop.Store(true)
			<-peerDone
		})
	}
}

// TestGoschedGOMAXPROCSShrinkAndGC exercises chained Gosched yields concurrently
// with GOMAXPROCS shrink/grow transitions and STW GC cycles.
func TestGoschedGOMAXPROCSShrinkAndGC(t *testing.T) {
	defer withGOMAXPROCS(4)()

	var stop atomic.Bool
	var wg sync.WaitGroup
	var total atomic.Uint64

	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local uint64
			for !stop.Load() {
				local++
				runtime.Gosched()
			}
			total.Add(local)
		}()
	}

	for iter := range 6 {
		if iter%2 == 0 {
			runtime.GOMAXPROCS(1)
		} else {
			runtime.GOMAXPROCS(4)
		}
		runtime.GC()
		for range 16 {
			runtime.Gosched()
		}
	}
	runtime.GOMAXPROCS(4)
	stop.Store(true)
	wg.Wait()
	if total.Load() == 0 {
		t.Fatal("yielding goroutines made zero progress across GOMAXPROCS/GC churn")
	}
}

//go:noinline
func deepGoschedPanicFrame(depth int, turn *atomic.Uint64) (res string) {
	if depth == 64 {
		defer func() {
			if r := recover(); r != nil {
				res = fmt.Sprint(r)
			}
		}()
	}
	if depth > 0 {
		return deepGoschedPanicFrame(depth-1, turn)
	}
	for range 4 {
		turn.Add(1)
		runtime.Gosched()
	}
	panic("deep-gosched-recovered")
}

//go:noinline
func deepGoschedGoexitFrame(depth int, deferCount *atomic.Int32) {
	if depth%32 == 0 {
		defer func() {
			deferCount.Add(1)
		}()
	}
	if depth > 0 {
		deepGoschedGoexitFrame(depth-1, deferCount)
		return
	}
	runtime.Gosched()
	runtime.Goexit()
}

// TestGoschedDeep128PanicRecoverGoexitStack verifies that EH catch/unwind,
// Goexit defer unwinding, and runtime.Stack(buf, true) remain exact across
// 128-deep chained Gosched hops on both P=1 and P=4.
func TestGoschedDeep128PanicRecoverGoexitStack(t *testing.T) {
	for _, procs := range []int{1, 4} {
		t.Run(fmt.Sprintf("P%d", procs), func(t *testing.T) {
			defer withGOMAXPROCS(procs)()
			var turn atomic.Uint64

			// 1. Panic + recover across 128-deep Gosched chain with a yielding peer.
			var stopPeer atomic.Bool
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				for !stopPeer.Load() {
					runtime.Gosched()
				}
			}()
			got := deepGoschedPanicFrame(128, &turn)
			if got != "deep-gosched-recovered" {
				stopPeer.Store(true)
				<-peerDone
				t.Fatalf("P=%d: recovered=%q, want deep-gosched-recovered", procs, got)
			}

			// 2. Goexit from 128-deep Gosched chain runs every defer along the stack.
			var deferCount atomic.Int32
			exitDone := make(chan struct{})
			go func() {
				defer close(exitDone)
				deepGoschedGoexitFrame(128, &deferCount)
			}()
			<-exitDone
			// depths 128, 96, 64, 32, 0 -> 5 defers.
			if deferCount.Load() != 5 {
				stopPeer.Store(true)
				<-peerDone
				t.Fatalf("P=%d: Goexit deferCount=%d, want 5", procs, deferCount.Load())
			}

			// 3. runtime.Stack(all=true) succeeds while peers yield in Gosched.
			buf := make([]byte, 64*1024)
			n := runtime.Stack(buf, true)
			stopPeer.Store(true)
			<-peerDone
			if n == 0 || !strings.Contains(string(buf[:n]), "TestGoschedDeep128PanicRecoverGoexitStack") {
				t.Fatalf("P=%d: runtime.Stack(all=true) missing caller frame (n=%d)", procs, n)
			}
		})
	}
}
