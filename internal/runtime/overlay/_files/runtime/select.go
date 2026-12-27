//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go thread-safe randomized multi-case selectgo with lock-free Pass-1
// readiness hints, specialized 1/2-case fast paths, deterministic ascending
// channel lock ordering (ABBA deadlock-free), zero-alloc per-G cached 4-case
// selectWaitState with embedded inline sudogs, and inline g.inlineLeaf frames.

const (
	selectInlineSudogCap = 4
	selectExtraMaxCache  = 64
)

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
	won           uint32         // Atomic claim guard (0 -> 1 in claimSudog)
	done          uint32         // Atomic publish flag (0 -> 1 AFTER memmove/winner)
	winner        unsafe.Pointer // Atomic winning *sudog stored in claimSudog
	count         int
	smallExtraCap int
	extraCap      int
	extraOSBytes  uintptr
	cached        bool
	ownerG        *g
	inlineSudogs  [selectInlineSudogCap]sudog
	smallExtra    unsafe.Pointer // Bounded per-G <=64 *sudog spill array
	extra         unsafe.Pointer // Active spill array for count > selectInlineSudogCap
	osNext        *selectWaitState
	osPrev        *selectWaitState
}

type leafSelectFrame struct {
	hdr coroFrameHeader
	st  *selectWaitState
}

// chanCanSendHint performs a lock-free Acquire readiness check before locking
// ch. Checking qcount/recvq.head first and closedFlag second guarantees that a
// concurrent closechan (which stores closedFlag=1 Release before draining
// recvq) never creates a false negative when transitioning from waiter-ready
// to closed-ready.
//
//go:nosplit
func chanCanSendHint(ch *rtChan) bool {
	if ch.cap > 0 {
		if int(rtAtomicLoad32(&ch.qcount)) < ch.cap {
			return true
		}
		return rtAtomicLoad32(&ch.closedFlag) != 0
	}
	if rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&ch.recvq.head))) != nil {
		return true
	}
	return rtAtomicLoad32(&ch.closedFlag) != 0
}

// chanCanRecvHint performs a lock-free Acquire readiness check before locking
// ch. Checking qcount/sendq.head first and closedFlag second pairs with
// closechan's closedFlag=1 Release before queue drain.
//
//go:nosplit
func chanCanRecvHint(ch *rtChan) bool {
	if ch.cap > 0 {
		if rtAtomicLoad32(&ch.qcount) > 0 {
			return true
		}
		return rtAtomicLoad32(&ch.closedFlag) != 0
	}
	if rtAtomicLoadPtr((*unsafe.Pointer)(unsafe.Pointer(&ch.sendq.head))) != nil {
		return true
	}
	return rtAtomicLoad32(&ch.closedFlag) != 0
}

//go:nosplit
func selectCurM() *mState {
	if rtSingleMainM != 0 {
		return &gMainM
	}
	if mp := gTLS.m; mp != nil {
		return mp
	}
	return rtCurrentM()
}

//go:nosplit
func selectNextRand(x uint64) (uint64, uint32) {
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	return x, uint32((x * 0x2545f4914f6cdd1d) >> 32)
}

//go:nosplit
func chanLockRaw(ch *rtChan) {
	if rtAtomicCas32(&ch.lock.state, 0, 1) {
		return
	}
	ch.lock.lockSlow()
}

//go:nosplit
func chanUnlockRaw(ch *rtChan) {
	if rtAtomicXchg32(&ch.lock.state, 0) == 2 {
		osFutexWake(&ch.lock.state, 1)
	}
}

//go:nosplit
func selectLockOrderM(chans unsafe.Pointer, n int, mp *mState) {
	if mp != nil {
		mp.locks++
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := 0; i < n; i++ {
		if addr := *(*uintptr)(unsafe.Add(chans, uintptr(i)*ptrSz)); addr != 0 {
			chanLockRaw((*rtChan)(unsafe.Pointer(addr)))
		}
	}
}

//go:nosplit
func selectUnlockOrderM(chans unsafe.Pointer, n int, mp *mState) {
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := n - 1; i >= 0; i-- {
		if addr := *(*uintptr)(unsafe.Add(chans, uintptr(i)*ptrSz)); addr != 0 {
			chanUnlockRaw((*rtChan)(unsafe.Pointer(addr)))
		}
	}
	if mp != nil {
		mp.locks--
	}
}

//go:noinline
//go:nosplit
func selectSynctestCheckAll(cas0 unsafe.Pointer, ncases int) {
	caseSz := unsafe.Sizeof(rtSelectCase{})
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch != nil && (c.dir == 1 || c.dir == 2) {
			rtSynctestCheckChan(c.ch)
		}
	}
}

