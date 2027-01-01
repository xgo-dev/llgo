// Package spinlock provides a tiny non-blocking mutual exclusion lock for
// state shared with C->Go radio callbacks. A vendor callback may run on a
// stackful vendor task with live C frames below it, so it must never take the
// blocking sync.Mutex slow path (which can park the Go goroutine and publish a
// stackless suspend frame). Critical sections using this lock are short and
// never yield; spinning is therefore bounded.
//
// On RV32 targets without the A extension, sync/atomic lowers to compiler-rt
// __atomic_* helpers that mask mstatus.MIE on the local hart. That is safe for
// the single-hart bare-metal scheduler this package runs under; a job running
// on ESP32-S31 core1 must not share a Lock with core 0.
package spinlock

import "sync/atomic"

// Lock is a zero-value-ready test-and-test-and-set spin lock.
type Lock struct {
	state atomic.Uint32
}

// Lock acquires the lock, spinning until it is free.
func (l *Lock) Lock() {
	for l.state.CompareAndSwap(0, 1) == false {
		for l.state.Load() != 0 {
		}
	}
}

// Unlock releases the lock.
func (l *Lock) Unlock() { l.state.Store(0) }
