//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Multi-P timer polling across active and retired Ps, global earliest-deadline
// refresh (rtTimerRefreshNextWhen), earliest-deadline wakeup gating
// (rtTimerNotifySchedIfEarlier), and goroutine-aware time.Sleep.

type leafSleepFrame struct {
	hdr coroFrameHeader
	tm  *rtTimer
}

var (
	rtTimerActiveMask uint64  // Atomic bitmask of Ps whose timer heap has len > 0 (includes retired Ps).
	rtTimerNextWhen   uint64  // Atomic cached global earliest deadline (0 when empty or refreshing).
	rtTimersRunning   uint32  // Atomic count of timers currently firing outside locks.
	rtTimerScanLock   rtMutex // Leaf lock serializing sleeper/poll refresh of rtTimerNextWhen.
)

//go:nosplit
func rtCallTimerFunc(f func(any, uintptr, int64), arg any, seq uintptr, delta int64) {
	if f != nil {
		f(arg, seq, delta)
	}
}

// rtTimerNotifySchedIfEarlier gates scheduler and netpoll wakeups so adding or
// resetting a timer later than rtTimerNextWhen executes zero barriers and zero
// netpollBreak syscalls.
//
//go:nosplit
func rtTimerNotifySchedIfEarlier(when int64) {
	if when <= 0 {
		return
	}
	w := uint64(when)
	if rtMultiM == 0 {
		cur := rtAtomicLoadRelaxed64(&rtTimerNextWhen)
		if cur == 0 || w < cur {
			rtAtomicStoreRelaxed64(&rtTimerNextWhen, w)
			rtSysmonWake()
		}
		return
	}
	cur := rtAtomicLoadSeq64(&rtTimerNextWhen)
	if cur != 0 && w >= cur {
		return
	}
	rtTimerNotifySchedSlow(w)
}

//go:noinline
//go:nosplit
func rtTimerNotifySchedSlow(w uint64) {
	for {
		cur := rtAtomicLoadSeq64(&rtTimerNextWhen)
		if cur != 0 && w >= cur {
			return
		}
		if rtAtomicCas64(&rtTimerNextWhen, cur, w) {
			rtTimerNotifySched()
			return
		}
	}
}

//go:noinline
//go:nosplit
func rtTimerNotifySched() {
	rtSysmonWake()
	if rtMultiM == 0 {
		return
	}
	rtAtomicFence()
	if rtAtomicLoad32(&rtNetpollOwner) != 0 {
		netpollBreak()
	}
	if rtIdleWorkerCount() > 0 {
		rtWakeP()
	}
	rtWakeMainM()
}

//go:nosplit
func rtTimerCount() int {
	mask := rtAtomicLoad64(&rtTimerActiveMask)
	total := 0
	for m := mask; m != 0; {
		i := rtTrailingZeros64(m)
		m &= m - 1
		if i >= rtMaxP {
			break
		}
		total += int(rtAllP[i].timers.activeCount())
	}
	if rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		total += int(rtAtomicLoadSeq32(&rtTimersRunning))
	}
	return total
}

//go:nosplit
func rtTimerPeekMinWhen() int64 {
	mask := rtAtomicLoad64(&rtTimerActiveMask)
	var minWhen int64
	for m := mask; m != 0; {
		i := rtTrailingZeros64(m)
		m &= m - 1
		if i >= rtMaxP {
			break
		}
		ts := &rtAllP[i].timers
		if ts.activeCount() == 0 {
			continue
		}
		if w := ts.wakeTime(); w > 0 && (minWhen == 0 || w < minWhen) {
			minWhen = w
		}
	}
	return minWhen
}

//go:nosplit
func rtNextTimerDeadlinePeekNs() int64 { return rtTimerPeekMinWhen() }

// rtTimerRefreshNextWhen recomputes the global earliest active deadline and
// publishes it to rtTimerNextWhen under rtTimerScanLock (preventing 0-ABA).
//
//go:nosplit
func rtTimerRefreshNextWhen() int64 {
	if rtMultiM == 0 {
		minWhen := rtTimerPeekMinWhen()
		rtAtomicStoreRelaxed64(&rtTimerNextWhen, uint64(minWhen))
		return minWhen
	}
	rtTimerScanLock.lock()
	rtAtomicXchg64(&rtTimerNextWhen, 0)
	rtAtomicFence()
	minWhen := rtTimerPeekMinWhen()
	if minWhen > 0 {
		target := uint64(minWhen)
		if !rtAtomicCas64(&rtTimerNextWhen, 0, target) {
			for {
				cur := rtAtomicLoadSeq64(&rtTimerNextWhen)
				if cur != 0 && cur <= target {
					minWhen = int64(cur)
					break
				}
				if rtAtomicCas64(&rtTimerNextWhen, cur, target) {
					break
				}
			}
		}
	} else if cur := rtAtomicLoadSeq64(&rtTimerNextWhen); cur != 0 {
		minWhen = int64(cur)
	}
	rtTimerScanLock.unlock()
	return minWhen
}

//go:nosplit
func rtNextTimerDeadlineNs() int64 {
	if rtMultiM == 0 {
		return rtTimerRefreshNextWhen()
	}
	cur := rtAtomicLoadSeq64(&rtTimerNextWhen)
	mask := rtAtomicLoadSeq64(&rtTimerActiveMask)
	if cur == 0 {
		if mask == 0 {
			return 0
		}
		return rtTimerRefreshNextWhen()
	}
	if mask == 0 {
		return rtTimerRefreshNextWhen()
	}
	for m := mask; m != 0; {
		i := rtTrailingZeros64(m)
		m &= m - 1
		if i >= rtMaxP {
			break
		}
		if rtAllP[i].timers.activeCount() > 0 {
			return int64(cur)
		}
	}
	return rtTimerRefreshNextWhen()
}

