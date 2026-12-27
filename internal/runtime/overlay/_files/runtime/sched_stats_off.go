//go:build llgo && !llgo_sched_stats

package runtime

// Zero-cost no-op scheduler telemetry stubs for default builds (without
// -tags=llgo_sched_stats). No counter storage or RTTI types are emitted, and
// rtSchedStatsOn / rtSchedStatsEnabled evaluate to a constant false so guarded
// hooks fold away completely before codegen.

const rtSchedStatsOn = false

//go:nosplit
func rtSchedStatsEnabled() bool {
	return false
}

//go:nosplit
func rtSchedStatIncRunqPutLocal() {}

//go:nosplit
func rtSchedStatIncRunqPutGlobal() {}

//go:nosplit
func rtSchedStatIncRunqSteal() {}

//go:nosplit
func rtSchedStatIncWakeP() {}

//go:nosplit
func rtSchedStatIncParkM() {}

//go:nosplit
func rtSchedStatIncSyscallRetake() {}

//go:nosplit
func rtSchedStatIncSuspend() {}

//go:nosplit
func rtSchedStatIncPark() {}

//go:nosplit
func rtSchedStatIncForcedPreempt() {}

//go:nosplit
func rtSchedStatIncFutexWake() {}

//go:nosplit
func rtSchedStatIncNetpollBreak() {}

//go:nosplit
func rtSchedStatIncWatchdogWake() {}

//go:nosplit
func rtSchedStatsSnapshot() (runqPutLocal, runqPutGlobal, runqSteal, wakeP, parkM, syscallRetake uint64) {
	return 0, 0, 0, 0, 0, 0
}

//go:nosplit
func rtReadSchedStats(suspends, parks, forcedPreemptions, futexWakes, netpollBreaks, watchdogWakes *uint64) {
	if suspends != nil {
		*suspends = 0
	}
	if parks != nil {
		*parks = 0
	}
	if forcedPreemptions != nil {
		*forcedPreemptions = 0
	}
	if futexWakes != nil {
		*futexWakes = 0
	}
	if netpollBreaks != nil {
		*netpollBreaks = 0
	}
	if watchdogWakes != nil {
		*watchdogWakes = 0
	}
}
