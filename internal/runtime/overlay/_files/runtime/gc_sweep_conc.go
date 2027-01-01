//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Concurrent allocation-driven and background span sweeper driven by the
// unified sweepGen state machine. Every small span is popped under gcHeapLock
// and swept/zeroed strictly OUTSIDE gcHeapLock; OS unmap and madvise syscalls
// execute strictly OUTSIDE gcHeapLock and OUTSIDE STW.

//go:nosplit
//go:nowritebarrierrec
func gcInitSmallSpanLocked(sp *gcSpan, cls int, ns uint8, dirty uint8) {
	sg := rtAtomicLoad32(&gcSweepGen)
	elemSize := gcClassSize(cls)
	usable := sp.spanBytes
	if ns == 0 {
		usable -= gcSmallHeapBitsBytes(sp.spanBytes)
		sp.heapBits = (*uint64)(unsafe.Add(sp.base, usable))
	} else {
		sp.heapBits = nil
	}
	sp.elemType = nil
	nelems := uint16(usable / elemSize)
	bw := uint8((nelems + 63) >> 6)
	sp.elemSize, sp.reqSize, sp.nelems, sp.nalloc, sp.freeCur = elemSize, elemSize, nelems, 0, 0
	sp.bumpCur, sp.bumpEnd = sp.base, unsafe.Add(sp.base, uintptr(nelems)*elemSize)
	sp.bitmapW, sp.kind, sp.class, sp.noscan = bw, gcSpanSmall, uint8(cls), ns
	sp.inPartial, sp.dead, sp.dirty, sp.idleCycles, sp.scavenged = 0, 0, dirty, 0, 0
	rtAtomicStore32(&sp.sweepGen, sg)
	for w := uint8(0); w < bw; w++ {
		sp.allocBits[w], sp.markBits[w] = 0, 0
	}
	rtAtomicStore32(&sp.active, 1)
	gcLinkSpan(&gcSmallAll[gcSweepCurIdx(sg)][(cls<<1)|int(ns)], sp)
	gcLiveSpans++
}

//go:nosplit
//go:nowritebarrierrec
func gcPopIdleSmallLocked(spanBytes uintptr) *gcSpan {
	if spanBytes == gcSmallSpan4K && gcIdleSmall4K != nil {
		sp := gcIdleSmall4K
		gcIdleSmall4K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall4KCount > 0 {
			gcIdleSmall4KCount--
		}
		return sp
	}
	if spanBytes == gcSmallSpan16K && gcIdleSmall16K != nil {
		sp := gcIdleSmall16K
		gcIdleSmall16K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall16KCount > 0 {
			gcIdleSmall16KCount--
		}
		return sp
	}
	if spanBytes == gcSmallSpan64K && gcIdleSmall64K != nil {
		sp := gcIdleSmall64K
		gcIdleSmall64K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall64KCount > 0 {
			gcIdleSmall64KCount--
		}
		return sp
	}
	return nil
}

