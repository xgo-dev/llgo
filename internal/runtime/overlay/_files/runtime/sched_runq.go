//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Lock-free per-P Chase-Lev bounded work-stealing ring buffers and global
// overflow runqueue for the M:N scheduler.

//go:nosplit
func globRunqPush(gp *g) {
	gp.schedNext = nil
	rtSchedLock.lock()
	if rtSched.globTail != nil {
		rtSched.globTail.schedNext = gp
		rtSched.globTail = gp
	} else {
		rtSched.globHead = gp
		rtSched.globTail = gp
	}
	rtAtomicXadd32(&rtSched.globLen, 1)
	rtSchedLock.unlock()
}

//go:nosplit
func globRunqPushBatch(head, tail *g, n uint32) {
	if head == nil || n == 0 {
		return
	}
	tail.schedNext = nil
	rtSchedLock.lock()
	if rtSched.globTail != nil {
		rtSched.globTail.schedNext = head
		rtSched.globTail = tail
	} else {
		rtSched.globHead = head
		rtSched.globTail = tail
	}
	rtAtomicXadd32(&rtSched.globLen, int32(n))
	rtSchedLock.unlock()
}

//go:nosplit
func globRunqPop(pp *pState, maxBatch uint32) *g {
	if rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 {
		return nil
	}
	rtSchedLock.lock()
	if rtSched.globHead == nil {
		rtSchedLock.unlock()
		return nil
	}
	gp := rtSched.globHead
	rtSched.globHead = gp.schedNext
	if rtSched.globHead == nil {
		rtSched.globTail = nil
	}
	gp.schedNext = nil
	rem := rtAtomicXadd32(&rtSched.globLen, -1)
	if pp != nil && maxBatch > 1 && rem > 0 {
		maxP := rtAtomicLoad32(&rtMaxProcsVal)
		if maxP < 1 {
			maxP = 1
		}
		n := uint32(rem)/maxP + 1
		if n > maxBatch-1 {
			n = maxBatch - 1
		}
		if n > uint32(rem) {
			n = uint32(rem)
		}
		for i := uint32(0); i < n && rtSched.globHead != nil; i++ {
			g2 := rtSched.globHead
			rtSched.globHead = g2.schedNext
			if rtSched.globHead == nil {
				rtSched.globTail = nil
			}
			g2.schedNext = nil
			rtAtomicXadd32(&rtSched.globLen, -1)
			t := pp.runqTail
			pp.runq[t&rtLocalQMask] = g2
			rtAtomicStore32(&pp.runqTail, t+1)
		}
	}
	rtSchedLock.unlock()
	if pp != nil && pp.directHandoffs != 0 {
		rtAtomicStore32(&pp.directHandoffs, 0)
	}
	return gp
}

//go:nosplit
func runqPut(gp *g, next bool) bool {
	if gp == nil {
		return false
	}
	mp := rtCurrentM()
	pp := (*pState)(mp.p)
	if pp == nil {
		globRunqPush(gp)
		return false
	}
	return pRunqPut(pp, gp, next)
}

// pRunqPut enqueues gp onto pp and reports true iff gp landed in an empty
// runnext while pp's local ring buffer was also empty (single-waiter handoff).
//
//go:nosplit
func pRunqPut(pp *pState, gp *g, next bool) bool {
	if rtMultiM == 0 {
		if next {
			old := (*g)(pp.runnext)
			rtAtomicStorePtr(&pp.runnext, unsafe.Pointer(gp))
			if old == nil {
				return pp.runqHead == pp.runqTail
			}
			gp = old
		}
		h := pp.runqHead
		t := pp.runqTail
		if t-h < rtLocalQSize {
			pp.runq[t&rtLocalQMask] = gp
			rtAtomicStore32(&pp.runqTail, t+1)
			return false
		}
		pRunqPutSlow(pp, gp, h, t)
		return false
	}
	if next {
		rtAtomicStore32(&pp.runnextGen, pp.runnextGen+1)
		old := (*g)(rtAtomicXchgPtr(&pp.runnext, unsafe.Pointer(gp)))
		if old == nil {
			h := rtAtomicLoad32(&pp.runqHead)
			t := pp.runqTail
			if h == t {
				return true
			}
			if pp.directHandoffs != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			return false
		}
		gp = old
	}
	if pp.directHandoffs != 0 {
		rtAtomicStore32(&pp.directHandoffs, 0)
	}
	for {
		h := rtAtomicLoad32(&pp.runqHead)
		t := pp.runqTail
		if t-h < rtLocalQSize {
			pp.runq[t&rtLocalQMask] = gp
			rtAtomicStore32(&pp.runqTail, t+1)
			return false
		}
		if pRunqPutSlow(pp, gp, h, t) {
			return false
		}
	}
}

