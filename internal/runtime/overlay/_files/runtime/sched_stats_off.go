//go:build llgo && !llgo_sched_stats

package runtime

// Zero-cost no-op scheduler telemetry stubs for default builds (without
// -tags=llgo_sched_stats). No counter storage or RTTI types are emitted, and
// rtSchedStatsEnabled evaluates to a constant false so guarded hooks fold away
// completely under optimization.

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
func rtSchedStatsSnapshot() (runqPutLocal, runqPutGlobal, runqSteal, wakeP, parkM, syscallRetake uint64) {
	return 0, 0, 0, 0, 0, 0
}
