//go:build llgo && go1.24 && !wasm && !baremetal && !nogc

package runtimehooks

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func measureFinInPlaceUpdateOps(n int) time.Duration {
	objs := make([]*finIndexBox, n)
	for i := range objs {
		objs[i] = &finIndexBox{id: i}
	}
	fn1 := func(*finIndexBox) {}
	fn2 := func(*finIndexBox) {}

	start := time.Now()
	for i := 0; i < n; i++ {
		runtime.SetFinalizer(objs[i], fn1)
	}
	for i := 0; i < n; i++ {
		runtime.SetFinalizer(objs[i], fn2)
	}
	for i := 0; i < n; i++ {
		runtime.SetFinalizer(objs[i], nil)
	}
	dur := time.Since(start)
	runtime.KeepAlive(objs)
	return dur
}

func TestFinalizerHashIndexLLGoInPlaceUpdateAndInteriorBase(t *testing.T) {
	// 1. Direct in-place SetFinalizer overwrite scaling (O(1) hash lookup + update).
	// Retry up to 3 samples so a single transient host preemption or GC pause on
	// a busy CI runner does not flake while genuine O(N^2) regressions still fail.
	_ = measureFinInPlaceUpdateOps(1024)
	var d10k, d40k time.Duration
	var ratio float64
	passed := false
	for attempt := 0; attempt < 3; attempt++ {
		runtime.GC()
		d10k = measureFinInPlaceUpdateOps(10_000)
		runtime.GC()
		d40k = measureFinInPlaceUpdateOps(40_000)
		ratio = float64(d40k) / float64(max(d10k, time.Millisecond))
		t.Logf("LLGo in-place SetFinalizer update scaling (attempt %d): N=10k %v, N=40k %v, ratio=%.2fx", attempt+1, d10k, d40k, ratio)
		if d40k <= 2*time.Second && d40k <= 10*d10k+25*time.Millisecond {
			passed = true
			break
		}
	}
	if !passed {
		t.Fatalf("non-linear in-place update scaling: N=10k=%v, N=40k=%v (ratio=%.2fx)", d10k, d40k, ratio)
	}

	// 2. Direct in-place replacement runs only the replacement callback, and
	// interior pointers resolve to the same canonical objBase in gcFinObjIdx.
	const n = 256
	var oldRan atomic.Int64
	var newRan atomic.Int64
	var clearedRan atomic.Int64

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < n; i++ {
			a := &finIndexBox{id: i}
			runtime.SetFinalizer(a, func(*finIndexBox) { oldRan.Add(1) })
			runtime.SetFinalizer(a, func(*finIndexBox) { newRan.Add(1) })
			runtime.KeepAlive(a)

			b := &finIndexBox{id: i}
			runtime.SetFinalizer(&b.pad[4], func(*byte) { clearedRan.Add(1) })
			runtime.SetFinalizer(b, func(*finIndexBox) { clearedRan.Add(1) })
			runtime.SetFinalizer(&b.pad[16], nil)
			runtime.KeepAlive(b)
		}
	}()
	<-done

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if newRan.Load() == n {
			break
		}
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if got := oldRan.Load(); got != 0 {
		t.Fatalf("overwritten finalizer ran %d times, want 0", got)
	}
	if got := clearedRan.Load(); got != 0 {
		t.Fatalf("interior-pointer cleared finalizer ran %d times, want 0", got)
	}
	if got := newRan.Load(); got != n {
		t.Fatalf("in-place replaced finalizer ran %d/%d times", got, n)
	}
}
