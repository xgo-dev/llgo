//go:build llgo && !freestanding

package runtime

import "unsafe"

// Synctest time, timer, channel, select, WaitGroup association, semaphore, and
// sync.Cond hooks backing synctest_bubble.go.

// --- Time & Timer Hooks ---

//go:nosplit
func rtSynctestTimeNowImpl() (sec int64, nsec int32, mono int64, bubbled bool) {
	b := rtSynctestCurBubble()
	if b == nil {
		return 0, 0, 0, false
	}
	b.mu.lock()
	now := b.now
	b.mu.unlock()
	sec = now / 1_000_000_000
	nsec = int32(now - sec*1_000_000_000)
	return sec, nsec, 0, true
}

//go:nosplit
func rtSynctestTimeNanoImpl() (int64, bool) {
	b := rtSynctestCurBubble()
	if b == nil {
		return 0, false
	}
	b.mu.lock()
	now := b.now
	b.mu.unlock()
	return now, true
}

//go:nosplit
func rtSynctestSleepNsImpl(ns int64) {
	b := rtSynctestCurBubble()
	if b == nil {
		rtSleepNs(ns)
		return
	}
	if ns <= 0 {
		return
	}
	gp := rtCurrentG()
	tm := (*rtSynctestTimer)(rtAllocZeroed(unsafe.Sizeof(rtSynctestTimer{})))
	tm.bubble = b
	tm.wakeG = gp
	tm.active = true
	b.mu.lock()
	tm.when = b.now + ns
	tm.next = b.timers
	b.timers = tm
	if rtCanSuspend() {
		gopark(waitReasonSleep)
		b.mu.unlock()
		rtSynctestDurableBlock(b, gp, &tm.fired)
		rtSynctestParkOnFlag(&tm.fired, waitReasonSleep)
		return
	}
	tm.direct = true
	b.mu.unlock()
	rtSynctestDurableBlock(b, gp, &tm.fired)
	rtMainWaitFlag(&tm.fired)
	rtWaitDirectWakeDone(&tm.fired, rtDirectWakeDone)
}

//go:noinline
//go:nosplit
func rtSynctestNewTimerImpl(when, period int64, f func(any, uintptr, int64), arg any, cp unsafe.Pointer) unsafe.Pointer {
	b := rtSynctestCurBubble()
	if b == nil {
		return rtTimerNewWithChan(when, period, f, arg, 0, cp)
	}
	// Allocate standard *rtTimer (when=0 so it is NOT put into the real OS timer heap).
	raw := rtTimerNewWithChan(0, 0, f, arg, 0, cp)
	tm := (*rtSynctestTimer)(rtAllocZeroed(unsafe.Sizeof(rtSynctestTimer{})))
	tm.timerPtr = raw
	tm.bubble = b
	tm.when = when
	tm.period = period
	tm.f = f
	tm.arg = arg
	tm.active = when > 0

	b.mu.lock()
	tm.next = b.timers
	b.timers = tm
	b.mu.unlock()

	gcSynctestLock.lock()
	oldBuf, oldBytes := gcSynctestEnsureCap(&gcSynctestTimerPtr, &gcSynctestTimerLen, &gcSynctestTimerCap, &gcSynctestTimerOSB, &gcSynctestTimerBoot[0], uintptr(len(gcSynctestTimerBoot)))
	e := gcSynctestEntryAt(gcSynctestTimerPtr, gcSynctestTimerLen)
	e.addr = uintptr(raw)
	e.objBase = uintptr(raw)
	e.bubble = b
	e.timer = tm
	gcSynctestTimerLen++
	gcSynctestLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
	return raw
}

//go:nosplit
func rtSynctestLookupTimer(p unsafe.Pointer) *rtSynctestTimer {
	if p == nil || rtAtomicLoadRelaxed32(&rtSynctestHooksOn) == 0 {
		return nil
	}
	addr := uintptr(p)
	gcSynctestLock.lock()
	for i := uintptr(0); i < gcSynctestTimerLen; i++ {
		e := gcSynctestEntryAt(gcSynctestTimerPtr, i)
		if e.addr == addr {
			tm := e.timer
			gcSynctestLock.unlock()
			return tm
		}
	}
	gcSynctestLock.unlock()
	return nil
}

