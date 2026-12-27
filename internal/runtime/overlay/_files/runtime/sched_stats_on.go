//go:build llgo && llgo_sched_stats

package runtime

// rtSchedStatsBlock isolates each monotonic scheduler telemetry counter on its
// own 64-byte cache line so concurrent M updates avoid false sharing. Only
// compiled when built with -tags=llgo_sched_stats.
const rtSchedStatsOn = true

type rtSchedStatsBlock struct {
	_padPre           [64]byte
	runqPutLocal      uint64
	_pad0             [56]byte
	runqPutGlobal     uint64
	_pad1             [56]byte
	runqSteal         uint64
	_pad2             [56]byte
	wakeP             uint64
	_pad3             [56]byte
	parkM             uint64
	_pad4             [56]byte
	syscallRetake     uint64
	_pad5             [56]byte
	suspends          uint64
	_pad6             [56]byte
	parks             uint64
	_pad7             [56]byte
	forcedPreemptions uint64
	_pad8             [56]byte
	futexWakes        uint64
	_pad9             [56]byte
	netpollBreaks     uint64
	_pad10            [56]byte
	watchdogWakes     uint64
	_padPost          [56]byte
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

//go:nosplit
func rtSchedStatIncSuspend() {
	rtAtomicXadd64(&rtSchedStats.suspends, 1)
}

//go:nosplit
func rtSchedStatIncPark() {
	rtAtomicXadd64(&rtSchedStats.parks, 1)
}

//go:nosplit
func rtSchedStatIncForcedPreempt() {
	rtAtomicXadd64(&rtSchedStats.forcedPreemptions, 1)
}

//go:nosplit
func rtSchedStatIncFutexWake() {
	rtAtomicXadd64(&rtSchedStats.futexWakes, 1)
}

//go:nosplit
func rtSchedStatIncNetpollBreak() {
	rtAtomicXadd64(&rtSchedStats.netpollBreaks, 1)
}

//go:nosplit
func rtSchedStatIncWatchdogWake() {
	rtAtomicXadd64(&rtSchedStats.watchdogWakes, 1)
}

// rtSchedStatsSnapshot reads the runqueue/M scheduler counters atomically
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

// rtReadSchedStats snapshots exact Layer-2 scheduler counters into any non-nil
// output pointers without allocating or acquiring locks.
//
//go:nosplit
func rtReadSchedStats(suspends, parks, forcedPreemptions, futexWakes, netpollBreaks, watchdogWakes *uint64) {
	if suspends != nil {
		*suspends = rtAtomicLoad64(&rtSchedStats.suspends)
	}
	if parks != nil {
		*parks = rtAtomicLoad64(&rtSchedStats.parks)
	}
	if forcedPreemptions != nil {
		*forcedPreemptions = rtAtomicLoad64(&rtSchedStats.forcedPreemptions)
	}
	if futexWakes != nil {
		*futexWakes = rtAtomicLoad64(&rtSchedStats.futexWakes)
	}
	if netpollBreaks != nil {
		*netpollBreaks = rtAtomicLoad64(&rtSchedStats.netpollBreaks)
	}
	if watchdogWakes != nil {
		*watchdogWakes = rtAtomicLoad64(&rtSchedStats.watchdogWakes)
	}
}
