//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Go 1.23+ per-P 4-ary min-heap timers embedded directly on pState, packed
// atomic (zombies<<32 | active) counters, and STW zombie compaction.
// Multi-P polling and earliest-deadline wakeup gating live in timer_poll.go;
// per-timer lifecycle APIs live in timer_api.go.

const (
	rtTimerHeapN = 4
	rtMaxWhen    = int64(1<<63 - 1)

	rtTimerPollNone uint8 = iota
	rtTimerPollRead
	rtTimerPollWrite
	rtTimerPollBoth

	// Go 1.23+ per-timer state bits (protected by t.mu, mirrored to t.astate).
	timerHeaped     uint32 = 1 << 0
	timerModified   uint32 = 1 << 1
	timerZombie     uint32 = 1 << 2
	timerSending    uint32 = 1 << 3
	timerDraining   uint32 = 1 << 4
	timerDirectWake uint32 = 1 << 5

	// Packed pTimers.counts deltas: low 32 bits = active, high 32 bits = zombies.
	rtTimerCntAddActive      int64 = 1
	rtTimerCntSubActive      int64 = -1
	rtTimerCntSubZombie      int64 = -(int64(1) << 32)
	rtTimerCntActiveToZombie int64 = (int64(1) << 32) - 1
	rtTimerCntZombieToActive int64 = -((int64(1) << 32) - 1)
)

type rtTimerWhen struct {
	timer *rtTimer
	when  int64
}

// pTimers is embedded on pState on its own 128-byte cache line.
// Strict lock order across the timer subsystem: ts.mu -> t.mu (never reverse).
// Growing heapBuf happens strictly outside ts.mu so ts.mu never nests with gcHeapLock.
type pTimers struct {
	mu              rtMutex
	id              int32
	len             uint32 // Atomic copy of heapLen updated on unlock.
	_padA           uint32
	counts          uint64         // Atomic packed (zombies << 32) | active.
	minWhenHeap     uint64         // Atomic earliest heap[0].when (0 when empty).
	minWhenModified uint64         // Atomic lower bound on modified timers' when (0 when none).
	heapBuf         unsafe.Pointer // GC-allocated array of rtTimerWhen.
	heapLen         int
	heapCap         int
	_pad            [64]byte // Pad to 128B on 64-bit targets.
}

type poppedTimer struct {
	t          *rtTimer
	wakeG      *g
	rawArg     unsafe.Pointer
	ch         *rtChan
	f          func(any, uintptr, int64)
	arg        any
	seq        uintptr
	pollSeq    uint64
	delay      int64
	pollMode   uint8
	sendThis   bool
	directWake bool
}

//go:nosplit
func rtTimerCurM() *mState {
	return gTLS.m
}

//go:nosplit
func (ts *pTimers) addCounts(delta int64) { rtAtomicXadd64(&ts.counts, delta) }

//go:nosplit
func (ts *pTimers) activeCount() uint32 { return uint32(rtAtomicLoad64(&ts.counts)) }

//go:nosplit
func (ts *pTimers) zombieCount() uint32 { return uint32(rtAtomicLoadRelaxed64(&ts.counts) >> 32) }

//go:nosplit
func (ts *pTimers) slot(i int) *rtTimerWhen {
	return (*rtTimerWhen)(unsafe.Add(ts.heapBuf, uintptr(i)*unsafe.Sizeof(rtTimerWhen{})))
}

//go:noinline
//go:nosplit
func rtTimerClearActiveBit(bit uint64) {
	for {
		old := rtAtomicLoadSeq64(&rtTimerActiveMask)
		if (old & bit) == 0 {
			return
		}
		if rtAtomicCas64(&rtTimerActiveMask, old, old&^bit) {
			return
		}
	}
}

//go:nosplit
func (ts *pTimers) unlockWithM(mp *mState) {
	n := uint32(ts.heapLen)
	rtAtomicStore32(&ts.len, n)
	if n == 0 {
		rtAtomicStore64(&ts.minWhenHeap, 0)
		rtAtomicStore64(&ts.minWhenModified, 0)
		bit := uint64(1) << uint32(ts.id)
		if (rtAtomicLoadSeq64(&rtTimerActiveMask) & bit) != 0 {
			rtTimerClearActiveBit(bit)
		}
	}
	ts.mu.unlockWithM(mp)
}

