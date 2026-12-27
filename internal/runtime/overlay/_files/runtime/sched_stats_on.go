//go:build llgo && llgo_sched_stats

package runtime

// rtSchedStatsBlock isolates each monotonic scheduler telemetry counter on its
// own 64-byte cache line so concurrent M updates avoid false sharing. Only
// compiled when built with -tags=llgo_sched_stats.
type rtSchedStatsBlock struct {
	_padPre       [64]byte
	runqPutLocal  uint64
	_pad0         [56]byte
	runqPutGlobal uint64
	_pad1         [56]byte
	runqSteal     uint64
	_pad2         [56]byte
	wakeP         uint64
	_pad3         [56]byte
	parkM         uint64
	_pad4         [56]byte
	syscallRetake uint64
	_padPost      [56]byte
}

var rtSchedStats rtSchedStatsBlock

//go:nosplit
func rtSchedStatsEnabled() bool {
	return true
}

//go:nosplit
func rtSchedStatIncRunqPutLocal() {
	rtAtomicXadd64(&rtSchedStats.runqPutLocal, 1)
}

//go:nosplit
func rtSchedStatIncRunqPutGlobal() {
	rtAtomicXadd64(&rtSchedStats.runqPutGlobal, 1)
}

//go:nosplit
func rtSchedStatIncRunqSteal() {
	rtAtomicXadd64(&rtSchedStats.runqSteal, 1)
}

//go:nosplit
func rtSchedStatIncWakeP() {
	rtAtomicXadd64(&rtSchedStats.wakeP, 1)
}

//go:nosplit
func rtSchedStatIncParkM() {
	rtAtomicXadd64(&rtSchedStats.parkM, 1)
}

//go:nosplit
func rtSchedStatIncSyscallRetake() {
	rtAtomicXadd64(&rtSchedStats.syscallRetake, 1)
}

// rtSchedStatsSnapshot reads all monotonic scheduler counters atomically
// without allocating or acquiring locks.
//
//go:nosplit
func rtSchedStatsSnapshot() (runqPutLocal, runqPutGlobal, runqSteal, wakeP, parkM, syscallRetake uint64) {
	return rtAtomicLoad64(&rtSchedStats.runqPutLocal),
		rtAtomicLoad64(&rtSchedStats.runqPutGlobal),
		rtAtomicLoad64(&rtSchedStats.runqSteal),
		rtAtomicLoad64(&rtSchedStats.wakeP),
		rtAtomicLoad64(&rtSchedStats.parkM),
		rtAtomicLoad64(&rtSchedStats.syscallRetake)
}
