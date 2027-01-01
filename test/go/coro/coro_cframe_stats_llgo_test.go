//go:build llgo && !wasm && !baremetal

package coro

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe"
)

//go:linkname readCFrameStats runtime.rtReadCFrameStats
func readCFrameStats(inUse, freeSlots, reused, osBytes *uint64)

func waitCFrameBaselineSettled(baseG int, timeout time.Duration) {
	var buf [32768]byte
	deadline := time.Now().Add(timeout)
	for i := 0; ; i++ {
		if runtime.NumGoroutine() <= baseG {
			n := runtime.Stack(buf[:], true)
			st := string(buf[:n])
			if strings.Count(st, "[running]:") == 1 &&
				!strings.Contains(st, "[runnable]:") &&
				!strings.Contains(st, "[syscall]:") {
				return
			}
		}
		if !time.Now().Before(deadline) {
			return
		}
		if i < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
}

//go:noinline
func runCFrameChurnPass(t *testing.T) {
	t.Helper()
	for range 3 {
		runtime.GOMAXPROCS(4)
		var wg sync.WaitGroup
		var total atomic.Int64
		for w := range 16 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ch := make(chan int, 1)
				done := make(chan int)
				go func() {
					done <- coroDeepScalar(24, 4, ch)
				}()
				for i := range 4 {
					ch <- id + i
					runtime.Gosched()
				}
				total.Add(int64(<-done))
			}(w)
		}
		wg.Wait()
		if total.Load() <= 0 {
			t.Fatal("unexpected zero total")
		}
		runtime.GC()
		runtime.GOMAXPROCS(1)
		runtime.Gosched()
	}
}

func TestCoroUnifiedCFramePoolReuseNoLeak(t *testing.T) {
	origProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(origProcs)

	// Warm up one pass so any caller/test-runner coroutine frames and runtime
	// helper goroutines are already established before taking the baseline.
	baseG := runtime.NumGoroutine()
	runCFrameChurnPass(t)
	waitCFrameBaselineSettled(baseG, 2*time.Second)

	var inUse0, free0, reused0, osBytes0 uint64
	readCFrameStats(&inUse0, &free0, &reused0, &osBytes0)

	runCFrameChurnPass(t)

	var inUse1, free1, reused1, osBytes1 uint64
	deadline := time.Now().Add(2 * time.Second)
	for i := 0; ; i++ {
		readCFrameStats(&inUse1, &free1, &reused1, &osBytes1)
		if (inUse1 <= inUse0 && runtime.NumGoroutine() <= baseG) || !time.Now().Before(deadline) {
			break
		}
		if i < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(time.Millisecond)
		}
	}
	if inUse1 > inUse0 || reused1 <= reused0 {
		t.Fatalf("cframe leak or zero reuse: before(inUse=%d reused=%d) after(inUse=%d freeSlots=%d reused=%d osBytes=%d)",
			inUse0, reused0, inUse1, free1, reused1, osBytes1)
	}
}
