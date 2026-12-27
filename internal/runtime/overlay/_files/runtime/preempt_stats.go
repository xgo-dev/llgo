//go:build llgo && !(embedded && sched_none)

package runtime

// rtPreemptStatsBlock holds exact cold-path counters for cooperative loop
// preemption and GC STW preemption signals, with each counter isolated on its
// own 64-byte cache line to avoid false sharing with rtPreemptFlag, neighboring
// globals, or concurrent sysmon/GC/mutator updates.
type rtPreemptStatsBlock struct {
	_padPre  [64]byte
	arms     uint64
	_pad0    [56]byte
	checks   uint64
	_pad1    [56]byte
	suspends uint64
	_pad2    [56]byte
	polls    uint64
	_pad3    [56]byte
	stws     uint64
	_padPost [56]byte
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