//go:noinline
//go:nosplit
func pRunqPutSlow(pp *pState, gp *g, h, t uint32) bool {
	n := (t - h) / 2
	if n != rtLocalQSize/2 {
		return false
	}
	var batch [rtLocalQSize/2 + 1]*g
	for i := uint32(0); i < n; i++ {
		batch[i] = pp.runq[(h+i)&rtLocalQMask]
	}
	if rtMultiM != 0 {
		if !rtAtomicCas32(&pp.runqHead, h, h+n) {
			return false
		}
	} else {
		rtAtomicStore32(&pp.runqHead, h+n)
	}
	batch[n] = gp
	for i := uint32(0); i < n; i++ {
		batch[i].schedNext = batch[i+1]
	}
	globRunqPushBatch(batch[0], batch[n], n+1)
	return true
}

//go:nosplit
func pRunqGet(pp *pState) *g {
	if rtMultiM == 0 {
		if rn := (*g)(pp.runnext); rn != nil && (pp.runqHead == pp.runqTail || pp.runnextStreak < runnextStreakCap) {
			rtAtomicStorePtr(&pp.runnext, nil)
			if pp.runqHead != pp.runqTail {
				pp.runnextStreak++
			} else {
				pp.runnextStreak = 0
			}
			return rn
		}
		if pp.runqHead != pp.runqTail {
			gp := pp.runq[pp.runqHead&rtLocalQMask]
			rtAtomicStore32(&pp.runqHead, pp.runqHead+1)
			pp.runnextStreak = 0
			return gp
		}
		if rn := (*g)(pp.runnext); rn != nil {
			rtAtomicStorePtr(&pp.runnext, nil)
			pp.runnextStreak = 0
			return rn
		}
		return nil
	}

	h := rtAtomicLoad32(&pp.runqHead)
	t := pp.runqTail
	if rn := rtAtomicLoadPtr(&pp.runnext); rn != nil && (h == t || pp.runnextStreak < runnextStreakCap) {
		if rtAtomicCasPtr(&pp.runnext, rn, nil) {
			if h != t {
				pp.runnextStreak++
				if pp.directHandoffs != 0 {
					rtAtomicStore32(&pp.directHandoffs, 0)
				}
			} else {
				pp.runnextStreak = 0
				if dh := pp.directHandoffs; dh < 64 {
					rtAtomicStore32(&pp.directHandoffs, dh+1)
				}
			}
			return (*g)(rn)
		}
	}
	for {
		h = rtAtomicLoad32(&pp.runqHead)
		t = pp.runqTail
		if t == h {
			break
		}
		gp := pp.runq[h&rtLocalQMask]
		if rtAtomicCas32(&pp.runqHead, h, h+1) {
			pp.runnextStreak = 0
			if pp.directHandoffs != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			return gp
		}
	}
	if rn := rtAtomicLoadPtr(&pp.runnext); rn != nil {
		if rtAtomicCasPtr(&pp.runnext, rn, nil) {
			pp.runnextStreak = 0
			if dh := pp.directHandoffs; dh < 64 {
				rtAtomicStore32(&pp.directHandoffs, dh+1)
			}
			return (*g)(rn)
		}
	}
	if pp.directHandoffs != 0 {
		rtAtomicStore32(&pp.directHandoffs, 0)
	}
	return nil
}

