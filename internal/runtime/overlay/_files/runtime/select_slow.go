//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Cold-path and >4-case helpers for runtime.selectgo.

//go:noinline
//go:nosplit
func selectTrySendSlow(ch *rtChan, val unsafe.Pointer, mp *mState) bool {
	sent, closed, wakeG := chansendTryLocked(ch, val)
	chanUnlockM(ch, mp)
	if closed {
		rtPanicSendClosed()
		return true
	}
	if sent {
		if wakeG != nil {
			rtSynctestWakeAndReady(wakeG)
		}
		return true
	}
	return false
}

//go:noinline
//go:nosplit
func selectTryRecvSlow(ch *rtChan, val unsafe.Pointer, mp *mState) (bool, bool) {
	sel, ok, wakeG := chanrecvTryLocked(ch, val)
	chanUnlockM(ch, mp)
	if sel {
		if wakeG != nil {
			rtSynctestWakeAndReady(wakeG)
		}
		return true, ok
	}
	return false, false
}

//go:noinline
//go:nosplit
func selectCleanupExtra(st *selectWaitState, winner *sudog, mp *mState) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	extraN := st.count - selectInlineSudogCap
	if mp != nil {
		mp.locks++
	}
	for i := 0; i < extraN; i++ {
		slot := (**sudog)(unsafe.Add(st.extra, uintptr(i)*ptrSz))
		sg := *slot
		*slot = nil
		if sg == nil {
			continue
		}
		if sg != winner && sg.ch != nil {
			ch := sg.ch
			chanLockRaw(ch)
			if sg.isSend() {
				ch.sendq.remove(sg)
			} else {
				ch.recvq.remove(sg)
			}
			chanUnlockRaw(ch)
		}
		releaseSudog(sg)
	}
	if mp != nil {
		mp.locks--
	}
}

//go:noinline
//go:nosplit
func selectReleaseUnusedSudogs(st *selectWaitState, mp *mState) {
	n := st.count
	nInline := n
	if nInline > selectInlineSudogCap {
		nInline = selectInlineSudogCap
	}
	base, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
	for i := 0; i < nInline; i++ {
		selectScrubInlineSudog((*sudog)(unsafe.Add(base, uintptr(i)*sgSz)))
	}
	if n > selectInlineSudogCap && st.extra != nil {
		ptrSz := unsafe.Sizeof(uintptr(0))
		extraN := n - selectInlineSudogCap
		for i := 0; i < extraN; i++ {
			slot := (**sudog)(unsafe.Add(st.extra, uintptr(i)*ptrSz))
			sg := *slot
			*slot = nil
			releaseSudog(sg)
		}
	}
	selectResetState(st, mp)
}

//go:nosplit
func selectTryLockedOrder(cas0, ordPtr unsafe.Pointer, n int) (done, closedPanic bool, idx int, ok bool, wakeG *g) {
	caseSz, intSz := unsafe.Sizeof(rtSelectCase{}), unsafe.Sizeof(int(0))
	for k := 0; k < n; k++ {
		idx := *(*int)(unsafe.Add(ordPtr, uintptr(k)*intSz))
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if c.ch == nil {
			continue
		}
		ch := (*rtChan)(c.ch)
		if c.dir == 1 {
			if sent, closed, wg := chansendTryLocked(ch, c.val); sent || closed {
				return true, closed, idx, false, wg
			}
		} else if c.dir == 2 {
			if sel, recvOK, wg := chanrecvTryLocked(ch, c.val); sel {
				return true, false, idx, recvOK, wg
			}
		}
	}
	return false, false, -1, false, nil
}

