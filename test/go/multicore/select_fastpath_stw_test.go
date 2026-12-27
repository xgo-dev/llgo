//go:build darwin || linux

package multicore

import (
	"runtime"
	"sync/atomic"
	"testing"
)

// TestSelectAlwaysReadyLoopNoSTWDeadlock verifies that both pure always-ready
// select loops and mixed channel+select loops (reusing their loop descriptor
// with zero allocations and zero parking) preserve GC safepoints so concurrent
// STW GC completes promptly on multi-M scheduler targets.
func TestSelectAlwaysReadyLoopNoSTWDeadlock(t *testing.T) {
	orig := runtime.GOMAXPROCS(min(2, max(2, runtime.NumCPU())))
	defer runtime.GOMAXPROCS(orig)

	t.Run("PureClosedSelect", func(t *testing.T) {
		c1 := make(chan int)
		c2 := make(chan int)
		close(c1)
		close(c2)

		var started, stop atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			started.Store(true)
			for !stop.Load() {
				select {
				case <-c1:
				case <-c2:
				}
			}
		}()
		for !started.Load() {
			runtime.Gosched()
		}
		for i := 0; i < 10; i++ {
			runtime.GC()
		}
		stop.Store(true)
		<-done
	})

	t.Run("MixedRecvAndClosedSelect", func(t *testing.T) {
		a := make(chan int)
		b := make(chan int)
		close(a)
		close(b)

		var started, stop atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			started.Store(true)
			for !stop.Load() {
				<-a
				select {
				case <-a:
				case <-b:
				}
			}
		}()
		for !started.Load() {
			runtime.Gosched()
		}
		for i := 0; i < 10; i++ {
			runtime.GC()
		}
		stop.Store(true)
		<-done
	})
}
