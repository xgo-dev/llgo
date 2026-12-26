//go:build llgo && !llgo_bdwgc && !baremetal && !nogc && !wasm

package gotest

import (
	"runtime"
	"sync"
	"testing"
	"time"
	"unsafe"
)

type concurrentFinalizerValue struct {
	value int
	pad   [64]byte
}

func TestRuntimeBlockedFinalizerDoesNotBlockGC(t *testing.T) {
	entered := make(chan struct{}, 32)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	created := make(chan struct{})
	go func() {
		for i := range 32 {
			p := &concurrentFinalizerValue{value: i}
			runtime.SetFinalizer(p, func(*concurrentFinalizerValue) {
				entered <- struct{}{}
				<-release
			})
		}
		close(created)
	}()
	<-created
	deadline := time.After(3 * time.Second)
	for {
		runGCWithTimeout(t)
		select {
		case <-entered:
			runGCWithTimeout(t)
			return
		case <-deadline:
			t.Fatal("no finalizer started")
		default:
			runtime.Gosched()
		}
	}
}

//go:noinline
func finalizableClosure(value int, finalized chan<- int) func() int {
	fn := func() int { return value }
	runtime.SetFinalizer(&fn, func(fn *func() int) { finalized <- (*fn)() })
	return func() int { return fn() }
}

func TestRuntimeGoroutineClosureFinalizers(t *testing.T) {
	const n = 32
	entered := make(chan struct{}, n)
	completed := make(chan int, n)
	finalized := make(chan int, n)
	release := make(chan struct{})
	released := false
	t.Cleanup(func() {
		if !released {
			close(release)
		}
	})
	go func() {
		for i := range n {
			fn := finalizableClosure(i, finalized)
			go func() {
				entered <- struct{}{}
				<-release
				completed <- fn()
			}()
		}
	}()
	for range n {
		<-entered
	}
	for range 3 {
		runGCWithTimeout(t)
	}
	if got := len(finalized); got != 0 {
		t.Fatalf("finalized %d function variables still captured by live goroutines", got)
	}
	close(release)
	released = true
	seen := make([]bool, n)
	for range n {
		value := <-completed
		if value < 0 || value >= n || seen[value] {
			t.Fatalf("invalid closure result %d", value)
		}
		seen[value] = true
	}
	clear(seen)
	count := 0
	deadline := time.After(3 * time.Second)
	for count <= n/2 {
		runGCWithTimeout(t)
		for {
			select {
			case value := <-finalized:
				if value < 0 || value >= n || seen[value] {
					t.Fatalf("invalid or duplicate finalized closure %d", value)
				}
				seen[value] = true
				count++
			default:
				goto drained
			}
		}
	drained:
		if count > n/2 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("only %d/%d completed goroutine closures were finalized", count, n)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestRuntimeAddCleanupStop(t *testing.T) {
	const n = 32
	stopped := make(chan int32, n)
	active := make(chan int32, n)
	activeHandles := make(chan runtime.Cleanup, n)
	created := make(chan struct{})
	go func() {
		for i := range int32(n) {
			stoppedObject := new([64]byte)
			cleanup := runtime.AddCleanup(stoppedObject, func(value int32) {
				stopped <- value
			}, i)
			cleanup.Stop()
			cleanup.Stop()
			runtime.KeepAlive(stoppedObject)

			activeObject := new([64]byte)
			activeHandles <- runtime.AddCleanup(activeObject, func(value int32) {
				active <- value
			}, i)
		}
		close(created)
	}()
	<-created

	deadline := time.After(3 * time.Second)
	for len(active) <= n/2 {
		runtime.Gosched()
		runGCWithTimeout(t)
		select {
		case <-deadline:
			t.Fatalf("only %d/%d active cleanups ran", len(active), n)
		default:
		}
	}
	for range n {
		(<-activeHandles).Stop()
	}
	for range 3 {
		runGCWithTimeout(t)
	}
	if got := len(stopped); got != 0 {
		t.Fatalf("%d stopped cleanups ran", got)
	}
}

func TestRuntimeConcurrentGCFinalizers(t *testing.T) {
	const (
		objects = 32
		workers = 4
	)
	finalized := make(chan int, objects)
	registered := make(chan struct{})
	go func() {
		for i := range objects {
			p := &concurrentFinalizerValue{value: i}
			runtime.SetFinalizer(p, func(p *concurrentFinalizerValue) {
				finalized <- p.value
			})
		}
		close(registered)
	}()
	<-registered

	seen := make(map[int]bool)
	deadline := time.After(3 * time.Second)
	for len(seen) <= objects/2 {
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				runtime.GC()
			}()
		}
		wg.Wait()

		for {
			select {
			case value := <-finalized:
				if value < 0 || value >= objects {
					t.Fatalf("finalizer got %d, want [0,%d)", value, objects)
				}
				if seen[value] {
					t.Fatalf("finalizer got duplicate value %d", value)
				}
				seen[value] = true
			default:
				goto drained
			}
		}
	drained:
		if len(seen) > objects/2 {
			return
		}
		runtime.Gosched()
		select {
		case <-deadline:
			t.Fatalf("only %d/%d concurrent finalizers ran", len(seen), objects)
		default:
		}
	}
}

type interiorAlignedHolder struct {
	head  [64]byte
	inner [37]byte
	tail  [64]byte
}

func TestRuntimeInteriorFinalizerAndCleanup(t *testing.T) {
	for _, asInterface := range []bool{false, true} {
		done := make(chan uintptr, 1)
		wantCh := make(chan uintptr, 1)
		created := make(chan struct{})
		mode := asInterface
		go func() {
			defer close(created)
			h := &interiorAlignedHolder{}
			h.inner[0] = 93
			p := &h.inner
			// Invert pointer bits when passing addresses out of the producer so
			// conservative stack scanning on the waiting test goroutine cannot
			// retain h via the expected uintptr value.
			if mode {
				runtime.SetFinalizer(p, func(v any) {
					q := v.(*[37]byte)
					if q[0] != 93 {
						done <- 0
						return
					}
					done <- ^uintptr(unsafe.Pointer(q))
				})
			} else {
				runtime.SetFinalizer(p, func(q *[37]byte) {
					if q[0] != 93 {
						done <- 0
						return
					}
					done <- ^uintptr(unsafe.Pointer(q))
				})
			}
			wantCh <- ^uintptr(unsafe.Pointer(p))
		}()
		want := <-wantCh
		<-created
		deadline := time.After(3 * time.Second)
		for {
			runGCWithTimeout(t)
			select {
			case got := <-done:
				if got != want {
					t.Fatalf("asInterface=%v interior finalizer pointer = %#x, want %#x", mode, ^got, ^want)
				}
				goto nextMode
			case <-deadline:
				t.Fatalf("asInterface=%v interior finalizer did not run", mode)
			default:
				runtime.Gosched()
				time.Sleep(2 * time.Millisecond)
			}
		}
	nextMode:
	}

	cleanupDone := make(chan int, 1)
	created := make(chan struct{})
	go func() {
		defer close(created)
		h := &interiorAlignedHolder{}
		runtime.AddCleanup(&h.inner, func(v int) { cleanupDone <- v }, 93)
	}()
	<-created
	deadline := time.After(3 * time.Second)
	for {
		runGCWithTimeout(t)
		select {
		case got := <-cleanupDone:
			if got != 93 {
				t.Fatalf("interior cleanup arg = %d, want 93", got)
			}
			return
		case <-deadline:
			t.Fatal("interior cleanup did not run")
		default:
			runtime.Gosched()
			time.Sleep(2 * time.Millisecond)
		}
	}
}
