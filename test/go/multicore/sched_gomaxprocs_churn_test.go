package multicore

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type churnPoolBox struct {
	owner atomic.Int64
	seq   int64
	data  [32]byte
}

func TestSchedGOMAXPROCSChurnMultiSubsystem(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(0)
	defer runtime.GOMAXPROCS(origProcs)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var errMsg atomic.Pointer[string]
	recordErr := func(msg string) {
		s := msg
		errMsg.CompareAndSwap(nil, &s)
	}

	var burstsDone atomic.Int64
	var chanSent, chanRecvd atomic.Int64
	var poolOps atomic.Int64
	var lockOps atomic.Int64
	var gcCycles atomic.Int64

	// Subsystem 1: burst goroutine spawn and join with exact per-burst sum check.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for round := int64(1); ; round++ {
			select {
			case <-stop:
				return
			default:
			}
			const n = 16
			var bwg sync.WaitGroup
			var sum atomic.Int64
			for i := int64(1); i <= n; i++ {
				bwg.Add(1)
				v := round*100 + i
				go func() {
					defer bwg.Done()
					sum.Add(v)
				}()
			}
			bwg.Wait()
			want := int64(n)*round*100 + int64(n*(n+1)/2)
			if got := sum.Load(); got != want {
				recordErr(fmt.Sprintf("burst %d sum mismatch: got %d want %d", round, got, want))
				return
			}
			burstsDone.Add(1)
		}
	}()

	// Subsystem 2: unbuffered + buffered channel ping-pong and select.
	for pair := range 2 {
		wg.Add(1)
		id := pair + 1
		go func() {
			defer wg.Done()
			unbuf := make(chan int64)
			buf := make(chan int64, 4)
			ack := make(chan int64, 4)
			peerStop := make(chan struct{})
			peerDone := make(chan struct{})
			go func() {
				defer close(peerDone)
				for {
					select {
					case v := <-unbuf:
						chanRecvd.Add(v)
						ack <- v
					case v := <-buf:
						chanRecvd.Add(v)
						ack <- v
					case <-peerStop:
						return
					}
				}
			}()
			for step := int64(1); ; step++ {
				select {
				case <-stop:
					close(peerStop)
					<-peerDone
					return
				default:
				}
				v := int64(id)*1000 + (step & 255) + 1
				chanSent.Add(v)
				if step&1 == 0 {
					unbuf <- v
				} else {
					buf <- v
				}
				if got := <-ack; got != v {
					recordErr(fmt.Sprintf("chan pair %d mismatch: got %d want %d", id, got, v))
					close(peerStop)
					<-peerDone
					return
				}
				if step&31 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}

	// Subsystem 3: sync.Pool Get/Put hammering with exclusive ownership sentinel.
	var pools [2]sync.Pool
	for i := range pools {
		pools[i].New = func() any { return &churnPoolBox{} }
	}
	for w := range 4 {
		wg.Add(1)
		id := int64(w + 1)
		go func() {
			defer wg.Done()
			for i := int64(0); ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p := &pools[(int(id)+int(i))%len(pools)]
				box := p.Get().(*churnPoolBox)
				if !box.owner.CompareAndSwap(0, id) {
					recordErr(fmt.Sprintf("sync.Pool aliasing: worker %d saw owner %d", id, box.owner.Load()))
					return
				}
				box.seq = i
				box.data[0] = byte(id ^ i)
				if box.seq != i || box.data[0] != byte(id^i) || !box.owner.CompareAndSwap(id, 0) {
					recordErr(fmt.Sprintf("sync.Pool corruption on worker %d", id))
					return
				}
				p.Put(box)
				poolOps.Add(1)
				if i&31 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}

	// Subsystem 4: LockOSThread enter/park-on-channel/exit under GOMAXPROCS churn.
	for w := range 2 {
		wg.Add(1)
		id := w + 1
		go func() {
			defer wg.Done()
			for step := 1; ; step++ {
				select {
				case <-stop:
					return
				default:
				}
				runtime.LockOSThread()
				req := make(chan int)
				resp := make(chan int)
				go func(val int) {
					v := <-req
					resp <- v + 7
				}(step)
				req <- id*1000 + step
				got := <-resp
				runtime.Gosched()
				runtime.UnlockOSThread()
				if got != id*1000+step+7 {
					recordErr(fmt.Sprintf("LockOSThread worker %d mismatch: got %d", id, got))
					return
				}
				lockOps.Add(1)
			}
		}()
	}

	// Subsystem 5: throttled STW GC cycles concurrent with GOMAXPROCS oscillation.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(4 * time.Millisecond)
		defer ticker.Stop()
		for range 8 {
			b := make([]byte, 512)
			b[0] = 1
			runtime.GC()
			gcCycles.Add(1)
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()

	// Oscillate GOMAXPROCS rapidly across grow/shrink boundaries.
	seq := []int{1, 4, 2, 8, 1, 3, origProcs}
	for cycle := range 4 {
		for idx, target := range seq {
			if target < 1 {
				target = 1
			}
			runtime.GOMAXPROCS(target)
			if (cycle*len(seq)+idx)%3 == 0 {
				runtime.GC()
			}
			runtime.Gosched()
		}
	}

	// Wait briefly for every subsystem to record non-zero activity under churn.
	waitDeadline := time.Now().Add(5 * time.Second)
	for burstsDone.Load() == 0 || chanRecvd.Load() == 0 || poolOps.Load() == 0 || lockOps.Load() == 0 || gcCycles.Load() == 0 {
		if time.Now().After(waitDeadline) {
			break
		}
		runtime.Gosched()
	}

	close(stop)
	waitWGTimeout(t, &wg, 10*time.Second, "GOMAXPROCS multi-subsystem churn workers")

	if p := errMsg.Load(); p != nil {
		t.Fatal(*p)
	}
	if chanSent.Load() != chanRecvd.Load() {
		t.Fatalf("channel conservation mismatch: sent=%d recvd=%d", chanSent.Load(), chanRecvd.Load())
	}
	if burstsDone.Load() == 0 || chanRecvd.Load() == 0 || poolOps.Load() == 0 || lockOps.Load() == 0 || gcCycles.Load() == 0 {
		t.Fatalf("insufficient subsystem activity: bursts=%d chan=%d pool=%d lock=%d gc=%d",
			burstsDone.Load(), chanRecvd.Load(), poolOps.Load(), lockOps.Load(), gcCycles.Load())
	}
}

func TestSchedGOMAXPROCSShrinkDrainsRetiredPs(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(origProcs)

	for round := range 6 {
		runtime.GOMAXPROCS(8)

		const workers = 64
		gate := make(chan struct{})
		var ready atomic.Int32
		var sum atomic.Int64
		var wg sync.WaitGroup

		for i := 1; i <= workers; i++ {
			wg.Add(1)
			id := int64(i)
			go func() {
				defer wg.Done()
				ready.Add(1)
				<-gate
				var acc uint64 = uint64(id)
				for k := range 200 {
					acc ^= acc<<7 ^ uint64(k)
				}
				if acc == 0 {
					sum.Add(0)
				}
				sum.Add(id)
			}()
		}

		// Also park 2 LockOSThread goroutines that will be woken across the shrink.
		lockCh := make(chan int, 2)
		var lockWG sync.WaitGroup
		var lockSum atomic.Int64
		for i := range 2 {
			lockWG.Add(1)
			id := i + 1
			go func() {
				defer lockWG.Done()
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				ready.Add(1)
				v := <-lockCh
				lockSum.Add(int64(v + id))
			}()
		}

		deadline := time.Now().Add(5 * time.Second)
		for ready.Load() < workers+2 {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: waiters did not park (%d/%d)", round, ready.Load(), workers+2)
			}
			runtime.Gosched()
		}

		// Release all waiters and simultaneously shrink 8 -> 4 -> 2 -> 1.
		close(gate)
		lockCh <- 100
		lockCh <- 200
		runtime.GOMAXPROCS(4)
		runtime.Gosched()
		runtime.GOMAXPROCS(2)
		runtime.Gosched()
		runtime.GOMAXPROCS(1)

		waitWGTimeout(t, &wg, 5*time.Second, fmt.Sprintf("round %d shrink-drained workers", round))
		waitWGTimeout(t, &lockWG, 5*time.Second, fmt.Sprintf("round %d shrink-drained LockOSThread workers", round))

		wantSum := int64(workers * (workers + 1) / 2)
		if got := sum.Load(); got != wantSum {
			t.Fatalf("round %d: worker sum=%d want %d", round, got, wantSum)
		}
		if got := lockSum.Load(); got != 303 {
			t.Fatalf("round %d: locked worker sum=%d want 303", round, got)
		}
	}
}