//go:noinline
//go:nosplit
func rtSynctestStopTimerImpl(p unsafe.Pointer) bool {
	tm := rtSynctestLookupTimer(p)
	if tm == nil {
		return rtTimerStop(p)
	}
	if rtSynctestCurBubble() != tm.bubble {
		rtFatalWrite("fatal error: synctest: timer operated on from outside bubble\n")
		osExit(2)
	}
	b := tm.bubble
	b.mu.lock()
	was := tm.active
	tm.active = false
	b.mu.unlock()
	return was
}

//go:noinline
//go:nosplit
func rtSynctestResetTimerImpl(p unsafe.Pointer, when, period int64) bool {
	tm := rtSynctestLookupTimer(p)
	if tm == nil {
		return rtTimerReset(p, when, period)
	}
	if rtSynctestCurBubble() != tm.bubble {
		rtFatalWrite("fatal error: synctest: timer operated on from outside bubble\n")
		osExit(2)
	}
	b := tm.bubble
	b.mu.lock()
	was := tm.active
	tm.when = when
	tm.period = period
	tm.active = when > 0
	b.mu.unlock()
	return was
}

// --- Channel & Select Hooks (called from chan_sync_time.go & select.go) ---

//go:nosplit
func rtSynctestOnMakeChanImpl(ch unsafe.Pointer) {
	b := rtSynctestCurBubble()
	if b == nil || ch == nil {
		return
	}
	gcSynctestLock.lock()
	oldBuf, oldBytes := gcSynctestEnsureCap(&gcSynctestChanPtr, &gcSynctestChanLen, &gcSynctestChanCap, &gcSynctestChanOSB, &gcSynctestChanBoot[0], uintptr(len(gcSynctestChanBoot)))
	e := gcSynctestEntryAt(gcSynctestChanPtr, gcSynctestChanLen)
	e.addr = uintptr(ch)
	e.objBase = uintptr(ch)
	e.bubble = b
	e.timer = nil
	gcSynctestChanLen++
	gcSynctestLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
}

//go:nosplit
func rtSynctestChanBubble(ch unsafe.Pointer) *rtSynctestBubble {
	if ch == nil || rtAtomicLoadRelaxed32(&rtSynctestHooksOn) == 0 {
		return nil
	}
	addr := uintptr(ch)
	gcSynctestLock.lock()
	for i := uintptr(0); i < gcSynctestChanLen; i++ {
		e := gcSynctestEntryAt(gcSynctestChanPtr, i)
		if e.addr == addr {
			b := e.bubble
			gcSynctestLock.unlock()
			return b
		}
	}
	gcSynctestLock.unlock()
	return nil
}

//go:noinline
//go:nosplit
func rtSynctestCheckChanSlow(ch unsafe.Pointer) {
	cb := rtSynctestChanBubble(ch)
	if cb == nil {
		return
	}
	if rtSynctestCurBubble() != cb {
		rtFatalWrite("fatal error: synctest: channel operated on from outside bubble\n")
		osExit(2)
	}
}

//go:nosplit
func rtSynctestCheckChanImpl(ch unsafe.Pointer) {
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		rtSynctestCheckChanSlow(ch)
	}
}

//go:noinline
//go:nosplit
func rtSynctestChanBlockSlow(ch unsafe.Pointer, gp *g, doneFlag *uint32) {
	b := rtSynctestCurBubble()
	if b == nil {
		return
	}
	if ch != nil && rtSynctestChanBubble(ch) != b {
		return
	}
	rtSynctestDurableBlock(b, gp, doneFlag)
}

//go:nosplit
func rtSynctestChanBlockImpl(ch unsafe.Pointer, gp *g, doneFlag *uint32) {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestChanBlockSlow(ch, gp, doneFlag)
	}
}

