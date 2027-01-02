//go:build llgo && !(embedded && gc_nogc)

package runtime

// Soft memory-limit enforcement (GOMEMLIMIT and runtime/debug.SetMemoryLimit),
// IEC byte-count parser, memory-aware idle-span trimming, and leaky-bucket
// anti-thrashing GC CPU limiter (~50% GC CPU ceiling).

const (
	gcMemLimitOff uint64 = ^uint64(0) >> 1 // math.MaxInt64 (limit disabled)

	gcMemLimitMinStepNative       uint64 = 64 << 10  // 64 KiB minimum runway above live heap on native OS
	gcMemLimitMinStepFreestanding uint64 = 8 << 10   // 8 KiB minimum runway on freestanding heaps
	gcMemLimitHeadroomCap         uint64 = 1 << 20   // 1 MiB cap on the 12.5% minimum-headroom floor
	gcMemLimitHeadroomDiv         uint64 = 20        // 5% safety headroom below soft limit
	gcMemLimitIdleFloor           uint64 = 256 << 10 // 256 KiB cap on warm idle-span floor near limit

	// Leaky-bucket anti-thrashing GC CPU limiter constants:
	// Fills 1:1 with GC time and drains 1:1 with mutator time, capping
	// sustained GC CPU around 50% when live memory exceeds GOMEMLIMIT.
	gcLimiterBucketCapNs uint64 = 50_000_000  // 50 ms burst capacity
	gcLimiterMaxDebtNs   uint64 = 250_000_000 // 250 ms debt clamp
	gcLimiterMinWaitNs   uint64 = 1_000_000   // 1 ms minimum deferral window when throttled
	gcLimiterStepInit    uint64 = 256 << 10   // 256 KiB initial deferral step
	gcLimiterStepMax     uint64 = 16 << 20    // 16 MiB maximum deferral step
)

var (
	// gcMemLimit holds the active soft memory limit in bytes (math.MaxInt64
	// when disabled). Accessed strictly through rtAtomicLoad64/rtAtomicStore64
	// and serialized with gcHeapLock for updates.
	gcMemLimit uint64 = gcMemLimitOff

	// Upper heap-byte ceiling on CPU-limiter deferral (min of GOGC goal and
	// 1.5x post-GC live fallback) and whether gcNextTarget is governed by
	// GOMEMLIMIT rather than GOGC (accessed atomically).
	gcLimiterDeferCeiling uint64 = ^uint64(0)
	gcMemoryLimited       uint32

	// Post-sweep live heap bytes recorded at the end of the last completed GC cycle.
	gcMarkedBytes uint64

	// Anti-thrashing GC CPU limiter state.
	// gcLimiterFillNs and gcLimiterLastEndNs are updated strictly under STW
	// or single-M (gcInProgress == 1); gcLimiterDeferStep is guarded by
	// gcHeapLock or STW; gcLimiterActive, gcLimiterNextAllowedNs, and
	// gcLimiterLastCycle are accessed atomically.
	gcLimiterFillNs        uint64
	gcLimiterLastEndNs     int64
	gcLimiterDeferStep     uint64 = gcLimiterStepInit
	gcLimiterActive        uint32
	gcLimiterNextAllowedNs uint64
	gcLimiterLastCycle     uint64
)

