//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Processor count controls (NumCPU, GOMAXPROCS) and lock-free per-P sync.Pool
// pinning (rtSyncProcPin / rtSyncProcUnpin) coordinated with live GOMAXPROCS
// shrinks and foreign C thread borrowers.

//go:noinline
//go:nosplit
func rtNumCPUSlow() int {
	n := osNumCPU()
	if n < 1 {
		n = 1
	}
	rtAtomicStore32(&rtNumCPUVal, uint32(n))
	return n
}

//go:nosplit
func rtNumCPU() int {
	if n := int(rtAtomicLoadRelaxed32(&rtNumCPUVal)); n > 0 {
		return n
	}
	return rtNumCPUSlow()
}

func NumCPU() int {
	return rtNumCPU()
}

const (
	rtPoolPinSlowBit     int32 = 1 << 30
	rtPoolPinBorrowerBit int32 = 1 << 29
	rtPoolPinPIDMask     int32 = (1 << 29) - 1
)

// rtPoolFastLine isolates the read-mostly procPin fast-path gate and cached
// GOMAXPROCS limit onto a dedicated 128-byte cache line so hot multi-core
// sync.Pool.Get/Put calls never false-share against sched_m.go's frequently
// mutated scheduler bitmasks (rtRunningPMask, rtWorkerPark, rtSpinningMs).
type rtPoolFastLine struct {
	_padPre  [16]uint64 // 128B leading isolation + 8B alignment so slowFlag/maxProcs share one 8B word
	slowFlag uint32     // >0 while GOMAXPROCS shrink or non-owner borrower is active
	maxProcs uint32     // Read-mostly mirror of rtMaxProcsVal (0 until synced)
	_padPost [120]byte
}

var (
	rtPoolFast      rtPoolFastLine
	rtPoolSlowPins  uint32         // Active slow-path pin count (scanned by GOMAXPROCS shrink & GC)
	rtProcsUpdating uint32         // Serializes concurrent GOMAXPROCS(n >= 1) updates (STW-safe)
	rtPoolBorrow    [rtMaxP]uint32 // Per-P exclusive borrow locks for slow-path callers (0=free, 1=held)
)

//go:noinline
//go:nosplit
func rtWaitProcPinsDrain() {
	selfFastPID := int32(-1)
	var selfSlow uint32
	if mp := gTLS.m; mp != nil && mp.poolPinDepth > 0 {
		if (mp.poolPinP & rtPoolPinSlowBit) != 0 {
			selfSlow = 1
		} else {
			selfFastPID = mp.poolPinP
		}
	}
	for {
		busy := rtAtomicLoadSeq32(&rtPoolSlowPins) > selfSlow
		if !busy {
			hi := int32(rtAtomicLoadSeq32(&rtHighWaterP))
			if hi < 1 {
				hi = 1
			} else if hi > rtMaxP {
				hi = rtMaxP
			}
			for i := int32(0); i < hi; i++ {
				if i == selfFastPID {
					continue
				}
				if rtAtomicLoadSeq32(&rtAllP[i].poolPinned) != 0 {
					busy = true
					break
				}
			}
		}
		if !busy {
			return
		}
		gcSTWCheck()
		osYield()
	}
}

// rtHasAnyProcPin reports whether any M currently holds an active sync.Pool
// procPin. Called only from gcCollectImpl (single-M or during STW after
// gcStopTheWorld's fence), eliminating per-pin global RMW contention.
//
//go:nosplit
func rtHasAnyProcPin() bool {
	if mp := gTLS.m; mp != nil && mp.poolPinDepth > 0 {
		return true
	}
	if rtAtomicLoad32(&rtPoolSlowPins) != 0 {
		return true
	}
	hi := rtAtomicLoad32(&rtHighWaterP)
	if hi < 1 {
		hi = 1
	} else if hi > rtMaxP {
		hi = rtMaxP
	}
	for i := uint32(0); i < hi; i++ {
		if rtAtomicLoad32(&rtAllP[i].poolPinned) != 0 {
			return true
		}
	}
	return false
}