//go:nosplit
func selectTryCaseNoPanic(c *rtSelectCase, mp *mState) (done, closedPanic, ok bool) {
	if !selectCheckCaseHint(c) {
		return false, false, false
	}
	ch := (*rtChan)(c.ch)
	if mp == nil {
		mp = selectCurM()
	}
	if c.dir == 1 {
		chanLockM(ch, mp)
		sent, closed, wakeG := chansendTryLocked(ch, c.val)
		chanUnlockM(ch, mp)
		if closed {
			return true, true, false
		}
		if sent {
			if wakeG != nil {
				rtSynctestWakeAndReady(wakeG)
			}
			return true, false, false
		}
		return false, false, false
	}
	if c.dir == 2 {
		sel, ok := selectTryRecvHinted(ch, c.val, mp)
		return sel, false, ok
	}
	return false, false, false
}

//go:noinline
//go:nosplit
func selectMainWait(gp *g, mp *mState, st *selectWaitState) (int, bool) {
	_ = gp
	rtMainWaitFlag(&st.done)
	winner := (*sudog)(rtAtomicLoadPtr(&st.winner))
	rtAtomicStoreRelaxedPtrWB(&st.winner, nil)
	chosen, recvOK, wasClosed := -1, false, false
	if winner != nil {
		ws := rtAtomicLoadRelaxed32(&winner.completed)
		chosen, recvOK, wasClosed = winner.caseIdx(), (ws&sudogSuccessBit) != 0, (ws&sudogClosedBit) != 0
	}
	selectCleanup(st, winner, mp)
	if wasClosed {
		rtPanicSendClosed()
		return -1, false
	}
	return chosen, recvOK
}

//go:noinline
//go:nosplit
func selectParkForever() (int, bool) {
	if rtCanSuspend() {
		gopark(waitReasonSelect)
		if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
			rtSynctestChanBlock(nil, rtCurrentG(), nil)
		}
		pc := rtLeafChanNilResumePC
		if pc == 0 {
			pc = rtResumeCodePtr(leafChanNilResume)
		}
		rtPublishLeafFrame(coroPoolAlloc(unsafe.Sizeof(coroFrameHeader{})), pc)
		return -1, false
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestChanBlock(nil, rtCurrentG(), nil)
	}
	rtBlockForeverDeadlock()
	return -1, false
}

//go:nosplit
func selectShuffleOrder(ordPtr unsafe.Pointer, n int, mp *mState) {
	if n <= 1 {
		return
	}
	if mp == nil {
		mp = selectCurM()
	}
	intSz := unsafe.Sizeof(int(0))
	rx := mp.randState
	if rx == 0 {
		rx = selectSeedRand(mp)
	}
	for i := n - 1; i > 0; i-- {
		var r uint32
		rx, r = selectNextRand(rx)
		j := int((uint64(r) * uint64(i+1)) >> 32)
		pi := (*int)(unsafe.Add(ordPtr, uintptr(i)*intSz))
		pj := (*int)(unsafe.Add(ordPtr, uintptr(j)*intSz))
		*pi, *pj = *pj, *pi
	}
	mp.randState = rx
}

//go:noinline
//go:nosplit
func selectTrySmallReadyMask(cas0 unsafe.Pointer, ncases int, mask uint32, mp *mState) (bool, int, bool) {
	caseSz, intSz := unsafe.Sizeof(rtSelectCase{}), unsafe.Sizeof(int(0))
	var ord [selectInlineSudogCap]int
	ordPtr := unsafe.Pointer(&ord[0])
	nReady := 0
	for i := 0; i < ncases; i++ {
		if (mask & (uint32(1) << uint(i))) != 0 {
			*(*int)(unsafe.Add(ordPtr, uintptr(nReady)*intSz)) = i
			nReady++
		}
	}
	selectShuffleOrder(ordPtr, nReady, mp)
	for k := 0; k < nReady; k++ {
		idx := *(*int)(unsafe.Add(ordPtr, uintptr(k)*intSz))
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if done, ok := selectTryCaseInline(c, mp); done {
			return true, idx, ok
		}
	}
	return false, -1, false
}

