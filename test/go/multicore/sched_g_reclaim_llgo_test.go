//go:build llgo && !wasm && !baremetal && !nogc

package multicore

import (
	"iter"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname schedReadGPoolStats runtime.rtReadGPoolStats
func schedReadGPoolStats(allGLen, freeGCnt *uint64)

type reclaimPayload24 struct {
	a uint64
	b uint64
	p *uint64
}

type reclaimPayload40 struct {
	a [4]uint64
	p *uint64
}

// TestSchedBoundedAllGReclamationAfterBurst verifies that after a 10,000-goroutine
// burst exits and GC runs, rtAllG compacts back to bounded steady-state size
// (rather than permanently staying at peak-G) and reclaims dead g memory.
func TestSchedBoundedAllGReclamationAfterBurst(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	const burst = 10_000
	runtime.GC()
	runtime.GC()

	var msBefore, msPeak, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)
	baseG := runtime.NumGoroutine()

	gate := make(chan struct{})
	var armed atomic.Int64
	var wg sync.WaitGroup
	wg.Add(burst)
	for range burst {
		go func() {
			armed.Add(1)
			<-gate
			wg.Done()
		}()
	}
	waitArmedDeadline(t, &armed, burst, 10*time.Second, "10k burst arm", func() { close(gate) })
	for range 16 {
		runtime.Gosched()
	}

	var peakAllG, peakFreeG uint64
	schedReadGPoolStats(&peakAllG, &peakFreeG)
	runtime.GC()
	runtime.ReadMemStats(&msPeak)

	close(gate)
	wg.Wait()

	// Wait for exiting goroutines to finish rtFinishG before forcing GC.
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; runtime.NumGoroutine() > baseG+4 && time.Now().Before(deadline); i++ {
		if i < 16 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	runtime.GC()
	runtime.GC()

	var afterAllG, afterFreeG uint64
	schedReadGPoolStats(&afterAllG, &afterFreeG)
	runtime.ReadMemStats(&msAfter)

	t.Logf("10k burst reclamation: allG peak=%d -> after=%d (freeG=%d); HeapAlloc before=%d peak=%d after=%d",
		peakAllG, afterAllG, afterFreeG, msBefore.HeapAlloc, msPeak.HeapAlloc, msAfter.HeapAlloc)

	if peakAllG < burst {
		t.Fatalf("expected peak allG >= %d while 10k goroutines parked, got %d", burst, peakAllG)
	}
	// Bounded ceiling: active Gs + <=32*4 per-P cache + <=64 global cache + margin.
	if afterAllG > 320 {
		t.Fatalf("allG stayed bloated after 10k burst exit + GC: got %d, want <= 320", afterAllG)
	}
	if msPeak.HeapAlloc > msBefore.HeapAlloc {
		peakDelta := msPeak.HeapAlloc - msBefore.HeapAlloc
		afterDelta := uint64(0)
		if msAfter.HeapAlloc > msBefore.HeapAlloc {
			afterDelta = msAfter.HeapAlloc - msBefore.HeapAlloc
		}
		if afterDelta*2 > peakDelta {
			t.Fatalf("dead g memory not reclaimed after 10k burst: peakDelta=%dB afterDelta=%dB",
				peakDelta, afterDelta)
		}
	}
}

// TestSchedCompactGWaitOverlapAndGCStress exercises every overlapped inline
// wait mode on compacted runtime.g (channel <=24B inline including pointer
// payload, channel >24B slow path, sync.Mutex semaWaiter, 4-way select
// cachedSelect, and iter.Pull coroutines) concurrently under multi-M GC stress.
func TestSchedCompactGWaitOverlapAndGCStress(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	var mu sync.Mutex
	var shared uint64
	ch24 := make(chan reclaimPayload24)
	ch40 := make(chan reclaimPayload40)
	selA := make(chan uint64)
	selB := make(chan uint64)
	selC := make(chan uint64)
	selD := make(chan uint64)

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

	const workers = 32
	const iters = 40
	var wg sync.WaitGroup

	// 1. 24-byte inline leaf channel payload (with live heap pointer) + mutex sema.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= workers*iters; i++ {
			v := new(uint64)
			*v = i * 3
			ch24 <- reclaimPayload24{a: i, b: i + 7, p: v}
		}
	}()
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= workers*iters; i++ {
			msg := <-ch24
			if msg.a != i || msg.b != i+7 || msg.p == nil || *msg.p != i*3 {
				t.Errorf("ch24 corrupted at %d: %+v", i, msg)
				return
			}
			mu.Lock()
			shared += *msg.p
			mu.Unlock()
		}
	}()

	// 2. 40-byte slow-path channel payload (> inlineLeafBufSize).
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 200; i++ {
			v := new(uint64)
			*v = i * 5
			ch40 <- reclaimPayload40{a: [4]uint64{i, i + 1, i + 2, i + 3}, p: v}
		}
	}()
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 200; i++ {
			msg := <-ch40
			if msg.a[0] != i || msg.a[3] != i+3 || msg.p == nil || *msg.p != i*5 {
				t.Errorf("ch40 corrupted at %d: %+v", i, msg)
				return
			}
		}
	}()

	// 3. Repeated 4-way blocking select reusing cachedSelect in gp.fn.
	wg.Add(2)
	go func() {
		defer wg.Done()
		chs := [4]chan uint64{selA, selB, selC, selD}
		for i := uint64(1); i <= 400; i++ {
			chs[i&3] <- i
		}
	}()
	go func() {
		defer wg.Done()
		var sum uint64
		for range 400 {
			var v uint64
			select {
			case v = <-selA:
			case v = <-selB:
			case v = <-selC:
			case v = <-selD:
			}
			sum += v
		}
		if sum != 400*401/2 {
			t.Errorf("select sum=%d, want %d", sum, 400*401/2)
		}
	}()

	// 4. Short-lived goroutines + iter.Pull coroutines exercising per-P gFree reuse.
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for r := range iters {
				mu.Lock()
				shared += uint64(id + r + 1)
				mu.Unlock()
				next, stop := iter.Pull(func(yield func(int) bool) {
					for k := range 4 {
						if !yield(id*10 + k) {
							return
						}
					}
				})
				for range 4 {
					if _, ok := next(); !ok {
						t.Errorf("iter.Pull ended early")
						break
					}
				}
				stop()
			}
		}(w)
	}

	wg.Wait()
	close(stopGC)
	gcWG.Wait()

	runtime.GC()
	runtime.GC()
	var afterAllG, afterFreeG uint64
	schedReadGPoolStats(&afterAllG, &afterFreeG)
	if afterAllG > 320 {
		t.Fatalf("allG leaked after multi-M stress: got %d, want <= 320", afterAllG)
	}
	if shared == 0 {
		t.Fatal("unexpected zero shared counter")
	}
}