// gcParseNonNegInt64 parses a base-10 non-negative int64 matching Go's
// strconv.ParseInt(s, 10, 64) + n >= 0 semantics (accepting "-0" and optional
// leading "+", rejecting negative non-zero values and overflows past MaxInt64).
func gcParseNonNegInt64(s string) (uint64, bool) {
	if len(s) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if s[0] == '-' {
		neg = true
		i = 1
	} else if s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return 0, false
	}
	var v uint64
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if neg && d != 0 {
			return 0, false
		}
		if v > (gcMemLimitOff-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// gcParseByteCount parses a GOMEMLIMIT byte count string matching Go's
// runtime.parseByteCount grammar: ^[0-9]+(([KMGT]i)?B)?$ (with "-0" allowed).
// Returns a non-negative int64 in [0, math.MaxInt64] and true on success.
func gcParseByteCount(s string) (int64, bool) {
	n := len(s)
	if n == 0 {
		return 0, false
	}
	last := s[n-1]
	if last >= '0' && last <= '9' {
		v, ok := gcParseNonNegInt64(s)
		if !ok {
			return 0, false
		}
		return int64(v), true
	}
	if last != 'B' || n < 2 {
		return 0, false
	}
	prev := s[n-2]
	if prev >= '0' && prev <= '9' {
		v, ok := gcParseNonNegInt64(s[:n-1])
		if !ok {
			return 0, false
		}
		return int64(v), true
	}
	if prev != 'i' || n < 4 {
		return 0, false
	}
	var shift uint
	switch s[n-3] {
	case 'K':
		shift = 10
	case 'M':
		shift = 20
	case 'G':
		shift = 30
	case 'T':
		shift = 40
	default:
		return 0, false
	}
	v, ok := gcParseNonNegInt64(s[:n-3])
	if !ok || v > gcMemLimitOff>>shift {
		return 0, false
	}
	return int64(v << shift), true
}

// gcParseInt32 parses a signed base-10 32-bit integer for GOGC env parsing.
func gcParseInt32(s string) (int32, bool) {
	if len(s) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if s[0] == '-' {
		neg = true
		i = 1
	} else if s[0] == '+' {
		i = 1
	}
	if i >= len(s) {
		return 0, false
	}
	maxMag := uint64(1<<31 - 1)
	if neg {
		maxMag = uint64(1 << 31)
	}
	var v uint64
	for ; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (maxMag-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	if neg {
		return int32(-int64(v)), true
	}
	return int32(v), true
}

// gcInitPercentFromEnv initializes GOGC from the process environment.
// Invalid values are ignored (leaving default 100), matching Go's readGOGC.
func gcInitPercentFromEnv(v string) {
	if v == "off" {
		rtSetGCPercent(-1)
		return
	}
	if n, ok := gcParseInt32(v); ok {
		if n < 0 {
			n = -1
		}
		rtSetGCPercent(int64(n))
	}
}

// gcInitMemLimitFromEnv initializes GOMEMLIMIT from the process environment.
// Malformed values abort at startup with exit status 2, matching Go's
// readGOMEMLIMIT behavior.
func gcInitMemLimitFromEnv(v string) {
	if v == "" || v == "off" {
		gcSetInitialMemLimit(gcMemLimitOff)
		return
	}
	n, ok := gcParseByteCount(v)
	if !ok {
		rtFatalWrite("GOMEMLIMIT=")
		rtFatalWrite(v)
		rtFatalWrite("\nfatal error: malformed GOMEMLIMIT; see `go doc runtime/debug.SetMemoryLimit`\n")
		osExit(2)
	}
	gcSetInitialMemLimit(uint64(n))
}

//go:nosplit
func gcSetInitialMemLimit(limit uint64) {
	gcHeapLock.lock()
	rtAtomicStore64(&gcMemLimit, limit)
	gcUpdateTrigger()
	gcHeapLock.unlock()
}

//go:nosplit
func rtGetMemoryLimit() uint64 {
	return rtAtomicLoad64(&gcMemLimit)
}

//go:nosplit
func gcLimiterLastEnabledCycle() uint64 {
	return rtAtomicLoad64(&gcLimiterLastCycle)
}

//go:nosplit
func gcMemLimitMinStep() uint64 {
	if gcIsNativeOS() {
		return gcMemLimitMinStepNative
	}
	return gcMemLimitMinStepFreestanding
}

//go:nosplit
func gcMemLimitHeadroom(goal uint64) uint64 {
	h := goal / gcMemLimitHeadroomDiv
	floor := goal >> 3
	if floor > gcMemLimitHeadroomCap {
		floor = gcMemLimitHeadroomCap
	}
	if h < floor {
		h = floor
	}
	return h
}

// gcIdlePoolBytesLocked returns total OS-mapped bytes currently sitting in the
// small and large idle span recycle pools. Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcIdlePoolBytesLocked() uint64 {
	return uint64(gcIdleSmall4KCount)*uint64(gcSmallSpan4K) +
		uint64(gcIdleSmall16KCount)*uint64(gcSmallSpan16K) +
		uint64(gcIdleSmall64KCount)*uint64(gcSmallSpan64K) +
		gcIdleLargeBytes
}

// gcPendingMappedBytesLocked returns gcOSHeapBytes excluding spans already
// queued onto gcDeadSpans awaiting unlocked osFreePages.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcPendingMappedBytesLocked() uint64 {
	if gcOSHeapBytes >= gcDeadSpanBytes {
		return gcOSHeapBytes - gcDeadSpanBytes
	}
	return 0
}

