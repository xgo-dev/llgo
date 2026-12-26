//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe randomized multi-case selectgo with deterministic
// ascending-address channel lock ordering (ABBA deadlock-free), locked
// re-probe before parking, and stackless coroutine suspension support.

type rtSelectCase struct {
	dir int // 1=Send, 2=Recv, 0 or 3=Default
	typ unsafe.Pointer
	ch  unsafe.Pointer
	val unsafe.Pointer
}

type rtSelectResult struct {
	chosen int
	recvOK bool
}

type selectWaitState struct {
	won    uint32 // Atomic claim guard (0 -> 1 in claimSudog)
	done   uint32 // Atomic publish flag (0 -> 1 AFTER memmove/success/param)
	count  int
	inline [8]*sudog
	extra  unsafe.Pointer // *sudog array when count > 8
}

type leafSelectFrame struct {
	hdr coroFrameHeader
	st  *selectWaitState
}

//go:nosplit
func selectCleanup(st *selectWaitState, winner *sudog) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := 0; i < st.count; i++ {
		var sg *sudog
		if i < len(st.inline) {
			sg = st.inline[i]
		} else {
			sg = *(**sudog)(unsafe.Add(st.extra, uintptr(i-len(st.inline))*ptrSz))
		}
		if sg == nil {
			continue
		}
		if sg != winner && sg.ch != nil {
			ch := sg.ch
			ch.lock.lock()
			if sg.isSend {
				ch.sendq.remove(sg)
			} else {
				ch.recvq.remove(sg)
			}
			ch.lock.unlock()
		}
		releaseSudog(sg)
	}
}

//go:nosplit
func leafSelectResume(tls, frame, retOut unsafe.Pointer) int32 {
	_ = tls
	f := (*leafSelectFrame)(frame)
	st := f.st
	if st == nil || rtAtomicLoad32(&st.done) == 0 {
		gopark(waitReasonSelect)
		return coroSuspended
	}
	gp := rtCurrentG()
	winner := (*sudog)(rtAtomicLoadPtr(&gp.param))
	rtAtomicStorePtr(&gp.param, nil)
	chosen := -1
	recvOK := false
	wasClosed := false
	if winner != nil {
		chosen = winner.caseIdx
		recvOK = winner.success
		wasClosed = winner.closed
	}
	selectCleanup(st, winner)
	f.st = nil
	if wasClosed {
		rtPanicSendClosed()
		return coroDone
	}
	if retOut != nil {
		res := (*rtSelectResult)(retOut)
		res.chosen = chosen
		res.recvOK = recvOK
	}
	return coroDone
}

//go:nosplit
func selectReleaseUnusedSudogs(st *selectWaitState) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := 0; i < st.count; i++ {
		var sg *sudog
		if i < len(st.inline) {
			sg = st.inline[i]
		} else {
			sg = *(**sudog)(unsafe.Add(st.extra, uintptr(i-len(st.inline))*ptrSz))
		}
		releaseSudog(sg)
	}
}

//go:nosplit
func selectUnlockOrder(chans unsafe.Pointer, n int) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := n - 1; i >= 0; i-- {
		ch := *(**rtChan)(unsafe.Add(chans, uintptr(i)*ptrSz))
		if ch != nil {
			ch.lock.unlock()
		}
	}
}