// gcSweepOneSmallUnlocked sweeps one small span exclusively owned by the caller
// (popped from gcSmallAll[oldIdx][bin], active == 1, sweepGen == sg-1) strictly
// OUTSIDE gcHeapLock. Atomic stores on allocBits/markBits keep concurrent
// gcFindObject (under gcHeapLock) completely data-race-free.
//
//go:nosplit
//go:nowritebarrierrec
func gcSweepOneSmallUnlocked(sp *gcSpan) (uint16, bool) {
	sp.partPrev = nil
	sp.partNext = nil
	sp.inPartial = 0

	var anyMarked uint64
	for w := uint8(0); w < sp.bitmapW; w++ {
		anyMarked |= rtAtomicLoadRelaxed64(&sp.markBits[w])
	}
	if anyMarked == 0 {
		freed := sp.nalloc
		sp.nalloc = 0
		for w := uint8(0); w < sp.bitmapW; w++ {
			rtAtomicStore64(&sp.allocBits[w], 0)
		}
		if freed > 0 {
			rtAtomicXadd64(&gcFreedObjects, int64(freed))
		}
		return freed, true
	}

	var freed uint16
	firstFreed := sp.nelems
	for w := uint8(0); w < sp.bitmapW; w++ {
		marked := rtAtomicLoadRelaxed64(&sp.markBits[w])
		alloc := rtAtomicLoadRelaxed64(&sp.allocBits[w])
		dead := alloc &^ marked
		rtAtomicStore64(&sp.allocBits[w], marked)
		rtAtomicStore64(&sp.markBits[w], 0)
		for dead != 0 {
			bit := gcTrailingZeros64(dead)
			dead &^= uint64(1) << uint64(bit)
			slotIdx := (uint16(w) << 6) + bit
			if sp.noscan == 0 {
				memclrNoHeapPointers(unsafe.Add(sp.base, uintptr(slotIdx)*sp.elemSize), sp.elemSize)
				gcHeapBitsSetSlotOnes(sp, slotIdx)
			}
			freed++
			if slotIdx < firstFreed {
				firstFreed = slotIdx
			}
		}
	}

	if freed > 0 {
		if sp.nalloc >= freed {
			sp.nalloc -= freed
		} else {
			sp.nalloc = 0
		}
		rtAtomicXadd64(&gcFreedObjects, int64(freed))
	}

	if sp.nalloc == 0 {
		return freed, true
	}
	if sp.nalloc < sp.nelems {
		if sp.noscan == 0 {
			if sp.dirty != 0 {
				if uintptr(sp.bumpCur) < uintptr(sp.bumpEnd) {
					memclrNoHeapPointers(sp.bumpCur, uintptr(sp.bumpEnd)-uintptr(sp.bumpCur))
				}
				sp.dirty = 0
			}
		} else if freed > 0 {
			sp.dirty = 1
		}
		sp.bumpCur = nil
		sp.bumpEnd = nil
		if freed > 0 && firstFreed < sp.freeCur {
			sp.freeCur = firstFreed
		} else if sp.freeCur >= sp.nelems {
			sp.freeCur = 0
		}
	}
	return freed, false
}

//go:nosplit
//go:nowritebarrierrec
func gcPopUnsweptSmallLocked(oldIdx, bin int) *gcSpan {
	sp := gcSmallAll[oldIdx][bin]
	if sp == nil {
		return nil
	}
	gcUnlinkSpan(&gcSmallAll[oldIdx][bin], sp)
	if gcSmallAll[oldIdx][bin] == nil {
		mask := rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) &^ (uint64(1) << uint(bin))
		rtAtomicStore64(&gcUnsweptSmallMask, mask)
	}
	return sp
}

// gcMaybeFinishSweepLocked runs once when all unswept spans of the cycle have
// completed, trimming native idle pools and detaching dead spans for unlocked
// OS reclamation. Also detaches accumulated dead spans in bounded groups.
// Caller holds gcHeapLock.
//
//go:nosplit
//go:nowritebarrierrec
func gcMaybeFinishSweepLocked() (deadList, scavList *gcSpan, startedScav bool) {
	if rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) == 0 &&
		rtAtomicLoadRelaxed32(&gcUnsweptLargeFlag) == 0 &&
		rtAtomicLoadSeq32(&gcSweepInFlight) == 0 {
		if rtAtomicCas32(&gcSweepIdleTrimNeeded, 1, 0) {
			if gcShouldTrimIdleSpans() {
				warmBudget := gcIdleWarmBudget()
				if rtAtomicLoad64(&gcLiveBytes) == 0 || warmBudget == 0 {
					gcDrainIdleSpans()
				} else {
					agedFloor := gcIdleAgedFloorByte
					if gcCompactSmallSpanBytes != 0 {
						agedFloor = gcIdleAgedFloorFreestanding
					}
					if gcMemLimitUnderPressureLocked() {
						agedFloor = 0
					} else if agedFloor > warmBudget {
						agedFloor = warmBudget
					}
					var scavCount uint32
					warmBudget, agedFloor, scavList, scavCount = gcTrimIdleLargeLocked(warmBudget, agedFloor, scavList, scavCount)
					gcIdleSmall64KCount, warmBudget, agedFloor, scavList, scavCount = gcTrimIdlePoolLocked(&gcIdleSmall64K, warmBudget, agedFloor, scavList, scavCount)
					gcIdleSmall16KCount, warmBudget, agedFloor, scavList, scavCount = gcTrimIdlePoolLocked(&gcIdleSmall16K, warmBudget, agedFloor, scavList, scavCount)
					gcIdleSmall4KCount, _, _, scavList, _ = gcTrimIdlePoolLocked(&gcIdleSmall4K, warmBudget, agedFloor, scavList, scavCount)
				}
			}
			deadList = gcDetachDeadSpansLocked()
			if rtAtomicLoad32(&gcPhase) == gcPhaseOff {
				rtAtomicStore32(&gcMarksClean, 1)
			}
			if deadList != nil || scavList != nil {
				rtAtomicXadd32(&gcScavengeInFlight, 1)
				startedScav = true
			}
			return deadList, scavList, startedScav
		}
	}
	spanThresh := uintptr(gcDeadDetachSpans)
	if ratio := gcSpanIdxLen >> 2; ratio > spanThresh {
		spanThresh = ratio
	}
	byteThresh := uint64(gcDeadDetachBytes)
	if !gcMemLimitUnderPressureLocked() {
		if ratio := gcOSHeapBytes >> 3; ratio > byteThresh {
			byteThresh = ratio
		}
	}
	if uintptr(gcDeadSpanCount) >= spanThresh || gcDeadSpanBytes >= byteThresh {
		deadList = gcDetachDeadSpansLocked()
	}
	return deadList, nil, false
}

