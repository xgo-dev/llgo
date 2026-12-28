package coro_test

import (
	"iter"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestIterPullProducerBlocksOnSleepAndChan(t *testing.T) {
	t.Run("sleep", func(t *testing.T) {
		next, stop := iter.Pull(func(yield func(int) bool) {
			time.Sleep(5 * time.Millisecond)
			yield(7)
		})
		defer stop()
		v, ok := next()
		if !ok || v != 7 {
			t.Fatalf("next() = (%d, %v), want (7, true)", v, ok)
		}
		v2, ok2 := next()
		if ok2 || v2 != 0 {
			t.Fatalf("second next() = (%d, %v), want (0, false)", v2, ok2)
		}
	})

	t.Run("chan", func(t *testing.T) {
		ch := make(chan int)
		go func() {
			runtime.Gosched()
			ch <- 7
		}()
		next, stop := iter.Pull(func(yield func(int) bool) {
			yield(<-ch)
		})
		defer stop()
		v, ok := next()
		if !ok || v != 7 {
			t.Fatalf("next() = (%d, %v), want (7, true)", v, ok)
		}
	})

	t.Run("single_p_spin_preempt", func(t *testing.T) {
		prev := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(prev)
		var flag atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(20 * time.Millisecond)
			flag.Store(true)
		}()
		next, stop := iter.Pull(func(yield func(int) bool) {
			for !flag.Load() {
			}
			yield(1)
		})
		defer stop()
		v, ok := next()
		<-done
		if !ok || v != 1 {
			t.Fatalf("next() = (%d, %v), want (1, true)", v, ok)
		}
	})
}