func GOMAXPROCS(n int) int {
	rtInitMainThread()
	if n < 1 {
		prev := int(rtAtomicLoad32(&rtMaxProcsVal))
		if prev < 1 {
			def := rtNumCPU()
			if def > rtMaxP {
				def = rtMaxP
			}
			if rtAtomicCas32(&rtMaxProcsVal, 0, uint32(def)) {
				rtAtomicCas32(&rtPoolFast.maxProcs, 0, uint32(def))
				return def
			}
			prev = int(rtAtomicLoad32(&rtMaxProcsVal))
		}
		return prev
	}
	if n > rtMaxP {
		n = rtMaxP
	}

	// Coordinate shrinks using a two-step protocol so rtProcsUpdating is NEVER
	// held across rtWaitProcPinsDrain(). That guarantees a pinned M calling a
	// non-shrinking GOMAXPROCS(n >= cur) cannot deadlock behind a shrinker
	// waiting for its pin to drain.
	var prev int
	drained := false
	for {
		cur := int(rtAtomicLoad32(&rtMaxProcsVal))
		if cur < 1 {
			def := rtNumCPU()
			if def > rtMaxP {
				def = rtMaxP
			}
			if rtAtomicCas32(&rtMaxProcsVal, 0, uint32(def)) {
				rtAtomicCas32(&rtPoolFast.maxProcs, 0, uint32(def))
				cur = def
			} else {
				cur = int(rtAtomicLoad32(&rtMaxProcsVal))
			}
		}
		if n < cur && !drained {
			// Step 1: block new pins (both fast-path owners and slow-path
			// borrowers) and drain all in-flight pins outside rtProcsUpdating.
			rtAtomicXadd32(&rtProcsShrinking, 1)
			rtAtomicXadd32(&rtPoolFast.slowFlag, 1)
			rtWaitProcPinsDrain()
			drained = true
		}
		for !rtAtomicCas32(&rtProcsUpdating, 0, 1) {
			gcSTWCheck()
			osYield()
		}
		prev = int(rtAtomicLoad32(&rtMaxProcsVal))
		if prev < 1 {
			prev = rtNumCPU()
			if prev > rtMaxP {
				prev = rtMaxP
			}
		}
		if n < prev && !drained {
			// A concurrent grow raised rtMaxProcsVal above n before we
			// entered Step 2; release and perform the Step 1 pin drain.
			rtAtomicStore32(&rtProcsUpdating, 0)
			continue
		}
		rtAtomicStoreSeq32(&rtMaxProcsVal, uint32(n))
		rtAtomicStoreSeq32(&rtPoolFast.maxProcs, uint32(n))
		rtAtomicStore32(&rtProcsUpdating, 0)
		if drained {
			rtAtomicXadd32(&rtPoolFast.slowFlag, -1)
			rtAtomicXadd32(&rtProcsShrinking, -1)
		}
		break
	}
	if n > 1 && rtLiveGoroutines() > 1 {
		rtEnableMultiM()
	}
	rtOnSetGOMAXPROCS(prev, n)
	return prev
}

func SetDefaultGOMAXPROCS() {
	n := rtNumCPU()
	if n > rtMaxP {
		n = rtMaxP
	}
	GOMAXPROCS(n)
}