// gcActiveMappedBytesLocked returns OS-mapped bytes belonging to active
// (non-idle, non-dead) spans, clamped at >= live. Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcActiveMappedBytesLocked(live uint64) uint64 {
	idle := gcIdlePoolBytesLocked()
	active := gcPendingMappedBytesLocked()
	if active >= idle {
		active -= idle
	} else {
		active = live
	}
	if active < live {
		active = live
	}
	return active
}

// gcMemoryLimitGoalLocked computes the live-heap GC trigger threshold derived
// from GOMEMLIMIT. Returns ^uint64(0) when the limit is disabled.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcMemoryLimitGoalLocked(live uint64) uint64 {
	const maxU64 = ^uint64(0)
	limit := rtAtomicLoad64(&gcMemLimit)
	if limit >= gcMemLimitOff {
		return maxU64
	}

	mapped := gcPendingMappedBytesLocked()
	active := gcActiveMappedBytesLocked(live)
	var nonLive uint64
	if active > live {
		nonLive = active - live
	}
	var overage uint64
	if mapped > limit {
		overage = mapped - limit
	}

	minStep := gcMemLimitMinStep()
	var floor uint64
	if live > maxU64-minStep {
		floor = maxU64
	} else {
		floor = live + minStep
	}

	if nonLive >= limit || overage >= limit-nonLive {
		return floor
	}
	goal := limit - (nonLive + overage)
	headroom := gcMemLimitHeadroom(goal)
	if goal > headroom {
		goal -= headroom
	} else {
		goal = 0
	}
	if goal < floor {
		return floor
	}
	return goal
}

// gcApplyMemLimitTriggerLocked combines the GOGC goal and GOMEMLIMIT goal and
// publishes gcNextTarget and gcLimiterDeferCeiling atomically.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcApplyMemLimitTriggerLocked(live, gogcGoal uint64) {
	const maxU64 = ^uint64(0)

	// Bound how far the CPU limiter may defer memory-limit GCs: never exceed
	// gogcGoal, and when GOGC=off (or >50%), cap deferral growth at
	// max(live/2, gcMinTarget()) so a slow GC pause cannot permit unbounded
	// heap growth before the next collection runs.
	fallbackGrowth := live >> 1
	if minT := gcMinTarget(); fallbackGrowth < minT {
		fallbackGrowth = minT
	}
	var ceiling uint64
	if live > maxU64-fallbackGrowth {
		ceiling = maxU64
	} else {
		ceiling = live + fallbackGrowth
	}
	if gogcGoal < ceiling {
		ceiling = gogcGoal
	}
	rtAtomicStore64(&gcLimiterDeferCeiling, ceiling)

	limitGoal := gcMemoryLimitGoalLocked(live)
	if limitGoal < gogcGoal {
		rtAtomicStore32(&gcMemoryLimited, 1)
		rtAtomicStore64(&gcNextTarget, limitGoal)
		return
	}
	rtAtomicStore32(&gcMemoryLimited, 0)
	rtAtomicStore64(&gcNextTarget, gogcGoal)
}

// gcMemLimitIdleCapLocked returns the maximum idle-span bytes permitted so
// total mapped heap stays within limit with headroom, while retaining a small
// warm floor (64 KiB..256 KiB) when live > 0 so steady-state cycles near or
// above the limit do not mmap/munmap a fresh span on every collection.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcMemLimitIdleCapLocked(limit uint64) uint64 {
	if limit >= gcMemLimitOff {
		return ^uint64(0)
	}
	live := rtAtomicLoad64(&gcLiveBytes)
	if live == 0 {
		return 0
	}
	active := gcActiveMappedBytesLocked(live)
	headroom := gcMemLimitHeadroom(limit)
	var capBytes uint64
	if limit > headroom && active < limit-headroom {
		capBytes = limit - headroom - active
	}
	var floor uint64
	if limit >= uint64(gcSmallSpan64K)*2 {
		if active >= limit {
			floor = uint64(gcSmallSpan64K)
		} else {
			floor = headroom >> 2
			if floor > gcMemLimitIdleFloor {
				floor = gcMemLimitIdleFloor
			}
			if floor < uint64(gcSmallSpan64K) {
				floor = uint64(gcSmallSpan64K)
			}
		}
	}
	if capBytes < floor {
		capBytes = floor
	}
	return capBytes
}

