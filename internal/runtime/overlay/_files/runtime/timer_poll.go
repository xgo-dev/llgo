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
			rtTimerNotifySched(w)
			return
		}
	}
}

//go:noinline
//go:nosplit
func rtTimerNotifySched(w uint64) {
	if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
	if rtMultiM == 0 {
		return
	}
	rtAtomicFence()
	owner := rtAtomicLoad32(&rtNetpollOwner)
	if owner != 0 {
		until := rtAtomicLoadRelaxed64(&rtNetpollBusyPad.pollUntil)
		if until == 0 || w < until {
			if rtSchedStatsOn {
				rtSchedStatIncNetpollBreak()
			}
			netpollBreak()
		}
	}
	if owner == 0 && rtIdleWorkerCount() > 0 {
		rtWakeP()
	}
	if rtAtomicLoadRelaxed64(&rtExtWaiters) != 0 {
		rtWakeExtPoller()
	}
	if owner == 2 || (rtAtomicLoadRelaxed32(&rtMainParked) != 0 && rtAtomicLoadRelaxed32(&rtActiveWorkers) == 0) {
		rtWakeMainM()
	}
}

//go:nosplit
func rtTimerCount() int {
	mask := rtAtomicLoadSeq64(&rtTimerActiveMask)
	total := 0
	for m := mask; m != 0; {
		i := rtTrailingZeros64(m)
		m &= m - 1
		if i >= rtMaxP {
			break
		}
		total += int(rtAllP[i].timers.activeCount())
	}
	total += int(rtAtomicLoadSeq32(&rtTimersRunning))
	return total
}

//go:nosplit
func rtTimerPeekMinWhen() int64 {
	mask := rtAtomicLoadSeq64(&rtTimerActiveMask)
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
//go:nowritebarrier
func rtTimersPoll(now int64) int {
	mp := rtTimerCurM()
	if mp != nil && mp.firingTimer != nil {
		return 0
	}
	if next := int64(rtAtomicLoadSeq64(&rtTimerNextWhen)); next > now {
		return 0
	}
	mask := rtAtomicLoadSeq64(&rtTimerActiveMask)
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
			batchWake := 0
			locked := true
			ts.mu.lockWithM(mp)
			if ts.heapLen > 0 {
				adjMin = ts.adjustLocked(mp, now, zombiesOnly)
				for ts.heapLen > 0 && ts.popDueLocked(mp, now, &item) {
					totalFired++
					if item.wakeG != nil {
						if item.directWake {
							rtWakeDirectFlag(item.wakeG, &item.t.fired, 1, rtDirectWakeDone)
						} else if item.f == nil && item.pollMode == rtTimerPollNone {
							if goreadyNoWake(item.wakeG, rtAtomicLoadRelaxed32(&ts.len) == 0) {
								batchWake++
							}
						} else {
							goready(item.wakeG)
						}
					}
					if batchWake > 0 && (item.f != nil || item.pollMode != rtTimerPollNone) {
						rtWakePN(batchWake)
						batchWake = 0
					}
					switch item.pollMode {
					case rtTimerPollRead:
						rtPollReadDeadline(item.rawArg, item.pollSeq)
					case rtTimerPollWrite:
						rtPollWriteDeadline(item.rawArg, item.pollSeq)
					case rtTimerPollBoth:
						rtPollDeadline(item.rawArg, item.pollSeq)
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
					rtAtomicXadd32(&rtTimersRunning, -1)
					if rtAtomicLoadRelaxed32(&ts.len) == 0 {
						locked = false
						break
					}
					now = osNanotime()
					if nextW := ts.wakeTime(); (nextW == 0 || nextW > now) && !(isLocal && int(ts.zombieCount()) > int(rtAtomicLoadRelaxed32(&ts.len))/4) {
						locked = false
						break
					}
					ts.mu.lockWithM(mp)
				}
				if locked && ts.heapLen > 0 && isLocal && int(ts.zombieCount()) > ts.heapLen/4 {
					if m := ts.adjustLocked(mp, now, true); m > 0 && (adjMin == 0 || m < adjMin) {
						adjMin = m
					}
				}
			}
			if locked {
				ts.unlockWithM(mp)
			}
			if batchWake > 0 {
				rtWakePN(batchWake)
			}
			if adjMin > 0 {
				rtTimerNotifySchedIfEarlier(adjMin)
			}
		}
	}
	rtTimerRefreshNextWhen()
	return totalFired
}

// rtDetachGTimer safely stops and clears any lazily cached per-g sleep timer
// before g exits or is recycled into gFree, preventing dangling references or
// stale wakeups across goroutine reuse.
//
//go:noinline
//go:nosplit
func rtDetachGTimer(gp *g) {
	t := gp.timer
	if t == nil {
		return
	}
	gp.timer = nil
	mp := rtTimerCurM()
	t.mu.lockWithM(mp)
	t.when = 0
	t.wakeG = nil
	t.markZombieLocked()
	t.unlockWithM(mp)
}

//go:nosplit
func initInlineSleepLeaf(gp *g, tm *rtTimer) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	f := (*leafSleepFrame)(unsafe.Pointer(&gp.inlineLeaf.frame.hdr))
	f.tm = tm
	return unsafe.Pointer(&f.hdr)
}

