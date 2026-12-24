package sys

import (
	"sync"
	"sync/atomic"
)

// ForkSTWCoordinator enforces the deadlock-free lock hierarchy proved in
// Formal Verification Group 4 (Proposal 05 §2):
//
//	forkMu (outer) -> stwMu (middle) -> rtMu (inner)
//
// Rules guaranteed structurally:
//  1. BeforeFork acquires forkMu then stwMu (blocking any new GC STW cycle and
//     waiting for any active STW cycle to finish before fork(2)).
//  2. EnterSTW acquires stwMu only (never forkMu), and never waits for STW
//     while holding rtMu.
//  3. AfterForkChild resets mutex state cleanly in the forked child process
//     so subsequent allocations/STW cycles in the child cannot inherit a locked
//     mutex owned by a vanished parent thread.
type ForkSTWCoordinator struct {
	forkMu sync.Mutex
	stwMu  sync.Mutex
	rtMu   sync.Mutex

	inFork atomic.Bool
	inSTW  atomic.Bool
}

// BeforeFork quiesces GC STW cycles prior to fork(2).
func (c *ForkSTWCoordinator) BeforeFork() {
	c.forkMu.Lock()
	c.stwMu.Lock()
	c.inFork.Store(true)
}

// AfterForkParent releases the fork/STW barrier in the parent process.
func (c *ForkSTWCoordinator) AfterForkParent() {
	c.inFork.Store(false)
	c.stwMu.Unlock()
	c.forkMu.Unlock()
}

// AfterForkChild reinitializes lock state in a newly forked single-threaded child.
func (c *ForkSTWCoordinator) AfterForkChild() {
	c.inFork.Store(false)
	c.inSTW.Store(false)
	c.forkMu = sync.Mutex{}
	c.stwMu = sync.Mutex{}
	c.rtMu = sync.Mutex{}
}

// EnterSTW acquires exclusive STW authority (mutually exclusive with BeforeFork).
func (c *ForkSTWCoordinator) EnterSTW() {
	c.stwMu.Lock()
	c.inSTW.Store(true)
}

// ExitSTW releases exclusive STW authority.
func (c *ForkSTWCoordinator) ExitSTW() {
	c.inSTW.Store(false)
	c.stwMu.Unlock()
}

// WithRTLock executes fn under the innermost runtime lock (never allowed to
// call EnterSTW or BeforeFork while held).
func (c *ForkSTWCoordinator) WithRTLock(fn func()) {
	c.rtMu.Lock()
	defer c.rtMu.Unlock()
	fn()
}

// InFork reports whether a fork barrier is currently active.
func (c *ForkSTWCoordinator) InFork() bool { return c.inFork.Load() }

// InSTW reports whether a GC STW cycle is currently active.
func (c *ForkSTWCoordinator) InSTW() bool { return c.inSTW.Load() }