//go:nosplit
//go:nowritebarrierrec
func gcFlushSweepDetached(deadList, scavList *gcSpan, startedScav bool) {
	if deadList != nil {
		gcFreeDetachedSpansNoSTW(deadList)
	}
	if scavList != nil {
		gcScavengeDetachedSpansUnlocked(scavList)
	}
	if startedScav {
		rtAtomicXadd32(&gcScavengeInFlight, -1)
	}
}

// gcSweepOneSmallAny pops one unswept small span from any non-empty bin, sweeps
// it strictly outside gcHeapLock, and relinks or releases it under gcHeapLock.
//
//go:nosplit
//go:nowritebarrierrec
func gcSweepOneSmallAny() bool {
	if rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) == 0 {
		return false
	}
	gcHeapLock.lock()
	sg := rtAtomicLoadSeq32(&gcSweepGen)
	mask := rtAtomicLoadRelaxed64(&gcUnsweptSmallMask)
	if mask == 0 {
		gcHeapLock.unlock()
		return false
	}
	bin := int(gcTrailingZeros64(mask))
	oldIdx := gcSweepOldIdx(sg)
	curIdx := gcSweepCurIdx(sg)
	sp := gcPopUnsweptSmallLocked(oldIdx, bin)
	if sp == nil {
		gcHeapLock.unlock()
		return false
	}
	rtAtomicStore32(&sp.sweepGen, sg-1)
	rtAtomicXadd32(&gcSweepInFlight, 1)
	gcHeapLock.unlock()

	_, empty := gcSweepOneSmallUnlocked(sp)

	gcHeapLock.lock()
	rtAtomicStore32(&sp.sweepGen, sg)
	if empty {
		gcReleaseSmallSpan(sp)
		if gcLiveSpans > 0 {
			gcLiveSpans--
		}
		gcFreedSpans++
	} else {
		gcLinkSpan(&gcSmallAll[curIdx][bin], sp)
		if sp.nalloc < sp.nelems {
			gcPushPartialSpan(sp)
		}
	}
	rtAtomicXadd32(&gcSweepInFlight, -1)
	deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
	gcHeapLock.unlock()

	gcFlushSweepDetached(deadList, scavList, startedScav)
	return true
}

// gcSweepOneLargeAny pops and sweeps one unswept large span, deferring any OS
// page free strictly outside gcHeapLock.
//
//go:nosplit
//go:nowritebarrierrec
func gcSweepOneLargeAny() bool {
	if rtAtomicLoadRelaxed32(&gcUnsweptLargeFlag) == 0 {
		return false
	}
	gcHeapLock.lock()
	sg := rtAtomicLoadSeq32(&gcSweepGen)
	oldIdx := gcSweepOldIdx(sg)
	curIdx := gcSweepCurIdx(sg)
	sp := gcLargeAll[oldIdx]
	if sp == nil {
		rtAtomicStore32(&gcUnsweptLargeFlag, 0)
		deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
		gcHeapLock.unlock()
		gcFlushSweepDetached(deadList, scavList, startedScav)
		return false
	}
	gcUnlinkSpan(&gcLargeAll[oldIdx], sp)
	if gcLargeAll[oldIdx] == nil {
		rtAtomicStore32(&gcUnsweptLargeFlag, 0)
	}
	marked := (rtAtomicLoadRelaxed64(&sp.markBits[0]) & 1) != 0
	rtAtomicStore64(&sp.markBits[0], 0)
	rtAtomicStore32(&sp.sweepGen, sg)
	if !marked {
		rtAtomicStore64(&sp.allocBits[0], 0)
		sp.nalloc = 0
		rtAtomicXadd64(&gcFreedObjects, 1)
		gcReleaseLargeSpan(sp)
		if gcLiveSpans > 0 {
			gcLiveSpans--
		}
		gcFreedSpans++
	} else {
		gcLinkSpan(&gcLargeAll[curIdx], sp)
	}
	deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
	gcHeapLock.unlock()

	gcFlushSweepDetached(deadList, scavList, startedScav)
	return true
}

