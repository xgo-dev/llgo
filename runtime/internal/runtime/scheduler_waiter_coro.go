//go:build llgo && coro && !baremetal && !wasm && (darwin || linux || windows)

package runtime

// SchedulerWaiter keeps the waiting G independent of the M that runs it.
// A release between queue insertion and Park is recorded by readyLocked.
type SchedulerWaiter struct{ gp *g }

func CurrentSchedulerWaiter() SchedulerWaiter { return SchedulerWaiter{gp: getg()} }

func (w SchedulerWaiter) Park() { parkG(w.gp) }

func (w SchedulerWaiter) Ready() { goready(w.gp) }
