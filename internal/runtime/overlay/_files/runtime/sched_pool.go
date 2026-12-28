//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-P goroutine freelist, bounded/reclaimable allG tracking, exact G root
// scanning, sudog pool, inline leaf channel helpers, and fast element copy/zero.

const rtAllGBootCap = 256

var (
	rtAllGBoot        [rtAllGBootCap]*g
	rtAllGPtr         **g
	rtAllGLen         uint32
	rtAllGCap         uint32
	rtAllGOSBytes     uintptr
	rtAllGDetachedPtr unsafe.Pointer
	rtAllGDetachedOSB uintptr
)

//go:nosplit
func rtAllGAt(idx uint32) *g {
	return *(**g)(unsafe.Add(unsafe.Pointer(rtAllGPtr), uintptr(idx)*unsafe.Sizeof((*g)(nil))))
}

//go:nosplit
//go:nowritebarrierrec
func rtAllGSet(idx uint32, gp *g) {
	*(**g)(unsafe.Add(unsafe.Pointer(rtAllGPtr), uintptr(idx)*unsafe.Sizeof((*g)(nil)))) = gp
}

//go:nosplit
func rtRegisterG(gp *g) {
	ptrSz := unsafe.Sizeof((*g)(nil))
	var oldPtr unsafe.Pointer
	var oldOSB uintptr
	rtGPoolLock.lock()
	if rtAllGPtr == nil {
		rtAllGPtr = &rtAllGBoot[0]
		rtAllGCap = rtAllGBootCap
	}
	if rtAllGLen >= rtAllGCap {
		newCap := rtAllGCap * 2
		if newCap < rtAllGCap {
			rtGPoolLock.unlock()
			rtOOM()
		}
		needBytes, ok := rtAlignUp(uintptr(newCap)*ptrSz, 4096)
		if !ok {
			rtGPoolLock.unlock()
			rtOOM()
		}
		raw := osAllocPages(needBytes)
		if raw == nil {
			rtGPoolLock.unlock()
			rtOOM()
		}
		if rtAllGLen > 0 {
			memmove(raw, unsafe.Pointer(rtAllGPtr), uintptr(rtAllGLen)*ptrSz)
		}
		if rtAllGOSBytes > 0 {
			oldPtr = unsafe.Pointer(rtAllGPtr)
			oldOSB = rtAllGOSBytes
		}
		rtAllGPtr = (**g)(raw)
		rtAllGCap = uint32(needBytes / ptrSz)
		rtAllGOSBytes = needBytes
	}
	idx := rtAllGLen
	rtAllGSet(idx, gp)
	rtAllGLen = idx + 1
	gp.allGIdx = idx + 1
	rtGPoolLock.unlock()
	if oldPtr != nil && oldOSB > 0 {
		osFreePages(oldPtr, oldOSB)
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtUnregisterGLocked(gp *g) {
	idx1 := gp.allGIdx
	if idx1 == 0 || rtAllGLen == 0 {
		return
	}
	idx := idx1 - 1
	lastIdx := rtAllGLen - 1
	if idx > lastIdx {
		gp.allGIdx = 0
		return
	}
	if idx != lastIdx {
		last := rtAllGAt(lastIdx)
		rtAllGSet(idx, last)
		if last != nil {
			last.allGIdx = idx + 1
		}
	}
	rtAllGSet(lastIdx, nil)
	rtAllGLen = lastIdx
	gp.allGIdx = 0
}

// rtTrimGPoolSTW trims excess cached dead Gs from per-P and global freelists
// during STW GC (before stack-object collection and root shading), unregisters
// them from rtAllG so GC reclaims peak-G memory, and shrinks an oversized
// OS-backed rtAllG table back to rtAllGBoot when demand subsides.
//
//go:nosplit
//go:nowritebarrierrec
func rtTrimGPoolSTW() {
	np := rtNumProcs()
	hi := int32(rtAtomicLoadRelaxed32(&rtHighWaterP))
	if hi < 1 {
		hi = 1
	} else if hi > rtMaxP {
		hi = rtMaxP
	}
	for i := int32(0); i < hi; i++ {
		pp := &rtAllP[i]
		keep := uint32(rtPFreeGGCKeep)
		if i >= np {
			keep = 0
		}
		for pp.gFreeCnt > keep && pp.gFreeHead != nil {
			gp := pp.gFreeHead
			pp.gFreeHead = gp.schedNext
			gp.schedNext = nil
			pp.gFreeCnt--
			rtUnregisterGLocked(gp)
		}
	}
	for rtSched.freeGCnt > rtSchedFreeGGCKeep && rtSched.freeG != nil {
		gp := rtSched.freeG
		rtSched.freeG = gp.schedNext
		gp.schedNext = nil
		rtSched.freeGCnt--
		rtUnregisterGLocked(gp)
	}
	if rtAllGOSBytes > 0 && rtAllGLen <= rtAllGBootCap && rtAllGDetachedPtr == nil {
		if rtAllGLen > 0 {
			memmove(unsafe.Pointer(&rtAllGBoot[0]), unsafe.Pointer(rtAllGPtr), uintptr(rtAllGLen)*unsafe.Sizeof((*g)(nil)))
		}
		rtAllGDetachedPtr = unsafe.Pointer(rtAllGPtr)
		rtAllGDetachedOSB = rtAllGOSBytes
		rtAllGPtr = &rtAllGBoot[0]
		rtAllGCap = rtAllGBootCap
		rtAllGOSBytes = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtAllGDetachOS() (unsafe.Pointer, uintptr) {
	ptr, osb := rtAllGDetachedPtr, rtAllGDetachedOSB
	rtAllGDetachedPtr, rtAllGDetachedOSB = nil, 0
	return ptr, osb
}

//go:nosplit
func rtAllGFreeDetachedOS(ptr unsafe.Pointer, osb uintptr) {
	if ptr != nil && osb > 0 {
		osFreePages(ptr, osb)
	}
}

// rtReadGPoolStats exports current rtAllG slot count and global cached freeG
// count for runtime tests and diagnostics.
//
//go:nosplit
func rtReadGPoolStats(allGLen, freeGCnt *uint64) {
	rtGPoolLock.lock()
	if allGLen != nil {
		*allGLen = uint64(rtAllGLen)
	}
	if freeGCnt != nil {
		*freeGCnt = uint64(rtSched.freeGCnt)
	}
	rtGPoolLock.unlock()
}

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

//go:noinline
//go:nosplit
func rtAllocGSlow(mp *mState, pp *pState) *g {
	if rtAtomicLoadRelaxed32(&rtSched.freeGCnt) != 0 {
		rtGPoolLock.lock()
		if gp := rtSched.freeG; gp != nil {
			rtSched.freeG = gp.schedNext
			gp.schedNext = nil
			rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-1)
			if pp != nil {
				for i := 1; i < pGFreeChunk && rtSched.freeG != nil && pp.gFreeCnt < pGFreeCap; i++ {
					g2 := rtSched.freeG
					rtSched.freeG = g2.schedNext
					rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-1)
					g2.schedNext = pp.gFreeHead
					pp.gFreeHead = g2
					pp.gFreeCnt++
				}
			}
			rtGPoolLock.unlock()
			gp.goid = rtNextGoid(mp)
			return gp
		}
		rtGPoolLock.unlock()
	}
	gp := &(*rtGAlloc)(rtAllocZeroed(unsafe.Sizeof(rtGAlloc{}))).base
	rtAtomicStoreRelaxed32(&gp.execKind, gExecStackless)
	rtRegisterG(gp)
	gp.goid = rtNextGoid(mp)
	return gp
}

//go:nosplit
func rtAllocGOnMP(mp *mState, pp *pState) *g {
	if pp != nil && pp.gFreeHead != nil {
		gp := pp.gFreeHead
		pp.gFreeHead = gp.schedNext
		pp.gFreeCnt--
		gp.schedNext, gp.goid = nil, rtNextGoid(mp)
		return gp
	}
	return rtAllocGSlow(mp, pp)
}

//go:nosplit
func rtAllocGOnM(mp *mState) *g {
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	return rtAllocGOnMP(mp, pp)
}

//go:nosplit
func rtAllocG() *g { return rtAllocGOnM(rtCurrentM()) }

// gcScanGAuxRoots shades auxiliary pointer fields and inline waiter structs on
// gp. Shared by gcScanOneG and cgo_ext_thread.go:gcScanExtGAuxRoots so regular
// and external-thread goroutines never drift.
//
//go:nosplit
func gcScanGAuxRoots(gp *g) {
	if gp.fn != nil {
		gcShade(gp.fn)
	}
	if gp.profLabels != nil {
		gcShade(gp.profLabels)
	}
	if gp.timer != nil {
		gcShade(unsafe.Pointer(gp.timer))
	}
	if gp.hasFlag(gFlagInlineSudog) {
		if gp.inlineWait.elem != nil {
			gcShade(gp.inlineWait.elem)
		}
		if gp.inlineWait.ch != nil {
			gcShade(unsafe.Pointer(gp.inlineWait.ch))
		}
	} else if gp.hasFlag(gFlagInlineSema) {
		w := (*semaWaiter)(unsafe.Pointer(&gp.inlineWait))
		if w.addr != nil {
			gcShade(unsafe.Pointer(w.addr))
		}
		if w.next != nil {
			gcShade(unsafe.Pointer(w.next))
		}
	} else if gp.hasFlag(gFlagHasArg) && gp.inlineWait.elem != nil {
		gcShade(gp.inlineWait.elem)
	}
	if gp.hasFlag(gFlagInlineLeaf) {
		if gp.inlineLeaf.frame.sg != nil {
			gcShade(unsafe.Pointer(gp.inlineLeaf.frame.sg))
		}
		if gp.hasFlag(gFlagInlineSudog) {
			gcShadeRangeWords(unsafe.Pointer(&gp.inlineLeaf.buf[0]), unsafe.Sizeof(gp.inlineLeaf.buf))
		}
	}
}

//go:nosplit
func gcScanOneG(gp *g) {
	if gp == nil {
		return
	}
	if gp.role == gRoleNormal {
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

// gcCollectSchedStackObjs trims excess pooled dead Gs, then pre-registers
// demand-tagged stack objects from all scheduler-managed goroutines, external
// CGo threads, and nested callback stacks before STW root shading begins.
//
//go:nosplit
func gcCollectSchedStackObjs() {
	rtTrimGPoolSTW()
	if rtSched.mainInited && rtSched.mainG.status != gDead && rtSched.mainG.status != gIdle && rtSched.mainG.gcFrame != nil {
		gcCollectShadowStackObjs(rtSched.mainG.gcFrame)
	}
	for i := uint32(0); i < rtAllGLen; i++ {
		gp := rtAllGAt(i)
		if gp != nil && gp.status != gDead && gp.status != gIdle && gp.gcFrame != nil {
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
// mainG, and bounded warm pooled Gs) and their exact shadow stacks / coroutine
// frame chains.
//
//go:nosplit
func gcScanSchedRoots() {
	if rtSched.mainInited {
		gcScanOneG(&rtSched.mainG)
	}
	for i := uint32(0); i < rtAllGLen; i++ {
		gcScanOneG(rtAllGAt(i))
	}
	gcScanSelectRoots()
}

//go:noinline
//go:nosplit
func rtResetGInlineSlow(gp *g) {
	if gp.hasFlag(gFlagHasCachedSelect) && gp.fn != nil {
		if st := (*selectWaitState)(gp.fn); st.extraOSBytes != 0 {
			selectReleaseExtraOS(st, nil)
		}
	}
	if gp.hasFlag(gFlagInlineSudog) {
		gp.inlineWait.g = nil
		gp.inlineWait.next = nil
		gp.inlineWait.prev = nil
		gp.inlineWait.elem = nil
		gp.inlineWait.ch = nil
		gp.inlineWait.selectState = nil
		gp.inlineWait.completed = 0
		gp.inlineWait.meta = 0
	} else if gp.hasFlag(gFlagInlineSema) {
		w := (*semaWaiter)(unsafe.Pointer(&gp.inlineWait))
		w.addr = nil
		w.g = nil
		w.next = nil
		w.woken = 0
		w.isInline = false
	} else if gp.hasFlag(gFlagHasArg) {
		gp.inlineWait.elem = nil
	}
	if gp.hasFlag(gFlagInlineLeaf) {
		gp.inlineLeaf.cframeRaw[1] = 0
		gp.inlineLeaf.frame.hdr.child = nil
		gp.inlineLeaf.frame.sg = nil
		gp.inlineLeaf.buf = [3]uint64{}
	}
	gp.clearFlag(gFlagResetSlowMask)
}

// rtResetGInlineFields clears heap-pointer fields and any active inline waiter
// state on gp before pooling or recycling. Shared by rtFinishMainG and
// cgo_ext_thread.go:rtExtThreadDestructor.
//
//go:nosplit
func rtResetGInlineFields(gp *g) {
	gp.rootFrame, gp.activeFrame = nil, nil
	if (gp.flags & gFlagResetSlowMask) != 0 {
		rtResetGInlineSlow(gp)
	}
	if gp.timer != nil {
		rtDetachGTimer(gp)
	}
	gp.fn, gp.profLabels = nil, nil
	gp.inlineLeaf.cframeRaw[1] = 0
}

//go:noinline
//go:nosplit
func rtFreeGSpillChunk(head, tail *g, n uint32) {
	if head == nil || n == 0 {
		return
	}
	rtGPoolLock.lock()
	if rtSched.freeGCnt < rtSchedFreeGCap {
		tail.schedNext = rtSched.freeG
		rtSched.freeG = head
		rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt+n)
		rtGPoolLock.unlock()
		return
	}
	for cur := head; cur != nil; {
		next := cur.schedNext
		cur.schedNext = nil
		rtUnregisterGLocked(cur)
		cur = next
	}
	rtGPoolLock.unlock()
}

//go:nosplit
func rtFreeGOnP(pp *pState, gp *g) {
	if gp == nil || gp.role != gRoleNormal {
		return
	}
	if (gp.flags & gFlagResetSlowMask) != 0 {
		rtResetGInlineSlow(gp)
	}
	if gp.timer != nil {
		rtDetachGTimer(gp)
	}
	gp.gcFrame, gp.rootFrame, gp.activeFrame, gp.m = nil, nil, nil, nil
	gp.fn, gp.profLabels = nil, nil
	rtSetGCreator(gp, 0, 0)
	gp.parkState, gp.lockedParked, gp.mParkFutex, gp.flags = gParkNone, 0, 0, 0
	gp.lockedCount, gp.status, gp.waitReason = 0, gDead, waitReasonZero
	gp.isFuncVal, gp.isCoro, gp.panicOnFault = false, false, false
	if pp != nil {
		gp.schedNext = pp.gFreeHead
		pp.gFreeHead = gp
		pp.gFreeCnt++
		if pp.gFreeCnt < pGFreeCap {
			return
		}
		var chunkHead, chunkTail *g
		var n uint32
		for n < pGFreeChunk && pp.gFreeHead != nil {
			node := pp.gFreeHead
			pp.gFreeHead = node.schedNext
			pp.gFreeCnt--
			if chunkHead == nil {
				chunkHead = node
			} else {
				chunkTail.schedNext = node
			}
			chunkTail = node
			n++
		}
		if chunkTail != nil {
			chunkTail.schedNext = nil
			rtFreeGSpillChunk(chunkHead, chunkTail, n)
		}
		return
	}
	gp.schedNext = nil
	rtFreeGSpillChunk(gp, gp, 1)
}

//go:nosplit
func rtFreeGOnM(mp *mState, gp *g) {
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	rtFreeGOnP(pp, gp)
}

//go:nosplit
func rtFreeG(gp *g) { rtFreeGOnM(rtCurrentM(), gp) }

// --- Fast Channel Element Copy / Zero Helpers ---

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
		rtMemclrHasPointers(dst, ch.elemSize)
	}
}

//go:nosplit
func rtIncNumGOnP(pp *pState) {
	if pp != nil {
		rtAtomicStoreRelaxed64(&pp.coroDelta, rtAtomicLoadRelaxed64(&pp.coroDelta)+1)
		rtAtomicStoreRelaxed64(&pp.coroCreated, rtAtomicLoadRelaxed64(&pp.coroCreated)+1)
		return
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
func rtIncNumG() {
	var pp *pState
	if mp := rtCurrentM(); mp != nil {
		pp = (*pState)(mp.p)
	}
	rtIncNumGOnP(pp)
}

//go:nosplit
func rtDecNumGOnP(pp *pState) {
	if pp != nil {
		rtAtomicStoreRelaxed64(&pp.coroDelta, rtAtomicLoadRelaxed64(&pp.coroDelta)-1)
		return
	}
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtAtomicLoadRelaxed64(&rtNumG)-1)
	} else {
		rtAtomicXadd64(&rtNumG, -1)
	}
}

//go:nosplit
func rtDecNumG() {
	var pp *pState
	if mp := rtCurrentM(); mp != nil {
		pp = (*pState)(mp.p)
	}
	rtDecNumGOnP(pp)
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
func rtFinishGOnM(mp *mState, gp *g) {
	if gp == nil {
		return
	}
	if gp.role != gRoleNormal {
		if gp.role == gRoleMain {
			rtFinishMainG(gp)
		}
		return
	}
	if gp.hasFlag(gFlagNeedWorkerM) {
		gp.clearFlag(gFlagNeedWorkerM)
		rtAtomicXadd32(&rtNeedWorkerMs, -1)
	}
	if gp.lockedCount > 0 {
		if lmp := gp.m; lmp != nil {
			lmp.lockedThread = 0
		}
		gp.lockedCount = 0
	}
	var pp *pState
	if mp != nil {
		pp = (*pState)(mp.p)
	}
	rtDecNumGOnP(pp)
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnExitG(gp)
	}
	gcFinOnGExit(unsafe.Pointer(gp))
	rtFreeGOnP(pp, gp)
}

//go:nosplit
func rtFinishG(gp *g) { rtFinishGOnM(rtCurrentM(), gp) }