// rtOnSetGOMAXPROCS drains any idle Ps retired by a GOMAXPROCS shrink and
// wakes workers so active Ms holding retired Ps migrate cleanly.
//
//go:nosplit
func rtOnSetGOMAXPROCS(prev, n int) {
	if rtMultiM == 0 {
		return
	}
	drained := false
	if n < prev {
		hi := int32(prev)
		if hi > rtMaxP {
			hi = rtMaxP
		}
		for i := int32(n); i < hi; i++ {
			bit := uint64(1) << uint32(i)
			for {
				old := rtAtomicLoad64(&rtRunningPMask)
				if (old & bit) != 0 {
					// Active M currently owns rtAllP[i]; it will drain on next loop check.
					break
				}
				if rtAtomicCas64(&rtRunningPMask, old, old|bit) {
					pp := &rtAllP[i]
					if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
						rtAtomicStore32(&pp.directHandoffs, 0)
					}
					for {
						stranded := pRunqGet(pp)
						if stranded == nil {
							break
						}
						globRunqPush(stranded)
						drained = true
					}
					rtAtomicAnd64(&rtActivePMask, ^bit)
					rtAtomicAnd64(&rtRunningPMask, ^bit)
					break
				}
			}
		}
	}
	if drained || (n > prev && (rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 || rtAnyPNonEmpty())) {
		rtWakeP()
	}
	rtWakeAllWorkers()
	if n == 1 {
		rtWakeMainM()
	}
}