// gcMemLimitClampIdleBudgetLocked clamps the sweep idle-span warm budget when
// GOMEMLIMIT is active, overriding the default 4 MiB floor when tight.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcMemLimitClampIdleBudgetLocked(budget uint64) uint64 {
	limit := rtAtomicLoad64(&gcMemLimit)
	if limit >= gcMemLimitOff {
		return budget
	}
	capBytes := gcMemLimitIdleCapLocked(limit)
	if budget > capBytes {
		return capBytes
	}
	return budget
}

// gcMemLimitUnderPressureLocked reports whether pending mapped heap memory is
// close enough to GOMEMLIMIT that idle spans should be scavenged eagerly.
// Caller holds gcHeapLock or STW.
//
//go:nosplit
func gcMemLimitUnderPressureLocked() bool {
	limit := rtAtomicLoad64(&gcMemLimit)
	if limit >= gcMemLimitOff {
		return false
	}
	headroom := gcMemLimitHeadroom(limit)
	if limit <= headroom {
		return true
	}
	return gcPendingMappedBytesLocked() >= limit-headroom
}

//go:nosplit
func gcTrimListToBudgetLocked(head **gcSpan, budget uint64) (uint32, uint64) {
	var keepHead, keepTail *gcSpan
	var kept uint32
	for sp := *head; sp != nil; {
		next := sp.poolNext
		sp.poolNext = nil
		sz := uint64(sp.spanBytes)
		if budget < sz {
			gcQueueDeadSpan(sp)
			sp = next
			continue
		}
		budget -= sz
		if keepTail == nil {
			keepHead = sp
		} else {
			keepTail.poolNext = sp
		}
		keepTail = sp
		kept++
		sp = next
	}
	*head = keepHead
	return kept, budget
}

// gcTrimIdleToBudgetLocked trims idle span pools to budget bytes by queueing
// excess spans onto gcDeadSpans (without issuing OS syscalls).
// Caller holds gcHeapLock.
//
//go:nosplit
func gcTrimIdleToBudgetLocked(budget uint64) {
	if budget == 0 {
		gcDrainIdleSpans()
		return
	}
	gcIdleSmall4KCount, budget = gcTrimListToBudgetLocked(&gcIdleSmall4K, budget)
	gcIdleSmall16KCount, budget = gcTrimListToBudgetLocked(&gcIdleSmall16K, budget)
	gcIdleSmall64KCount, budget = gcTrimListToBudgetLocked(&gcIdleSmall64K, budget)
	mask := gcIdleLargeMask
	var newMask uint64
	var keptBytes uint64
	for mask != 0 {
		b := gcTrailingZeros64(mask) & (gcIdleLargeBuckets - 1)
		mask &^= uint64(1) << uint64(b)
		var kept uint32
		kept, budget = gcTrimListToBudgetLocked(&gcIdleLarge[b], budget)
		if kept > 0 {
			newMask |= uint64(1) << uint64(b)
			keptBytes += uint64(kept) * (uint64(b+1) << gcIdleLargeBucketShift)
		}
	}
	gcIdleLargeMask = newMask
	gcIdleLargeBytes = keptBytes
}