// growHeapForPushSlow sweeps zombies first and grows heapBuf strictly outside
// ts.mu so ts.mu never nests with gcHeapLock. Returns any lowered heap[0].when
// discovered during zombie/modified compaction so callers notify sleepers after
// unlocking ts.mu.
//
//go:noinline
//go:nosplit
func (ts *pTimers) growHeapForPushSlow(mp *mState) int64 {
	var adjMin int64
	for {
		if ts.heapLen < ts.heapCap {
			return adjMin
		}
		if ts.zombieCount() > 0 {
			if m := ts.adjustLocked(mp, 0, true); m > 0 && (adjMin == 0 || m < adjMin) {
				adjMin = m
			}
			if ts.heapLen < ts.heapCap {
				return adjMin
			}
		}
		newCap := 64
		if ts.heapCap > 0 {
			newCap = ts.heapCap * 2
		}
		ts.mu.unlockWithM(mp)
		elemSz := unsafe.Sizeof(rtTimerWhen{})
		nb := rtAllocZeroed(uintptr(newCap) * elemSz)
		ts.mu.lockWithM(mp)
		if newCap > ts.heapCap {
			if ts.heapLen > 0 && ts.heapBuf != nil {
				bytes := uintptr(ts.heapLen) * elemSz
				memmove(nb, ts.heapBuf, bytes)
				gcWriteBarrierRange(nb, bytes)
			}
			ts.heapBuf = nb
			ts.heapCap = newCap
		}
		if ts.heapLen < ts.heapCap {
			return adjMin
		}
	}
}

//go:nosplit
func (ts *pTimers) lockForPushWithM(mp *mState) int64 {
	ts.mu.lockWithM(mp)
	if ts.heapLen < ts.heapCap {
		return 0
	}
	return ts.growHeapForPushSlow(mp)
}

//go:nosplit
func (ts *pTimers) siftUpLocked(i int) {
	if i <= 0 || i >= ts.heapLen {
		return
	}
	tw, orig := *ts.slot(i), i
	for i > 0 {
		p := (i - 1) >> 2
		pw := *ts.slot(p)
		if tw.when >= pw.when {
			break
		}
		*ts.slot(i) = pw
		i = p
	}
	if i != orig {
		*ts.slot(i) = tw
	}
}

//go:nosplit
func (ts *pTimers) siftDownLocked(i int) {
	n := ts.heapLen
	if i < 0 || i >= n {
		return
	}
	tw, orig := *ts.slot(i), i
	for {
		c := (i << 2) + 1
		if c >= n {
			break
		}
		bestIdx, bestWhen := -1, tw.when
		end := c + rtTimerHeapN
		if end > n {
			end = n
		}
		for j := c; j < end; j++ {
			if jw := ts.slot(j).when; jw < bestWhen {
				bestWhen, bestIdx = jw, j
			}
		}
		if bestIdx < 0 {
			break
		}
		*ts.slot(i) = *ts.slot(bestIdx)
		i = bestIdx
	}
	if i != orig {
		*ts.slot(i) = tw
	}
}

//go:nosplit
func (ts *pTimers) initHeapLocked() {
	if ts.heapLen <= 1 {
		return
	}
	for i := (ts.heapLen - 2) >> 2; i >= 0; i-- {
		ts.siftDownLocked(i)
	}
}

//go:nosplit
func (ts *pTimers) updateMinWhenHeapLocked() {
	if ts.heapLen == 0 {
		rtAtomicStore64(&ts.minWhenHeap, 0)
		rtAtomicStore64(&ts.minWhenModified, 0)
		return
	}
	rtAtomicStore64(&ts.minWhenHeap, uint64(ts.slot(0).when))
}

//go:noinline
//go:nosplit
func (ts *pTimers) updateMinWhenModifiedSlow(w uint64) {
	for {
		old := rtAtomicLoad64(&ts.minWhenModified)
		if old != 0 && old <= w {
			return
		}
		if rtAtomicCas64(&ts.minWhenModified, old, w) {
			return
		}
	}
}

// wakeTime returns the earliest candidate trigger time in ts (0 if empty).
// Reads minWhenModified strictly before minWhenHeap so clearing minWhenModified
// in adjustLocked never hides a modified timer's deadline.
//
//go:nosplit
func (ts *pTimers) wakeTime() int64 {
	nextWhen := int64(rtAtomicLoadSeq64(&ts.minWhenModified))
	when := int64(rtAtomicLoadSeq64(&ts.minWhenHeap))
	if when == 0 || (nextWhen != 0 && nextWhen < when) {
		when = nextWhen
	}
	return when
}

