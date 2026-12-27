//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-timer lifecycle APIs (create, cancel, stop, reset, Go 1.23+ channel
// stale-tick drain, and goroutine-aware time.Sleep) backed by per-P 4-ary
// heaps in timer_heap.go and multi-P polling in timer_poll.go.

type rtTimer struct {
	// Prefix matching Go 1.23+ stdlib time.Timer and time.Ticker layouts
	// (`struct { C <-chan Time; initTimer bool }`), because time.newTimer
	// allocates the struct and returns *time.Timer directly.
	c         unsafe.Pointer
	initTimer bool
	pollMode  uint8
	canceled  bool // One-way latch under t.mu preventing arm-after-cancel leaks on poll timers.
	_pad0     uint8
	mu        rtMutex
	state     uint32
	astate    uint32
	fired     uint32
	_pad1     uint32
	when      int64
	period    int64
	f         func(any, uintptr, int64)
	arg       any
	seq       uintptr
	ch        *rtChan  // Non-nil for time.NewTimer / time.NewTicker channel timers.
	ts        *pTimers // Owning P's timer heap while timerHeaped is set.
	wakeG     *g
	rawArg    unsafe.Pointer
	pollPD    unsafe.Pointer // *pollDesc for netpoll deadline timers (immutable once published).
	pollSeq   uint64         // Monotonic rseq/wseq captured under rtPollLock (immutable once published).
}

//go:noinline
//go:nosplit
func rtCurrentPTimersSlow(mp *mState) *pTimers {
	if mp != nil {
		if oldP := (*pState)(mp.oldP); oldP != nil {
			return &oldP.timers
		}
		if np := uint32(rtNumProcs()); np > 1 {
			h := uintptr(unsafe.Pointer(mp)) >> 12
			h ^= h >> 7
			h *= 0x9e3779b1
			if idx := uint32((uint64(uint32(h)) * uint64(np)) >> 32); idx < rtMaxP {
				return &rtAllP[idx].timers
			}
		}
	}
	return &rtAllP[0].timers
}

//go:nosplit
func rtCurrentPTimersWithM(mp *mState) *pTimers {
	if mp != nil && mp.p != nil {
		return &(*pState)(mp.p).timers
	}
	return rtCurrentPTimersSlow(mp)
}

//go:nosplit
func (t *rtTimer) unlockWithM(mp *mState) {
	if rtMultiM == 0 {
		rtAtomicStoreRelaxed32(&t.astate, t.state)
		return
	}
	rtAtomicStore32(&t.astate, t.state)
	t.mu.unlockWithM(mp)
}

// markZombieLocked transitions a heaped timer to zombie while caller holds t.mu.
//
//go:nosplit
func (t *rtTimer) markZombieLocked() {
	if (t.state & timerHeaped) == 0 {
		return
	}
	t.state |= timerModified
	if (t.state & timerZombie) == 0 {
		t.state |= timerZombie
		if ts := t.ts; ts != nil {
			ts.addCounts(rtTimerCntActiveToZombie)
		}
	}
}

// rtChanDrainTimer empties any buffered stale tick from a timer's channel
// strictly outside t.mu and ts.mu. Fast-paths empty channels with one atomic load.
//
//go:nosplit
func rtChanDrainTimer(ch *rtChan) bool {
	if ch == nil || rtAtomicLoad32(&ch.qcount) == 0 {
		return false
	}
	ch.lock.lock()
	drained := false
	for ch.qcount > 0 {
		drained = true
		if ch.buf != nil && ch.elemSize > 0 {
			slot := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
			chanZeroElem(slot, ch.elemSize, ch.elemHasPtr)
		}
		if ch.recvIdx++; ch.recvIdx >= ch.cap {
			ch.recvIdx = 0
		}
		chanIncQCount(ch, ch.qcount-1)
	}
	ch.lock.unlock()
	return drained
}

