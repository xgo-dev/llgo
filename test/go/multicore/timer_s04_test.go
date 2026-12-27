package multicore_test

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestTimerStopResetNoStaleTick stresses Go 1.23+ stale-fire guarantees on
// time.NewTimer and time.NewTicker under GOMAXPROCS=8: once Stop() or
// Reset(time.Hour) returns, NO stale tick from an earlier firing may ever
// appear on t.C.
func TestTimerStopResetNoStaleTick(t *testing.T) {
	prev := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(prev)

	const workers = 8
	const iters = 400
	var wg sync.WaitGroup
	var errCount atomic.Int64

	// 1. Timer Stop() and Reset(time.Hour) racing with 1us..50us expirations.
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				d := time.Duration(1+((i+id*7)%50)) * time.Microsecond
				tm := time.NewTimer(d)
				// Spin briefly so Stop/Reset frequently races right across pop-and-fire.
				if (i & 1) == 0 {
					for k := 0; k < (i+id)%32; k++ {
						runtime.Gosched()
					}
				}
				if (i & 3) == 0 {
					tm.Stop()
					// After Stop returns, t.C must remain empty even after a brief wait.
					select {
					case <-tm.C:
						errCount.Add(1)
						return
					default:
					}
					runtime.Gosched()
					select {
					case <-tm.C:
						errCount.Add(1)
						return
					default:
					}
				} else {
					tm.Reset(time.Hour)
					select {
					case <-tm.C:
						errCount.Add(1)
						return
					default:
					}
					runtime.Gosched()
					select {
					case <-tm.C:
						errCount.Add(1)
						return
					default:
					}
					tm.Stop()
				}
			}
		}(w)
	}
	wg.Wait()
	if n := errCount.Load(); n != 0 {
		t.Fatalf("observed %d stale ticks after Timer Stop/Reset", n)
	}

	// 2. Ticker Stop() and Reset(time.Hour) racing with 20us periodic ticks.
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters/4; i++ {
				tk := time.NewTicker(time.Duration(20+(id*5)) * time.Microsecond)
				time.Sleep(time.Duration(30+(i%40)) * time.Microsecond)
				if (i & 1) == 0 {
					tk.Stop()
				} else {
					tk.Reset(time.Hour)
					defer tk.Stop()
				}
				select {
				case <-tk.C:
					errCount.Add(1)
					return
				default:
				}
				time.Sleep(50 * time.Microsecond)
				select {
				case <-tk.C:
					errCount.Add(1)
					return
				default:
				}
			}
		}(w)
	}
	wg.Wait()
	if n := errCount.Load(); n != 0 {
		t.Fatalf("observed %d stale ticks after Ticker Stop/Reset", n)
	}
}

// TestTimerReturnSemanticsGo123 verifies Go 1.23+ Stop/Reset return values
// for unread vs already-received expired ticks and dynamic GOMAXPROCS shrink
// safety across retired P heaps.
func TestTimerReturnSemanticsGo123(t *testing.T) {
	prev := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(prev)

	// Expired timer whose tick has NOT been received: Stop drains it and returns true.
	tm1 := time.NewTimer(time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	if !tm1.Stop() {
		t.Fatal("Stop on expired timer with unread tick returned false, want true")
	}
	select {
	case <-tm1.C:
		t.Fatal("unread tick still present after Stop returned")
	default:
	}
	if tm1.Stop() {
		t.Fatal("second Stop returned true, want false")
	}

	// Expired timer whose tick WAS received: Stop returns false.
	tm2 := time.NewTimer(time.Millisecond)
	<-tm2.C
	if tm2.Stop() {
		t.Fatal("Stop after receiving tick returned true, want false")
	}

	// Expired timer whose tick has NOT been received: Reset drains it and returns true.
	tm3 := time.NewTimer(time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	if !tm3.Reset(time.Hour) {
		t.Fatal("Reset on expired timer with unread tick returned false, want true")
	}
	select {
	case <-tm3.C:
		t.Fatal("unread tick still present after Reset(time.Hour) returned")
	default:
	}
	tm3.Stop()

	// Dynamic GOMAXPROCS shrink (8 -> 1 -> 8) must never strand active timers
	// originally inserted on retired Ps.
	const nTimers = 32
	var wg sync.WaitGroup
	timers := make([]*time.Timer, nTimers)
	for i := 0; i < nTimers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			timers[idx] = time.NewTimer(15 * time.Millisecond)
		}(i)
	}
	wg.Wait()

	runtime.GOMAXPROCS(1)
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for i, tm := range timers {
		select {
		case <-tm.C:
		case <-deadline.C:
			t.Fatalf("timer %d stranded after GOMAXPROCS 8 -> 1 shrink", i)
		}
	}
	runtime.GOMAXPROCS(8)

	// Stopped unreachable timer should be cleaned on STW GC (no leak).
	var finalized atomic.Bool
	func() {
		tm := time.NewTimer(time.Hour)
		runtime.SetFinalizer(tm, func(*time.Timer) { finalized.Store(true) })
		tm.Stop()
	}()
	for i := 0; i < 6 && !finalized.Load(); i++ {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if !finalized.Load() {
		t.Fatal("stopped unreachable time.Timer was not collected after runtime.GC()")
	}
}
