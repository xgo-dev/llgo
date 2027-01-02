//go:build esp32s31 || esp32s3

package pm

import "time"

// idleHookDeps are the runtime services the idle light-sleep hook drives.
type idleHookDeps struct {
	ready       func() bool
	slowClockHz func() uint32
	park        func(time.Duration) (uint64, error)
	addClock    func(uint32)
	ticksPerUs  func() uint32
	account     func(ticks uint64, hz uint32)
}

// s31IdleLightSleep is the shared idle light-sleep hook: the scheduler passes
// the wait to the earliest deadline in microseconds, this sleeps on the LP
// timer and steps the runtime clock by the elapsed LP time. It returns 1 after
// a completed sleep and 0 to fall back to the board's idle wait: a PMU
// rejection, a missing slow clock, or a veto (NoLightSleep, a core-1 job in
// flight). The hook runs on the idle path with interrupts masked, so it must
// not allocate.
func s31IdleLightSleep(us uint32, d idleHookDeps) int32 {
	if !d.ready() {
		return 0
	}
	hz := d.slowClockHz()
	if hz == 0 {
		return 0
	}
	ticks, err := d.park(time.Duration(us) * time.Microsecond)
	if err != nil {
		return 0
	}
	// Advance the clock before anything that can still fail: the sleep
	// already happened, so its elapsed time must reach the runtime clock.
	d.addClock(sleepTicksToClockTicks(ticks, hz, d.ticksPerUs()))
	d.account(ticks, hz)
	return 1
}

// s31AccountIdleSleep updates the automatic light-sleep counters under pmMu.
func s31AccountIdleSleep(ticks uint64, hz uint32) {
	pmMu.Lock()
	lightSleeps++
	lightSleepMs += ticks * 1000 / uint64(hz)
	pmMu.Unlock()
}