// gcAssistSweepForSmallBin sweeps unswept small spans belonging to (cls, ns) on
// demand during mcache refill, returning a directly reusable empty or partial
// span (with exclusive caller ownership) when found.
//
//go:nosplit
//go:nowritebarrierrec
func gcAssistSweepForSmallBin(cls int, ns uint8) *gcSpan {
	bin := (cls << 1) | int(ns)
	binBit := uint64(1) << uint(bin)
	for attempts := 0; attempts < gcAssistFullSpanCap; attempts++ {
		if (rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) & binBit) == 0 {
			return nil
		}
		gcHeapLock.lock()
		sg := rtAtomicLoadSeq32(&gcSweepGen)
		oldIdx := gcSweepOldIdx(sg)
		curIdx := gcSweepCurIdx(sg)
		sp := gcPopUnsweptSmallLocked(oldIdx, bin)
		if sp == nil {
			gcHeapLock.unlock()
			return nil
		}
		rtAtomicStore32(&sp.sweepGen, sg-1)
		rtAtomicXadd32(&gcSweepInFlight, 1)
		gcHeapLock.unlock()

		_, empty := gcSweepOneSmallUnlocked(sp)
		if empty && ns == 0 {
			gcFillHeapBitsAllOnes(sp)
		}

		gcHeapLock.lock()
		rtAtomicStore32(&sp.sweepGen, sg)
		if empty {
			elemSize := gcClassSize(cls)
			usable := sp.spanBytes
			if ns == 0 {
				usable -= gcSmallHeapBitsBytes(sp.spanBytes)
			}
			nelems := uint16(usable / elemSize)
			sp.elemSize, sp.reqSize, sp.nelems, sp.nalloc, sp.freeCur = elemSize, elemSize, nelems, 0, 0
			sp.bumpCur, sp.bumpEnd = sp.base, unsafe.Add(sp.base, uintptr(nelems)*elemSize)
			sp.inPartial, sp.dead, sp.dirty, sp.idleCycles, sp.scavenged = 0, 0, 1, 0, 0
			gcLinkSpan(&gcSmallAll[curIdx][bin], sp)
			rtAtomicXadd32(&gcSweepInFlight, -1)
			deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
			gcHeapLock.unlock()
			gcFlushSweepDetached(deadList, scavList, startedScav)
			return sp
		}
		gcLinkSpan(&gcSmallAll[curIdx][bin], sp)
		if sp.nalloc < sp.nelems {
			rtAtomicXadd32(&gcSweepInFlight, -1)
			deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
			gcHeapLock.unlock()
			gcFlushSweepDetached(deadList, scavList, startedScav)
			return sp
		}
		rtAtomicXadd32(&gcSweepInFlight, -1)
		deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
		gcHeapLock.unlock()
		gcFlushSweepDetached(deadList, scavList, startedScav)
	}
	return nil
}

// gcAssistSweepOtherSpans sweeps a small quota of unswept spans across other
// bins and large spans so dead spans recycle into idle pools before new mmaps.
//
//go:nosplit
//go:nowritebarrierrec
func gcAssistSweepOtherSpans(limit int) {
	for i := 0; i < limit; i++ {
		if gcSweepOneLargeAny() {
			continue
		}
		if !gcSweepOneSmallAny() {
			break
		}
	}
}

// gcAssistSweepForLarge pays proportional sweep work on large allocations so
// dead large and small spans recycle before mapping fresh OS pages.
//
//go:nosplit
//go:nowritebarrierrec
func gcAssistSweepForLarge(spanBytes uintptr) {
	for i := 0; i < 4; i++ {
		if !gcSweepOneLargeAny() {
			break
		}
	}
	smallQuota := int(spanBytes >> 16)
	if smallQuota < 1 {
		smallQuota = 1
	} else if smallQuota > 8 {
		smallQuota = 8
	}
	for i := 0; i < smallQuota; i++ {
		if !gcSweepOneSmallAny() {
			break
		}
	}
}

