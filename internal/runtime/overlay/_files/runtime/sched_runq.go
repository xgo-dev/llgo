//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Lock-free per-P Chase-Lev bounded work-stealing ring buffers and global
// overflow runqueue for the M:N scheduler.

//go:nosplit
//go:nowritebarrierrec
func pRunqSlotLoad(pp *pState, idx uint32) *g {
	return (*g)(rtAtomicLoadRelaxedPtr((*unsafe.Pointer)(unsafe.Pointer(&pp.runq[idx&rtLocalQMask]))))
}

//go:nosplit
//go:nowritebarrierrec
func pRunqSlotStore(pp *pState, idx uint32, gp *g) {
	rtAtomicStoreRelaxedPtr((*unsafe.Pointer)(unsafe.Pointer(&pp.runq[idx&rtLocalQMask])), unsafe.Pointer(gp))
}

//go:nosplit
//go:nowritebarrierrec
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
	if rtSchedStatsOn {
		rtSchedStatIncRunqPutGlobal()
	}
	if rtDSimOn {
		dsimOnGReady(gp)
	}
}

//go:nosplit
//go:nowritebarrierrec
func globRunqPushBatch(head, tail *g, n uint32) {
	if head == nil || n == 0 {
		return
	}
	tail.schedNext = nil
	if rtDSimOn {
		cur := head
		for i := uint32(0); i < n && cur != nil; i++ {
			dsimOnGReady(cur)
			if cur == tail {
				break
			}
			cur = cur.schedNext
		}
	}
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
	if rtSchedStatsOn {
		rtSchedStatIncRunqPutGlobal()
	}
}

const rtGlobPopPeriodicCap = 16

//go:nosplit
//go:nowritebarrierrec
func globRunqPop(pp *pState, maxPop uint32) *g {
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
	if pp != nil && maxPop > 1 && rem > 0 {
		maxP := rtAtomicLoad32(&rtMaxProcsVal)
		if maxP < 1 {
			maxP = 1
		}
		if uint32(pp.id) < maxP {
			// Fair-share split: gp already took 1 item, so only pull additional
			// items when rem >= maxP (ensuring <= maxP items distribute
			// 1-per-waking-P instead of starving sibling woken Ms), bounded by
			// available free slots in pp.runq so periodic non-empty checks
			// never overwrite queued local goroutines.
			n := uint32(rem) / maxP
			if n > maxPop-1 {
				n = maxPop - 1
			}
			if n > uint32(rem) {
				n = uint32(rem)
			}
			h := rtAtomicLoad32(&pp.runqHead)
			t := pp.runqTail
			used := t - h
			if used < rtLocalQSize {
				free := rtLocalQSize - used
				if n > free {
					n = free
				}
				var pulled uint32
				for pulled < n && rtSched.globHead != nil {
					g2 := rtSched.globHead
					rtSched.globHead = g2.schedNext
					if rtSched.globHead == nil {
						rtSched.globTail = nil
					}
					g2.schedNext = nil
					pRunqSlotStore(pp, t, g2)
					t++
					pulled++
				}
				if pulled > 0 {
					rtAtomicStore32(&pp.runqTail, t)
					rtAtomicXadd32(&rtSched.globLen, -int32(pulled))
				}
			}
		}
	}
	rtSchedLock.unlock()
	if pp != nil && rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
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
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	if pp == nil {
		globRunqPush(gp)
		return false
	}
	return pRunqPut(pp, gp, next)
}