//go:nosplit
func selectInsertUniqueAddr(locksPtr unsafe.Pointer, nLocks int, addr uintptr) int {
	ptrSz := unsafe.Sizeof(uintptr(0))
	pos := 0
	for pos < nLocks {
		curAddr := *(*uintptr)(unsafe.Add(locksPtr, uintptr(pos)*ptrSz))
		if curAddr == addr {
			return nLocks
		}
		if curAddr > addr {
			break
		}
		pos++
	}
	for m := nLocks; m > pos; m-- {
		prev := *(*uintptr)(unsafe.Add(locksPtr, uintptr(m-1)*ptrSz))
		*(*uintptr)(unsafe.Add(locksPtr, uintptr(m)*ptrSz)) = prev
	}
	*(*uintptr)(unsafe.Add(locksPtr, uintptr(pos)*ptrSz)) = addr
	return nLocks + 1
}

//go:noinline
//go:nosplit
func selectPass2aSmallReady(locksPtr unsafe.Pointer, nLocks int, mp *mState, st *selectWaitState, mask uint32) (bool, int, bool) {
	intSz := unsafe.Sizeof(int(0))
	base, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
	var ord [selectInlineSudogCap]int
	ordPtr := unsafe.Pointer(&ord[0])
	nReady := 0
	for i := 0; i < st.count; i++ {
		if (mask & (uint32(1) << uint(i))) != 0 {
			*(*int)(unsafe.Add(ordPtr, uintptr(nReady)*intSz)) = i
			nReady++
		}
	}
	selectShuffleOrder(ordPtr, nReady, mp)
	for k := 0; k < nReady; k++ {
		si := *(*int)(unsafe.Add(ordPtr, uintptr(k)*intSz))
		sg := (*sudog)(unsafe.Add(base, uintptr(si)*sgSz))
		ch := sg.ch
		if sg.isSend() {
			if sent, closed, wakeG := chansendTryLocked(ch, sg.elem); sent || closed {
				idx := sg.caseIdx()
				selectUnlockOrderM(locksPtr, nLocks, mp)
				selectReleaseUnusedSudogs(st, mp)
				if closed {
					rtPanicSendClosed()
					return true, -1, false
				}
				if wakeG != nil {
					rtSynctestWakeAndReady(wakeG)
				}
				return true, idx, false
			}
		} else {
			if sel, ok, wakeG := chanrecvTryLocked(ch, sg.elem); sel {
				idx := sg.caseIdx()
				selectUnlockOrderM(locksPtr, nLocks, mp)
				selectReleaseUnusedSudogs(st, mp)
				if wakeG != nil {
					rtSynctestWakeAndReady(wakeG)
				}
				return true, idx, ok
			}
		}
	}
	return false, -1, false
}

//go:noinline
//go:nosplit
func selectEnqueueSmallShuffled(st *selectWaitState, mp *mState) {
	intSz := unsafe.Sizeof(int(0))
	var ord [selectInlineSudogCap]int
	ordPtr := unsafe.Pointer(&ord[0])
	for i := 0; i < st.count; i++ {
		*(*int)(unsafe.Add(ordPtr, uintptr(i)*intSz)) = i
	}
	selectShuffleOrder(ordPtr, st.count, mp)
	base, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
	for k := 0; k < st.count; k++ {
		si := *(*int)(unsafe.Add(ordPtr, uintptr(k)*intSz))
		sg := (*sudog)(unsafe.Add(base, uintptr(si)*sgSz))
		if sg.isSend() {
			sg.ch.sendq.enqueue(sg)
		} else {
			sg.ch.recvq.enqueue(sg)
		}
	}
}

