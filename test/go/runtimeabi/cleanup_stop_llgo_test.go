//go:build llgo

package runtimeabi

import (
	"runtime"
	"testing"
	"time"
)

type cleanupStopBox struct{ ID int }

// TestCleanupStopAfterQueued verifies Go's runtime.Cleanup.Stop contract: once
// a cleanup has been queued for execution, Stop must be a no-op and the cleanup
// must still execute exactly once (including when the pending ring buffer head
// is non-zero).
func TestCleanupStopAfterQueued(t *testing.T) {
	// Advance pending queue head with two completed cleanups first so
	// gcFinPendHead > 0 when target is queued.
	warm := make(chan int, 2)
	func() {
		a := &cleanupStopBox{ID: 1}
		b := &cleanupStopBox{ID: 2}
		runtime.AddCleanup(a, func(id int) { warm <- id }, 1)
		runtime.AddCleanup(b, func(id int) { warm <- id }, 2)
	}()
	runtime.GC()
	for i := 0; i < 2; i++ {
		select {
		case <-warm:
		case <-time.After(2 * time.Second):
			t.Fatalf("warmup cleanup %d/2 did not run", i+1)
		}
	}

	// Park the finalizer/cleanup worker on a blocking cleanup so target
	// remains queued in gcFinPendPtr deterministically.
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	func() {
		blocker := &cleanupStopBox{ID: 3}
		runtime.AddCleanup(blocker, func(ch chan struct{}) {
			close(ch)
			<-release
		}, started)
	}()
	runtime.GC()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocker cleanup did not start")
	}

	// Queue target cleanup while worker is parked, then call Stop() AFTER
	// it is already queued; it must still execute exactly once once unblocked.
	ran := 0
	done := make(chan struct{}, 2)
	var c runtime.Cleanup
	func() {
		target := &cleanupStopBox{ID: 4}
		c = runtime.AddCleanup(target, func(ch chan struct{}) {
			ran++
			ch <- struct{}{}
		}, done)
	}()
	runtime.GC()
	c.Stop()
	released = true
	close(release)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("queued cleanup was improperly cancelled by Stop()")
	}
	runtime.GC()
	runtime.Gosched()
	if ran != 1 {
		t.Fatalf("cleanup_stop_after_queue = %d, want 1", ran)
	}
}