// pRunqPut enqueues gp onto pp. When next is true, it reports true iff gp
// landed in an empty runnext while pp's local ring buffer was also empty
// (single-waiter handoff). When next is false, it reports true iff gp landed
// as the sole runnable goroutine on pp (both ring and runnext were empty).
//
//go:nosplit
//go:nowritebarrierrec
func pRunqPut(pp *pState, gp *g, next bool) bool {
	if pp == nil {
		globRunqPush(gp)
		return false
	}
	if rtMultiM == 0 {
		if rtSchedStatsOn {
			rtSchedStatIncRunqPutLocal()
		}
		if next {
			old := (*g)(pp.runnext)
			rtAtomicStoreRelaxedPtr(&pp.runnext, unsafe.Pointer(gp))
			if old == nil {
				return pp.runqHead == pp.runqTail
			}
			gp = old
		}
		h := pp.runqHead
		t := pp.runqTail
		if t-h < rtLocalQSize {
			pRunqSlotStore(pp, t, gp)
			rtAtomicStoreRelaxed32(&pp.runqTail, t+1)
			return false
		}
		pRunqPutSlow(pp, gp, h, t)
		return false
	}
	if pp.id >= rtNumProcs() {
		globRunqPush(gp)
		return false
	}
	if rtSchedStatsOn {
		rtSchedStatIncRunqPutLocal()
	}
	if rtDSimOn {
		dsimOnGReady(gp)
	}
	if next {
		rtAtomicStoreRelaxed32(&pp.runnextGen, pp.runnextGen+1)
		old := (*g)(rtAtomicXchgPtr(&pp.runnext, unsafe.Pointer(gp)))
		if old == nil {
			h := rtAtomicLoad32(&pp.runqHead)
			t := pp.runqTail
			if h == t {
				return true
			}
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			return false
		}
		gp = old
	}
	if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
		rtAtomicStore32(&pp.directHandoffs, 0)
	}
	for {
		h := rtAtomicLoad32(&pp.runqHead)
		t := pp.runqTail
		if t-h < rtLocalQSize {
			pRunqSlotStore(pp, t, gp)
			rtAtomicStore32(&pp.runqTail, t+1)
			return !next && h == t && rtAtomicLoadPtr(&pp.runnext) == nil
		}
		if pRunqPutSlow(pp, gp, h, t) {
			return false
		}
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func pRunqPutSlow(pp *pState, gp *g, h, t uint32) bool {
	n := (t - h) / 2
	if n != rtLocalQSize/2 {
		return false
	}
	var batch [rtLocalQSize/2 + 1]*g
	for i := uint32(0); i < n; i++ {
		batch[i] = pRunqSlotLoad(pp, h+i)
	}
	if rtMultiM != 0 {
		if !rtAtomicCas32(&pp.runqHead, h, h+n) {
			return false
		}
	} else {
		rtAtomicStoreRelaxed32(&pp.runqHead, h+n)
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
		if rn := (*g)(pp.runnext); rn != nil && (pp.runqHead == pp.runqTail || rtRunnextSliceAllows(pp)) {
			rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
			pp.runnextStreak = 0
			if pp.runqHead == pp.runqTail {
				pp.runnextSliceStart = 0
			}
			return rn
		}
		if pp.runqHead != pp.runqTail {
			gp := pRunqSlotLoad(pp, pp.runqHead)
			rtAtomicStoreRelaxed32(&pp.runqHead, pp.runqHead+1)
			pp.runnextStreak = 0
			pp.runnextSliceStart = 0
			return gp
		}
		if rn := (*g)(pp.runnext); rn != nil {
			rtAtomicStoreRelaxedPtr(&pp.runnext, nil)
			pp.runnextStreak = 0
			pp.runnextSliceStart = 0
			return rn
		}
		return nil
	}

	h := rtAtomicLoad32(&pp.runqHead)
	t := pp.runqTail
	if rn := rtAtomicLoadPtr(&pp.runnext); rn != nil && (h == t || rtRunnextSliceAllows(pp)) {
		if rtAtomicCasPtr(&pp.runnext, rn, nil) {
			if h != t {
				pp.runnextStreak++
				if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
					rtAtomicStore32(&pp.directHandoffs, 0)
				}
			} else {
				pp.runnextStreak = 0
				pp.runnextSliceStart = 0
				if dh := rtAtomicLoadRelaxed32(&pp.directHandoffs); dh < 64 {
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
		gp := pRunqSlotLoad(pp, h)
		if rtAtomicCas32(&pp.runqHead, h, h+1) {
			pp.runnextStreak = 0
			pp.runnextSliceStart = 0
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			return gp
		}
	}
	if rn := rtAtomicLoadPtr(&pp.runnext); rn != nil {
		if rtAtomicCasPtr(&pp.runnext, rn, nil) {
			pp.runnextStreak = 0
			pp.runnextSliceStart = 0
			if dh := rtAtomicLoadRelaxed32(&pp.directHandoffs); dh < 64 {
				rtAtomicStore32(&pp.directHandoffs, dh+1)
			}
			return (*g)(rn)
		}
	}
	if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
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
	am := rtAtomicLoad64(&rtActivePMask) | 1
	for am != 0 {
		i := rtTrailingZeros64(am)
		am &= am - 1
		if i >= rtMaxP {
			break
		}
		if !pRunqEmpty(&rtAllP[i]) {
			return true
		}
	}
	return false
}

//go:nosplit
func rtAnyIdlePHasWork() bool {
	valid := rtValidPMask(rtNumProcs())
	im := (valid &^ rtAtomicLoad64(&rtRunningPMask)) & rtAtomicLoad64(&rtActivePMask)
	for im != 0 {
		i := rtTrailingZeros64(im)
		im &= im - 1
		if i >= rtMaxP {
			break
		}
		if !pRunqEmpty(&rtAllP[i]) {
			return true
		}
	}
	return false
}

//go:nosplit
func rtAnyPDirectHandoff() bool {
	am := rtAtomicLoad64(&rtActivePMask)
	for am != 0 {
		i := rtTrailingZeros64(am)
		am &= am - 1
		if i >= rtMaxP {
			break
		}
		if rtAtomicLoadRelaxed32(&rtAllP[i].directHandoffs) > 0 {
			return true
		}
	}
	return false
}

// rtAnyStealableWork reports whether any active P has immediately stealable
// work (any ring-buffer entries, or a runnext slot on an idle/non-handoff/in-C P).
//
//go:nosplit
func rtAnyStealableWork() bool {
	runMask := rtAtomicLoad64(&rtRunningPMask)
	am := rtAtomicLoad64(&rtActivePMask) | 1
	for am != 0 {
		i := rtTrailingZeros64(am)
		am &= am - 1
		if i >= rtMaxP {
			break
		}
		pp := &rtAllP[i]
		if rtAtomicLoad32(&pp.runqHead) != rtAtomicLoad32(&pp.runqTail) {
			return true
		}
		if rtAtomicLoadPtr(&pp.runnext) != nil {
			isIdle := (runMask & (uint64(1) << i)) == 0
			vm := (*mState)(rtAtomicLoadPtr(&pp.m))
			if isIdle || rtAtomicLoadRelaxed32(&pp.directHandoffs) == 0 ||
				vm == nil || int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&vm.cState)))) != mCStateGo {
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
//go:nowritebarrierrec
func pRunqSteal(dst, victim *pState, stealRunNext bool) *g {
	return pRunqStealMin(dst, victim, 1, stealRunNext)
}

//go:nosplit
//go:nowritebarrierrec
func pRunqStealMin(dst, victim *pState, minLen uint32, stealRunNext bool) *g {
	if victim == nil || dst == nil || dst == victim {
		return nil
	}
	if minLen < 1 {
		minLen = 1
	}
	for {
		h := rtAtomicLoad32(&victim.runqHead)
		t := rtAtomicLoad32(&victim.runqTail)
		qlen := t - h
		if qlen > rtLocalQSize {
			continue
		}
		if qlen < minLen {
			if qlen == 0 && stealRunNext {
				if rn := rtAtomicLoadPtr(&victim.runnext); rn != nil {
					if rtAtomicCasPtr(&victim.runnext, rn, nil) {
						rtAtomicStore32(&victim.directHandoffs, 0)
						if rtSchedStatsOn {
							rtSchedStatIncRunqSteal()
						}
						if rtDSimOn {
							dsimOnSteal(dst, victim, (*g)(rn))
						}
						return (*g)(rn)
					}
				}
			}
			return nil
		}
		n := qlen - qlen/2
		dstTail := dst.runqTail
		dstHead := rtAtomicLoad32(&dst.runqHead)
		if dstTail-dstHead+n > rtLocalQSize {
			n = 1
		}
		for i := uint32(0); i < n-1; i++ {
			pRunqSlotStore(dst, dstTail+i, pRunqSlotLoad(victim, h+i))
		}
		last := pRunqSlotLoad(victim, h+n-1)
		if rtAtomicCas32(&victim.runqHead, h, h+n) {
			if n > 1 {
				rtAtomicStore32(&dst.runqTail, dstTail+n-1)
			}
			if rtSchedStatsOn {
				rtSchedStatIncRunqSteal()
			}
			if rtDSimOn {
				dsimOnSteal(dst, victim, last)
			}
			return last
		}
	}
}

//go:nosplit
func rtStealWork(mp *mState, stealRunNext bool) *g {
	return rtStealWorkHysteresis(mp, 1, stealRunNext, nil, nil, nil)
}

// rtStealWorkHysteresis steals from active victims' ring buffers or idle/in-C/
// non-handoff runnext using rtActivePMask. For running victims, minBatch sets
// the minimum ring length required before stealing (idle/in-C victims always
// steal with minBatch=1), allowing burst producers to batch steals cleanly
// without cache-line ping-pong while spin probes relax minBatch down to 1.
//
//go:nosplit
func rtStealWorkHysteresis(mp *mState, minBatch uint32, forceHysteresis bool, seenP *int32, seenG *unsafe.Pointer, seenGen *uint32) *g {
	pp := (*pState)(mp.p)
	if pp == nil {
		return nil
	}
	mask := (rtAtomicLoad64(&rtActivePMask) | 1) &^ (uint64(1) << uint32(pp.id))
	if mask == 0 {
		return nil
	}
	runMask := rtAtomicLoad64(&rtRunningPMask)
	rot := rtFastrandn(64)
	rmask := mask
	if rot != 0 {
		rmask = (mask >> rot) | (mask << (64 - rot))
	}
	for rmask != 0 {
		bit := rtTrailingZeros64(rmask)
		rmask &= rmask - 1
		idx := int32((bit + rot) & 63)
		if idx >= rtMaxP || idx == pp.id {
			continue
		}
		victim := &rtAllP[idx]
		victimIdle := (runMask & (uint64(1) << uint32(idx))) == 0
		needLen := minBatch
		if victimIdle || needLen < 1 {
			needLen = 1
		}
		// Try stealing from victim's ring buffer first without touching victim.m
		// or victim.runnext unless the ring has fewer than needLen entries.
		if gp := pRunqStealMin(pp, victim, needLen, false); gp != nil {
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			return gp
		}
		if !victimIdle {
			vm := (*mState)(rtAtomicLoadPtr(&victim.m))
			victimIdle = vm == nil || int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&vm.cState)))) != mCStateGo
			if victimIdle && needLen > 1 {
				if gp := pRunqStealMin(pp, victim, 1, false); gp != nil {
					if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
						rtAtomicStore32(&pp.directHandoffs, 0)
					}
					return gp
				}
			}
		}
		stealRN := victimIdle || (forceHysteresis && rtAtomicLoadRelaxed32(&victim.directHandoffs) == 0)
		if stealRN {
			if rn := rtAtomicLoadPtr(&victim.runnext); rn != nil {
				if rtAtomicCasPtr(&victim.runnext, rn, nil) {
					rtAtomicStore32(&victim.directHandoffs, 0)
					if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
						rtAtomicStore32(&pp.directHandoffs, 0)
					}
					if rtSchedStatsOn {
						rtSchedStatIncRunqSteal()
					}
					if rtDSimOn {
						dsimOnSteal(pp, victim, (*g)(rn))
					}
					return (*g)(rn)
				}
			}
		} else if seenG != nil && *seenG == nil {
			if rn := rtAtomicLoadPtr(&victim.runnext); rn != nil {
				gen := rtAtomicLoad32(&victim.runnextGen)
				*seenP = idx
				*seenG = rn
				*seenGen = gen
			}
		}
	}
	if !forceHysteresis || seenG == nil || *seenG == nil || *seenP < 0 || *seenP >= rtMaxP {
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
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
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

//go:nosplit
func rtFindRunnableFast(mp *mState) *g {
	pp := (*pState)(mp.p)
	if pp != nil {
		if rtMultiM != 0 {
			pp.schedTick++
			if (pp.schedTick % 61) == 0 {
				if gp := globRunqPop(pp, rtGlobPopPeriodicCap); gp != nil {
					return gp
				}
			}
		}
		if gp := pRunqGet(pp); gp != nil {
			return gp
		}
	}
	return globRunqPop(pp, rtLocalQSize/2)
}

//go:nosplit
func rtFindRunnableLocal(mp *mState) *g {
	if gp := rtFindRunnableFast(mp); gp != nil {
		return gp
	}
	if rtMultiM != 0 {
		return rtStealWork(mp, false)
	}
	return nil
}

//go:nosplit
func rtFindRunnableWorker(mp *mState, pollSys, stealRunNext bool) *g {
	return rtFindRunnableWorkerBatch(mp, pollSys, stealRunNext, 1)
}

//go:nosplit
func rtFindRunnableWorkerBatch(mp *mState, pollSys, stealRunNext bool, minBatch uint32) *g {
	pp := (*pState)(mp.p)
	if pp == nil {
		return nil
	}
	if (pp.schedTick & 63) == 63 {
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			rtInvokeTimersPollHook(osNanotime())
		}
		if gp := rtInvokeNetpollPollNonBlockHook(mp); gp != nil {
			return gp
		}
	}
	if gp := rtFindRunnableFast(mp); gp != nil {
		return gp
	}
	if pollSys {
		if gp := rtInvokeNetpollPollNonBlockHook(mp); gp != nil {
			return gp
		}
		if rtAtomicLoadRelaxed64(&rtTimerActiveMask) != 0 {
			rtInvokeTimersPollHook(osNanotime())
			if gp := pRunqGet(pp); gp != nil {
				return gp
			}
		}
	}
	if stealRunNext || minBatch < 1 {
		minBatch = 1
	}
	if gp := rtStealWorkHysteresis(mp, minBatch, stealRunNext, nil, nil, nil); gp != nil {
		return gp
	}
	return globRunqPop(pp, rtLocalQSize/2)
}