//go:nosplit
func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool) {
	if cas0 == nil || ncases <= 0 {
		if rtCanSuspend() {
			gopark(waitReasonSelect)
			if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
				rtSynctestChanBlock(nil, rtCurrentG(), nil)
			}
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafChanNilResume))
			return -1, false
		}
		if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
			rtSynctestChanBlock(nil, rtCurrentG(), nil)
		}
		rtBlockForeverDeadlock()
		return -1, false
	}

	caseSz := unsafe.Sizeof(rtSelectCase{})
	defIdx := -1

	var inlineOrder [16]int
	var heapOrder unsafe.Pointer
	intSz := unsafe.Sizeof(int(0))
	if ncases > len(inlineOrder) {
		heapOrder = gcAllocObjectNoTrigger(uintptr(ncases)*intSz, true)
	}
	for i := 0; i < ncases; i++ {
		if heapOrder == nil {
			inlineOrder[i] = i
		} else {
			*(*int)(unsafe.Add(heapOrder, uintptr(i)*intSz)) = i
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.dir == 0 || c.dir == 3 {
			defIdx = i
		}
	}
	for i := ncases - 1; i > 0; i-- {
		j := int(rtFastrandn(uint32(i + 1)))
		if heapOrder == nil {
			inlineOrder[i], inlineOrder[j] = inlineOrder[j], inlineOrder[i]
		} else {
			pi := (*int)(unsafe.Add(heapOrder, uintptr(i)*intSz))
			pj := (*int)(unsafe.Add(heapOrder, uintptr(j)*intSz))
			*pi, *pj = *pj, *pi
		}
	}

	// Pass 1: non-blocking probe in randomized order (locks 1 channel at a time).
	for k := 0; k < ncases; k++ {
		var idx int
		if heapOrder == nil {
			idx = inlineOrder[k]
		} else {
			idx = *(*int)(unsafe.Add(heapOrder, uintptr(k)*intSz))
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		switch c.dir {
		case 1:
			if c.ch != nil {
				if chansend(c.ch, c.val, false) {
					return idx, false
				}
			}
		case 2:
			if c.ch != nil {
				if sel, ok := chanrecv(c.ch, c.val, false); sel {
					return idx, ok
				}
			}
		}
	}
	if defIdx >= 0 {
		return defIdx, false
	}

	// Build sorted unique channel lock order (ascending address prevents ABBA deadlock).
	ptrSz := unsafe.Sizeof(uintptr(0))
	var inlineLocks [16]*rtChan
	locksPtr := unsafe.Pointer(&inlineLocks[0])
	if ncases > len(inlineLocks) {
		locksPtr = gcAllocObjectNoTrigger(uintptr(ncases)*ptrSz, false)
	}
	nLocks := 0
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		ch := (*rtChan)(c.ch)
		addr := uintptr(c.ch)
		pos := 0
		dup := false
		for pos < nLocks {
			cur := *(**rtChan)(unsafe.Add(locksPtr, uintptr(pos)*ptrSz))
			curAddr := uintptr(unsafe.Pointer(cur))
			if curAddr == addr {
				dup = true
				break
			}
			if curAddr > addr {
				break
			}
			pos++
		}
		if dup {
			continue
		}
		for m := nLocks; m > pos; m-- {
			prev := *(**rtChan)(unsafe.Add(locksPtr, uintptr(m-1)*ptrSz))
			*(**rtChan)(unsafe.Add(locksPtr, uintptr(m)*ptrSz)) = prev
		}
		*(**rtChan)(unsafe.Add(locksPtr, uintptr(pos)*ptrSz)) = ch
		nLocks++
	}

	if nLocks == 0 {
		if rtCanSuspend() {
			gopark(waitReasonSelect)
			if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
				rtSynctestChanBlock(nil, rtCurrentG(), nil)
			}
			frame := coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{}))
			rtPublishLeafFrame(frame, rtResumeCodePtr(leafChanNilResume))
			return -1, false
		}
		if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
			rtSynctestChanBlock(nil, rtCurrentG(), nil)
		}
		rtBlockForeverDeadlock()
		return -1, false
	}

	// Pre-allocate selectWaitState and all sudogs strictly outside channel
	// locks so ch.lock never nests with gcHeapLock, rtSudogLock, or
	// rtCFramePoolLock.
	gp := rtCurrentG()
	st := (*selectWaitState)(rtAllocZeroed(unsafe.Sizeof(selectWaitState{})))
	if ncases > len(st.inline) {
		st.extra = rtAllocZeroed(uintptr(ncases-len(st.inline)) * ptrSz)
	}
	for k := 0; k < ncases; k++ {
		var idx int
		if heapOrder == nil {
			idx = inlineOrder[k]
		} else {
			idx = *(*int)(unsafe.Add(heapOrder, uintptr(k)*intSz))
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		sg := acquireSudog()
		sg.g = gp
		sg.ch = (*rtChan)(c.ch)
		sg.elem = c.val
		sg.isSelect = true
		sg.isSend = c.dir == 1
		sg.selectWon = &st.won
		sg.selectDone = &st.done
		sg.caseIdx = idx
		if st.count < len(st.inline) {
			st.inline[st.count] = sg
		} else {
			*(**sudog)(unsafe.Add(st.extra, uintptr(st.count-len(st.inline))*ptrSz)) = sg
		}
		st.count++
	}

	// Acquire all unique channel locks in ascending address order.
	for i := 0; i < nLocks; i++ {
		ch := *(**rtChan)(unsafe.Add(locksPtr, uintptr(i)*ptrSz))
		ch.lock.lock()
	}

	// Pass 2a: locked re-probe in randomized order to eliminate missed readiness.
	for k := 0; k < ncases; k++ {
		var idx int
		if heapOrder == nil {
			idx = inlineOrder[k]
		} else {
			idx = *(*int)(unsafe.Add(heapOrder, uintptr(k)*intSz))
		}
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if c.ch == nil {
			continue
		}
		ch := (*rtChan)(c.ch)
		switch c.dir {
		case 1:
			if sent, closed, wakeG := chansendTryLocked(ch, c.val); sent || closed {
				selectUnlockOrder(locksPtr, nLocks)
				selectReleaseUnusedSudogs(st)
				if closed {
					rtPanicSendClosed()
					return -1, false
				}
				if wakeG != nil {
					rtSynctestWakeAndReady(wakeG)
				}
				return idx, false
			}
		case 2:
			if sel, ok, wakeG := chanrecvTryLocked(ch, c.val); sel {
				selectUnlockOrder(locksPtr, nLocks)
				selectReleaseUnusedSudogs(st)
				if wakeG != nil {
					rtSynctestWakeAndReady(wakeG)
				}
				return idx, ok
			}
		}
	}

	// Pass 2b: enqueue pre-allocated sudogs while holding all channel locks.
	for i := 0; i < st.count; i++ {
		var sg *sudog
		if i < len(st.inline) {
			sg = st.inline[i]
		} else {
			sg = *(**sudog)(unsafe.Add(st.extra, uintptr(i-len(st.inline))*ptrSz))
		}
		if sg.isSend {
			sg.ch.sendq.enqueue(sg)
		} else {
			sg.ch.recvq.enqueue(sg)
		}
	}

	if rtCanSuspend() {
		gopark(waitReasonSelect)
		selectUnlockOrder(locksPtr, nLocks)
		if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
			rtSynctestSelectBlock(cas0, ncases, gp, &st.done)
		}
		frame := (*leafSelectFrame)(coroPoolAlloc(unsafe.Sizeof(leafSelectFrame{})))
		frame.st = st
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSelectResume))
		return -1, false
	}

	selectUnlockOrder(locksPtr, nLocks)
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestSelectBlock(cas0, ncases, gp, &st.done)
	}
	rtMainWaitFlag(&st.done)
	winner := (*sudog)(rtAtomicLoadPtr(&gp.param))
	rtAtomicStorePtr(&gp.param, nil)
	chosen := -1
	recvOK := false
	wasClosed := false
	if winner != nil {
		chosen = winner.caseIdx
		recvOK = winner.success
		wasClosed = winner.closed
	}
	selectCleanup(st, winner)
	if wasClosed {
		rtPanicSendClosed()
		return -1, false
	}
	return chosen, recvOK
}