// maybeAdd inserts an already-published timer into the current P's timer heap
// if still armed, uncanceled, and not already heaped (strict ts.mu -> t.mu order).
//
//go:noinline
//go:nosplit
func (t *rtTimer) maybeAdd() {
	var mp *mState
	var ts *pTimers
	if rtMultiM == 0 {
		ts = &rtAllP[0].timers
	} else {
		mp = gTLS.m
		ts = rtCurrentPTimersWithM(mp)
	}
	adjMin := ts.lockForPushWithM(mp)
	t.mu.lockWithM(mp)
	var wakeWhen int64
	if !t.canceled && (t.state&(timerHeaped|timerDraining)) == 0 && t.when > 0 {
		t.state = (t.state | timerHeaped) &^ (timerModified | timerZombie)
		t.ts = ts
		wakeWhen = t.when
		ts.addHeapLocked(t)
	}
	t.unlockWithM(mp)
	ts.unlockWithM(mp)
	if adjMin > 0 && (wakeWhen == 0 || adjMin < wakeWhen) {
		wakeWhen = adjMin
	}
	if wakeWhen > 0 {
		rtTimerNotifySchedIfEarlier(wakeWhen)
	}
}

//go:noinline
//go:nosplit
func rtTimerPushNewMulti(t *rtTimer, when int64) {
	mp := gTLS.m
	ts := rtCurrentPTimersWithM(mp)
	adjMin := ts.lockForPushWithM(mp)
	t.state = timerHeaped
	rtAtomicStore32(&t.astate, timerHeaped)
	t.ts = ts
	ts.addHeapLocked(t)
	rtAtomicStore32(&ts.len, uint32(ts.heapLen))
	ts.mu.unlockWithM(mp)
	if adjMin > 0 && adjMin < when {
		when = adjMin
	}
	rtTimerNotifySchedIfEarlier(when)
}

// rtTimerPushNew inserts a newly allocated (unpublished) timer into the current
// P's timer heap with zero t.mu locking. Single-M runs inline without TLS or atomics.
//
//go:nosplit
func rtTimerPushNew(t *rtTimer) {
	when := t.when
	if when <= 0 {
		return
	}
	if rtMultiM != 0 {
		rtTimerPushNewMulti(t, when)
		return
	}
	ts := &rtAllP[0].timers
	if ts.heapLen >= ts.heapCap {
		if adjMin := ts.growHeapForPushSlow(nil); adjMin > 0 && adjMin < when {
			when = adjMin
		}
	}
	t.state = timerHeaped
	rtAtomicStoreRelaxed32(&t.astate, timerHeaped)
	t.ts = ts
	ts.addHeapLocked(t)
	rtAtomicStoreRelaxed32(&ts.len, uint32(ts.heapLen))
	w := uint64(when)
	if cur := rtAtomicLoadRelaxed64(&rtTimerNextWhen); cur == 0 || w < cur {
		rtAtomicStoreRelaxed64(&rtTimerNextWhen, w)
		rtSysmonWake()
	}
}

//go:nosplit
func rtTimerNew(when, period int64, wakeG *g) *rtTimer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.when = when
	t.period = period
	t.wakeG = wakeG
	rtTimerPushNew(t)
	return t
}

//go:nosplit
func rtTimerNewWithFunc(when, period int64, f func(any, uintptr, int64), arg any, seq uintptr) unsafe.Pointer {
	return rtTimerNewWithChan(when, period, f, arg, seq, nil)
}

//go:nosplit
func rtTimerNewWithChan(when, period int64, f func(any, uintptr, int64), arg any, seq uintptr, cp unsafe.Pointer) unsafe.Pointer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.initTimer = true
	t.when = when
	t.period = period
	t.f = f
	t.arg = arg
	t.seq = seq
	t.ch = (*rtChan)(cp)
	rtTimerPushNew(t)
	return unsafe.Pointer(t)
}

// rtTimerAllocPoll allocates an unarmed netpoll deadline timer strictly outside
// rtPollLock and pTimers.mu. rawArg points to t itself so GC keeps both t and
// t.pollPD rooted while firing.
//
//go:nosplit
func rtTimerAllocPoll(pollMode uint8, pd unsafe.Pointer) *rtTimer {
	t := (*rtTimer)(rtAllocZeroed(unsafe.Sizeof(rtTimer{})))
	t.pollMode = pollMode
	t.rawArg = unsafe.Pointer(t)
	t.pollPD = pd
	return t
}

// rtTimerArmCancelable pushes a pre-allocated poll timer onto the current P's
// timer heap unless rtTimerCancel already marked it canceled.
//
//go:nosplit
func rtTimerArmCancelable(t *rtTimer) {
	if t == nil || t.when <= 0 {
		return
	}
	var mp *mState
	if rtMultiM != 0 {
		mp = gTLS.m
		t.mu.lockWithM(mp)
	}
	canceled := t.canceled || t.when <= 0
	if rtMultiM != 0 {
		t.mu.unlockWithM(mp)
	}
	if canceled {
		return
	}
	t.maybeAdd()
}

