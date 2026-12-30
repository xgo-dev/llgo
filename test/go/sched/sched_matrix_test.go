package sched_test

import (
	"bytes"
	"fmt"
	"io"
	"iter"
	"net"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMatrixGOMAXPROCSChurnAllSubsystems dynamically churns GOMAXPROCS through
// 4 -> 1 -> 4 -> 2 -> 1 -> 4 while channels/select, timers, loopback TCP,
// LockOSThread, iter.Pull coroutines, runtime.GC, and CPU profiling all run.
func TestMatrixGOMAXPROCSChurnAllSubsystems(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var prof bytes.Buffer
	if err := pprof.StartCPUProfile(&prof); err != nil {
		t.Fatalf("StartCPUProfile: %v", err)
	}
	defer pprof.StopCPUProfile()

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	// 1. Active channels + select.
	chA := make(chan int, 4)
	chB := make(chan int)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			select {
			case chA <- i:
			case chB <- i:
			default:
				runtime.Gosched()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for !stop.Load() {
			select {
			case <-chA:
			case <-chB:
			default:
				runtime.Gosched()
			}
		}
	}()

	// 2. Active timers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		tm := time.NewTimer(time.Millisecond)
		defer tm.Stop()
		for !stop.Load() {
			tm.Reset(time.Millisecond)
			select {
			case <-tm.C:
			default:
				time.Sleep(time.Millisecond)
			}
		}
	}()

	// 3. Netpoll loopback TCP echo.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		srv, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer srv.Close()
		var buf [8]byte
		for {
			n, rerr := srv.Read(buf[:])
			if rerr != nil {
				return
			}
			if _, werr := srv.Write(buf[:n]); werr != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		cli, derr := net.Dial("tcp", ln.Addr().String())
		if derr != nil {
			errCh <- derr
			return
		}
		defer cli.Close()
		var out, in [8]byte
		for i := 0; !stop.Load(); i++ {
			out[0] = byte(i)
			_ = cli.SetDeadline(time.Now().Add(2 * time.Second))
			if _, werr := cli.Write(out[:]); werr != nil {
				if !stop.Load() {
					errCh <- werr
				}
				return
			}
			if _, rerr := io.ReadFull(cli, in[:]); rerr != nil {
				if !stop.Load() {
					errCh <- rerr
				}
				return
			}
			if in[0] != byte(i) {
				errCh <- fmt.Errorf("tcp echo byte mismatch: got %d want %d", in[0], byte(i))
				return
			}
		}
	}()

	// 4. LockOSThread worker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for !stop.Load() {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
	}()

	// 5. iter.Pull coroutine worker.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			seq := func(yield func(int) bool) {
				for i := range 20 {
					if !yield(i) {
						return
					}
				}
			}
			next, stopPull := iter.Pull(seq)
			sum := 0
			for {
				v, ok := next()
				if !ok {
					break
				}
				sum += v
			}
			stopPull()
			if sum != 190 {
				errCh <- fmt.Errorf("iter.Pull sum=%d, want 190", sum)
				return
			}
		}
	}()

	// 6. Concurrent GOMAXPROCS churn + runtime.GC().
	seqProcs := []int{4, 1, 4, 2, 1, 4, 2, 1, 4}
	for i, p := range seqProcs {
		runtime.GOMAXPROCS(p)
		if i%2 == 0 {
			runtime.GC()
		}
		time.Sleep(8 * time.Millisecond)
	}

	stop.Store(true)
	_ = ln.Close()
	waitWGTimeout(t, &wg, 8*time.Second, "GOMAXPROCS churn subsystems")
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
}

// TestMatrixLockOSThreadGoexit verifies that calling runtime.Goexit() from a
// locked goroutine (with defers and nested locks) cleanly retires/detaches the
// locked thread without leaking a P or deadlocking STW/sibling goroutines.
func TestMatrixLockOSThreadGoexit(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)
			const rounds = 12
			var deferRan atomic.Int32
			for range rounds {
				done := make(chan struct{})
				go func() {
					defer func() {
						deferRan.Add(1)
						close(done)
					}()
					runtime.LockOSThread()
					runtime.LockOSThread()
					runtime.Gosched()
					runtime.Goexit()
				}()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatalf("GOMAXPROCS=%d: locked goroutine Goexit hung", procs)
				}
				runtime.GC()
			}
			if got := deferRan.Load(); got != rounds {
				t.Fatalf("deferRan=%d, want %d", got, rounds)
			}
			okCh := make(chan int, 4)
			for i := range 4 {
				go func(v int) { okCh <- v }(i)
			}
			sum := 0
			for range 4 {
				sum += <-okCh
			}
			if sum != 6 {
				t.Fatalf("post-Goexit sum=%d, want 6", sum)
			}
		})
	}
}

