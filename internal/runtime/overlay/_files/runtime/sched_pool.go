//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Goroutine pool, exact G root scanning, sudog pool, inline leaf channel
// helpers, and fast channel element copy/zero helpers.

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
	memclrNoHeapPointers(unsafe.Pointer(gp), unsafe.Offsetof(g{}.allNext))
	gp.goid = rtNextGoid(mp)
	return gp
}

// gcScanGAuxRoots shades auxiliary pointer fields and inline waiter structs on
// gp. Shared by gcScanOneG and cgo_ext_thread.go:gcScanExtGAuxRoots so regular
// and external-thread goroutines never drift.
//
//go:nosplit
func gcScanGAuxRoots(gp *g) {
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
	if gp.inlineSemaInUse {
		if gp.inlineSema.addr != nil {
			gcShade(unsafe.Pointer(gp.inlineSema.addr))
		}
		if gp.inlineSema.next != nil {
			gcShade(unsafe.Pointer(gp.inlineSema.next))
		}
	}
	if gp.cachedSelect != nil {
		gcShade(unsafe.Pointer(gp.cachedSelect))
	}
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
	gcScanGAuxRoots(gp)
}

// gcCollectSchedStackObjs pre-registers demand-tagged stack objects from all
// scheduler-managed goroutines, external CGo threads, and nested callback
// stacks before STW root shading begins.
//
//go:nosplit
func gcCollectSchedStackObjs() {
	if rtSched.mainInited && rtSched.mainG.status != gDead && rtSched.mainG.status != gIdle && rtSched.mainG.gcFrame != nil {
		gcCollectShadowStackObjs(rtSched.mainG.gcFrame)
	}
	for gp := rtSched.allG; gp != nil; gp = gp.allNext {
		if gp.status != gDead && gp.status != gIdle && gp.gcFrame != nil {
			gcCollectShadowStackObjs(gp.gcFrame)
		}
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		var activeGC *shadowFrame
		var activeCurG unsafe.Pointer
		if t := mp.tls; t != nil {
			activeGC = t.gcFrame
			activeCurG = t.curG
		}
		var extGPtr unsafe.Pointer
		if mp.extNode != nil {
			node := (*gcExtThreadNode)(mp.extNode)
			extGPtr = unsafe.Pointer(&node.extG)
			if node.extG.status != gIdle && activeCurG != extGPtr && node.extG.gcFrame != nil {
				gcCollectShadowStackObjs(node.extG.gcFrame)
			}
		}
		if mp.cbStack == nil {
			continue
		}
		st := (*rtCBStack)(mp.cbStack)
		if st.depth == 0 {
			continue
		}
		walkedShadow := activeGC != nil
		lastCurG := activeCurG
		for i := st.depth; i > 0; i-- {
			f := cbStackAt(st, i-1)
			if !walkedShadow && f.shadowTop != nil {
				gcCollectShadowStackObjs(f.shadowTop)
				walkedShadow = true
			}
			if f.curG != nil && f.curG != activeCurG && f.curG != lastCurG && f.curG != extGPtr {
				gp := (*g)(f.curG)
				if gp.gcFrame != nil && gp.gcFrame != activeGC {
					gcCollectShadowStackObjs(gp.gcFrame)
				}
				lastCurG = f.curG
			}
		}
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
	gcScanSelectRoots()
}

// rtResetGInlineFields clears heap-pointer fields and inline waiter state on
// gp before pooling or recycling. Shared by rtFreeG, rtFinishMainG, and
// cgo_ext_thread.go:rtExtThreadDestructor.
//
//go:nosplit
func rtResetGInlineFields(gp *g) {
	gp.rootFrame = nil
	gp.activeFrame = nil
	gp.fn = nil
	gp.arg = nil
	gp.param = nil
	gp.coroArg = nil
	gp.profLabels = nil
	gp.inlineSudogInUse = false
	gp.inlineSudog.g = nil
	gp.inlineSudog.elem = nil
	gp.inlineSudog.ch = nil
	gp.inlineSudog.next = nil
	gp.inlineSudog.prev = nil
	if gp.inlineLeafInUse {
		gp.inlineLeaf.cframeRaw[1] = 0
		gp.inlineLeaf.frame.hdr.child = nil
		gp.inlineLeaf.frame.sg = nil
		memclrNoHeapPointers(unsafe.Pointer(&gp.inlineLeaf.buf[0]), unsafe.Sizeof(gp.inlineLeaf.buf))
		gp.inlineLeafInUse = false
	} else {
		gp.inlineLeaf.frame.sg = nil
	}
	if gp.inlineSemaInUse {
		gp.inlineSema.addr = nil
		gp.inlineSema.g = nil
		gp.inlineSema.next = nil
		gp.inlineSema.woken = 0
		gp.inlineSemaInUse = false
	}
	if gp.cachedSelect != nil && gp.cachedSelect.extraOSBytes != 0 {
		selectReleaseExtraOS(gp.cachedSelect, nil)
	}
	gp.cachedSelect = nil
	gp.cachedSelectInUse = false
}

//go:nosplit
func rtFreeG(gp *g) {
	if gp == nil || gp.isMain {
		return
	}
	gp.status = gDead
	gp.parkState = gParkNone
	rtResetGInlineFields(gp)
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
	if gp == nil && mp != nil && mp.isMain && rtAtomicLoadRelaxed32(&rtSched.mainG.isMainCoro) == 0 {
		gp = &rtSched.mainG
	}
	return gp, mp != nil && mp.activeLoop && gp != nil && (!gp.isMain || gp.isCoro || rtAtomicLoadRelaxed32(&gp.isMainCoro) != 0) && gp.lockedCount == 0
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

//go:noinline
//go:nosplit
func chanCopyElemSlow(dst, src unsafe.Pointer, size uintptr) {
	if size == 16 && ((uintptr(dst)|uintptr(src))&7) == 0 {
		*(*uint64)(dst) = *(*uint64)(src)
		*(*uint64)(unsafe.Add(dst, 8)) = *(*uint64)(unsafe.Add(src, 8))
		return
	}
	if size == 4 && ((uintptr(dst)|uintptr(src))&3) == 0 {
		*(*uint32)(dst) = *(*uint32)(src)
		return
	}
	memmove(dst, src, size)
}

//go:nosplit
func chanCopyElem(dst, src unsafe.Pointer, size uintptr, hasPtr bool) {
	if hasPtr && rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrierRange(dst, size)
		gcWriteBarrierRange(src, size)
	}
	if size == 8 && ((uintptr(dst)|uintptr(src))&7) == 0 {
		*(*uint64)(dst) = *(*uint64)(src)
		return
	}
	chanCopyElemSlow(dst, src, size)
}

//go:nosplit
func chanCopyElem8(dst, src unsafe.Pointer, hasPtr bool) {
	if hasPtr && rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrierRange(dst, 8)
		gcWriteBarrierRange(src, 8)
	}
	*(*uint64)(dst) = *(*uint64)(src)
}

