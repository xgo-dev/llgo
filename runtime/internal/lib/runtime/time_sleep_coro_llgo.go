//go:build llgo && coro && !baremetal && (darwin || linux || windows)

package runtime

import _ "unsafe"

//go:linkname parkTimerG github.com/xgo-dev/llgo/runtime/internal/runtime.parkTimerG
func parkTimerG(deadline int64)

//go:linkname wakeTimerG github.com/xgo-dev/llgo/runtime/internal/runtime.wakeTimerG
func wakeTimerG()

func timerSchedulerSleep(wait int64) {
	// A 20 ms timer may spend 5 ms getting to park. Use the original
	// monotonic deadline so the poller only sleeps for the remaining 15 ms.
	var deadline int64
	if wait != 0 {
		deadline = timerSchedulerWakeAt
	}
	timerSchedulerUnlock()
	parkTimerG(deadline)
	timerSchedulerLock()
	timerSchedulerWait = timerNotWaiting
}