// rtTimerCancel permanently cancels a one-shot poll timer, marking it as a
// zombie in O(1) without locking ts.mu and blocking any racing arm call.
//
//go:nosplit
func rtTimerCancel(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	var mp *mState
	if rtMultiM != 0 {
		mp = gTLS.m
		t.mu.lockWithM(mp)
	}
	t.canceled = true
	was := t.when > 0
	t.when = 0
	t.markZombieLocked()
	t.unlockWithM(mp)
	return was
}

//go:noinline
//go:nosplit
func rtTimerStopSlow(t *rtTimer) bool {
	var mp *mState
	if rtMultiM != 0 {
		mp = gTLS.m
	}
	for spins := 0; ; spins++ {
		t.mu.lockWithM(mp)
		if (t.state & (timerSending | timerDraining)) != 0 {
			t.mu.unlockWithM(mp)
			gcSTWCheck()
			if spins < 16 {
				rtProcPause()
			} else {
				osYield()
			}
			continue
		}
		was := t.when > 0
		t.when = 0
		t.markZombieLocked()
		if t.ch != nil && rtAtomicLoad32(&t.ch.qcount) != 0 {
			t.state |= timerDraining
			t.unlockWithM(mp)
			drained := rtChanDrainTimer(t.ch)
			t.mu.lockWithM(mp)
			t.state &^= timerDraining
			t.unlockWithM(mp)
			return was || drained
		}
		t.unlockWithM(mp)
		return was
	}
}

//go:noinline
//go:nosplit
func rtTimerStopMulti(t *rtTimer) bool {
	mp := gTLS.m
	t.mu.lockWithM(mp)
	if (t.state&(timerSending|timerDraining)) != 0 || (t.ch != nil && rtAtomicLoad32(&t.ch.qcount) != 0) {
		t.mu.unlockWithM(mp)
		return rtTimerStopSlow(t)
	}
	was := t.when > 0
	t.when = 0
	t.markZombieLocked()
	rtAtomicStore32(&t.astate, t.state)
	t.mu.unlockWithM(mp)
	return was
}

// rtTimerStop stops t in O(1) without locking ts.mu. For channel timers,
// Go 1.23+ guarantees no stale tick can be received after Stop returns.
//
//go:nosplit
func rtTimerStop(p unsafe.Pointer) bool {
	if p == nil {
		return false
	}
	t := (*rtTimer)(p)
	if rtMultiM != 0 {
		return rtTimerStopMulti(t)
	}
	if (t.state&(timerSending|timerDraining)) != 0 || (t.ch != nil && rtAtomicLoadRelaxed32(&t.ch.qcount) != 0) {
		return rtTimerStopSlow(t)
	}
	was := t.when > 0
	t.when = 0
	t.markZombieLocked()
	rtAtomicStoreRelaxed32(&t.astate, t.state)
	return was
}

//go:noinline
//go:nosplit
func rtTimerResetSlow(t *rtTimer, when, period int64) bool {
	var mp *mState
	if rtMultiM != 0 {
		mp = gTLS.m
	}
	for spins := 0; ; spins++ {
		t.mu.lockWithM(mp)
		if t.canceled {
			t.mu.unlockWithM(mp)
			return false
		}
		if (t.state & (timerSending | timerDraining)) != 0 {
			t.mu.unlockWithM(mp)
			gcSTWCheck()
			if spins < 16 {
				rtProcPause()
			} else {
				osYield()
			}
			continue
		}
		was := t.when > 0
		drained := false
		if t.ch != nil && rtAtomicLoad32(&t.ch.qcount) != 0 {
			t.state |= timerDraining
			if (t.state & timerHeaped) != 0 {
				t.when = rtMaxWhen
				t.state |= timerModified
			}
			t.unlockWithM(mp)
			drained = rtChanDrainTimer(t.ch)
			t.mu.lockWithM(mp)
			t.state &^= timerDraining
			if t.canceled {
				t.unlockWithM(mp)
				return was || drained
			}
		}
		t.when = when
		t.period = period
		rtAtomicStoreRelaxed32(&t.fired, 0)
		if (t.state & timerHeaped) != 0 {
			ts := t.ts
			wasZombie := (t.state & timerZombie) != 0
			st := (t.state | timerModified) &^ timerZombie
			t.state = st
			if rtMultiM == 0 {
				rtAtomicStoreRelaxed32(&t.astate, st)
			} else {
				rtAtomicStoreSeq32(&t.astate, st)
			}
			if ts != nil {
				w := uint64(when)
				if rtMultiM == 0 {
					if m := rtAtomicLoadRelaxed64(&ts.minWhenModified); m == 0 || w < m {
						rtAtomicStoreRelaxed64(&ts.minWhenModified, w)
					}
				} else if m := rtAtomicLoadSeq64(&ts.minWhenModified); m == 0 || w < m {
					ts.updateMinWhenModifiedSlow(w)
				}
				if wasZombie {
					ts.addCounts(rtTimerCntZombieToActive)
				}
			}
			t.mu.unlockWithM(mp)
			rtTimerNotifySchedIfEarlier(when)
			return was || drained
		}
		t.unlockWithM(mp)
		t.maybeAdd()
		return was || drained
	}
}