// gcLimiterRecordCycle updates the leaky-bucket GC CPU limiter after one GC
// cycle [startNs, endNs]. Caller holds gcInProgress == 1 (STW or single-M).
//
//go:nosplit
func gcLimiterRecordCycle(startNs, endNs int64, cycle uint64, fromExplicit bool) {
	if startNs <= 0 || endNs <= 0 {
		return
	}
	if endNs < startNs {
		endNs = startNs
	}
	var mutDur uint64
	if gcLimiterLastEndNs > 0 && startNs > gcLimiterLastEndNs {
		mutDur = uint64(startNs - gcLimiterLastEndNs)
	}
	gcLimiterLastEndNs = endNs

	if mutDur >= gcLimiterFillNs {
		gcLimiterFillNs = 0
	} else {
		gcLimiterFillNs -= mutDur
	}

	if fromExplicit || rtAtomicLoad64(&gcMemLimit) >= gcMemLimitOff {
		if gcLimiterFillNs < gcLimiterBucketCapNs {
			rtAtomicStore32(&gcLimiterActive, 0)
			rtAtomicStore64(&gcLimiterNextAllowedNs, 0)
			gcLimiterDeferStep = gcLimiterStepInit
		}
		return
	}

	gcDur := uint64(endNs - startNs)
	maxFill := gcLimiterBucketCapNs + gcLimiterMaxDebtNs
	if gcDur >= maxFill-gcLimiterFillNs {
		gcLimiterFillNs = maxFill
	} else {
		gcLimiterFillNs += gcDur
	}

	if gcLimiterFillNs >= gcLimiterBucketCapNs {
		rtAtomicStore32(&gcLimiterActive, 1)
		rtAtomicStore64(&gcLimiterLastCycle, cycle)
		excess := gcLimiterFillNs - gcLimiterBucketCapNs
		waitNs := gcDur
		if waitNs < gcLimiterMinWaitNs {
			waitNs = gcLimiterMinWaitNs
		}
		waitNs += excess
		nextNs := uint64(endNs)
		if waitNs > gcMemLimitOff-nextNs {
			nextNs = gcMemLimitOff
		} else {
			nextNs += waitNs
		}
		rtAtomicStore64(&gcLimiterNextAllowedNs, nextNs)
		gcLimiterDeferStep = gcLimiterStepInit
		return
	}
	rtAtomicStore32(&gcLimiterActive, 0)
	rtAtomicStore64(&gcLimiterNextAllowedNs, 0)
	gcLimiterDeferStep = gcLimiterStepInit
}

// gcLimiterShouldDefer reports whether a memory-limit-only GC trigger should
// be deferred to preserve the ~50% GC CPU ceiling. When deferring, it advances
// gcNextTarget by an exponentially growing step so TLAB refills remain grouped
// until the mandatory mutator window elapses.
//
//go:nosplit
func gcLimiterShouldDefer(live, add uint64) bool {
	if rtAtomicLoad32(&gcMemoryLimited) == 0 || rtAtomicLoad32(&gcLimiterActive) == 0 {
		return false
	}
	const maxU64 = ^uint64(0)
	var after uint64
	if live > maxU64-add {
		after = maxU64
	} else {
		after = live + add
	}
	ceiling := rtAtomicLoad64(&gcLimiterDeferCeiling)
	if ceiling != maxU64 && after >= ceiling {
		return false
	}
	nextAllowed := int64(rtAtomicLoad64(&gcLimiterNextAllowedNs))
	if nextAllowed <= 0 {
		return false
	}
	now := osNanotime()
	if now <= 0 || now >= nextAllowed {
		return false
	}

	gcHeapLock.lock()
	if rtAtomicLoad32(&gcMemoryLimited) != 0 && rtAtomicLoad32(&gcLimiterActive) != 0 {
		step := gcLimiterDeferStep
		if step < gcLimiterStepInit {
			step = gcLimiterStepInit
		}
		var bumped uint64
		if after > maxU64-step {
			bumped = maxU64
		} else {
			bumped = after + step
		}
		ceil := rtAtomicLoad64(&gcLimiterDeferCeiling)
		if ceil != maxU64 && bumped > ceil {
			bumped = ceil
		}
		if bumped > rtAtomicLoad64(&gcNextTarget) {
			rtAtomicStore64(&gcNextTarget, bumped)
		}
		if step < gcLimiterStepMax {
			nextStep := step << 1
			if nextStep > gcLimiterStepMax {
				nextStep = gcLimiterStepMax
			}
			gcLimiterDeferStep = nextStep
		}
	}
	gcHeapLock.unlock()
	return true
}