//go:noinline
//go:nosplit
func selectSeedRand(mp *mState) uint64 {
	x := uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15)
	if x == 0 {
		x = 0x2545f4914f6cdd1d
	}
	return x
}

//go:noinline
//go:nosplit
func selectAllocStateSlow(gp *g) *selectWaitState {
	st := (*selectWaitState)(rtAllocZeroed(unsafe.Sizeof(selectWaitState{})))
	if gp != nil && gp.fn == nil && !gp.hasFlag(gFlagHasCachedSelect|gFlagCachedSelectUse) {
		st.cached, st.ownerG = true, gp
		gp.fn = unsafe.Pointer(st)
		gp.setFlag(gFlagHasCachedSelect | gFlagCachedSelectUse)
	}
	return st
}

//go:nosplit
func chanLockM(ch *rtChan, mp *mState) {
	if rtMultiM == 0 {
		return
	}
	if mp != nil {
		mp.locks++
	}
	chanLockRaw(ch)
}

//go:nosplit
func chanUnlockM(ch *rtChan, mp *mState) {
	if rtMultiM == 0 {
		return
	}
	chanUnlockRaw(ch)
	if mp != nil {
		mp.locks--
	}
}

//go:nosplit
func selectTrySendHinted(ch *rtChan, val unsafe.Pointer, mp *mState) bool {
	chanLockM(ch, mp)
	if !ch.closed && ch.recvq.head == nil && int(ch.qcount) < ch.cap {
		if ch.elemSize == 8 && !ch.elemHasPtr && ch.buf != nil && val != nil && ((uintptr(ch.buf)|uintptr(val))&7) == 0 {
			*(*uint64)(unsafe.Add(ch.buf, uintptr(ch.sendIdx)*8)) = *(*uint64)(val)
		} else if ch.buf != nil && val != nil && ch.elemSize > 0 {
			chanCopyElem(unsafe.Add(ch.buf, uintptr(ch.sendIdx)*ch.elemSize), val, ch.elemSize, ch.elemHasPtr)
		}
		if ch.sendIdx++; ch.sendIdx >= ch.cap {
			ch.sendIdx = 0
		}
		chanIncQCount(ch, ch.qcount+1)
		chanUnlockM(ch, mp)
		return true
	}
	return selectTrySendSlow(ch, val, mp)
}

//go:nosplit
func selectTryRecvHinted(ch *rtChan, val unsafe.Pointer, mp *mState) (bool, bool) {
	chanLockM(ch, mp)
	if ch.qcount > 0 && ch.sendq.head == nil {
		if ch.elemSize == 8 && !ch.elemHasPtr && ch.buf != nil && (uintptr(ch.buf)&7) == 0 && (val == nil || (uintptr(val)&7) == 0) {
			src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*8)
			if val != nil {
				*(*uint64)(val) = *(*uint64)(src)
			}
			*(*uint64)(src) = 0
		} else if ch.buf != nil && ch.elemSize > 0 {
			src := unsafe.Add(ch.buf, uintptr(ch.recvIdx)*ch.elemSize)
			if val != nil {
				chanCopyElem(val, src, ch.elemSize, ch.elemHasPtr)
			}
			chanZeroElem(src, ch.elemSize, ch.elemHasPtr)
		}
		if ch.recvIdx++; ch.recvIdx >= ch.cap {
			ch.recvIdx = 0
		}
		chanIncQCount(ch, ch.qcount-1)
		chanUnlockM(ch, mp)
		return true, true
	}
	return selectTryRecvSlow(ch, val, mp)
}

//go:nosplit
func selectCheckCaseHint(c *rtSelectCase) bool {
	if c.ch == nil {
		return false
	}
	ch := (*rtChan)(c.ch)
	if c.dir == 1 {
		return chanCanSendHint(ch)
	}
	if c.dir == 2 {
		return chanCanRecvHint(ch)
	}
	return false
}

//go:noinline
//go:nosplit
func selectTryHintedCase(c *rtSelectCase, mp *mState) (bool, bool) {
	ch := (*rtChan)(c.ch)
	if mp == nil && rtMultiM != 0 {
		mp = selectCurM()
	}
	if c.dir == 1 {
		return selectTrySendHinted(ch, c.val, mp), false
	}
	if c.dir == 2 {
		return selectTryRecvHinted(ch, c.val, mp)
	}
	return false, false
}