//go:noinline
//go:nosplit
func rtTimerResetMulti(t *rtTimer, when, period int64) bool {
	mp := gTLS.m
	t.mu.lockWithM(mp)
	if t.canceled {
		t.mu.unlockWithM(mp)
		return false
	}
	oldState := t.state
	if (oldState&(timerSending|timerDraining)) != 0 || (t.ch != nil && rtAtomicLoad32(&t.ch.qcount) != 0) {
		t.mu.unlockWithM(mp)
		return rtTimerResetSlow(t, when, period)
	}
	was := t.when > 0
	t.when = when
	t.period = period
	rtAtomicStoreRelaxed32(&t.fired, 0)
	if (oldState & timerHeaped) != 0 {
		ts := t.ts
		wasZombie := (oldState & timerZombie) != 0
		st := (oldState | timerModified) &^ timerZombie
		if st != oldState {
			t.state = st
			rtAtomicStoreSeq32(&t.astate, st)
		}
		if ts != nil {
			w := uint64(when)
			if minMod := rtAtomicLoadSeq64(&ts.minWhenModified); minMod == 0 || w < minMod {
				ts.updateMinWhenModifiedSlow(w)
			}
			if wasZombie {
				ts.addCounts(rtTimerCntZombieToActive)
			}
		}
		t.mu.unlockWithM(mp)
		rtTimerNotifySchedIfEarlier(when)
		return was
	}
	t.mu.unlockWithM(mp)
	t.maybeAdd()
	return was
}

// rtTimerReset updates t's deadline and period. For an already-heaped timer
// with an empty channel, Reset updates t in place with zero ts.mu locking and
// zero scheduler wakeups when not earlier than rtTimerNextWhen.
//
//go:nosplit
func rtTimerReset(p unsafe.Pointer, when, period int64) bool {
	if p == nil {
		return false
	}
	if when <= 0 {
		return rtTimerStop(p)
	}
	t := (*rtTimer)(p)
	if rtMultiM != 0 {
		return rtTimerResetMulti(t, when, period)
	}
	if t.canceled {
		return false
	}
	oldState := t.state
	if (oldState&(timerSending|timerDraining)) != 0 || (t.ch != nil && rtAtomicLoadRelaxed32(&t.ch.qcount) != 0) {
		return rtTimerResetSlow(t, when, period)
	}
	was := t.when > 0
	t.when = when
	t.period = period
	rtAtomicStoreRelaxed32(&t.fired, 0)
	if (oldState & timerHeaped) != 0 {
		ts := t.ts
		wasZombie := (oldState & timerZombie) != 0
		st := (oldState | timerModified) &^ timerZombie
		if st != oldState {
			t.state = st
			rtAtomicStoreRelaxed32(&t.astate, st)
		}
		w := uint64(when)
		if ts != nil {
			if minMod := rtAtomicLoadRelaxed64(&ts.minWhenModified); minMod == 0 || w < minMod {
				rtAtomicStoreRelaxed64(&ts.minWhenModified, w)
			}
			if wasZombie {
				ts.addCounts(rtTimerCntZombieToActive)
			}
		}
		if cur := rtAtomicLoadRelaxed64(&rtTimerNextWhen); cur == 0 || w < cur {
			rtAtomicStoreRelaxed64(&rtTimerNextWhen, w)
			rtSysmonWake()
		}
		return was
	}
	t.maybeAdd()
	return was
}