//go:nosplit
func rtTimersPoll(now int64) int {
	mp := gTLS.m
	if mp != nil && mp.firingTimer != nil {
		return 0
	}
	if next := int64(rtAtomicLoad64(&rtTimerNextWhen)); next > now {
		return 0
	}
	mask := rtAtomicLoad64(&rtTimerActiveMask)
	if mask == 0 {
		return 0
	}
	totalFired := 0
	localID := int32(-1)
	if mp != nil {
		if pp := (*pState)(mp.p); pp != nil {
			localID = pp.id
		}
	}

	var item poppedTimer
	for pass := 0; pass < 2; pass++ {
		var scan uint64
		if pass == 0 {
			if localID < 0 || localID >= rtMaxP {
				continue
			}
			bit := uint64(1) << uint32(localID)
			if (mask & bit) == 0 {
				continue
			}
			scan = bit
			mask &^= bit
		} else {
			scan = mask
		}
		for scan != 0 {
			i := int32(rtTrailingZeros64(scan))
			scan &= scan - 1
			if i >= rtMaxP {
				break
			}
			ts := &rtAllP[i].timers
			isLocal := i == localID
			w := ts.wakeTime()
			cnt := rtAtomicLoad64(&ts.counts)
			act, zmb := uint32(cnt), uint32(cnt>>32)
			n := rtAtomicLoadRelaxed32(&ts.len)
			zombiesOnly := act == 0 && n > 0
			forceLocal := isLocal && zmb > n/4
			if (w == 0 || w > now) && !zombiesOnly && !forceLocal {
				continue
			}
			var adjMin int64
			ts.mu.lockWithM(mp)
			if ts.heapLen > 0 {
				adjMin = ts.adjustLocked(mp, now, zombiesOnly)
				for ts.heapLen > 0 && ts.popDueLocked(mp, now, &item) {
					totalFired++
					if item.wakeG != nil {
						goready(item.wakeG)
					}
					switch item.pollMode {
					case rtTimerPollRead:
						rtPollReadDeadline(item.rawArg)
					case rtTimerPollWrite:
						rtPollWriteDeadline(item.rawArg)
					}
					if item.f != nil {
						if item.ch != nil {
							if item.sendThis {
								rtCallTimerFunc(item.f, item.arg, item.seq, item.delay)
								item.t.mu.lockWithM(mp)
								item.t.state &^= timerSending
								item.t.unlockWithM(mp)
							}
						} else {
							rtCallTimerFunc(item.f, item.arg, item.seq, item.delay)
						}
					}
					item = poppedTimer{}
					if mp != nil {
						mp.firingTimer = nil
					}
					rtTimerAddU32(&rtTimersRunning, -1)
					now = osNanotime()
					ts.mu.lockWithM(mp)
				}
				if ts.heapLen > 0 && isLocal && int(ts.zombieCount()) > ts.heapLen/4 {
					if m := ts.adjustLocked(mp, now, true); m > 0 && (adjMin == 0 || m < adjMin) {
						adjMin = m
					}
				}
			}
			ts.unlockWithM(mp)
			if adjMin > 0 {
				rtTimerNotifySchedIfEarlier(adjMin)
			}
		}
	}
	rtTimerRefreshNextWhen()
	return totalFired
}

//go:nosplit
func leafSleepResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSleepFrame)(frame)
	if f.tm == nil || rtAtomicLoad32(&f.tm.fired) == 0 {
		gopark(waitReasonSleep)
		return coroSuspended
	}
	f.tm = nil
	return coroDone
}

//go:nosplit
func rtSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	deadline := osNanotime() + ns
	if deadline <= 0 {
		deadline = rtMaxWhen
	}
	if rtCanSuspend() {
		gp := rtCurrentG()
		t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
		t.when = deadline
		t.wakeG = gp
		frame := (*leafSleepFrame)(coroPoolAlloc(unsafe.Sizeof(leafSleepFrame{})))
		frame.tm = t
		var mp *mState
		var ts *pTimers
		if rtMultiM == 0 {
			ts = &rtAllP[0].timers
		} else {
			mp = gTLS.m
			ts = rtCurrentPTimersWithM(mp)
		}
		adjMin := ts.lockForPushWithM(mp)
		goparkOnG(gp, waitReasonSleep)
		t.state = timerHeaped
		if rtMultiM == 0 {
			rtAtomicStoreRelaxed32(&t.astate, timerHeaped)
		} else {
			rtAtomicStore32(&t.astate, timerHeaped)
		}
		t.ts = ts
		ts.addHeapLocked(t)
		rtAtomicStore32(&ts.len, uint32(ts.heapLen))
		ts.mu.unlockWithM(mp)
		if adjMin > 0 && adjMin < deadline {
			deadline = adjMin
		}
		rtTimerNotifySchedIfEarlier(deadline)
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSleepResume))
		return
	}
	if rtMultiM != 0 || !runqEmpty() || rtTimerCount() > 0 || rtPollWaiterCount() > 0 {
		t := rtTimerNew(deadline, 0, rtCurrentG())
		rtMainWaitFlag(&t.fired)
		return
	}
	osSleepNs(ns)
}
