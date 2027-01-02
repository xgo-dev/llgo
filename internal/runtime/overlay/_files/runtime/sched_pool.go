//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Per-P G freelist, allG tracking, G root scanning, sudog pool, chan helpers.

const (
	rtAllGBootCap        = 256
	rtSchedFreeGSpillCap = 1024 // Higher burst pool cap between GCs; rtTrimGPoolSTW still trims to rtSchedFreeGGCKeep
	rtGFreeBatchCap      = 64   // Pre-linked batch stack for O(1) rtGPoolLock spill/refill (rooted by rtAllG)
)

type rtGFreeBatch struct {
	head uintptr
	tail uintptr
	n    uint32
}

type rtGFreeBatchPoolState struct {
	_pad0   [128]byte
	batches [rtGFreeBatchCap]rtGFreeBatch
	length  uint32
	_pad1   [124]byte
}

var (
	rtAllGBoot        [rtAllGBootCap]*g
	rtAllGPtr         **g
	rtAllGLen         uint32
	rtAllGCap         uint32
	rtAllGOSBytes     uintptr
	rtAllGDetachedPtr unsafe.Pointer
	rtAllGDetachedOSB uintptr
	rtGFreeBatchPool  rtGFreeBatchPoolState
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

// rtTrimGPoolSTW trims excess cached dead Gs during STW GC and shrinks rtAllG.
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
	for rtGFreeBatchPool.length > 0 && rtSched.freeGCnt > rtSchedFreeGGCKeep {
		rtGFreeBatchPool.length--
		b := rtGFreeBatchPool.batches[rtGFreeBatchPool.length]
		rtGFreeBatchPool.batches[rtGFreeBatchPool.length] = rtGFreeBatch{}
		head := (*g)(unsafe.Pointer(b.head))
		tail := (*g)(unsafe.Pointer(b.tail))
		if rtSched.freeGCnt >= rtSchedFreeGGCKeep+b.n {
			for cur := head; cur != nil; {
				next := cur.schedNext
				cur.schedNext = nil
				rtUnregisterGLocked(cur)
				cur = next
			}
			rtSched.freeGCnt -= b.n
		} else {
			if tail != nil {
				tail.schedNext = rtSched.freeG
				rtSched.freeG = head
			}
			break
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
		if pp != nil && pp.gFreeHead == nil && rtGFreeBatchPool.length > 0 {
			rtGFreeBatchPool.length--
			b := rtGFreeBatchPool.batches[rtGFreeBatchPool.length]
			rtGFreeBatchPool.batches[rtGFreeBatchPool.length] = rtGFreeBatch{}
			rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-b.n)
			rtGPoolLock.unlock()
			gp := (*g)(unsafe.Pointer(b.head))
			pp.gFreeHead = gp.schedNext
			pp.gFreeCnt = b.n - 1
			gp.schedNext = nil
			gp.goid = rtNextGoid(mp)
			return gp
		}
		if gp := rtSched.freeG; gp != nil {
			rtSched.freeG = gp.schedNext
			gp.schedNext = nil
			rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-1)
			if pp != nil {
				var pulled uint32
				for pulled < pGFreeChunk-1 && rtSched.freeG != nil && pp.gFreeCnt < pGFreeCap {
					g2 := rtSched.freeG
					rtSched.freeG = g2.schedNext
					g2.schedNext = pp.gFreeHead
					pp.gFreeHead = g2
					pp.gFreeCnt++
					pulled++
				}
				if pulled > 0 {
					rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-pulled)
				}
			}
			rtGPoolLock.unlock()
			gp.goid = rtNextGoid(mp)
			return gp
		}
		if rtGFreeBatchPool.length > 0 {
			rtGFreeBatchPool.length--
			b := rtGFreeBatchPool.batches[rtGFreeBatchPool.length]
			rtGFreeBatchPool.batches[rtGFreeBatchPool.length] = rtGFreeBatch{}
			head := (*g)(unsafe.Pointer(b.head))
			tail := (*g)(unsafe.Pointer(b.tail))
			if pp != nil && pp.gFreeCnt+b.n <= pGFreeCap+1 {
				rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-b.n)
				rtGPoolLock.unlock()
				gp := head
				if b.n > 1 {
					tail.schedNext = pp.gFreeHead
					pp.gFreeHead = gp.schedNext
					pp.gFreeCnt += b.n - 1
				}
				gp.schedNext = nil
				gp.goid = rtNextGoid(mp)
				return gp
			}
			gp := head
			if b.n > 1 && gp.schedNext != nil && tail != nil {
				tail.schedNext = rtSched.freeG
				rtSched.freeG = gp.schedNext
			}
			gp.schedNext = nil
			rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt-1)
			rtGPoolLock.unlock()
			gp.goid = rtNextGoid(mp)
			return gp
		}
		rtGPoolLock.unlock()
	}
	gp := &(*rtGAlloc)(gcAllocObjectNoTrigger(unsafe.Sizeof(rtGAlloc{}), true)).base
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