func rtInitProcsFromEnv(envs []string) {
	rtInitMainThread()
	const prefix = "GOMAXPROCS="
	for i := 0; i < len(envs); i++ {
		s := envs[i]
		if len(s) <= len(prefix) {
			continue
		}
		match := true
		for j := 0; j < len(prefix); j++ {
			if s[j] != prefix[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		val := 0
		valid := true
		for j := len(prefix); j < len(s); j++ {
			c := s[j]
			if c < '0' || c > '9' {
				valid = false
				break
			}
			if val < 1000000 {
				val = val*10 + int(c-'0')
			}
		}
		if valid && val >= 1 {
			if val > rtMaxP {
				val = rtMaxP
			}
			rtAtomicStore32(&rtMaxProcsVal, uint32(val))
			rtAtomicStore32(&rtPoolFast.maxProcs, uint32(val))
		}
	}
}

// rtSyncProcPin pins the calling M to an active P index strictly in
// [0, GOMAXPROCS(0)) and coordinates with dynamic GOMAXPROCS shrinks and
// foreign/overflow slow-path callers without global atomic RMW contention.
//
// Unified fast path (M owning pp = mp.p with pp.id < GOMAXPROCS):
//   - Always publishes pp.poolPinned = 1 (StoreSeq32 on pp's owner-private
//     128B cache line) BEFORE reading rtPoolFast.slowFlag (LoadSeq32, RCsc
//     Dekker pair) and rtPoolFast.maxProcs on one cold read-only line.
//   - Using the same Dekker handshake even before rtMultiM flips to 1 ensures
//     a foreign C callback activating multi-M via gcExtEnableMultiM cannot
//     collide with gMainM on processor 0.
//   - Zero global RMWs, zero per-P CAS.
//
//go:nosplit
func rtSyncProcPin() int {
	mp := gTLS.m
	if mp != nil {
		if mp.poolPinDepth > 0 {
			mp.poolPinDepth++
			return int(mp.poolPinP & rtPoolPinPIDMask)
		}
		if pp := (*pState)(mp.p); pp != nil {
			pid := pp.id
			rtAtomicStoreSeq32(&pp.poolPinned, 1)
			if rtAtomicLoadSeq32(&rtPoolFast.slowFlag) == 0 &&
				uint32(pid) < rtAtomicLoad32(&rtPoolFast.maxProcs) {
				mp.poolPinP = pid
				mp.poolPinDepth = 1
				return int(pid)
			}
			rtAtomicStore32(&pp.poolPinned, 0)
		}
	}
	return rtSyncProcPinSlow(mp)
}

//go:noinline
//go:nosplit
func rtSyncProcPinSlow(mp *mState) int {
	if mp == nil {
		// Bind an M before acquiring any borrow lock so a subsequent
		// rtInitMainThread (e.g. from sync.Pool.pinSlow -> GOMAXPROCS(0))
		// cannot leave rtSyncProcUnpin observing a non-nil M with depth 0.
		mp = rtAttachForeignM()
		if mp != nil && mp.poolPinDepth > 0 {
			mp.poolPinDepth++
			return int(mp.poolPinP & rtPoolPinPIDMask)
		}
	}
	for {
		for rtAtomicLoadRelaxed32(&rtProcsShrinking) != 0 {
			gcSTWCheck()
			rtProcPause()
		}
		rtAtomicXadd32(&rtPoolSlowPins, 1)
		if rtAtomicLoadSeq32(&rtProcsShrinking) == 0 {
			break
		}
		rtAtomicXadd32(&rtPoolSlowPins, -1)
	}
	maxP := int32(rtAtomicLoad32(&rtMaxProcsVal))
	if maxP < 1 {
		maxP = 1
	} else if maxP > rtMaxP {
		maxP = rtMaxP
	}
	if rtAtomicLoadRelaxed32(&rtPoolFast.maxProcs) == 0 {
		rtAtomicCas32(&rtPoolFast.maxProcs, 0, uint32(maxP))
	}

	var id int32
	isBorrower := true
	if mp != nil {
		if pp := (*pState)(mp.p); pp != nil {
			id = pp.id
			if id >= 0 && id < maxP {
				isBorrower = false
			}
		} else {
			// Foreign Ms are page-aligned (4 KiB / 16 KiB), so mix bits above
			// the page offset to distribute concurrent callbacks across shards.
			h := uintptr(unsafe.Pointer(mp)) >> 12
			h ^= h >> 7
			h *= 0x9e3779b1
			id = int32((h >> 16) % uintptr(maxP))
		}
	}
	if id < 0 || id >= maxP {
		id = id % maxP
		if id < 0 {
			id = 0
		}
	}

	// Only true non-owner borrowers (foreign C threads without a P or overflow
	// Ms with pp.id >= maxP) raise rtPoolFast.slowFlag. Diverted P owners still
	// serialize via rtPoolBorrow[id] and rtPoolSlowPins, so busy owners cannot
	// perpetuate global slow mode once the last borrower or shrink finishes.
	if isBorrower {
		rtAtomicXadd32(&rtPoolFast.slowFlag, 1)
	}

	for !rtAtomicCas32(&rtPoolBorrow[id], 0, 1) {
		gcSTWCheck()
		rtProcPause()
	}
	if isBorrower {
		for rtAtomicLoadSeq32(&rtAllP[id].poolPinned) != 0 {
			gcSTWCheck()
			rtProcPause()
		}
	}
	if mp != nil {
		tag := id | rtPoolPinSlowBit
		if isBorrower {
			tag |= rtPoolPinBorrowerBit
		}
		mp.poolPinP = tag
		mp.poolPinDepth = 1
	}
	return int(id)
}

//go:nosplit
func rtSyncProcUnpin() {
	mp := gTLS.m
	if mp == nil {
		rtSyncProcUnpinSlow(0, true)
		return
	}
	if mp.poolPinDepth == 0 {
		return
	}
	mp.poolPinDepth--
	if mp.poolPinDepth > 0 {
		return
	}
	raw := mp.poolPinP
	if (raw & rtPoolPinSlowBit) != 0 {
		rtSyncProcUnpinSlow(raw&rtPoolPinPIDMask, (raw&rtPoolPinBorrowerBit) != 0)
		return
	}
	if uint32(raw) < rtMaxP {
		// Always Release-publish pool shard writes before clearing poolPinned
		// so a foreign C thread activating multi-M via gcExtEnableMultiM and
		// waiting on LoadSeq32(&rtAllP[pid].poolPinned) observes them cleanly.
		rtAtomicStore32(&rtAllP[raw].poolPinned, 0)
	}
}

//go:noinline
//go:nosplit
func rtSyncProcUnpinSlow(pid int32, wasBorrower bool) {
	if uint32(pid) < rtMaxP {
		rtAtomicStore32(&rtPoolBorrow[pid], 0)
	}
	if wasBorrower {
		rtAtomicXadd32(&rtPoolFast.slowFlag, -1)
	}
	rtAtomicXadd32(&rtPoolSlowPins, -1)
}
