//go:build !baremetal && (!wasm || (wasip1 && llgo.wasi_threads)) && (!llgo || !coro || (!darwin && !linux && !windows))

package runtime

func wakeTimerG() { timerSchedulerSignalLocked() }

// A G holding the only P may be about to add a timer. Release the timer
// lock before waiting to reacquire P, then recheck the heap under the lock.
func timerSchedulerSleep(wait int64) {
	if handoffPOnWait {
		entersyscall()
	}
	if wait == 0 {
		timerSchedulerWaitIndefinitely()
	} else {
		timerSchedulerWaitTimed(wait)
	}
	timerSchedulerWait = timerNotWaiting
	if handoffPOnWait {
		timerSchedulerUnlock()
		exitsyscall()
		timerSchedulerLock()
	}
}
