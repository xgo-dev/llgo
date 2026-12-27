//go:build llgo && !(embedded && sched_none)

package runtime

// rtPreemptStatsBlock holds exact cold-path counters for cooperative loop
// preemption and GC STW preemption signals, padded on both sides to prevent
// false sharing with rtPreemptFlag and neighboring scheduler globals.
type rtPreemptStatsBlock struct {
	_padPre  [64]byte
	arms     uint64
	checks   uint64
	suspends uint64
	polls    uint64
	stws     uint64
	_padPost [64]byte
}

var rtPreemptStats rtPreemptStatsBlock

//go:nosplit
func rtStatIncPreemptArm() {
	rtAtomicXadd64(&rtPreemptStats.arms, 1)
}

//go:nosplit
func rtStatIncPreemptCheck() {
	rtAtomicXadd64(&rtPreemptStats.checks, 1)
}

//go:nosplit
func rtStatIncPreemptSuspend() {
	rtAtomicXadd64(&rtPreemptStats.suspends, 1)
}

//go:nosplit
func rtStatIncPreemptPoll() {
	rtAtomicXadd64(&rtPreemptStats.polls, 1)
}

//go:nosplit
func rtStatIncPreemptSTW() {
	rtAtomicXadd64(&rtPreemptStats.stws, 1)
}

// rtReadPreemptStats snapshots the monotonic preemption counters into any
// non-nil output pointers. Mirrors rtReadCFrameStats so tests can inspect
// exact counts via //go:linkname without allocating or mutating runtime state.
//
//go:nosplit
func rtReadPreemptStats(arms, checks, suspends, polls, stws *uint64) {
	if arms != nil {
		*arms = rtAtomicLoad64(&rtPreemptStats.arms)
	}
	if checks != nil {
		*checks = rtAtomicLoad64(&rtPreemptStats.checks)
	}
	if suspends != nil {
		*suspends = rtAtomicLoad64(&rtPreemptStats.suspends)
	}
	if polls != nil {
		*polls = rtAtomicLoad64(&rtPreemptStats.polls)
	}
	if stws != nil {
		*stws = rtAtomicLoad64(&rtPreemptStats.stws)
	}
}
