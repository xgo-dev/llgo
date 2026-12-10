//go:build llgo && js && wasm && llgo.wasm.workers

package runtime

import (
	"github.com/xgo-dev/llgo/runtime/internal/pollbudget"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
	"github.com/xgo-dev/llgo/runtime/internal/wasmsync"
	"github.com/xgo-dev/llgo/runtime/internal/wasmworkers"
)

// ExerciseWasmRunqueueTransitionForTesting holds this worker's queue from a
// different worker while Gosched transitions the caller to runnable. An
// exhausted budget must not reenter Gosched, and a concurrent GC must stop
// the caller in place until it has actually been inserted into the queue.
func ExerciseWasmRunqueueTransitionForTesting(collect func()) {
	exerciseWasmLockForTesting(&currentWasmWorker().lock, collect, goschedBackend)
}

// WasmSelectPolledTimersForTesting observes timer dispatch on worker zero
// while a select is waiting for its second channel lock.
func WasmSelectPolledTimersForTesting(collect func()) bool {
	a, b := NewChan(0, 0), NewChan(0, 0)
	if a.sortKey() > b.sortKey() {
		a, b = b, a
	}
	polled := false
	exerciseWasmLockForTesting(&b.mutex.mutex, collect, func() {
		hooks := loadWasmEventHooks()
		RegisterWasmTimerHooks(func() {
			polled = true
			hooks.pollTimerEvents()
		}, hooks.timerWait)
		TrySelect(ChanOp{C: a}, ChanOp{C: b})
		RegisterWasmTimerHooks(hooks.pollTimers, hooks.timerWait)
	})
	return polled
}

func exerciseWasmLockForTesting(lock *wasmsync.Mutex, collect, operation func()) {
	gp := getg()
	worker := currentWasmWorker()
	var held uint32
	previous := gp.context.platform.spawnWorker
	gp.context.platform.spawnWorker = worker
	go func() {}() // leave runnable work to trigger the preemptive slow path
	gp.context.platform.spawnWorker = &wasmMultiSched.workers[1]
	go func() {
		lock.Lock(nil)
		atomic.Store(&held, uint32(1))
		wasmworkers.Wake(&held)
		for !lock.Contended() {
			wasmworkers.Wait(&held, 1, 1_000_000)
		}
		// Allow an ordinary contention poll before requesting a GC stop.
		wasmworkers.Wait(&held, 1, 50_000_000)
		collect()
		lock.Unlock()
	}()
	gp.context.platform.spawnWorker = previous
	for atomic.Load(&held) == 0 {
		wasmworkers.Wait(&held, 0, 1_000_000)
	}
	budget := worker.safepointBudget
	worker.safepointBudget = pollbudget.New(1)
	operation()
	worker.safepointBudget = budget
}
