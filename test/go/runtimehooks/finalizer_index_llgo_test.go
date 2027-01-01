//go:build llgo && go1.24 && !wasm && !baremetal && !nogc

package runtimehooks

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func measureFinInPlaceUpdateOps(n int) (wall, cpu time.Duration) {
	objs := make([]*finIndexBox, n)
	for i := range objs {
		objs[i] = &finIndexBox{id: i}
	}
	fn1 := func(*finIndexBox) {}
	fn2 := func(*finIndexBox) {}

	start := time.Now()
	cpuStart, hasCPU := processCPUTime()
	for i := 0; i < n; i++ {
		runtime.SetFinalizer(objs[i], fn1)
	}
	for i := 0; i < n; i++ {
		runtime.SetFinalizer(objs[i], fn2)
	}
	for i := 0; i < n; i++ {
		runtime.SetFinalizer(objs[i], nil)
	}
	wall = time.Since(start)
	if hasCPU {
		if cpuEnd, ok := processCPUTime(); ok && cpuEnd >= cpuStart {
			cpu = cpuEnd - cpuStart
		} else {
			cpu = wall
		}
	} else {
		cpu = wall
	}
	runtime.KeepAlive(objs)
	return wall, cpu
}

func TestFinalizerHashIndexLLGoInPlaceUpdateAndInteriorBase(t *testing.T) {
	// 1. Direct in-place SetFinalizer overwrite scaling (O(1) hash lookup + update).
	// Measure process CPU time on Unix (falling back to wall time elsewhere) so
	// cgroup CFS throttling under parallel CI load does not distort the 4x ratio
	// while genuine O(N^2) regressions still fail both the ratio and 2s wall cap.
	_, _ = measureFinInPlaceUpdateOps(1024)
	var w10k, w40k, c10k, c40k time.Duration
	var ratio float64
	passed := false
	for attempt := 0; attempt < 3; attempt++ {
		runtime.GC()
		w10k, c10k = measureFinInPlaceUpdateOps(10_000)
		runtime.GC()
		w40k, c40k = measureFinInPlaceUpdateOps(40_000)
		ratio = float64(c40k) / float64(max(c10k, time.Millisecond))
		t.Logf("LLGo in-place SetFinalizer update scaling (attempt %d): N=10k cpu=%v (wall=%v), N=40k cpu=%v (wall=%v), cpuRatio=%.2fx",
			attempt+1, c10k, w10k, c40k, w40k, ratio)
		if w40k <= 2*time.Second && c40k <= 10*c10k+25*time.Millisecond {
			passed = true
			break
		}
	}
	if !passed {
		t.Fatalf("non-linear in-place update scaling: N=10k cpu=%v (wall=%v), N=40k cpu=%v (wall=%v) (cpuRatio=%.2fx)",
			c10k, w10k, c40k, w40k, ratio)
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