//go:noinline
//go:nosplit
func selectDefaultLockedSmall(cas0 unsafe.Pointer, ncases, defIdx int, mp *mState) (int, bool) {
	caseSz, intSz := unsafe.Sizeof(rtSelectCase{}), unsafe.Sizeof(int(0))
	var locks [selectInlineSudogCap]uintptr
	locksPtr := unsafe.Pointer(&locks[0])
	nLocks := 0
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		nLocks = selectInsertUniqueAddr(locksPtr, nLocks, uintptr(c.ch))
	}
	if nLocks == 0 {
		return defIdx, false
	}
	selectLockOrderM(locksPtr, nLocks, mp)
	var ord [selectInlineSudogCap]int
	ordPtr := unsafe.Pointer(&ord[0])
	nReady := 0
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch == nil {
			continue
		}
		ch := (*rtChan)(c.ch)
		ready := false
		if c.dir == 1 {
			ready = ch.closed || ch.recvq.head != nil || int(ch.qcount) < ch.cap
		} else if c.dir == 2 {
			ready = ch.closed || ch.qcount > 0 || ch.sendq.head != nil
		}
		if ready {
			*(*int)(unsafe.Add(ordPtr, uintptr(nReady)*intSz)) = i
			nReady++
		}
	}
	if nReady == 0 {
		selectUnlockOrderM(locksPtr, nLocks, mp)
		return defIdx, false
	}
	selectShuffleOrder(ordPtr, nReady, mp)
	done, closedPanic, idx, ok, wakeG := selectTryLockedOrder(cas0, ordPtr, nReady)
	selectUnlockOrderM(locksPtr, nLocks, mp)
	if done {
		if closedPanic {
			rtPanicSendClosed()
			return -1, false
		}
		if wakeG != nil {
			rtSynctestWakeAndReady(wakeG)
		}
		return idx, ok
	}
	return defIdx, false
}

//go:nosplit
func selectSiftDownAddrs(locksPtr unsafe.Pointer, root, end int) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	for {
		child := root*2 + 1
		if child >= end {
			return
		}
		childPtr := (*uintptr)(unsafe.Add(locksPtr, uintptr(child)*ptrSz))
		swap := root
		swapPtr := (*uintptr)(unsafe.Add(locksPtr, uintptr(swap)*ptrSz))
		if *swapPtr < *childPtr {
			swap = child
			swapPtr = childPtr
		}
		right := child + 1
		if right < end {
			rightPtr := (*uintptr)(unsafe.Add(locksPtr, uintptr(right)*ptrSz))
			if *swapPtr < *rightPtr {
				swap = right
				swapPtr = rightPtr
			}
		}
		if swap == root {
			return
		}
		rootPtr := (*uintptr)(unsafe.Add(locksPtr, uintptr(root)*ptrSz))
		*rootPtr, *swapPtr = *swapPtr, *rootPtr
		root = swap
	}
}

// selectBuildLockOrderLarge collects active channel addresses into locksPtr,
// sorts them in ascending order in O(n log n) worst-case time with O(1) stack
// space (in-place heapsort), and deduplicates adjacent entries.
//
//go:nosplit
func selectBuildLockOrderLarge(cas0, locksPtr unsafe.Pointer, ncases int) int {
	caseSz, ptrSz := unsafe.Sizeof(rtSelectCase{}), unsafe.Sizeof(uintptr(0))
	n := 0
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		*(*uintptr)(unsafe.Add(locksPtr, uintptr(n)*ptrSz)) = uintptr(c.ch)
		n++
	}
	if n <= 1 {
		return n
	}
	for start := (n - 2) / 2; start >= 0; start-- {
		selectSiftDownAddrs(locksPtr, start, n)
	}
	for end := n - 1; end > 0; end-- {
		headPtr := (*uintptr)(locksPtr)
		endPtr := (*uintptr)(unsafe.Add(locksPtr, uintptr(end)*ptrSz))
		*headPtr, *endPtr = *endPtr, *headPtr
		selectSiftDownAddrs(locksPtr, 0, end)
	}
	unique := 1
	prev := *(*uintptr)(locksPtr)
	for i := 1; i < n; i++ {
		cur := *(*uintptr)(unsafe.Add(locksPtr, uintptr(i)*ptrSz))
		if cur != prev {
			*(*uintptr)(unsafe.Add(locksPtr, uintptr(unique)*ptrSz)) = cur
			prev = cur
			unique++
		}
	}
	return unique
}

