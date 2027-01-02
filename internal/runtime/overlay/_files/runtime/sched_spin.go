//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Bounded adaptive worker spinning helper extracted from rtWorkerLoop.
// Uses architecture-calibrated pause counts (~4us total spin budget on both
// arm64 where YIELD is ~0.25ns and amd64 where PAUSE is ~30ns) with
// progressive steal-probe backoff so bursty producers batch work in their
// local runqueue without cache-line hammering or futex sleep/wake thrashing,
// while checking STW/done/yield/globLen frequently and parking at 0 Hz once
// truly idle.

//go:nosplit
func rtLeaveWorkerLoop(mp *mState, dispTracked, prevInWorker bool) {
	mp.inWorkerLoop = prevInWorker
	rtPreemptLeaveDispatch(mp, dispTracked)
}

//go:nosplit
func rtMaxSpinningMs(np int32) uint32 {
	if np <= 1 {
		return 0
	}
	if np == 2 {
		return 1
	}
	running := rtPopcount64(rtAtomicLoadRelaxed64(&rtRunningPMask) & rtValidPMask(np))
	limit := (running + 1) / 2
	if limit < 1 {
		limit = 1
	}
	capSpin := np / 2
	if capSpin > 4 {
		capSpin = 4
	}
	if limit > capSpin {
		limit = capSpin
	}
	return uint32(limit)
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func rtWorkerSpinSearch(mp *mState, curP *pState, done *uint32) *g {
	var seenP int32 = -1
	var seenG unsafe.Pointer
	var seenGen uint32
	if GOARCH == "arm64" {
		const (
			maxSpin = 16384
			lastIdx = maxSpin - 1
		)
		nextProbe := 511
		probeStep := 1024
		for spin := 0; spin < maxSpin; spin++ {
			if (spin & 63) == 0 {
				if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
					return nil
				}
				gcSTWCheck()
				if (*pState)(mp.p) != curP || rtAtomicLoadRelaxed32(&rtPYieldTickets) > 0 || curP.id >= rtNumProcs() {
					return nil
				}
				if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
					if gp := globRunqPop(curP, rtLocalQSize/2); gp != nil {
						return gp
					}
				}
			}
			if spin == nextProbe || spin == lastIdx {
				isLast := spin == lastIdx
				if isLast && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
					rtTimersPoll(osNanotime())
					if gp := pRunqGet(curP); gp != nil {
						return gp
					}
				}
				minBatch := uint32(1)
				if !rtDSimOn && !isLast && rtNumProcs() > 2 {
					if spin < 1024 {
						minBatch = 8
					} else if spin < 3072 {
						minBatch = 4
					}
				}
				if gp := rtStealWorkHysteresis(mp, minBatch, isLast, &seenP, &seenG, &seenGen); gp != nil {
					return gp
				}
				nextProbe += probeStep
				probeStep <<= 1
			}
			rtProcPause()
		}
		return nil
	}
	const (
		maxSpin = 128
		lastIdx = maxSpin - 1
	)
	nextProbe := 7
	probeStep := 16
	for spin := 0; spin < maxSpin; spin++ {
		if (spin & 7) == 0 {
			if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
				return nil
			}
			gcSTWCheck()
			if (*pState)(mp.p) != curP || rtAtomicLoadRelaxed32(&rtPYieldTickets) > 0 || curP.id >= rtNumProcs() {
				return nil
			}
			if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
				if gp := globRunqPop(curP, rtLocalQSize/2); gp != nil {
					return gp
				}
			}
		}
		if spin == nextProbe || spin == lastIdx {
			isLast := spin == lastIdx
			if isLast && rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
				rtTimersPoll(osNanotime())
				if gp := pRunqGet(curP); gp != nil {
					return gp
				}
			}
			minBatch := uint32(1)
			if !rtDSimOn && !isLast && rtNumProcs() > 2 {
				if spin < 16 {
					minBatch = 8
				} else if spin < 48 {
					minBatch = 4
				}
			}
			if gp := rtStealWorkHysteresis(mp, minBatch, isLast, &seenP, &seenG, &seenGen); gp != nil {
				return gp
			}
			nextProbe += probeStep
			probeStep <<= 1
		}
		rtProcPause()
	}
	return nil
}