//go:noinline
//go:nosplit
func rtSynctestWakeAndReadySlow(gp *g) {
	rtSynctestWakeG(gp)
	rtSynctestReadyG(gp)
}

//go:nosplit
func rtSynctestWakeAndReadyImpl(gp *g) {
	if gp != nil {
		if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
			rtSynctestWakeAndReadySlow(gp)
			return
		}
		goready(gp)
	}
}

//go:nosplit
func rtSynctestSelectBlockImpl(cas0 unsafe.Pointer, ncases int, gp *g, doneFlag *uint32) {
	b := rtSynctestCurBubble()
	if b == nil {
		return
	}
	caseSz := unsafe.Sizeof(rtSelectCase{})
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		if rtSynctestChanBubble(c.ch) != b {
			return
		}
	}
	rtSynctestDurableBlock(b, gp, doneFlag)
}

// --- Pointer Association (sync.WaitGroup) ---

func rtSynctestAssociate(p unsafe.Pointer) int {
	b := rtSynctestCurBubble()
	if b == nil || p == nil {
		return rtSynctestUnbubbled
	}
	gcHeapLock.lock()
	_, _, base, ok := gcFindObject(p)
	gcHeapLock.unlock()
	if !ok {
		return rtSynctestUnbubbled
	}
	addr := uintptr(p)
	gcSynctestLock.lock()
	for i := uintptr(0); i < gcSynctestAssocLen; i++ {
		e := gcSynctestEntryAt(gcSynctestAssocPtr, i)
		if e.addr == addr {
			if e.bubble == b {
				gcSynctestLock.unlock()
				return rtSynctestCurrentBubble
			}
			gcSynctestLock.unlock()
			return rtSynctestOtherBubble
		}
	}
	oldBuf, oldBytes := gcSynctestEnsureCap(&gcSynctestAssocPtr, &gcSynctestAssocLen, &gcSynctestAssocCap, &gcSynctestAssocOSB, &gcSynctestAssocBoot[0], uintptr(len(gcSynctestAssocBoot)))
	e := gcSynctestEntryAt(gcSynctestAssocPtr, gcSynctestAssocLen)
	e.addr = addr
	e.objBase = uintptr(base)
	e.bubble = b
	e.timer = nil
	gcSynctestAssocLen++
	gcSynctestLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
	return rtSynctestCurrentBubble
}

func rtSynctestDisassociate(p unsafe.Pointer) {
	if p == nil || rtAtomicLoadRelaxed32(&rtSynctestHooksOn) == 0 {
		return
	}
	addr := uintptr(p)
	gcSynctestLock.lock()
	for i := uintptr(0); i < gcSynctestAssocLen; i++ {
		e := gcSynctestEntryAt(gcSynctestAssocPtr, i)
		if e.addr == addr {
			last := gcSynctestAssocLen - 1
			if i != last {
				*e = *gcSynctestEntryAt(gcSynctestAssocPtr, last)
			}
			gcSynctestAssocLen = last
			gcSynctestLock.unlock()
			return
		}
	}
	gcSynctestLock.unlock()
}

func rtSynctestIsAssociated(p unsafe.Pointer) bool {
	b := rtSynctestCurBubble()
	if b == nil || p == nil {
		return false
	}
	addr := uintptr(p)
	gcSynctestLock.lock()
	for i := uintptr(0); i < gcSynctestAssocLen; i++ {
		e := gcSynctestEntryAt(gcSynctestAssocPtr, i)
		if e.addr == addr {
			ok := e.bubble == b
			gcSynctestLock.unlock()
			return ok
		}
	}
	gcSynctestLock.unlock()
	return false
}

// --- Durable WaitGroup Semaphore & Cond Hooks ---