//go:nosplit
func pRunqEmpty(pp *pState) bool {
	if pp == nil {
		return true
	}
	return rtAtomicLoadPtr(&pp.runnext) == nil &&
		rtAtomicLoad32(&pp.runqHead) == rtAtomicLoad32(&pp.runqTail)
}

//go:nosplit
func runqEmpty() bool {
	if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 {
		return false
	}
	mp := rtCurrentM()
	if mp != nil && !pRunqEmpty((*pState)(mp.p)) {
		return false
	}
	if rtMultiM != 0 {
		return !rtAnyPNonEmpty()
	}
	return true
}

//go:nosplit
func rtAnyPNonEmpty() bool {
	limit := int(rtAtomicLoad32(&rtActiveWorkers)) + 1
	if limit > rtMaxP {
		limit = rtMaxP
	}
	for i := 0; i < limit; i++ {
		if !pRunqEmpty(&rtAllP[i]) {
			return true
		}
	}
	return false
}

//go:nosplit
func rtAnyPDirectHandoff() bool {
	limit := int(rtAtomicLoad32(&rtActiveWorkers)) + 1
	if limit > rtMaxP {
		limit = rtMaxP
	}
	for i := 0; i < limit; i++ {
		if rtAtomicLoadRelaxed32(&rtAllP[i].directHandoffs) > 0 {
			return true
		}
	}
	return false
}

// rtAnyStealableWork reports whether any P has immediately stealable work
// (any ring-buffer entries, or a runnext slot on an idle/non-handoff P).
//
//go:nosplit
func rtAnyStealableWork() bool {
	limit := int(rtAtomicLoad32(&rtActiveWorkers)) + 1
	if limit > rtMaxP {
		limit = rtMaxP
	}
	for i := 0; i < limit; i++ {
		pp := &rtAllP[i]
		if rtAtomicLoad32(&pp.runqHead) != rtAtomicLoad32(&pp.runqTail) {
			return true
		}
		if rtAtomicLoadPtr(&pp.runnext) != nil {
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) == 0 ||
				pp.m == nil || rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&pp.m.cState))) != uint32(mCStateGo) {
				return true
			}
		}
	}
	return false
}

//go:nosplit
func pRunqDrainToGlobal(pp *pState) {
	if pp == nil {
		return
	}
	for {
		gp := pRunqGet(pp)
		if gp == nil {
			return
		}
		globRunqPush(gp)
	}
}

//go:nosplit
func pRunqSteal(dst, victim *pState, stealRunNext bool) *g {
	if victim == nil || dst == nil || dst == victim {
		return nil
	}
	for {
		h := rtAtomicLoad32(&victim.runqHead)
		t := rtAtomicLoad32(&victim.runqTail)
		n := t - h
		n = n - n/2
		if n == 0 {
			if stealRunNext {
				if rn := rtAtomicLoadPtr(&victim.runnext); rn != nil {
					if rtAtomicCasPtr(&victim.runnext, rn, nil) {
						rtAtomicStore32(&victim.directHandoffs, 0)
						return (*g)(rn)
					}
				}
			}
			return nil
		}
		if n > rtLocalQSize/2 {
			continue
		}
		dstTail := dst.runqTail
		dstHead := rtAtomicLoad32(&dst.runqHead)
		if dstTail-dstHead+n > rtLocalQSize {
			n = 1
		}
		for i := uint32(0); i < n-1; i++ {
			dst.runq[(dstTail+i)&rtLocalQMask] = victim.runq[(h+i)&rtLocalQMask]
		}
		last := victim.runq[(h+n-1)&rtLocalQMask]
		if rtAtomicCas32(&victim.runqHead, h, h+n) {
			if n > 1 {
				rtAtomicStore32(&dst.runqTail, dstTail+n-1)
			}
			return last
		}
	}
}

//go:nosplit
func rtStealWork(mp *mState, stealRunNext bool) *g {
	var seenP int32 = -1
	var seenG unsafe.Pointer
	var seenGen uint32
	return rtStealWorkHysteresis(mp, stealRunNext, &seenP, &seenG, &seenGen)
}