//go:nosplit
func chanZeroElem(dst unsafe.Pointer, size uintptr, hasPtr bool) {
	if hasPtr && rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrierRange(dst, size)
	}
	if size == 8 && (uintptr(dst)&7) == 0 {
		*(*uint64)(dst) = 0
		return
	}
	if size == 16 && (uintptr(dst)&7) == 0 {
		*(*uint64)(dst), *(*uint64)(unsafe.Add(dst, 8)) = 0, 0
		return
	}
	memclrNoHeapPointers(dst, size)
}

//go:nosplit
func chanZeroElem8(dst unsafe.Pointer, hasPtr bool) {
	if hasPtr && rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrierRange(dst, 8)
	}
	*(*uint64)(dst) = 0
}

//go:nosplit
func chanZeroRecvSlot(ch *rtChan, dst unsafe.Pointer) {
	if dst != nil && ch.elemHasPtr && ch.elemSize > 0 {
		memclrNoHeapPointers(dst, ch.elemSize)
	}
}

//go:nosplit
func rtIncNumG() {
	if mp := rtCurrentM(); mp != nil {
		if pp := (*pState)(mp.p); pp != nil {
			rtAtomicStoreRelaxed64(&pp.coroDelta, rtAtomicLoadRelaxed64(&pp.coroDelta)+1)
			rtAtomicStoreRelaxed64(&pp.coroCreated, rtAtomicLoadRelaxed64(&pp.coroCreated)+1)
			return
		}
	}
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtAtomicLoadRelaxed64(&rtNumG)+1)
		rtAtomicStore64(&rtGoroutinesCreated, rtAtomicLoadRelaxed64(&rtGoroutinesCreated)+1)
	} else {
		rtAtomicXadd64(&rtNumG, 1)
		rtAtomicXadd64(&rtGoroutinesCreated, 1)
	}
}