// Caller holds ts.mu with ts.heapLen < ts.heapCap.
//
//go:nosplit
func (ts *pTimers) addHeapLocked(t *rtTimer) {
	rtSetOptionalHook(&gcHookTimersCleanZombies, rtFuncVal0Ptr(rtTimersCleanZombiesSTWImpl))
	rtSetOptionalHook(&gcHookTimersPoll, rtFuncValTimersPollPtr(rtTimersPoll))
	rtSetOptionalHook(&gcHookNextTimerDeadline, rtFuncValNextTimerDeadlinePtr(rtNextTimerDeadlineNs))
	idx := ts.heapLen
	ts.heapLen = idx + 1
	w := t.when
	*ts.slot(idx) = rtTimerWhen{timer: t, when: w}
	if idx == 0 {
		rtAtomicStore64(&ts.minWhenHeap, uint64(w))
	} else if w < ts.slot((idx-1)>>2).when {
		ts.siftUpLocked(idx)
		if ts.slot(0).timer == t {
			ts.updateMinWhenHeapLocked()
		}
	}
	ts.addCounts(rtTimerCntAddActive)
	bit := uint64(1) << uint32(ts.id)
	if (rtAtomicLoadRelaxed64(&rtTimerActiveMask) & bit) == 0 {
		rtAtomicOr64(&rtTimerActiveMask, bit)
	}
}

// Caller holds ts.mu with ts.heapLen > 0.
//
//go:nosplit
func (ts *pTimers) deleteMinLocked() {
	last := ts.heapLen - 1
	if last > 0 {
		*ts.slot(0) = *ts.slot(last)
	}
	*ts.slot(last) = rtTimerWhen{}
	ts.heapLen = last
	if last > 0 {
		ts.siftDownLocked(0)
	}
	ts.updateMinWhenHeapLocked()
}

// Caller holds both ts.mu and t.mu; t must be ts.slot(0).timer.
//
//go:nosplit
func (t *rtTimer) updateHeapLocked(ts *pTimers) bool {
	if ts == nil || ts.heapLen == 0 || ts.slot(0).timer != t {
		return false
	}
	if (t.state & timerZombie) != 0 {
		t.state &^= timerHeaped | timerZombie | timerModified
		t.ts = nil
		ts.addCounts(rtTimerCntSubZombie)
		ts.deleteMinLocked()
		return true
	}
	if (t.state & timerModified) != 0 {
		t.state &^= timerModified
		ts.slot(0).when = t.when
		ts.siftDownLocked(0)
		ts.updateMinWhenHeapLocked()
		return true
	}
	return false
}

// adjustLocked reconciles modified deadlines and removes zombies using Go 1.23+'s
// 4-step minWhenHeap/minWhenModified handover. Caller holds ts.mu.
// Returns heap[0].when if a modified timer lowered minWhenHeap below the locked-in
// step-1 bound so callers can wake any sleeper that raced between steps 1 and 4.
//
//go:nosplit
func (ts *pTimers) adjustLocked(mp *mState, now int64, force bool) int64 {
	if !force {
		if first := int64(rtAtomicLoad64(&ts.minWhenModified)); first == 0 || first > now {
			return 0
		}
	}
	lockedMin := ts.wakeTime()
	rtAtomicStoreSeq64(&ts.minWhenHeap, uint64(lockedMin))
	rtAtomicStoreSeq64(&ts.minWhenModified, 0)

	changed := false
	var removed int64
	for i := 0; i < ts.heapLen; i++ {
		tw := ts.slot(i)
		t := tw.timer
		if (rtAtomicLoadSeq32(&t.astate) & (timerModified | timerZombie)) == 0 {
			continue
		}
		t.mu.lockWithM(mp)
		if (t.state & timerZombie) != 0 {
			removed++
			t.state &^= timerHeaped | timerZombie | timerModified
			t.ts = nil
			last := ts.heapLen - 1
			if i != last {
				*tw = *ts.slot(last)
			}
			*ts.slot(last) = rtTimerWhen{}
			ts.heapLen = last
			i--
			changed = true
		} else if (t.state & timerModified) != 0 {
			tw.when = t.when
			t.state &^= timerModified
			changed = true
		}
		t.unlockWithM(mp)
	}
	if removed > 0 {
		ts.addCounts(-(removed << 32))
	}
	if changed {
		ts.initHeapLocked()
	}
	ts.updateMinWhenHeapLocked()
	if changed && ts.heapLen > 0 {
		newMin := ts.slot(0).when
		if newMin > 0 && (lockedMin == 0 || newMin < lockedMin) {
			return newMin
		}
	}
	return 0
}