// rtStealWorkHysteresis steals immediately from any victim's ring buffer or
// idle/non-handoff runnext. When a busy victim is in direct-handoff mode
// (directHandoffs > 0), runnext is only stolen if the exact same (seenG, seenGen)
// pair sat unconsumed until forceHysteresis is true.
//
//go:nosplit
func rtStealWorkHysteresis(mp *mState, forceHysteresis bool, seenP *int32, seenG *unsafe.Pointer, seenGen *uint32) *g {
	pp := (*pState)(mp.p)
	if pp == nil {
		return nil
	}
	nProcs := int(rtAtomicLoad32(&rtActiveWorkers)) + 1
	if nProcs > rtMaxP {
		nProcs = rtMaxP
	}
	if nProcs <= 1 {
		return nil
	}
	start := int(rtFastrandn(uint32(nProcs)))
	// Pass 1: steal from victims' local ring buffers (and idle/non-handoff Ps' runnext).
	for i := 0; i < nProcs; i++ {
		idx := start + i
		if idx >= nProcs {
			idx -= nProcs
		}
		victim := &rtAllP[idx]
		if victim == pp {
			continue
		}
		victimIdle := victim.m == nil || rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&victim.m.cState))) != uint32(mCStateGo)
		stealRN := victimIdle || (forceHysteresis && rtAtomicLoadRelaxed32(&victim.directHandoffs) == 0)
		if gp := pRunqSteal(pp, victim, stealRN); gp != nil {
			if pp.directHandoffs != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			return gp
		}
		if *seenG == nil {
			if rn := rtAtomicLoadPtr(&victim.runnext); rn != nil {
				gen := rtAtomicLoad32(&victim.runnextGen)
				if rtAtomicLoadRelaxed32(&victim.directHandoffs) == 0 {
					if forceHysteresis && rtAtomicCasPtr(&victim.runnext, rn, nil) {
						rtAtomicStore32(&victim.directHandoffs, 0)
						return (*g)(rn)
					}
				}
				*seenP = int32(idx)
				*seenG = rn
				*seenGen = gen
			}
		}
	}
	if !forceHysteresis || *seenG == nil || *seenP < 0 || int(*seenP) >= nProcs {
		return nil
	}
	victim := &rtAllP[*seenP]
	if victim == pp {
		*seenP = -1
		*seenG = nil
		return nil
	}
	curG := rtAtomicLoadPtr(&victim.runnext)
	curGen := rtAtomicLoad32(&victim.runnextGen)
	if curG == *seenG && curGen == *seenGen {
		if rtAtomicCasPtr(&victim.runnext, curG, nil) {
			rtAtomicStore32(&victim.directHandoffs, 0)
			if pp.directHandoffs != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			*seenP = -1
			*seenG = nil
			return (*g)(curG)
		}
	}
	*seenP = -1
	*seenG = nil
	return nil
}

// --- Goroutine Pool & Root Scanning ---

//go:nosplit
func rtNextGoid(mp *mState) uint64 {
	if rtMultiM == 0 {
		id := rtSched.nextGoid
		if id < 2 {
			id = 2
		}
		rtSched.nextGoid = id + 1
		return id
	}
	if mp != nil {
		if mp.goidCache >= mp.goidCacheEnd {
			end := uint64(rtAtomicXadd64(&rtSched.nextGoid, goidBatchSize))
			mp.goidCache = end - goidBatchSize
			mp.goidCacheEnd = end
		}
		id := mp.goidCache
		mp.goidCache++
		return id
	}
	return uint64(rtAtomicXadd64(&rtSched.nextGoid, 1))
}