//go:nosplit
func selectTryCaseInline(c *rtSelectCase, mp *mState) (bool, bool) {
	if !selectCheckCaseHint(c) {
		return false, false
	}
	return selectTryHintedCase(c, mp)
}

//go:nosplit
func initInlineSelectLeaf(gp *g, st *selectWaitState) unsafe.Pointer {
	gp.setFlag(gFlagInlineLeaf)
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	f := (*leafSelectFrame)(unsafe.Pointer(&gp.inlineLeaf.frame.hdr))
	f.st = st
	return unsafe.Pointer(&f.hdr)
}

//go:nosplit
func selectScrubInlineSudog(sg *sudog) {
	sg.g, sg.next, sg.prev, sg.elem, sg.ch, sg.selectState = nil, nil, nil, nil, nil, nil
	sg.completed, sg.meta = 0, 0
}

//go:nosplit
func selectResetState(st *selectWaitState, mp *mState) {
	st.count = 0
	rtAtomicStoreRelaxedPtr(&st.winner, nil)
	if st.extra != nil {
		if st.extraOSBytes != 0 {
			selectReleaseExtraOS(st, mp)
		} else if st.extra != st.smallExtra {
			extraPtr, extraCap := st.extra, st.extraCap
			st.extra, st.extraCap = nil, 0
			selectReleaseExtraManaged(extraPtr, extraCap, mp)
		} else {
			st.extra, st.extraCap = nil, 0
		}
	}
	rtAtomicStoreRelaxed32(&st.won, 0)
	rtAtomicStoreRelaxed32(&st.done, 0)
	if st.cached && st.ownerG != nil {
		st.ownerG.clearFlag(gFlagCachedSelectUse)
	}
}

//go:nosplit
func selectCleanup(st *selectWaitState, winner *sudog, mp *mState) {
	n := st.count
	nInline := n
	if nInline > selectInlineSudogCap {
		nInline = selectInlineSudogCap
	}
	if mp != nil {
		mp.locks++
	}
	base, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
	sgPtr := base
	for i := 0; i < nInline; i++ {
		sg := (*sudog)(sgPtr)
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
		selectScrubInlineSudog(sg)
		sgPtr = unsafe.Add(sgPtr, sgSz)
	}
	if mp != nil {
		mp.locks--
	}
	if n > selectInlineSudogCap && st.extra != nil {
		selectCleanupExtra(st, winner, mp)
	}
	selectResetState(st, mp)
}

//go:nosplit
func leafSelectResume(tls, frame, retOut unsafe.Pointer) int32 {
	f := (*leafSelectFrame)(frame)
	st := f.st
	if st == nil || rtAtomicLoad32(&st.done) == 0 {
		gopark(waitReasonSelect)
		return coroSuspended
	}
	var gp *g
	var mp *mState
	if tls != nil {
		t := (*tlsState)(tls)
		gp, mp = (*g)(t.curG), t.m
	}
	if gp == nil {
		gp = rtCurrentG()
	}
	if mp == nil {
		mp = selectCurM()
	}
	winner := (*sudog)(rtAtomicLoadPtr(&st.winner))
	rtAtomicStoreRelaxedPtr(&st.winner, nil)
	chosen, recvOK, wasClosed := -1, false, false
	if winner != nil {
		ws := rtAtomicLoadRelaxed32(&winner.completed)
		chosen, recvOK, wasClosed = winner.caseIdx(), (ws&sudogSuccessBit) != 0, (ws&sudogClosedBit) != 0
	}
	f.st = nil
	if gp != nil && frame == unsafe.Pointer(&gp.inlineLeaf.frame.hdr) {
		gp.inlineLeaf.cframeRaw[1] = 0
		gp.clearFlag(gFlagInlineLeaf)
	}
	n := st.count
	if n <= selectInlineSudogCap {
		if mp != nil {
			mp.locks++
		}
		sgPtr, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
		for i := 0; i < n; i++ {
			sg := (*sudog)(sgPtr)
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
			selectScrubInlineSudog(sg)
			sgPtr = unsafe.Add(sgPtr, sgSz)
		}
		if mp != nil {
			mp.locks--
		}
		selectResetState(st, mp)
	} else {
		selectCleanup(st, winner, mp)
	}
	if wasClosed {
		rtPanicSendClosed()
		return coroDone
	}
	if retOut != nil {
		res := (*rtSelectResult)(retOut)
		res.chosen, res.recvOK = chosen, recvOK
	}
	return coroDone
}