//go:noinline
//go:nosplit
func rtResetGInlineSlow(gp *g) {
	if gp.hasFlag(gFlagHasCachedSelect) && gp.fn != nil {
		if st := (*selectWaitState)(gp.fn); st.extraOSBytes != 0 {
			rtInvokeSelectReleaseExtraOSHook(st, nil)
		}
	}
	if gp.hasFlag(gFlagInlineSudog) {
		gp.inlineWait.g, gp.inlineWait.next, gp.inlineWait.prev = nil, nil, nil
		gp.inlineWait.elem, gp.inlineWait.ch, gp.inlineWait.selectState = nil, nil, nil
		gp.inlineWait.completed, gp.inlineWait.meta = 0, 0
	} else if gp.hasFlag(gFlagInlineSema) {
		w := (*semaWaiter)(unsafe.Pointer(&gp.inlineWait))
		w.addr, w.g, w.next, w.woken, w.isInline = nil, nil, nil, 0, false
	} else if gp.hasFlag(gFlagInlineNotify) {
		rtResetInlineNotify(gp)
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

// rtResetGInlineFields clears heap pointers and inline waiter state on gp.
//
//go:nosplit
func rtResetGInlineFields(gp *g) {
	gp.coro.rootFrame, gp.coro.activeFrame = nil, nil
	if (gp.flags & gFlagResetSlowMask) != 0 {
		rtResetGInlineSlow(gp)
	}
	if gp.timer != nil {
		rtDetachGTimer(gp)
	}
	rtDStackReleaseAll(gp)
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
	if rtSched.freeGCnt < rtSchedFreeGSpillCap {
		if n > 1 && rtGFreeBatchPool.length < rtGFreeBatchCap {
			rtGFreeBatchPool.batches[rtGFreeBatchPool.length] = rtGFreeBatch{
				head: uintptr(unsafe.Pointer(head)),
				tail: uintptr(unsafe.Pointer(tail)),
				n:    n,
			}
			rtGFreeBatchPool.length++
			rtAtomicStoreRelaxed32(&rtSched.freeGCnt, rtSched.freeGCnt+n)
			rtGPoolLock.unlock()
			return
		}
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
	gp.gcFrame, gp.coro.rootFrame, gp.coro.activeFrame, gp.m = nil, nil, nil, nil
	gp.fn, gp.profLabels = nil, nil
	a := (*rtGAlloc)(unsafe.Pointer(gp))
	if !gp.isCoro {
		if a.coroOwner != nil {
			rtDStackReleaseAll(gp)
		}
	} else if a.creatorPC != 0 {
		rtDStackReleaseAll(gp)
	}
	a.creatorPC = 0
	a.creatorGoid = 0
	a.coroOwner = nil
	rtAtomicStoreRelaxed32(&gp.parkState, gParkNone)
	rtAtomicStoreRelaxed32(&gp.lockedParked, 0)
	rtAtomicStoreRelaxed32(&gp.mParkFutex, 0)
	gp.flags = 0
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
		if gp.m != nil {
			gp.m.lockedThread = 0
		}
		if mp != nil && !mp.isMain && mp.id > 0 {
			mp.lockedThread = 0
			mp.exitAfterG = 1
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