//go:nosplit
func rtAllocG() *g {
	mp := rtCurrentM()
	var gp *g
	if mp != nil && mp.gFreeCache != nil {
		gp = (*g)(mp.gFreeCache)
		mp.gFreeCache = unsafe.Pointer(gp.schedNext)
		mp.gFreeCacheCnt--
	} else {
		rtGPoolLock.lock()
		if rtSched.freeG != nil {
			gp = rtSched.freeG
			rtSched.freeG = gp.schedNext
			if mp != nil {
				for i := 1; i < gFreeBatchSize && rtSched.freeG != nil; i++ {
					g2 := rtSched.freeG
					rtSched.freeG = g2.schedNext
					g2.schedNext = (*g)(mp.gFreeCache)
					mp.gFreeCache = unsafe.Pointer(g2)
					mp.gFreeCacheCnt++
				}
			}
			rtGPoolLock.unlock()
		} else {
			rtGPoolLock.unlock()
			gp = (*g)(rtAllocZeroed(unsafe.Sizeof(g{})))
			rtGPoolLock.lock()
			gp.allNext = rtSched.allG
			rtSched.allG = gp
			rtGPoolLock.unlock()
			gp.goid = rtNextGoid(mp)
			return gp
		}
	}
	allNext := gp.allNext
	memclrNoHeapPointers(unsafe.Pointer(gp), unsafe.Sizeof(g{}))
	gp.allNext = allNext
	gp.goid = rtNextGoid(mp)
	return gp
}

//go:nosplit
func gcScanOneG(gp *g) {
	if gp == nil {
		return
	}
	if !gp.isMain {
		gcShade(unsafe.Pointer(gp))
	}
	if gp.status == gDead || gp.status == gIdle {
		return
	}
	if gp.gcFrame != nil {
		gcScanShadowStack(gp.gcFrame)
	}
	if gp.rootFrame != nil {
		gcScanCoroFrameChain(gp.rootFrame)
	}
	if gp.fn != nil {
		gcShade(gp.fn)
	}
	if gp.arg != nil {
		gcShade(gp.arg)
	}
	if gp.param != nil {
		gcShade(gp.param)
	}
	if gp.coroArg != nil {
		gcShade(unsafe.Pointer(gp.coroArg))
	}
	if gp.profLabels != nil {
		gcShade(gp.profLabels)
	}
	if gp.inlineSudogInUse {
		if gp.inlineSudog.elem != nil {
			gcShade(gp.inlineSudog.elem)
		}
		if gp.inlineSudog.ch != nil {
			gcShade(unsafe.Pointer(gp.inlineSudog.ch))
		}
	}
	if gp.inlineLeafInUse {
		if gp.inlineLeaf.frame.sg != nil {
			gcShade(unsafe.Pointer(gp.inlineLeaf.frame.sg))
		}
		gcShadeRangeWords(unsafe.Pointer(&gp.inlineLeaf.buf[0]), unsafe.Sizeof(gp.inlineLeaf.buf))
	}
}

// gcScanSchedRoots scans all scheduler-owned goroutines (runnable, parked,
// mainG, and pooled) and their exact shadow stacks / coroutine frame chains.
//
//go:nosplit
func gcScanSchedRoots() {
	if rtSched.mainInited {
		gcScanOneG(&rtSched.mainG)
	}
	for gp := rtSched.allG; gp != nil; gp = gp.allNext {
		gcScanOneG(gp)
	}
}

//go:nosplit
func rtFreeG(gp *g) {
	if gp == nil || gp.isMain {
		return
	}
	gp.status = gDead
	gp.parkState = gParkNone
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.fn = nil
	gp.arg = nil
	gp.param = nil
	gp.coroArg = nil
	gp.profLabels = nil
	gp.inlineSudogInUse = false
	gp.inlineLeafInUse = false
	gp.inlineSudog.g = nil
	gp.inlineSudog.elem = nil
	gp.inlineSudog.ch = nil
	gp.inlineLeaf.frame.sg = nil
	mp := rtCurrentM()
	if mp != nil {
		gp.schedNext = (*g)(mp.gFreeCache)
		mp.gFreeCache = unsafe.Pointer(gp)
		mp.gFreeCacheCnt++
		if mp.gFreeCacheCnt < gFreeCacheCap {
			return
		}
		var batchHead, batchTail *g
		for i := 0; i < gFreeBatchSize && mp.gFreeCache != nil; i++ {
			node := (*g)(mp.gFreeCache)
			mp.gFreeCache = unsafe.Pointer(node.schedNext)
			mp.gFreeCacheCnt--
			if batchHead == nil {
				batchHead = node
			} else {
				batchTail.schedNext = node
			}
			batchTail = node
		}
		if batchHead != nil {
			rtGPoolLock.lock()
			batchTail.schedNext = rtSched.freeG
			rtSched.freeG = batchHead
			rtGPoolLock.unlock()
		}
		return
	}
	rtGPoolLock.lock()
	gp.schedNext = rtSched.freeG
	rtSched.freeG = gp
	rtGPoolLock.unlock()
}

