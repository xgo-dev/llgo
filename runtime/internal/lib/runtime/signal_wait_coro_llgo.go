//go:build llgo && coro && !baremetal && !wasm && (darwin || linux || windows)

package runtime

import (
	llruntime "github.com/xgo-dev/llgo/runtime/internal/runtime"
	psync "github.com/xgo-dev/llgo/runtime/internal/sync"
)

// The receiver and Stop can both wait for a pipe acknowledgement. Register
// under the signal lock so an acknowledgement before Park still wakes G.
type signalCond struct{ waiters []llruntime.SchedulerWaiter }

func (*signalCond) init() {}

func (c *signalCond) wait(mu *psync.Mutex) {
	w := llruntime.CurrentSchedulerWaiter()
	c.waiters = append(c.waiters, w)
	mu.Unlock()
	w.Park()
	mu.Lock()
}

func (c *signalCond) broadcast() {
	for i := range c.waiters {
		c.waiters[i].Ready()
		c.waiters[i] = llruntime.SchedulerWaiter{}
	}
	c.waiters = c.waiters[:0]
}

// Stop may resume on a different M, so its barrier cannot own a pthread mutex.
type signalBarrierLock struct{ sema uint32 }

func (l *signalBarrierLock) init()   { l.sema = 1 }
func (l *signalBarrierLock) lock()   { semaAcquire(&l.sema, false) }
func (l *signalBarrierLock) unlock() { semaRelease(&l.sema, false) }