//go:nosplit
func rtSynctestSemaAcquireWGImpl(s *uint32, synctestDurable bool) {
	if !synctestDurable || s == nil || rtAtomicLoadRelaxed32(&rtSynctestActive) == 0 {
		rtSemaAcquire(s, false)
		return
	}
	b := rtSynctestCurBubble()
	if b == nil {
		rtSemaAcquire(s, false)
		return
	}
	if rtCanSemaAcquire(s) {
		return
	}
	gp := rtCurrentG()
	w := (*rtSynctestSemaWaiter)(rtAllocZeroed(unsafe.Sizeof(rtSynctestSemaWaiter{})))
	w.addr = s
	w.bubble = b
	w.g = gp

	rtSynctestSemaLock.lock()
	if rtCanSemaAcquire(s) {
		rtSynctestSemaLock.unlock()
		return
	}
	w.next = rtSynctestSemaHead
	rtSynctestSemaHead = w
	if rtCanSuspend() {
		gopark(waitReasonSema)
		rtSynctestSemaLock.unlock()
		rtSynctestDurableBlock(b, gp, &w.woken)
		rtSynctestParkOnFlag(&w.woken, waitReasonSema)
		return
	}
	w.direct = true
	rtSynctestSemaLock.unlock()
	rtSynctestDurableBlock(b, gp, &w.woken)
	rtMainWaitFlag(&w.woken)
	rtWaitDirectWakeDone(&w.woken, rtDirectWakeDone)
}

func rtSynctestSemaReleaseImpl(s *uint32, handoff bool) {
	if s == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		curB := rtSynctestCurBubble()
		rtSynctestSemaLock.lock()
		var prev *rtSynctestSemaWaiter
		for cur := rtSynctestSemaHead; cur != nil; cur = cur.next {
			if cur.addr == s {
				if cur.bubble != curB {
					rtSynctestSemaLock.unlock()
					gopanic(plainError("synctest: semaphore wake from outside bubble"))
				}
				if prev != nil {
					prev.next = cur.next
				} else {
					rtSynctestSemaHead = cur.next
				}
				cur.next = nil
				gp := cur.g
				if cur.direct {
					rtSynctestSemaLock.unlock()
					rtSynctestWakeDirectFlag(gp, &cur.woken)
					return
				}
				rtAtomicStore32(&cur.woken, 1)
				rtSynctestSemaLock.unlock()
				rtSynctestWakeG(gp)
				if rtMultiM == 0 && gp != nil && gp.parkState == gParkParking {
					gp.clearFlag(gFlagParked)
					gp.parkState = gParkNone
					gp.waitReason = waitReasonZero
				} else if handoff {
					goready(gp)
				} else {
					goreadyTail(gp)
				}
				return
			}
			prev = cur
		}
		rtSynctestSemaLock.unlock()
	}
	rtSemaRelease(s, handoff)
}

//go:nosplit
func rtSynctestNotifyWaitImpl(l unsafe.Pointer, t uint32) {
	if l == nil {
		return
	}
	b := rtSynctestCurBubble()
	if b == nil {
		rtNotifyWait(l, t)
		return
	}
	nl := (*rtNotifyList)(l)
	if int32(rtAtomicLoad32(&nl.notify)-t) > 0 {
		return
	}
	gp := rtCurrentG()
	w := (*rtSynctestCondWaiter)(rtAllocZeroed(unsafe.Sizeof(rtSynctestCondWaiter{})))
	w.list = l
	w.ticket = t
	w.bubble = b
	w.g = gp

	rtSynctestCondLock.lock()
	if int32(rtAtomicLoad32(&nl.notify)-t) > 0 {
		rtSynctestCondLock.unlock()
		return
	}
	w.next = rtSynctestCondHead
	rtSynctestCondHead = w
	if rtCanSuspend() {
		gopark(waitReasonNotifyList)
		rtSynctestCondLock.unlock()
		rtSynctestDurableBlock(b, gp, &w.woken)
		rtSynctestParkOnFlag(&w.woken, waitReasonNotifyList)
		return
	}
	w.direct = true
	rtSynctestCondLock.unlock()
	rtSynctestDurableBlock(b, gp, &w.woken)
	rtMainWaitFlag(&w.woken)
	rtWaitDirectWakeDone(&w.woken, rtDirectWakeDone)
}

