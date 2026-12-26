//go:build llgo && llgo_bdwgc && !baremetal && !nogc && !wasm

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
			// An already-running finalizer must not prevent a subsequent GC
			// from completing either.
			runGCWithTimeout(t)
			return
		case <-deadline:
			t.Fatal("no finalizer started")
		default:
			runtime.Gosched()
		}
	}
}

//go:linkname getBDWGCFinalizeOnDemand C.GC_get_finalize_on_demand
func getBDWGCFinalizeOnDemand() int32

//go:linkname setBDWGCFinalizeOnDemand C.GC_set_finalize_on_demand
func setBDWGCFinalizeOnDemand(enabled int32)

//llgo:type C
type collectorFinalizer func(unsafe.Pointer, unsafe.Pointer)

//go:linkname registerCollectorFinalizer C.GC_register_finalizer
func registerCollectorFinalizer(unsafe.Pointer, collectorFinalizer, unsafe.Pointer, *collectorFinalizer, *unsafe.Pointer)

func TestRuntimeCollectorFinalizersWakeWorker(t *testing.T) {
	finalized := make(chan struct{}, 1)
	p := new(concurrentFinalizerValue)
	runtime.SetFinalizer(p, func(*concurrentFinalizerValue) { finalized <- struct{}{} })
	// Retrieve and unregister the real collector callback, then invoke it
	// directly. This isolates waking the worker from conservative root lifetime
	// and collection duration; other tests exercise actual GC discovery.
	var callback collectorFinalizer
	var data unsafe.Pointer
	registerCollectorFinalizer(unsafe.Pointer(p), nil, nil, &callback, &data)
	if callback == nil {
		t.Fatal("SetFinalizer did not register a collector callback")
	}
	callback(unsafe.Pointer(p), data)
	select {
	case <-finalized:
	case <-time.After(3 * time.Second):
		t.Fatal("collector callback did not wake the finalizer worker")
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
			// Unblock workers on early failure; completed sends are buffered.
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
		// Conservative stack/register values can retain a few dead closures.
		// As in the neighboring native finalizer tests, require progress and
		// detect wholesale retention of the completed goroutines' captured
		// function variables.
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
	old := getBDWGCFinalizeOnDemand()
	setBDWGCFinalizeOnDemand(1)
	t.Cleanup(func() {
		setBDWGCFinalizeOnDemand(old)
	})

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

func TestRuntimeGCDrainsBDWGCFinalizersOnDemand(t *testing.T) {
	// BDWGC normally may invoke ready finalizers during a later allocation.
	// On-demand mode makes runtime.GC's explicit drain observable without
	// relying on allocation timing. This setting is process-global, so this
	// test and the neighboring finalizer tests must remain sequential.
	old := getBDWGCFinalizeOnDemand()
	setBDWGCFinalizeOnDemand(1)
	t.Cleanup(func() {
		setBDWGCFinalizeOnDemand(old)
	})

	const n = 32
	finalized := make(chan int32, n)
	created := make(chan struct{})
	go func() {
		makeFinalizerTinyObjects(n, finalized)
		close(created)
	}()
	<-created

	// BDWGC callbacks enqueue work, and the independent worker executes user
	// finalizers. Let both the producer's conservative roots disappear and the
	// worker run; GC completion does not imply finalizer completion.
	deadline := time.After(3 * time.Second)
	for {
		runtime.Gosched()
		runGCWithTimeout(t)
		if len(finalized) > n/2 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("only %d/%d on-demand finalizers completed", len(finalized), n)
		default:
		}
	}
}

func TestRuntimeConcurrentGCFinalizers(t *testing.T) {
	// Keep finalizer discovery inside the concurrent runtime.GC calls below instead
	// of letting an unrelated allocation drain BDWGC's ready queue first.
	old := getBDWGCFinalizeOnDemand()
	setBDWGCFinalizeOnDemand(1)
	t.Cleanup(func() {
		setBDWGCFinalizeOnDemand(old)
	})

	const (
		// Keep the routine regression small. The opt-in high-load variant lives
		// in test/_stress/runtime/finalizer.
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