// TestMatrixLockOSThreadGoschedGCShrink verifies GOMAXPROCS shrink to 1 while
// locked goroutines actively hold or wait for P across Gosched and runtime.GC.
func TestMatrixLockOSThreadGoschedGCShrink(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var stop atomic.Bool
	var wg sync.WaitGroup
	var ticks [3]atomic.Int64

	for i := range ticks {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			for !stop.Load() {
				ticks[idx].Add(1)
				runtime.Gosched()
			}
		}()
	}

	startWait := time.Now().Add(3 * time.Second)
	for (ticks[0].Load() == 0 || ticks[1].Load() == 0 || ticks[2].Load() == 0) && time.Now().Before(startWait) {
		runtime.Gosched()
	}

	for _, p := range []int{1, 4, 1, 2, 1, 4} {
		runtime.GOMAXPROCS(p)
		runtime.GC()
		before := [3]int64{ticks[0].Load(), ticks[1].Load(), ticks[2].Load()}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if ticks[0].Load() > before[0] && ticks[1].Load() > before[1] && ticks[2].Load() > before[2] {
				break
			}
			time.Sleep(time.Millisecond)
		}
		for i := range ticks {
			if ticks[i].Load() <= before[i] {
				stop.Store(true)
				_ = waitWGBounded(&wg, time.Second)
				t.Fatalf("GOMAXPROCS=%d: locked worker %d made no progress", p, i)
			}
		}
	}

	stop.Store(true)
	waitWGTimeout(t, &wg, 5*time.Second, "locked shrink workers")
}

// TestMatrixIterPullSinglePPreemptGCPanic combines iter.Pull coroutines on
// GOMAXPROCS=1 with a tight non-suspending spinner, runtime.GC(), and
// defer/panic/recover inside both consumer and producer.
func TestMatrixIterPullSinglePPreemptGCPanic(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(origProcs)

	var stop atomic.Bool
	spinWG, _ := startMatrixSpinners(1, &stop)
	defer func() {
		stop.Store(true)
		_ = waitWGBounded(spinWG, 2*time.Second)
	}()

	seq := func(yield func(int) bool) {
		for i := range 16 {
			if i%4 == 0 {
				runtime.GC()
			}
			if !yield(i * i) {
				return
			}
		}
	}
	next, stopPull := iter.Pull(seq)
	got := 0
	count := 0
	for {
		v, ok := next()
		if !ok {
			break
		}
		got += v
		count++
	}
	stopPull()
	if count != 16 || got != 1240 {
		t.Fatalf("iter.Pull count=%d sum=%d, want 16/1240", count, got)
	}

	deferRan := false
	panicSeq := func(yield func(int) bool) {
		defer func() { deferRan = true }()
		if !yield(10) {
			return
		}
		runtime.GC()
		panic("pull-boom")
	}
	next2, stopPull2 := iter.Pull(panicSeq)
	defer stopPull2()
	v, ok := next2()
	if !ok || v != 10 {
		t.Fatalf("first yield got (%d, %v), want (10, true)", v, ok)
	}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = next2()
	}()
	if !deferRan {
		t.Fatal("producer defer did not run on panic")
	}
	if s, ok := recovered.(string); !ok || !strings.Contains(s, "pull-boom") {
		t.Fatalf("recovered=%v, want pull-boom", recovered)
	}

	stop.Store(true)
	waitWGTimeout(t, spinWG, 5*time.Second, "iter.Pull spinner")
}

// TestMatrixChanSelectFanoutAndTimerStorm stresses high-fanout close broadcast,
// multi-way select wakeup fairness, and rapid timer Reset/Stop churn across
// GOMAXPROCS=1, 2, and 4.
func TestMatrixChanSelectFanoutAndTimerStorm(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	for _, procs := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("GOMAXPROCS_%d", procs), func(t *testing.T) {
			runtime.GOMAXPROCS(procs)

			const fanout = 128
			gate := make(chan struct{})
			ready := make(chan struct{}, fanout)
			done := make(chan int, fanout)
			for i := range fanout {
				id := i
				go func() {
					ready <- struct{}{}
					<-gate
					done <- id
				}()
			}
			for range fanout {
				<-ready
			}
			close(gate)
			sum := 0
			for range fanout {
				select {
				case v := <-done:
					sum += v
				case <-time.After(3 * time.Second):
					t.Fatalf("GOMAXPROCS=%d: close broadcast stalled", procs)
				}
			}
			if want := fanout * (fanout - 1) / 2; sum != want {
				t.Fatalf("fanout sum=%d, want %d", sum, want)
			}

			var twg sync.WaitGroup
			for range 8 {
				twg.Add(1)
				go func() {
					defer twg.Done()
					tm := time.NewTimer(time.Hour)
					for k := range 80 {
						tm.Reset(time.Duration(1+k%5) * 100 * time.Microsecond)
						if k%3 == 0 {
							tm.Stop()
						} else {
							select {
							case <-tm.C:
							case <-time.After(2 * time.Second):
								t.Errorf("timer storm stalled at k=%d", k)
								return
							}
						}
					}
					tm.Stop()
				}()
			}
			waitWGTimeout(t, &twg, 5*time.Second, "timer storm")
		})
	}
}

// TestMatrixNumGoroutineConservation spawns, parks, wakes, and exits thousands
// of goroutines and verifies exact runtime.NumGoroutine() conservation.
func TestMatrixNumGoroutineConservation(t *testing.T) {
	for range 20 {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	base := runtime.NumGoroutine()

	const rounds = 20
	const perRound = 100
	for range rounds {
		gate := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(perRound)
		for range perRound {
			go func() {
				defer wg.Done()
				<-gate
			}()
		}
		close(gate)
		wg.Wait()
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() == base {
			return
		}
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("NumGoroutine leaked: got %d, want baseline %d", runtime.NumGoroutine(), base)
}