func rtSynctestNotifyOneImpl(l unsafe.Pointer) {
	if l == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		nl := (*rtNotifyList)(l)
		if rtAtomicLoad32(&nl.notify) == rtAtomicLoad32(&nl.wait) {
			return
		}
		curB := rtSynctestCurBubble()
		rtSynctestCondLock.lock()
		t := rtAtomicLoad32(&nl.notify)
		if t == rtAtomicLoad32(&nl.wait) {
			rtSynctestCondLock.unlock()
			return
		}
		var prev *rtSynctestCondWaiter
		for cur := rtSynctestCondHead; cur != nil; cur = cur.next {
			if cur.list == l && cur.ticket == t {
				if cur.bubble != curB {
					rtSynctestCondLock.unlock()
					gopanic(plainError("synctest: cond wake from outside bubble"))
				}
				rtAtomicStore32(&nl.notify, t+1)
				if prev != nil {
					prev.next = cur.next
				} else {
					rtSynctestCondHead = cur.next
				}
				cur.next = nil
				gp := cur.g
				if cur.direct {
					rtSynctestCondLock.unlock()
					rtSynctestWakeDirectFlag(gp, &cur.woken)
					return
				}
				rtAtomicStore32(&cur.woken, 1)
				rtSynctestCondLock.unlock()
				rtSynctestWakeG(gp)
				rtSynctestReadyG(gp)
				return
			}
			prev = cur
		}
		rtSynctestCondLock.unlock()
	}
	rtNotifyOne(l)
}

func rtSynctestNotifyAllImpl(l unsafe.Pointer) {
	if l == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		nl := (*rtNotifyList)(l)
		if rtAtomicLoad32(&nl.notify) == rtAtomicLoad32(&nl.wait) {
			return
		}
		curB := rtSynctestCurBubble()
		rtSynctestCondLock.lock()
		w := rtAtomicLoad32(&nl.wait)
		if rtAtomicLoad32(&nl.notify) == w {
			rtSynctestCondLock.unlock()
			return
		}
		// Validate ownership of ALL bubbled waiters on l before mutating nl.notify
		// or unlinking any waiter so a recovered panic leaves waiters intact.
		hasBubbled := false
		for cur := rtSynctestCondHead; cur != nil; cur = cur.next {
			if cur.list == l {
				hasBubbled = true
				if cur.bubble != curB {
					rtSynctestCondLock.unlock()
					gopanic(plainError("synctest: cond wake from outside bubble"))
				}
			}
		}
		if hasBubbled {
			rtAtomicStore32(&nl.notify, w)
			var wakeHead *rtSynctestCondWaiter
			var prev *rtSynctestCondWaiter
			cur := rtSynctestCondHead
			for cur != nil {
				next := cur.next
				if cur.list == l {
					if prev != nil {
						prev.next = next
					} else {
						rtSynctestCondHead = next
					}
					cur.next = wakeHead
					wakeHead = cur
				} else {
					prev = cur
				}
				cur = next
			}
			rtSynctestCondLock.unlock()
			for wakeHead != nil {
				node := wakeHead
				wakeHead = node.next
				node.next = nil
				gp := node.g
				if node.direct {
					rtSynctestWakeDirectFlag(gp, &node.woken)
					continue
				}
				rtAtomicStore32(&node.woken, 1)
				rtSynctestWakeG(gp)
				rtSynctestReadyG(gp)
			}
			return
		}
		rtSynctestCondLock.unlock()
	}
	rtNotifyAll(l)
}