// rtSetMemoryLimit implements runtime/debug.SetMemoryLimit.
// Negative inputs return the current limit unchanged; non-negative inputs
// update the limit atomically, detach excess idle spans under gcHeapLock
// (releasing their OS pages via gcFreeDetachedSpansUnlocked strictly outside
// gcHeapLock), recompute GC pacing, and when lowered while not CPU-limited,
// nudge GC if remaining footprint still exceeds the new limit.
//
//go:nosplit
func rtSetMemoryLimit(in int64) int64 {
	if in < 0 {
		return int64(rtAtomicLoad64(&gcMemLimit))
	}
	newLim := uint64(in)
	if newLim < rtAtomicLoad64(&gcMemLimit) && gcHasPendingSweepWork() {
		gcSweepAllRemainingSTW()
	}
	gcHeapLock.lock()
	prev := int64(rtAtomicLoad64(&gcMemLimit))
	if newLim == uint64(prev) {
		gcHeapLock.unlock()
		return prev
	}
	lowered := newLim < uint64(prev)
	rtAtomicStore64(&gcMemLimit, newLim)
	if newLim >= gcMemLimitOff {
		rtAtomicStore32(&gcLimiterActive, 0)
	}
	rtAtomicStore64(&gcLimiterNextAllowedNs, 0)
	gcLimiterDeferStep = gcLimiterStepInit

	var deadList *gcSpan
	needGC := false
	if newLim < gcMemLimitOff && lowered {
		if gcShouldTrimIdleSpans() && rtAtomicLoad32(&gcPhase) == gcPhaseOff && gcPendingMappedBytesLocked() > newLim {
			idleCap := gcMemLimitIdleCapLocked(newLim)
			if gcIdlePoolBytesLocked() > idleCap {
				gcTrimIdleToBudgetLocked(idleCap)
				deadList = gcDetachDeadSpansLocked()
			}
		}
		live := rtAtomicLoad64(&gcLiveBytes)
		if rtAtomicLoad32(&gcLimiterActive) == 0 && (live > newLim || gcPendingMappedBytesLocked() > newLim) {
			needGC = true
		}
	}
	gcUpdateTrigger()
	gcHeapLock.unlock()

	if deadList != nil {
		gcFreeDetachedSpansUnlocked(deadList)
	}
	if needGC && rtAtomicLoadRelaxed32(&gcInProgress) == 0 && rtAtomicLoad32(&gcPhase) == gcPhaseOff && rtAtomicLoadRelaxed32(&gcConcState) == gcConcIdle {
		if mp := gTLS.m; mp == nil || mp.locks == 0 {
			gcCollect()
		}
	}
	return prev
}

//go:nosplit
func gcEffectivePercent() int64 {
	if !gcPercentSet {
		if !gcIsNativeOS() {
			// Bounded bare-metal heaps are often only a few tens of KiB and
			// cannot grow to GOGC's default 2x live target; collect at a
			// smaller growth step so dead spans are reclaimed before the
			// bump window is exhausted.
			return 10
		}
		return 100
	}
	return gcPercentVal
}

//go:nosplit
func gcMinTarget() uint64 {
	if gcIsNativeOS() {
		return gcMinTargetNative
	}
	// On a bounded bare-metal window a flat 64 KiB floor is a large fraction of
	// the entire heap, so collection starts only after garbage has already
	// pinned most spans. Pace the floor to the window instead.
	if gcHeapCapacity != 0 {
		if floor := uint64(gcHeapCapacity) / 4; floor < gcMinTargetFreestanding {
			return floor
		}
	}
	return gcMinTargetFreestanding
}

//go:linkname debugSetGCPercent runtime/debug.setGCPercent
//go:nosplit
func debugSetGCPercent(in int32) int32 {
	return int32(rtSetGCPercent(int64(in)))
}

//go:nosplit
func rtSetGCPercent(pct int64) int64 {
	gcHeapLock.lock()
	prev := gcEffectivePercent()
	gcPercentVal = pct
	gcPercentSet = true
	gcUpdateTrigger()
	gcHeapLock.unlock()
	if pct < 0 && rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
		if mp := gTLS.m; mp == nil || mp.locks == 0 {
			seq := rtAtomicLoadSeq32(&gcConcCycleSeq)
			if rtAtomicLoadSeq32(&gcConcState) != gcConcIdle {
				rtInvokeDriveConcCycleHook(mp, seq)
			}
		}
	}
	return prev
}

//go:nosplit
func rtReadGCExtraStats(osBytes, liveSpans, freedSpans, nextTarget *uint64) {
	gcHeapLock.lock()
	if osBytes != nil {
		*osBytes = gcOSHeapBytes
	}
	if liveSpans != nil {
		*liveSpans = gcLiveSpans
	}
	if freedSpans != nil {
		*freedSpans = gcFreedSpans
	}
	if nextTarget != nil {
		*nextTarget = rtAtomicLoad64(&gcNextTarget)
	}
	gcHeapLock.unlock()
}