//go:nosplit
func rtDecNumG() {
	if mp := rtCurrentM(); mp != nil {
		if pp := (*pState)(mp.p); pp != nil {
			rtAtomicStoreRelaxed64(&pp.coroDelta, rtAtomicLoadRelaxed64(&pp.coroDelta)-1)
			return
		}
	}
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtAtomicLoadRelaxed64(&rtNumG)-1)
	} else {
		rtAtomicXadd64(&rtNumG, -1)
	}
}

// rtHasMultipleGoroutines reports whether more than one goroutine is live
// without scanning remote per-P coroDelta lines on active multi-M hot paths.
//
//go:nosplit
func rtHasMultipleGoroutines() bool {
	if rtMultiM == 0 {
		return int64(rtAtomicLoadRelaxed64(&rtNumG))+int64(rtAtomicLoadRelaxed64(&rtAllP[0].coroDelta)) > 1
	}
	if rtAtomicLoadRelaxed32(&rtSched.globLen) > 0 ||
		rtAtomicLoadRelaxed32(&rtDetachedMs) > 0 ||
		rtAtomicLoadRelaxed32(&rtLockedMs) > 0 ||
		rtPopcount64(rtAtomicLoadRelaxed64(&rtRunningPMask)) > 1 {
		return true
	}
	return rtLiveGoroutines() > 1
}

// rtLiveGoroutines sums baseline rtNumG with per-P coroDelta entries so
// hot spawn/exit paths avoid global atomic RMW contention.
//
//go:nosplit
func rtLiveGoroutines() uint64 {
	total := int64(rtAtomicLoadRelaxed64(&rtNumG))
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		total += int64(rtAtomicLoadRelaxed64(&rtAllP[0].coroDelta))
	} else {
		n := int(rtAtomicLoad32(&rtHighWaterP))
		if n < 1 {
			n = 1
		}
		if n > rtMaxP {
			n = rtMaxP
		}
		for i := 0; i < n; i++ {
			total += int64(rtAtomicLoadRelaxed64(&rtAllP[i].coroDelta))
		}
	}
	if total < 0 {
		return 0
	}
	return uint64(total)
}

// rtTotalGoroutinesCreated sums baseline rtGoroutinesCreated with per-P
// creation counters for runtime/metrics reporting.
//
//go:nosplit
func rtTotalGoroutinesCreated() uint64 {
	total := rtAtomicLoadRelaxed64(&rtGoroutinesCreated)
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		total += rtAtomicLoadRelaxed64(&rtAllP[0].coroCreated)
	} else {
		n := int(rtAtomicLoad32(&rtHighWaterP))
		if n < 1 {
			n = 1
		}
		if n > rtMaxP {
			n = rtMaxP
		}
		for i := 0; i < n; i++ {
			total += rtAtomicLoadRelaxed64(&rtAllP[i].coroCreated)
		}
	}
	return total
}

//go:nosplit
func rtFinishG(gp *g) {
	if gp == nil {
		return
	}
	if gp.isMain {
		rtFinishMainG(gp)
		return
	}
	if gp.needWorkerM {
		gp.needWorkerM = false
		rtAtomicXadd32(&rtNeedWorkerMs, -1)
	}
	if gp.lockedCount > 0 {
		if mp := gp.lockedM; mp != nil {
			mp.lockedThread = 0
		}
		gp.lockedCount = 0
		gp.lockedM = nil
	}
	rtDecNumG()
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnExitG(gp)
	}
	gcFinOnGExit(unsafe.Pointer(gp))
	rtFreeG(gp)
}