// gcSweepAllRemaining drains all remaining unswept spans without hitting STW
// safepoints (safe for ReadMemStats, single-M, and callers holding gcInProgress).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcSweepAllRemaining() {
	if !gcHasPendingSweepWork() {
		return
	}
	for {
		progressed := false
		for rtAtomicLoadRelaxed32(&gcUnsweptLargeFlag) != 0 {
			if !gcSweepOneLargeAny() {
				break
			}
			progressed = true
		}
		for rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) != 0 {
			if !gcSweepOneSmallAny() {
				break
			}
			progressed = true
		}
		if rtAtomicLoadSeq32(&gcSweepInFlight) != 0 {
			osYield()
			continue
		}
		if rtAtomicLoadRelaxed32(&gcSweepIdleTrimNeeded) != 0 {
			gcHeapLock.lock()
			deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
			gcHeapLock.unlock()
			gcFlushSweepDetached(deadList, scavList, startedScav)
			progressed = true
		}
		if !progressed && !gcHasPendingSweepWork() {
			break
		}
	}
}

// gcSweepAllRemainingSTW drains all remaining unswept spans while cooperating
// with STW safepoints between spans (used by runtime.GC, debug.FreeOSMemory,
// SetMemoryLimit, and multi-M pre-STW1 drain).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcSweepAllRemainingSTW() {
	if !gcHasPendingSweepWork() {
		return
	}
	for {
		progressed := false
		for rtAtomicLoadRelaxed32(&gcUnsweptLargeFlag) != 0 {
			if !gcSweepOneLargeAny() {
				break
			}
			progressed = true
			if mp := gTLS.m; mp == nil || mp.locks == 0 {
				gcSTWCheck()
			}
		}
		for rtAtomicLoadRelaxed64(&gcUnsweptSmallMask) != 0 {
			if !gcSweepOneSmallAny() {
				break
			}
			progressed = true
			if mp := gTLS.m; mp == nil || mp.locks == 0 {
				gcSTWCheck()
			}
		}
		if rtAtomicLoadSeq32(&gcSweepInFlight) != 0 {
			if mp := gTLS.m; mp == nil || mp.locks == 0 {
				gcSTWCheck()
			}
			osYield()
			continue
		}
		if rtAtomicLoadRelaxed32(&gcSweepIdleTrimNeeded) != 0 {
			gcHeapLock.lock()
			deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
			gcHeapLock.unlock()
			gcFlushSweepDetached(deadList, scavList, startedScav)
			progressed = true
		}
		if !progressed && !gcHasPendingSweepWork() {
			break
		}
	}
}

// gcWorkerRunBgSweep executes a bounded concurrent sweep slice on an idle P,
// yielding immediately whenever a runnable goroutine or STW request arrives.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWorkerRunBgSweep(mp *mState, curP *pState, done *uint32) bool {
	if mp == nil || mp.locks > 0 || rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseOff {
		return false
	}
	if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
		return false
	}
	if !gcHasPendingSweepWork() {
		return false
	}
	if !rtAtomicCas32(&gcSweepBgActive, 0, 1) {
		return false
	}
	swept := false
	for i := 0; i < gcBgSweepSliceCap; i++ {
		if done != nil && rtAtomicLoadRelaxed32(done) != 0 {
			break
		}
		if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
			break
		}
		if rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseOff {
			break
		}
		if (i & 3) == 3 {
			if rtAtomicLoadRelaxed32(&rtPYieldTickets) != 0 ||
				(curP != nil && (curP.id >= rtNumProcs() || !pRunqEmpty(curP))) ||
				rtAtomicLoadRelaxed32(&rtSched.globLen) != 0 {
				break
			}
		}
		if gcSweepOneLargeAny() {
			swept = true
			continue
		}
		if gcSweepOneSmallAny() {
			swept = true
			continue
		}
		if rtAtomicLoadRelaxed32(&gcSweepIdleTrimNeeded) != 0 && rtAtomicLoadSeq32(&gcSweepInFlight) == 0 {
			gcHeapLock.lock()
			deadList, scavList, startedScav := gcMaybeFinishSweepLocked()
			gcHeapLock.unlock()
			gcFlushSweepDetached(deadList, scavList, startedScav)
			swept = true
		}
		break
	}
	rtAtomicStore32(&gcSweepBgActive, 0)
	if rtAtomicLoadRelaxed32(&gcSTWRequested) != 0 {
		gcSTWCheck()
		return true
	}
	return swept
}