//go:noinline
//go:nosplit
func selectDefaultLockedLarge(cas0, ordPtr, locksPtr unsafe.Pointer, ncases, defIdx int, mp *mState) (closedPanic bool, idx int, ok bool) {
	nLocks := selectBuildLockOrderLarge(cas0, locksPtr, ncases)
	if nLocks == 0 {
		return false, defIdx, false
	}
	selectLockOrderM(locksPtr, nLocks, mp)
	done, closed, chosen, recvOK, wakeG := selectTryLockedOrder(cas0, ordPtr, ncases)
	selectUnlockOrderM(locksPtr, nLocks, mp)
	if done {
		if !closed && wakeG != nil {
			rtSynctestWakeAndReady(wakeG)
		}
		return closed, chosen, recvOK
	}
	return false, defIdx, false
}

//go:noinline
//go:nosplit
func selectgoLarge(cas0 unsafe.Pointer, ncases int) (int, bool) {
	caseSz, intSz, ptrSz := unsafe.Sizeof(rtSelectCase{}), unsafe.Sizeof(int(0)), unsafe.Sizeof(uintptr(0))
	t := rtCurTLS()
	mp := t.m

	var inlineOrder [selectLargeInlineCap]int
	var inlineLocks [selectLargeInlineCap]uintptr
	ordPtr := unsafe.Pointer(&inlineOrder[0])
	locksPtr := unsafe.Pointer(&inlineLocks[0])
	var scratchPtr unsafe.Pointer
	var scratchCap uintptr
	if ncases > selectLargeInlineCap {
		ordBytes := uintptr(ncases) * intSz
		needBytes := ordBytes + uintptr(ncases)*ptrSz
		scratchPtr, scratchCap = selectAcquireScratch(needBytes, mp)
		ordPtr = scratchPtr
		locksPtr = unsafe.Add(scratchPtr, ordBytes)
	}
	defIdx, nActive := -1, 0
	for i := 0; i < ncases; i++ {
		*(*int)(unsafe.Add(ordPtr, uintptr(i)*intSz)) = i
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.dir == 0 || c.dir == 3 {
			defIdx = i
		} else if c.ch != nil && (c.dir == 1 || c.dir == 2) {
			nActive++
		}
	}
	selectShuffleOrder(ordPtr, ncases, mp)

	for k := 0; k < ncases; k++ {
		idx := *(*int)(unsafe.Add(ordPtr, uintptr(k)*intSz))
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if done, closedPanic, ok := selectTryCaseNoPanic(c, mp); done {
			selectReleaseScratch(scratchPtr, scratchCap, mp)
			if closedPanic {
				rtPanicSendClosed()
				return -1, false
			}
			return idx, ok
		}
	}
	if defIdx >= 0 {
		if nActive <= 1 {
			selectReleaseScratch(scratchPtr, scratchCap, mp)
			return defIdx, false
		}
		closedPanic, idx, ok := selectDefaultLockedLarge(cas0, ordPtr, locksPtr, ncases, defIdx, mp)
		selectReleaseScratch(scratchPtr, scratchCap, mp)
		if closedPanic {
			rtPanicSendClosed()
			return -1, false
		}
		return idx, ok
	}

	nLocks := selectBuildLockOrderLarge(cas0, locksPtr, ncases)
	if nLocks == 0 {
		selectReleaseScratch(scratchPtr, scratchCap, mp)
		return selectParkForever()
	}

	gp := (*g)(t.curG)
	if gp == nil && mp != nil && mp.isMain && rtAtomicLoadRelaxed32(&rtSched.mainG.isMainCoro) == 0 {
		gp = &rtSched.mainG
	}
	canSusp := mp != nil && mp.activeLoop && gp != nil && (!gp.isMain || gp.isCoro || rtAtomicLoadRelaxed32(&gp.isMainCoro) != 0) && gp.lockedCount == 0
	var st *selectWaitState
	if gp != nil && (gp.flags&(gFlagHasCachedSelect|gFlagCachedSelectUse)) == gFlagHasCachedSelect {
		gp.setFlag(gFlagCachedSelectUse)
		st = (*selectWaitState)(gp.fn)
		st.count = 0
		rtAtomicStoreRelaxed32(&st.won, 0)
		rtAtomicStoreRelaxed32(&st.done, 0)
		rtAtomicStoreRelaxedPtrWB(&st.winner, nil)
	} else {
		st = selectAllocStateSlow(gp)
	}
	if nActive > selectInlineSudogCap {
		needExtra := nActive - selectInlineSudogCap
		if needExtra <= selectExtraMaxCache {
			if needExtra > st.smallExtraCap {
				st.smallExtra = rtAllocZeroed(uintptr(needExtra) * ptrSz)
				st.smallExtraCap = needExtra
			}
			st.extra = st.smallExtra
			st.extraCap = st.smallExtraCap
		} else {
			selectAcquireExtra(st, needExtra, mp)
		}
	}
	base, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
	for k := 0; k < ncases; k++ {
		idx := *(*int)(unsafe.Add(ordPtr, uintptr(k)*intSz))
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(idx)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		var sg *sudog
		if st.count < selectInlineSudogCap {
			sg = (*sudog)(unsafe.Add(base, uintptr(st.count)*sgSz))
		} else {
			sg = acquireSudog()
			*(**sudog)(unsafe.Add(st.extra, uintptr(st.count-selectInlineSudogCap)*ptrSz)) = sg
		}
		sg.g, sg.ch, sg.elem, sg.selectState = gp, (*rtChan)(c.ch), c.val, st
		meta := uint32(idx) & sudogMetaCaseMask
		if c.dir == 1 {
			meta |= sudogMetaSendBit
		}
		sg.completed, sg.meta = 0, meta
		st.count++
	}

	selectLockOrderM(locksPtr, nLocks, mp)
	if done, closedPanic, idx, ok, wakeG := selectTryLockedOrder(cas0, ordPtr, ncases); done {
		selectUnlockOrderM(locksPtr, nLocks, mp)
		selectReleaseUnusedSudogs(st, mp)
		selectReleaseScratch(scratchPtr, scratchCap, mp)
		if closedPanic {
			rtPanicSendClosed()
			return -1, false
		}
		if wakeG != nil {
			rtSynctestWakeAndReady(wakeG)
		}
		return idx, ok
	}
	for i := 0; i < st.count; i++ {
		var sg *sudog
		if i < selectInlineSudogCap {
			sg = (*sudog)(unsafe.Add(base, uintptr(i)*sgSz))
		} else {
			sg = *(**sudog)(unsafe.Add(st.extra, uintptr(i-selectInlineSudogCap)*ptrSz))
		}
		if sg.isSend() {
			sg.ch.sendq.enqueue(sg)
		} else {
			sg.ch.recvq.enqueue(sg)
		}
	}
	if canSusp {
		goparkOnG(gp, waitReasonSelect)
		selectUnlockOrderM(locksPtr, nLocks, mp)
		selectReleaseScratch(scratchPtr, scratchCap, mp)
		if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
			rtSynctestSelectBlock(cas0, ncases, gp, &st.done)
		}
		var frameRaw unsafe.Pointer
		if !gp.hasFlag(gFlagInlineLeaf) {
			frameRaw = initInlineSelectLeaf(gp, st)
		} else {
			frame := (*leafSelectFrame)(coroPoolAlloc(unsafe.Sizeof(leafSelectFrame{})))
			frame.st = st
			frameRaw = unsafe.Pointer(frame)
		}
		pc := rtLeafSelectResumePC
		if pc == 0 {
			pc = rtResumeCodePtr(leafSelectResume)
		}
		rtPublishLeafFrame(frameRaw, pc)
		return -1, false
	}
	selectUnlockOrderM(locksPtr, nLocks, mp)
	selectReleaseScratch(scratchPtr, scratchCap, mp)
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestSelectBlock(cas0, ncases, gp, &st.done)
	}
	return selectMainWait(gp, mp, st)
}