// rtTimersCleanZombiesSTW strips stopped zombie timers from all P heaps during
// stop-the-world GC root marking so unreachable stopped timers are collectible
// immediately without adding zombie-cleanup overhead to the hot push path.
//
//go:nosplit
//go:nowritebarrierrec
func rtTimersCleanZombiesSTWImpl() {
	mask := rtAtomicLoadRelaxed64(&rtTimerActiveMask)
	for m := mask; m != 0; {
		i := rtTrailingZeros64(m)
		m &= m - 1
		if i >= rtMaxP {
			break
		}
		ts := &rtAllP[i].timers
		if ts.heapLen == 0 || ts.zombieCount() == 0 {
			continue
		}
		var removed int64
		for j := 0; j < ts.heapLen; j++ {
			tw := ts.slot(j)
			t := tw.timer
			if t == nil || (t.state&(timerZombie|timerSending|timerDraining)) != timerZombie {
				continue
			}
			t.state &^= timerHeaped | timerZombie | timerModified
			rtAtomicStoreRelaxed32(&t.astate, t.state)
			t.ts = nil
			last := ts.heapLen - 1
			if j != last {
				*tw = *ts.slot(last)
			}
			*ts.slot(last) = rtTimerWhen{}
			ts.heapLen = last
			j--
			removed++
		}
		if removed > 0 {
			cur := rtAtomicLoadRelaxed64(&ts.counts)
			rtAtomicStoreRelaxed64(&ts.counts, uint64(int64(cur)-(removed<<32)))
			ts.initHeapLocked()
			ts.updateMinWhenHeapLocked()
			rtAtomicStoreRelaxed32(&ts.len, uint32(ts.heapLen))
			if ts.heapLen == 0 {
				bit := uint64(1) << uint32(ts.id)
				rtAtomicStoreRelaxed64(&rtTimerActiveMask, rtAtomicLoadRelaxed64(&rtTimerActiveMask)&^bit)
			}
		}
	}
}

// timerDivPos64 computes n / d for n >= 0 and d > 0. On 64-bit targets it uses
// a single native hardware division; on 32-bit targets it uses bit-shift
// restoring division so it never emits a 64-bit __aeabi_ldivmod / __divdi3
// libcall or implicit divide-by-zero panic check.
//
//go:nosplit
func timerDivPos64(n, d int64) int64 {
	if d <= 0 || n < d {
		return 0
	}
	if unsafe.Sizeof(uintptr(0)) == 8 {
		return int64(uint64(n) / uint64(d))
	}
	un := uint64(n)
	ud := uint64(d)
	var q uint64
	shift := uint(0)
	for ud <= un>>1 {
		ud <<= 1
		shift++
	}
	for {
		if un >= ud {
			un -= ud
			q |= uint64(1) << shift
		}
		if shift == 0 {
			break
		}
		ud >>= 1
		shift--
	}
	return int64(q)
}

// popDueLocked inspects ts.heap[0] under ts.mu. When due, it anchors the timer
// on mp.firingTimer, increments rtTimersRunning, updates/removes the heap entry,
// sets timerSending for channel timers, unlocks t.mu and ts.mu, and returns true.
//
//go:nosplit
func (ts *pTimers) popDueLocked(mp *mState, now int64, out *poppedTimer) bool {
	for ts.heapLen > 0 {
		tw := *ts.slot(0)
		cand := tw.timer
		if (rtAtomicLoad32(&cand.astate)&(timerModified|timerZombie)) == 0 && tw.when > now {
			return false
		}
		cand.mu.lockWithM(mp)
		if cand.updateHeapLocked(ts) {
			cand.unlockWithM(mp)
			continue
		}
		if cand.when <= 0 || cand.when > now {
			cand.unlockWithM(mp)
			return false
		}
		if mp != nil {
			mp.firingTimer = unsafe.Pointer(cand)
		}
		rtAtomicXadd32(&rtTimersRunning, 1)
		delay := now - cand.when
		*out = poppedTimer{
			t: cand, wakeG: cand.wakeG, rawArg: cand.rawArg, ch: cand.ch,
			f: cand.f, arg: cand.arg, seq: cand.seq, pollSeq: cand.pollSeq, delay: delay, pollMode: cand.pollMode,
			directWake: (cand.state & timerDirectWake) != 0,
		}
		if p := cand.period; p > 0 {
			next := cand.when + p
			if next <= now {
				steps := timerDivPos64(delay, p) + 1
				if steps > timerDivPos64(rtMaxWhen-cand.when, p) {
					next = rtMaxWhen
				} else {
					next = cand.when + p*steps
				}
			}
			if next <= 0 {
				next = rtMaxWhen
			}
			cand.when = next
			ts.slot(0).when = next
			ts.siftDownLocked(0)
			ts.updateMinWhenHeapLocked()
		} else {
			cand.when = 0
			cand.state &^= timerHeaped | timerModified | timerZombie | timerDirectWake
			cand.ts = nil
			ts.deleteMinLocked()
			ts.addCounts(rtTimerCntSubActive)
			if out.wakeG != nil && !out.directWake {
				rtAtomicStore32(&cand.fired, 1)
			}
		}
		if out.ch != nil && (cand.state&timerSending) == 0 {
			cand.state |= timerSending
			out.sendThis = true
		}
		cand.unlockWithM(mp)
		ts.unlockWithM(mp)
		return true
	}
	return false
}
