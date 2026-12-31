//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc

package runtime

// Single-hart cooperative scheduling keeps every channel operation inside one
// running G, so channel locks need no memory synchronization and waiting is a
// scheduler park, mirroring chan_sync_wasm.go.

type chanMutex struct{}

func (*chanMutex) init()   {}
func (*chanMutex) Lock()   {}
func (*chanMutex) Unlock() {}

type chanSignal struct {
	waiter SchedulerWaiter
}

// The waiter is captured at park time, not at init time: upstream's chan
// paths may use the zero value without calling init, and park is always
// invoked by the G that is about to suspend itself, so the captured handle
// is the parked G that a later ready() wakes.
func (*chanSignal) init() {}

// The lockfree fast path relies on preemption to resume a parked G between
// the signal and the scheduler run loop; cooperative single-hart scheduling
// has no such preemption, so the fiber backend keeps the plain park/ready
// pair and reports the fast path as unavailable.
func (*chanSignal) initFast()              {}
func (*chanSignal) useFast() bool          { return false }
func (*chanSignal) ensureMutexInit()       {}
func (*chanSignal) resetFast()             {}
func (*chanSignal) parkFast(*uint32, bool) {}
func (*chanSignal) readyFast()             {}
func (*chanSignal) parkIdleFast()          {}
func (s *chanSignal) parkIdle()            { s.waiter = CurrentSchedulerWaiter(); s.waiter.Park() }

func (*chanSignal) lock()   {}
func (*chanSignal) unlock() {}

func (s *chanSignal) park() {
	s.waiter = CurrentSchedulerWaiter()
	s.waiter.Park()
}

func (s *chanSignal) ready() {
	s.waiter.Ready()
}

func (*chanSignal) destroy() {}

// chanBlockForever parks forever for select on nil channels and similar
// dead ends. NewSynctestWaiter returns nil outside a synctest bubble (the
// nil receiver makes Block a no-op), so on this backend the wait itself is
// the scheduler park in CurrentSchedulerWaiter().Park; a wake would only
// come from goready on this G, which no code path issues, hence the fatal.
func chanBlockForever() {
	NewSynctestWaiter().Block()
	CurrentSchedulerWaiter().Park()
	fatal("runtime: permanently parked goroutine was resumed")
}

// SchedulerWaiter is an opaque handle used by runtime primitives that park
// the current G without exposing scheduler-owned state.
type SchedulerWaiter struct {
	gp *g
}

// CurrentSchedulerWaiter returns a handle for the current G.
func CurrentSchedulerWaiter() SchedulerWaiter {
	return SchedulerWaiter{gp: getg()}
}

// Park suspends the waiter until Ready makes it runnable.
func (w SchedulerWaiter) Park() {
	if w.gp == nil || getg() != w.gp {
		fatal("runtime: invalid baremetal scheduler waiter")
		return
	}
	gopark()
}

// Ready makes a previously parked waiter runnable.
func (w SchedulerWaiter) Ready() {
	if w.gp == nil {
		fatal("runtime: ready of invalid baremetal scheduler waiter")
		return
	}
	goready(w.gp)
}
