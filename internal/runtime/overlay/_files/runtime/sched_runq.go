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
	return gp
}

//go:nosplit
func runqPut(gp *g, next bool) {
	if gp == nil {
		return
	}
	mp := rtCurrentM()
	pp := (*pState)(mp.p)
	if pp == nil {
		globRunqPush(gp)
		return
	}
	pRunqPut(pp, gp, next)
}

//go:nosplit
func pRunqPut(pp *pState, gp *g, next bool) {
	if rtMultiM == 0 {
		if next {
			old := (*g)(pp.runnext)
			pp.runnext = unsafe.Pointer(gp)
			if old == nil {
				return
			}
			gp = old
		}
		h := pp.runqHead
		t := pp.runqTail
		if t-h < rtLocalQSize {
			pp.runq[t&rtLocalQMask] = gp
			pp.runqTail = t + 1
			return
		}
		pRunqPutSlow(pp, gp, h, t)
		return
	}
	if next {
		old := (*g)(rtAtomicXchgPtr(&pp.runnext, unsafe.Pointer(gp)))
		if old == nil {
			return
		}
		gp = old
	}
	for {
		h := rtAtomicLoad32(&pp.runqHead)
		t := pp.runqTail
		if t-h < rtLocalQSize {
			pp.runq[t&rtLocalQMask] = gp
			rtAtomicStore32(&pp.runqTail, t+1)
			return
		}
		if pRunqPutSlow(pp, gp, h, t) {
			return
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
		pp.runqHead = h + n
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
			pp.runnext = nil
			if pp.runqHead != pp.runqTail {
				pp.runnextStreak++
			} else {
				pp.runnextStreak = 0
			}
			return rn
		}
		if pp.runqHead != pp.runqTail {
			gp := pp.runq[pp.runqHead&rtLocalQMask]
			pp.runqHead++
			pp.runnextStreak = 0
			return gp
		}
		if rn := (*g)(pp.runnext); rn != nil {
			pp.runnext = nil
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
			} else {
				pp.runnextStreak = 0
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
			return gp
		}
	}
	if rn := rtAtomicLoadPtr(&pp.runnext); rn != nil {
		if rtAtomicCasPtr(&pp.runnext, rn, nil) {
			pp.runnextStreak = 0
			return (*g)(rn)
		}
	}
	return nil
}

//go:nosplit
func pRunqEmpty(pp *pState) bool {
	if pp == nil {
		return true
	}
	if rtMultiM == 0 {
		return pp.runnext == nil && pp.runqHead == pp.runqTail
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
	// Pass 1: steal from victims' local ring buffers (and idle Ps' runnext).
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
		if gp := pRunqSteal(pp, victim, victimIdle); gp != nil {
			return gp
		}
	}
	if !stealRunNext {
		return nil
	}
	// Pass 2 (after spinning threshold): steal active Ps' runnext so a single
	// spawned goroutine whose parent stays busy in CPU work runs in parallel.
	for i := 0; i < nProcs; i++ {
		idx := start + i
		if idx >= nProcs {
			idx -= nProcs
		}
		victim := &rtAllP[idx]
		if victim == pp {
			continue
		}
		if gp := pRunqSteal(pp, victim, true); gp != nil {
			return gp
		}
	}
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