//go:noinline
//go:nosplit
func selectgoSmall(cas0 unsafe.Pointer, ncases int, pass1Done bool) (int, bool) {
	caseSz := unsafe.Sizeof(rtSelectCase{})
	t := rtCurTLS()
	mp := t.m

	if !pass1Done {
		var readyMask uint32
		firstReady, defIdx, nActive := -1, -1, 0
		for i := 0; i < ncases; i++ {
			c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
			if c.dir == 0 || c.dir == 3 {
				defIdx = i
				continue
			}
			if c.ch == nil || (c.dir != 1 && c.dir != 2) {
				continue
			}
			nActive++
			ch := (*rtChan)(c.ch)
			ready := false
			if c.dir == 1 {
				ready = chanCanSendHint(ch)
			} else {
				ready = chanCanRecvHint(ch)
			}
			if ready {
				if firstReady < 0 {
					firstReady = i
				}
				readyMask |= uint32(1) << uint(i)
			}
		}
		if readyMask != 0 {
			if (readyMask & (readyMask - 1)) == 0 {
				c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(firstReady)*caseSz))
				if done, ok := selectTryCaseInline(c, mp); done {
					return firstReady, ok
				}
			} else if done, idx, ok := selectTrySmallReadyMask(cas0, ncases, readyMask, mp); done {
				return idx, ok
			}
		}
		if defIdx >= 0 {
			if nActive <= 1 {
				return defIdx, false
			}
			return selectDefaultLockedSmall(cas0, ncases, defIdx, mp)
		}
	}

	// Detect all-nil blocking selects before allocating or attaching a
	// cachedSelect state so a forever-parked goroutine never retains unused
	// waiter memory.
	hasActive := false
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch != nil && (c.dir == 1 || c.dir == 2) {
			hasActive = true
			break
		}
	}
	if !hasActive {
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
		rtAtomicStoreRelaxed32(&st.won, 0)
		rtAtomicStoreRelaxed32(&st.done, 0)
		rtAtomicStoreRelaxedPtr(&st.winner, nil)
	} else {
		st = selectAllocStateSlow(gp)
	}
	base, sgSz := unsafe.Pointer(&st.inlineSudogs[0]), unsafe.Sizeof(sudog{})
	cnt := 0
	sgPtr := base
	for i := 0; i < ncases; i++ {
		c := (*rtSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		if c.ch == nil || (c.dir != 1 && c.dir != 2) {
			continue
		}
		sg := (*sudog)(sgPtr)
		sg.g, sg.ch, sg.elem, sg.selectState = gp, (*rtChan)(c.ch), c.val, st
		meta := uint32(i) & sudogMetaCaseMask
		if c.dir == 1 {
			meta |= sudogMetaSendBit
		}
		sg.completed, sg.meta = 0, meta
		sgPtr = unsafe.Add(sgPtr, sgSz)
		cnt++
	}
	st.count = cnt

	// Store unique sorted channel addresses as uintptr so the stack array stays
	// noscan and never escapes; all channels remain rooted via cas0 and st.
	// Always lock ch.lock unconditionally so a concurrent first foreign-thread
	// attach (gcExtEnableMultiM) can never race with queue mutation or Pass 2a.
	var locks [selectInlineSudogCap]uintptr
	locksPtr := unsafe.Pointer(&locks[0])
	nLocks := 0
	sgPtr = base
	for i := 0; i < cnt; i++ {
		addr := uintptr(unsafe.Pointer((*sudog)(sgPtr).ch))
		sgPtr = unsafe.Add(sgPtr, sgSz)
		nLocks = selectInsertUniqueAddr(locksPtr, nLocks, addr)
	}
	hasDup := nLocks < cnt
	selectLockOrderM(locksPtr, nLocks, mp)

	// Pass 2a: locked re-probe; compute bitmask inline so unready selects make
	// zero calls and keep TLS/mp live in registers across the lock region.
	var lockedReady uint32
	sgPtr = base
	for i := 0; i < cnt; i++ {
		sg := (*sudog)(sgPtr)
		ch := sg.ch
		if sg.isSend() {
			if ch.closed || ch.recvq.head != nil || int(ch.qcount) < ch.cap {
				lockedReady |= uint32(1) << uint(i)
			}
		} else if ch.closed || ch.qcount > 0 || ch.sendq.head != nil {
			lockedReady |= uint32(1) << uint(i)
		}
		sgPtr = unsafe.Add(sgPtr, sgSz)
	}
	if lockedReady != 0 {
		if done, idx, ok := selectPass2aSmallReady(locksPtr, nLocks, mp, st, lockedReady); done {
			return idx, ok
		}
	}

	// Pass 2b: enqueue inline sudogs while holding all channel locks.
	// Disjoint channel queues under simultaneously held locks are order-independent;
	// shuffle only when duplicate channels exist.
	if hasDup {
		selectEnqueueSmallShuffled(st, mp)
	} else {
		sgPtr = base
		for i := 0; i < cnt; i++ {
			sg := (*sudog)(sgPtr)
			if sg.isSend() {
				sg.ch.sendq.enqueue(sg)
			} else {
				sg.ch.recvq.enqueue(sg)
			}
			sgPtr = unsafe.Add(sgPtr, sgSz)
		}
	}

	if canSusp {
		goparkOnG(gp, waitReasonSelect)
		selectUnlockOrderM(locksPtr, nLocks, mp)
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
		hdr := (*coroFrameHeader)(frameRaw)
		hdr.child, hdr.resume, hdr.state, hdr.flags = nil, pc, 1, cframeFlagCFrame|cframeFlagLeaf
		t.suspFrame = frameRaw
		return -1, false
	}

	selectUnlockOrderM(locksPtr, nLocks, mp)
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestSelectBlock(cas0, ncases, gp, &st.done)
	}
	return selectMainWait(gp, mp, st)
}