//go:nosplit
func leafSleepResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = retOut
	f := (*leafSleepFrame)(frame)
	if f.tm == nil || rtAtomicLoad32(&f.tm.fired) == 0 {
		gopark(waitReasonSleep)
		return coroSuspended
	}
	f.tm = nil
	var gp *g
	if tls != nil {
		gp = (*g)((*tlsState)(tls).curG)
	}
	if gp == nil {
		gp = rtCurrentG()
	}
	if gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
		gp.inlineLeaf.cframeRaw[1] = 0
		gp.clearFlag(gFlagInlineLeaf)
	}
	return coroDone
}

// rtSleepArmTimer inserts or re-arms gp's reusable sleep timer in strict
// ts.mu -> t.mu lock order. Acquiring t.mu on reuse synchronizes with the
// prior popDueLocked's t.unlockWithM so reusing gp.timer is 100% TSan-clean.
//
//go:nosplit
func rtSleepArmTimer(mp *mState, gp *g, t *rtTimer, deadline int64, reused, parkG bool) {
	ts := rtCurrentPTimersWithM(mp)
	adjMin := ts.lockForPushWithM(mp)
	if reused {
		t.mu.lockWithM(mp)
		if (t.state & timerHeaped) != 0 {
			// Defensive: timer still heaped on a P; update in place without nesting locks.
			t.when = deadline
			t.wakeG = gp
			rtAtomicStoreRelaxed32(&t.fired, 0)
			wasZombie := (t.state & timerZombie) != 0
			st := (t.state | timerModified) &^ (timerZombie | timerDirectWake)
			if !parkG {
				st |= timerDirectWake
			}
			t.state = st
			if ots := t.ts; ots != nil {
				w := uint64(deadline)
				if minMod := rtAtomicLoadSeq64(&ots.minWhenModified); minMod == 0 || w < minMod {
					ots.updateMinWhenModifiedSlow(w)
				}
				if wasZombie {
					ots.addCounts(rtTimerCntZombieToActive)
				}
			}
			if parkG {
				goparkOnG(gp, waitReasonSleep)
			}
			t.unlockWithM(mp)
			ts.mu.unlockWithM(mp)
		} else {
			t.when = deadline
			t.wakeG = gp
			rtAtomicStoreRelaxed32(&t.fired, 0)
			st := timerHeaped
			if !parkG {
				st |= timerDirectWake
			}
			t.state = st
			t.ts = ts
			if parkG {
				goparkOnG(gp, waitReasonSleep)
			}
			ts.addHeapLocked(t)
			rtAtomicStoreRelaxed32(&ts.len, uint32(ts.heapLen))
			t.unlockWithM(mp)
			ts.mu.unlockWithM(mp)
		}
	} else {
		t.when = deadline
		t.wakeG = gp
		if parkG {
			goparkOnG(gp, waitReasonSleep)
		}
		st := timerHeaped
		if !parkG {
			st |= timerDirectWake
		}
		t.state = st
		rtAtomicStoreRelaxed32(&t.astate, st)
		t.ts = ts
		ts.addHeapLocked(t)
		rtAtomicStoreRelaxed32(&ts.len, uint32(ts.heapLen))
		ts.mu.unlockWithM(mp)
	}
	if adjMin > 0 && adjMin < deadline {
		deadline = adjMin
	}
	rtTimerNotifySchedIfEarlier(deadline)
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
		mp := rtTimerCurM()
		var t *rtTimer
		reused := false
		if gp != nil {
			t = gp.timer
		}
		if t == nil {
			t = (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
			t.wakeG = gp
			if gp != nil {
				gp.timer = t
			}
		} else {
			reused = true
		}
		var frameRaw unsafe.Pointer
		if gp != nil && !gp.hasFlag(gFlagInlineLeaf) {
			frameRaw = initInlineSleepLeaf(gp, t)
		} else {
			frame := (*leafSleepFrame)(coroPoolAlloc(unsafe.Sizeof(leafSleepFrame{})))
			frame.tm = t
			frameRaw = unsafe.Pointer(frame)
		}
		rtSleepArmTimer(mp, gp, t, deadline, reused, true)
		pc := rtLoadPC(&rtLeafSleepResumePC)
		if pc == 0 {
			pc = rtResumeCodePtr(leafSleepResume)
			rtStorePC(&rtLeafSleepResumePC, pc)
		}
		rtPublishLeafFrame(frameRaw, pc)
		return
	}
	if gp := rtCurrentG(); gp != nil && (rtMultiM != 0 || !runqEmpty() || rtTimerCount() > 0 || rtPollHasWaiters()) {
		mp := rtTimerCurM()
		t := gp.timer
		reused := true
		if t == nil {
			t = (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
			t.wakeG = gp
			gp.timer = t
			reused = false
		}
		rtSleepArmTimer(mp, gp, t, deadline, reused, false)
		rtMainWaitFlag(&t.fired)
		rtWaitDirectWakeDone(&t.fired, rtDirectWakeDone)
		return
	}
	osSleepNs(ns)
}