//go:nosplit
//go:nowritebarrierrec
func rtRegisterSynctestHooks() {
	fTimeNow := rtSynctestTimeNowImpl
	rtSetOptionalHook(&gcHookSynctestTimeNow, *(*unsafe.Pointer)(unsafe.Pointer(&fTimeNow)))
	fTimeNano := rtSynctestTimeNanoImpl
	rtSetOptionalHook(&gcHookSynctestTimeNano, *(*unsafe.Pointer)(unsafe.Pointer(&fTimeNano)))
	fInBubble := rtSynctestIsInBubbleImpl
	rtSetOptionalHook(&gcHookSynctestIsInBubble, *(*unsafe.Pointer)(unsafe.Pointer(&fInBubble)))
	fSleep := rtSynctestSleepNsImpl
	rtSetOptionalHook(&gcHookSynctestSleepNs, *(*unsafe.Pointer)(unsafe.Pointer(&fSleep)))
	fNewTimer := rtSynctestNewTimerImpl
	rtSetOptionalHook(&gcHookSynctestNewTimer, *(*unsafe.Pointer)(unsafe.Pointer(&fNewTimer)))
	fStopTimer := rtSynctestStopTimerImpl
	rtSetOptionalHook(&gcHookSynctestStopTimer, *(*unsafe.Pointer)(unsafe.Pointer(&fStopTimer)))
	fResetTimer := rtSynctestResetTimerImpl
	rtSetOptionalHook(&gcHookSynctestResetTimer, *(*unsafe.Pointer)(unsafe.Pointer(&fResetTimer)))
	fNewG := rtSynctestOnNewGImpl
	rtSetOptionalHook(&gcHookSynctestOnNewG, *(*unsafe.Pointer)(unsafe.Pointer(&fNewG)))
	fExitG := rtSynctestOnExitGImpl
	rtSetOptionalHook(&gcHookSynctestOnExitG, *(*unsafe.Pointer)(unsafe.Pointer(&fExitG)))
	fMakeChan := rtSynctestOnMakeChanImpl
	rtSetOptionalHook(&gcHookSynctestOnMakeChan, *(*unsafe.Pointer)(unsafe.Pointer(&fMakeChan)))
	fCheckChan := rtSynctestCheckChanImpl
	rtSetOptionalHook(&gcHookSynctestCheckChan, *(*unsafe.Pointer)(unsafe.Pointer(&fCheckChan)))
	fChanBlock := rtSynctestChanBlockImpl
	rtSetOptionalHook(&gcHookSynctestChanBlock, *(*unsafe.Pointer)(unsafe.Pointer(&fChanBlock)))
	fSelBlock := rtSynctestSelectBlockImpl
	rtSetOptionalHook(&gcHookSynctestSelectBlock, *(*unsafe.Pointer)(unsafe.Pointer(&fSelBlock)))
	fWakeReady := rtSynctestWakeAndReadyImpl
	rtSetOptionalHook(&gcHookSynctestWakeAndReady, *(*unsafe.Pointer)(unsafe.Pointer(&fWakeReady)))
	fWakeOnly := rtSynctestWakeG
	rtSetOptionalHook(&gcHookSynctestWakeOnly, *(*unsafe.Pointer)(unsafe.Pointer(&fWakeOnly)))
	fSemaAcq := rtSynctestSemaAcquireWGImpl
	rtSetOptionalHook(&gcHookSynctestSemaAcquire, *(*unsafe.Pointer)(unsafe.Pointer(&fSemaAcq)))
	fSemaRel := rtSynctestSemaReleaseImpl
	rtSetOptionalHook(&gcHookSynctestSemaRelease, *(*unsafe.Pointer)(unsafe.Pointer(&fSemaRel)))
	fNotWait := rtSynctestNotifyWaitImpl
	rtSetOptionalHook(&gcHookSynctestNotifyWait, *(*unsafe.Pointer)(unsafe.Pointer(&fNotWait)))
	fNotOne := rtSynctestNotifyOneImpl
	rtSetOptionalHook(&gcHookSynctestNotifyOne, *(*unsafe.Pointer)(unsafe.Pointer(&fNotOne)))
	fNotAll := rtSynctestNotifyAllImpl
	rtSetOptionalHook(&gcHookSynctestNotifyAll, *(*unsafe.Pointer)(unsafe.Pointer(&fNotAll)))
	rtSetOptionalHook(&gcHookSynctestSweep, rtFuncVal0Ptr(gcSynctestSweepImpl))
}
