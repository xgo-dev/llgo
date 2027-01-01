//go:build go1.24 && !wasm && !baremetal && !nogc

package runtimehooks

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type finIndexBox struct {
	id   int
	next *finIndexBox
	pad  [24]byte
}

func measureFinIndexOps(n int) (wall, cpu time.Duration) {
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
	for i := 0; i < n; i += 2 {
		runtime.SetFinalizer(objs[i], nil)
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

func measureCleanupIndexOps(n int) (wall, cpu time.Duration) {
	objs := make([]*finIndexBox, n)
	cs := make([]runtime.Cleanup, n)
	for i := range objs {
		objs[i] = &finIndexBox{id: i}
	}
	cb := func(struct{}) {}

	start := time.Now()
	cpuStart, hasCPU := processCPUTime()
	for i := 0; i < n; i++ {
		cs[i] = runtime.AddCleanup(objs[i], cb, struct{}{})
	}
	for i := n - 1; i >= 0; i-- {
		cs[i].Stop()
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

func TestFinalizerHashIndexScaling(t *testing.T) {
	// Warm up table growth and GC spans briefly.
	_, _ = measureFinIndexOps(1024)
	_, _ = measureCleanupIndexOps(1024)

	// Run runtime.GC() before each measurement and measure process CPU time on
	// Unix (wall fallback elsewhere) so cgroup CFS throttling under parallel CI
	// load does not distort the 4x ratio while genuine O(N^2) regressions fail.
	var w10k, w40k, d10k, d40k time.Duration
	var ratio float64
	finPassed := false
	for attempt := 0; attempt < 3; attempt++ {
		runtime.GC()
		w10k, d10k = measureFinIndexOps(10_000)
		runtime.GC()
		w40k, d40k = measureFinIndexOps(40_000)
		ratio = float64(d40k) / float64(max(d10k, time.Millisecond))
		t.Logf("SetFinalizer register+update+clear scaling (attempt %d): N=10k cpu=%v (wall=%v), N=40k cpu=%v (wall=%v), cpuRatio=%.2fx",
			attempt+1, d10k, w10k, d40k, w40k, ratio)
		if w40k <= 2*time.Second && d40k <= 10*d10k+25*time.Millisecond {
			finPassed = true
			break
		}
	}
	if !finPassed {
		if w40k > 2*time.Second {
			t.Fatalf("N=40k finalizer register+update+clear took %v, want < 2s (O(N^2) regression)", w40k)
		}
		// Linear O(N) scaling yields ~4x for 4x N, whereas O(N^2) yields ~16x.
		t.Fatalf("non-linear finalizer scaling: N=10k cpu=%v (wall=%v), N=40k cpu=%v (wall=%v) (cpuRatio=%.2fx, want << 16x)",
			d10k, w10k, d40k, w40k, ratio)
	}

	var cw10k, cw40k, c10k, c40k time.Duration
	var cRatio float64
	cleanupPassed := false
	for attempt := 0; attempt < 3; attempt++ {
		runtime.GC()
		cw10k, c10k = measureCleanupIndexOps(10_000)
		runtime.GC()
		cw40k, c40k = measureCleanupIndexOps(40_000)
		cRatio = float64(c40k) / float64(max(c10k, time.Millisecond))
		t.Logf("AddCleanup+Stop scaling (attempt %d): N=10k cpu=%v (wall=%v), N=40k cpu=%v (wall=%v), cpuRatio=%.2fx",
			attempt+1, c10k, cw10k, c40k, cw40k, cRatio)
		if cw40k <= 2*time.Second && c40k <= 10*c10k+25*time.Millisecond {
			cleanupPassed = true
			break
		}
	}
	if !cleanupPassed {
		if cw40k > 2*time.Second {
			t.Fatalf("N=40k AddCleanup+Stop took %v, want < 2s (O(N^2) regression)", cw40k)
		}
		t.Fatalf("non-linear AddCleanup+Stop scaling: N=10k cpu=%v (wall=%v), N=40k cpu=%v (wall=%v) (cpuRatio=%.2fx, want << 16x)",
			c10k, cw10k, c40k, cw40k, cRatio)
	}
}

func TestFinalizerHashIndex50kTriggerUpdateClear(t *testing.T) {
	const total = 50_000
	var oldFired atomic.Int64
	var replacedFired atomic.Int64
	var clearedFired atomic.Int64

	start := time.Now()
	doneCreate := make(chan struct{})
	go func() {
		defer close(doneCreate)
		objs := make([]*finIndexBox, total)
		for i := range objs {
			objs[i] = &finIndexBox{id: i}
		}
		fnOld := func(b *finIndexBox) {
			if b.id%4 == 3 {
				clearedFired.Add(1)
				return
			}
			oldFired.Add(1)
		}
		fnNew := func(*finIndexBox) {
			replacedFired.Add(1)
		}
		for i := 0; i < total; i++ {
			runtime.SetFinalizer(objs[i], fnOld)
		}
		for i := 0; i < total; i += 2 {
			runtime.SetFinalizer(objs[i], nil)
			runtime.SetFinalizer(objs[i], fnNew)
		}
		for i := 3; i < total; i += 4 {
			runtime.SetFinalizer(objs[i], nil)
		}
		runtime.KeepAlive(objs)
	}()
	<-doneCreate

	const wantReplaced = total / 2
	const wantOld = total / 4
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if replacedFired.Load() == wantReplaced && oldFired.Load() == wantOld {
			break
		}
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	elapsed := time.Since(start)
	t.Logf("50k finalizers (25k replaced, 12.5k original, 12.5k cleared) completed in %v", elapsed)

	if got := clearedFired.Load(); got != 0 {
		t.Fatalf("cleared finalizers ran %d times, want 0", got)
	}
	if got := replacedFired.Load(); got != wantReplaced {
		t.Fatalf("replaced finalizers ran %d times, want %d", got, wantReplaced)
	}
	if got := oldFired.Load(); got != wantOld {
		t.Fatalf("original finalizers ran %d times, want %d", got, wantOld)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("50k finalizer trigger took %v, want <= 3s", elapsed)
	}
}

func TestFinalizerHashIndexChurnAndCleanupCoexistence(t *testing.T) {
	// 1. Repeated insert/delete churn across shrink/grow boundaries for both
	// SetFinalizer and AddCleanup / Cleanup.Stop.
	const churnN = 2048
	for round := 0; round < 4; round++ {
		objs := make([]*finIndexBox, churnN)
		cleanups := make([]runtime.Cleanup, churnN)
		var unexpected atomic.Int64
		for i := 0; i < churnN; i++ {
			objs[i] = &finIndexBox{id: i}
			runtime.SetFinalizer(objs[i], func(*finIndexBox) { unexpected.Add(1) })
			cleanups[i] = runtime.AddCleanup(objs[i], func(struct{}) { unexpected.Add(1) }, struct{}{})
		}
		// Delete odds first, then evens in reverse order to exercise backward-shift
		// deletion across probe chains and table shrinking back to boot storage.
		for i := 1; i < churnN; i += 2 {
			runtime.SetFinalizer(objs[i], nil)
			cleanups[i].Stop()
		}
		for i := churnN - 2; i >= 0; i -= 2 {
			runtime.SetFinalizer(objs[i], nil)
			cleanups[i].Stop()
		}
		runtime.KeepAlive(objs)
		objs = nil
		runtime.GC()
		if got := unexpected.Load(); got != 0 {
			t.Fatalf("round %d: cleared/stopped callbacks ran %d times, want 0", round, got)
		}
	}

	// 2. Coexistence on the same object: clearing SetFinalizer must leave
	// AddCleanup registrations intact, and Cleanup.Stop must leave SetFinalizer
	// and sibling cleanups intact.
	const pairN = 128
	var keptCleanups atomic.Int64
	var stoppedCleanups atomic.Int64
	var clearedFins atomic.Int64
	var keptFins atomic.Int64
	var coCleanups atomic.Int64

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < pairN; i++ {
			a := &finIndexBox{id: i}
			runtime.SetFinalizer(a, func(*finIndexBox) { clearedFins.Add(1) })
			runtime.AddCleanup(a, func(struct{}) { keptCleanups.Add(1) }, struct{}{})
			stopMid := runtime.AddCleanup(a, func(struct{}) { stoppedCleanups.Add(1) }, struct{}{})
			runtime.AddCleanup(a, func(struct{}) { keptCleanups.Add(1) }, struct{}{})
			stopMid.Stop()
			runtime.SetFinalizer(a, nil)
			runtime.KeepAlive(a)

			b := &finIndexBox{id: i}
			runtime.AddCleanup(b, func(struct{}) { coCleanups.Add(1) }, struct{}{})
			stopB := runtime.AddCleanup(b, func(struct{}) { stoppedCleanups.Add(1) }, struct{}{})
			runtime.SetFinalizer(b, func(*finIndexBox) { keptFins.Add(1) })
			stopB.Stop()
			runtime.KeepAlive(b)
		}
	}()
	<-done

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if keptCleanups.Load() == 2*pairN && keptFins.Load() == pairN && coCleanups.Load() == pairN {
			break
		}
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if got := clearedFins.Load(); got != 0 {
		t.Fatalf("cleared SetFinalizer ran %d times, want 0", got)
	}
	if got := stoppedCleanups.Load(); got != 0 {
		t.Fatalf("stopped AddCleanup ran %d times, want 0", got)
	}
	if keptCleanups.Load() != 2*pairN || keptFins.Load() != pairN || coCleanups.Load() != pairN {
		t.Fatalf("coexistence counts = (keptCleanups=%d/%d, keptFins=%d/%d, coCleanups=%d/%d)",
			keptCleanups.Load(), 2*pairN, keptFins.Load(), pairN, coCleanups.Load(), pairN)
	}
}

func TestFinalizerHashIndexResurrectionAndConcurrency(t *testing.T) {
	// 1. Dependency ordering and resurrection: A -> B with B registered before A.
	var mu sync.Mutex
	var resurrected []*finIndexBox
	var bRan atomic.Int64
	const chainN = 64

	doneChain := make(chan struct{})
	go func() {
		defer close(doneChain)
		for i := 0; i < chainN; i++ {
			b := &finIndexBox{id: 1000 + i}
			a := &finIndexBox{id: i, next: b}
			runtime.SetFinalizer(b, func(*finIndexBox) { bRan.Add(1) })
			runtime.SetFinalizer(a, func(p *finIndexBox) {
				mu.Lock()
				resurrected = append(resurrected, p)
				mu.Unlock()
			})
			runtime.KeepAlive(a)
		}
	}()
	<-doneChain

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(resurrected)
		mu.Unlock()
		if n == chainN {
			break
		}
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < 3; i++ {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	if len(resurrected) != chainN {
		mu.Unlock()
		t.Fatalf("resurrected %d/%d parents", len(resurrected), chainN)
	}
	if got := bRan.Load(); got != 0 {
		mu.Unlock()
		t.Fatalf("child finalizer ran %d times while resurrected parent was live", got)
	}
	for _, p := range resurrected {
		if p.next == nil || p.next.id != 1000+p.id {
			mu.Unlock()
			t.Fatalf("resurrected child corrupted for parent %d", p.id)
		}
	}
	resurrected = nil
	mu.Unlock()

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if bRan.Load() == chainN {
			break
		}
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if got := bRan.Load(); got != chainN {
		t.Fatalf("child finalizers ran %d/%d after releasing resurrected parents", got, chainN)
	}

	// 2. Concurrent growth/shrink/update/clear across multiple goroutines + GC.
	const workers = 8
	const perWorker = 1000
	var badRun atomic.Int64
	var wg sync.WaitGroup
	stopGC := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	var workerWG sync.WaitGroup
	for w := 0; w < workers; w++ {
		workerWG.Add(1)
		go func(wid int) {
			defer workerWG.Done()
			objs := make([]*finIndexBox, perWorker)
			cs := make([]runtime.Cleanup, perWorker)
			for i := 0; i < perWorker; i++ {
				objs[i] = &finIndexBox{id: wid*perWorker + i}
				runtime.SetFinalizer(objs[i], func(*finIndexBox) { badRun.Add(1) })
				cs[i] = runtime.AddCleanup(objs[i], func(struct{}) { badRun.Add(1) }, struct{}{})
			}
			for i := 0; i < perWorker; i += 2 {
				runtime.SetFinalizer(objs[i], nil)
				runtime.SetFinalizer(objs[i], func(*finIndexBox) { badRun.Add(1) })
			}
			for i := 0; i < perWorker; i++ {
				runtime.SetFinalizer(objs[i], nil)
				cs[i].Stop()
			}
			runtime.KeepAlive(objs)
		}(w)
	}
	workerWG.Wait()
	close(stopGC)
	wg.Wait()
	runtime.GC()
	if got := badRun.Load(); got != 0 {
		t.Fatalf("concurrent cleared/stopped callbacks ran %d times, want 0", got)
	}
}