// --- Sudog Pool & Inline Leaf Channel Helpers ---

//go:nosplit
func acquireSudog() *sudog {
	if mp := rtCurrentM(); mp != nil && mp.sudogCache != nil {
		sg := (*sudog)(mp.sudogCache)
		mp.sudogCache = unsafe.Pointer(sg.next)
		mp.sudogCacheCnt--
		memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	rtSudogLock.lock()
	if sg := rtSudogPool; sg != nil {
		rtSudogPool = sg.next
		rtSudogLock.unlock()
		memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
		return sg
	}
	rtSudogLock.unlock()
	return (*sudog)(rtAllocZeroed(unsafe.Sizeof(sudog{})))
}

//go:noinline
//go:nosplit
func releaseSudogPool(sg *sudog) {
	memclrNoHeapPointers(unsafe.Pointer(sg), unsafe.Sizeof(sudog{}))
	if mp := rtCurrentM(); mp != nil && mp.sudogCacheCnt < sudogCacheCap {
		sg.next, mp.sudogCache = (*sudog)(mp.sudogCache), unsafe.Pointer(sg)
		mp.sudogCacheCnt++
		return
	}
	rtSudogLock.lock()
	sg.next, rtSudogPool = rtSudogPool, sg
	rtSudogLock.unlock()
}

//go:nosplit
func releaseSudog(sg *sudog) {
	if sg == nil {
		return
	}
	if sg.isInline {
		gp := sg.g
		sg.g, sg.elem, sg.ch, sg.completed = nil, nil, nil, 0
		if gp != nil {
			gp.inlineSudogInUse = false
		}
		return
	}
	releaseSudogPool(sg)
}

//go:nosplit
func rtChanCurG() (*g, bool) {
	t := rtCurTLS()
	mp, gp := t.m, (*g)(t.curG)
	if gp == nil && mp != nil && mp.isMain {
		gp = &rtSched.mainG
	}
	return gp, mp != nil && mp.activeLoop && gp != nil && (!gp.isMain || gp.isCoro)
}

//go:nosplit
func initInlineSudog(gp *g, ch *rtChan, elem unsafe.Pointer, isSend bool) *sudog {
	gp.inlineSudogInUse = true
	sg := &gp.inlineSudog
	sg.g, sg.next, sg.prev, sg.elem, sg.ch = gp, nil, nil, elem, ch
	sg.selectWon, sg.selectDone, sg.caseIdx = nil, nil, 0
	sg.isSelect, sg.isSend, sg.isInline = false, isSend, true
	sg.completed, sg.success, sg.closed = 0, false, false
	return sg
}

//go:nosplit
func initInlineLeafFrame(gp *g, sg *sudog, elemSize uintptr, hasOk bool) unsafe.Pointer {
	gp.inlineLeafInUse = true
	chdr := (*cframeHeader)(unsafe.Pointer(&gp.inlineLeaf.cframeRaw[0]))
	chdr.magic, chdr.class, chdr.flags, chdr.parent = cframeMagicInline, 0, 0, nil
	gp.inlineLeaf.frame.sg, gp.inlineLeaf.frame.elemSize, gp.inlineLeaf.frame.hasOk = sg, elemSize, hasOk
	return unsafe.Pointer(&gp.inlineLeaf.frame.hdr)
}
