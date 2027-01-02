//go:build llgo && baremetal && esp32s31

package bluedroid

import (
	"sync/atomic"

	"github.com/xgo-dev/llgo/pkg/esp/internal/vendortask"
)

// coopLock is the OSAL's mutex. The stock sync.Mutex takes the
// runtime goroutine-park slow path under contention; when the waiter is a
// synchronous C->Go OSAL callback, parking publishes a stackless suspend
// frame that the C caller can never resume (observed as a stale suspFrame
// prologue fault in queueRecv). This lock keeps the same mutual exclusion
// contract but waits by stepping the cooperative scheduler or yielding the
// stackful vendor task without ever publishing a suspend frame.
type coopLock struct {
	state atomic.Uint32
}

func (l *coopLock) Lock() {
	for !l.state.CompareAndSwap(0, 1) {
		coopLockWait()
	}
}

func (l *coopLock) TryLock() bool {
	return l.state.CompareAndSwap(0, 1)
}

func (l *coopLock) Unlock() {
	l.state.Store(0)
}

// coopLockWait advances the cooperative scheduler while a lock is contended.
// On a vendor stack it yields through the stackful context; on a synchronous
// C->Go callback it takes a non-suspending scheduler step and falls back to
// a short non-suspending sleep when no runnable goroutine is ready.
func coopLockWait() {
	if vendortask.Active() {
		vendortask.Yield()
		return
	}
	if rtCgoCallbackStep() {
		return
	}
	rtCgoCallbackSleep(50 * 1000)
}
