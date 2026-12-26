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
	return gp, mp != nil && mp.activeLoop && gp != nil && (!gp.isMain || gp.isCoro) && gp.lockedCount == 0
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
func chanCopyElem(dst, src unsafe.Pointer, size uintptr) {
	if size == 8 && ((uintptr(dst)|uintptr(src))&7) == 0 {
		*(*uint64)(dst) = *(*uint64)(src)
		return
	}
	chanCopyElemSlow(dst, src, size)
}

//go:nosplit
func chanZeroElem(dst unsafe.Pointer, size uintptr) {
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
func rtIncNumG() {
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtNumG+1)
		rtGoroutinesCreated++
	} else {
		rtAtomicXadd64(&rtNumG, 1)
		rtAtomicXadd64(&rtGoroutinesCreated, 1)
	}
}

//go:nosplit
func rtFinishG(gp *g) {
	if gp == nil || gp.isMain {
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
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtNumG-1)
	} else {
		rtAtomicXadd64(&rtNumG, -1)
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnExitG(gp)
	}
	rtFreeG(gp)
}