//go:nosplit
func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool) {
	if cas0 == nil || ncases <= 0 {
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

	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) != 0 {
		selectSynctestCheckAll(cas0, ncases)
	}

	if ncases == 2 {
		c0 := (*rtSelectCase)(cas0)
		c1 := (*rtSelectCase)(unsafe.Add(cas0, unsafe.Sizeof(rtSelectCase{})))
		if c1.dir == 0 || c1.dir == 3 {
			if c0.dir == 0 || c0.dir == 3 {
				return 0, false
			}
			if selectCheckCaseHint(c0) {
				if done, ok := selectTryHintedCase(c0, nil); done {
					return 0, ok
				}
			}
			return 1, false
		}
		if c0.dir == 0 || c0.dir == 3 {
			if selectCheckCaseHint(c1) {
				if done, ok := selectTryHintedCase(c1, nil); done {
					return 1, ok
				}
			}
			return 0, false
		}
		mp := selectCurM()
		x := mp.randState
		if x == 0 {
			x = selectSeedRand(mp)
		}
		nx, r := selectNextRand(x)
		mp.randState = nx
		first, second := c0, c1
		firstIdx, secondIdx := 0, 1
		if (r & 1) != 0 {
			first, second = c1, c0
			firstIdx, secondIdx = 1, 0
		}
		if ch := (*rtChan)(first.ch); ch != nil {
			if first.dir == 1 {
				if chanCanSendHint(ch) && selectTrySendHinted(ch, first.val, mp) {
					return firstIdx, false
				}
			} else if first.dir == 2 {
				if chanCanRecvHint(ch) {
					if sel, ok := selectTryRecvHinted(ch, first.val, mp); sel {
						return firstIdx, ok
					}
				}
			}
		}
		if ch := (*rtChan)(second.ch); ch != nil {
			if second.dir == 1 {
				if chanCanSendHint(ch) && selectTrySendHinted(ch, second.val, mp) {
					return secondIdx, false
				}
			} else if second.dir == 2 {
				if chanCanRecvHint(ch) {
					if sel, ok := selectTryRecvHinted(ch, second.val, mp); sel {
						return secondIdx, ok
					}
				}
			}
		}
		return selectgoSmall(cas0, 2, true)
	}

	if ncases == 1 {
		c0 := (*rtSelectCase)(cas0)
		if c0.dir == 0 || c0.dir == 3 {
			return 0, false
		}
		if selectCheckCaseHint(c0) {
			if done, ok := selectTryHintedCase(c0, nil); done {
				return 0, ok
			}
		}
		return selectgoSmall(cas0, 1, true)
	}

	if ncases <= selectInlineSudogCap {
		return selectgoSmall(cas0, ncases, false)
	}
	return selectgoLarge(cas0, ncases)
}
