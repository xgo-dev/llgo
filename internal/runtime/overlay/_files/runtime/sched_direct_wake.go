//go:build llgo && !(embedded && sched_none)

package runtime

// Direct-wake completion handshake for non-suspendable (direct-parked) waiters.
//
// When a waiter parks directly on its OS thread (LockOSThread, C->Go callback,
// or stack-pinned mainG), publishing *flag != 0 lets the waiter wake at once
// and call UnlockOSThread or recycle its waiter storage / G. To keep wakeups
// free of data races and stale-G wakeups, the waker:
//   1. Never calls goready(gp) (which inspects non-atomic gp.lockedCount)
//      after publishing the wake value;
//   2. Invokes rtWakeDirectParkedG(gp) directly when multi-M is active;
//   3. Stores doneVal (or sets doneBit) as a final Release store AFTER
//      rtWakeDirectParkedG returns, establishing happens-before with the
//      waiter's post-wake barrier before waiter reuse or UnlockOSThread.

const (
	rtDirectWakeDone      uint32 = 2
	rtDirectWakeSpinLimit        = 32
)

//go:nosplit
func rtWaitDirectWakeDone(flag *uint32, doneVal uint32) {
	for spins := 0; rtAtomicLoad32(flag) != doneVal; spins++ {
		if spins < rtDirectWakeSpinLimit {
			rtProcPause()
		} else {
			osYield()
		}
	}
}

//go:nosplit
func rtWaitDirectWakeBit(flag *uint32, bit uint32) {
	for spins := 0; (rtAtomicLoad32(flag) & bit) == 0; spins++ {
		if spins < rtDirectWakeSpinLimit {
			rtProcPause()
		} else {
			osYield()
		}
	}
}

//go:nosplit
func rtWakeDirectFlag(gp *g, flag *uint32, wakeVal, doneVal uint32) {
	rtAtomicStore32(flag, wakeVal)
	if gp != nil && rtMultiM != 0 {
		rtWakeDirectParkedG(gp)
	}
	rtAtomicStore32(flag, doneVal)
}
