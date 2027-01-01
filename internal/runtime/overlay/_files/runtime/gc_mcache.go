//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Per-M lock-free TLAB bump-pointer allocator, warm mcache span refill,
// exact TLAB tail rollback for STW / stats, and worker retirement flush.
//
// Invariants:
//   1. Exclusive Ownership: Each small *gcSpan is held by at most one M in
//      mp.mcache[bin] and is never simultaneously on gcPartialSpans or an
//      idle/dead list.
//   2. TLAB Pre-Commit: Whenever uintptr(mp.tlab[bin][0]) < (uintptr(mp.tlab[bin][1]) &^ 1),
//      mp.mcache[bin] points to the owning *gcSpan, every slot in [cur, end) has
//      allocBits set and pre-accounted in sp.nalloc and counters, scan bins are
//      pre-zeroed while dirty noscan bins set bit 0 of tlab[bin][1] for lazy zero.
//   3. Exact Rollback: Before GC mark/sweep, on M retirement, and in exact
//      single-M stats, unused tail slots [cur, end) are rolled back in allocBits,
//      nalloc, bumpCur/freeCur, and byte/object counters so zero objects are
//      miscounted or mis-scanned.

const (
	gcNumBins = gcNumSizeClasses * 2

	gcLocalFlushThreshold   uint64  = 65536 // Batch cross-M atomic counter flush at 64 KiB
	gcTLABSmallBytes        uintptr = 8192  // 8 KiB TLAB refill for < 128 B classes
	gcTLABMedBytes          uintptr = 65536 // 64 KiB TLAB refill for 128..4096 B classes (matches gcSmallSpan64K)
	gcTLABFreestandingBytes uintptr = 2048  // Compact 2 KiB TLAB refill on freestanding heaps
	gcTLABMaxSlots          uint16  = 512   // Cap slots per refill so STW safepoints stay <1us
)

//go:nosplit
//go:nowritebarrierrec
func gcSetTLABPtr(slot *unsafe.Pointer, v unsafe.Pointer) {
	if rtSanitizerEnabled {
		rtAtomicStoreRelaxedPtr(slot, v)
		return
	}
	*slot = v
}

//go:nosplit
//go:nowritebarrierrec
func gcStoreLocalU64(p *uint64, v uint64) {
	if rtSanitizerEnabled {
		rtAtomicStoreRelaxed64(p, v)
		return
	}
	*p = v
}

//go:nosplit
func gcUpdateBitRange(bits *[gcBitmapWords]uint64, start, count uint16, set bool) {
	for s, rem := start, count; rem > 0; {
		w := s >> 6
		lo := s & 63
		take := min(rem, 64-lo)
		mask := ^uint64(0)
		if take < 64 {
			mask = ((uint64(1) << uint64(take)) - 1) << uint64(lo)
		}
		old := rtAtomicLoadRelaxed64(&bits[w])
		if set {
			rtAtomicStore64(&bits[w], old|mask)
		} else {
			rtAtomicStore64(&bits[w], old&^mask)
		}
		s += take
		rem -= take
	}
}

//go:nosplit
func gcSetBitRange(bits *[gcBitmapWords]uint64, start, count uint16) {
	gcUpdateBitRange(bits, start, count, true)
}

//go:nosplit
func gcClearBitRange(bits *[gcBitmapWords]uint64, start, count uint16) {
	gcUpdateBitRange(bits, start, count, false)
}

//go:nosplit
func gcAccountBatch(mp *mState, bytes uintptr, objs uint64) {
	if rtMultiM == 0 {
		gcLiveBytes, gcTotalAlloc, gcTotalAllocs = gcLiveBytes+uint64(bytes), gcTotalAlloc+uint64(bytes), gcTotalAllocs+objs
		return
	}
	seq := mp.tlabSeq
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+1)
	rtAtomicFence()
	gcStoreLocalU64(&mp.localLiveBytes, mp.localLiveBytes+uint64(bytes))
	gcStoreLocalU64(&mp.localTotalAlloc, mp.localTotalAlloc+uint64(bytes))
	gcStoreLocalU64(&mp.localAllocs, mp.localAllocs+objs)
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
	if mp.localLiveBytes >= gcLocalFlushThreshold {
		gcFlushLocalCounters(mp)
	}
}

//go:nosplit
func gcSubClamp(p *uint64, rem uint64) {
	if *p >= rem {
		*p -= rem
		return
	}
	*p = 0
}

// gcRollbackOne rolls back rem from a per-M local counter, spilling any
// remainder into global while the caller holds gcStatsLock (clamping at zero).
//
//go:nosplit
func gcRollbackOne(local, global *uint64, rem uint64) {
	if *local >= rem {
		gcStoreLocalU64(local, *local-rem)
		return
	}
	left := rem - *local
	gcStoreLocalU64(local, 0)
	if cur := rtAtomicLoad64(global); cur >= left {
		rtAtomicStore64(global, cur-left)
	} else {
		rtAtomicStore64(global, 0)
	}
}

//go:nosplit
func gcRollbackCounters(mp *mState, bytes, objs uint64, directGlobal bool) {
	if bytes == 0 && objs == 0 {
		return
	}
	if directGlobal || rtMultiM == 0 {
		gcSubClamp(&gcLiveBytes, bytes)
		gcSubClamp(&gcTotalAlloc, bytes)
		gcSubClamp(&gcTotalAllocs, objs)
		return
	}
	gcRollbackOne(&mp.localLiveBytes, &gcLiveBytes, bytes)
	gcRollbackOne(&mp.localTotalAlloc, &gcTotalAlloc, bytes)
	gcRollbackOne(&mp.localAllocs, &gcTotalAllocs, objs)
}

// gcSpanFindFreeRun locates a contiguous run of up to maxRun free slots inside
// a swept partial span within a single 64-bit bitmap word.
//
//go:nosplit
func gcSpanFindFreeRun(sp *gcSpan, maxRun uint16) (uint16, uint16, bool) {
	if sp.nalloc >= sp.nelems || maxRun == 0 {
		return 0, 0, false
	}
	words := uint16(sp.bitmapW)
	cur := sp.freeCur
	if cur >= sp.nelems {
		cur = 0
	}
	startW := cur >> 6
	startBit := cur & 63
	for pass := 0; pass < 2; pass++ {
		wStart := startW
		wEnd := words
		if pass == 1 {
			wStart = 0
			wEnd = startW + 1
			if wEnd > words {
				wEnd = words
			}
		}
		for w := wStart; w < wEnd; w++ {
			free := ^sp.allocBits[w]
			if pass == 0 && w == startW && startBit != 0 {
				free &^= (uint64(1) << uint64(startBit)) - 1
			}
			base := w << 6
			if base >= sp.nelems {
				break
			}
			valid := sp.nelems - base
			if valid < 64 {
				free &= (uint64(1) << uint64(valid)) - 1
			}
			if free == 0 {
				continue
			}
			b0 := gcTrailingZeros64(free)
			shifted := free >> uint64(b0)
			var r uint16
			if shifted == ^uint64(0) {
				r = 64 - b0
			} else {
				r = gcTrailingZeros64(^shifted)
			}
			if r > maxRun {
				r = maxRun
			}
			slot0 := base + b0
			if slot0+r > sp.nelems {
				r = sp.nelems - slot0
			}
			return slot0, r, true
		}
	}
	return 0, 0, false
}

// gcInitSmallSpanLocked initializes a newly allocated or recycled empty small
// span and links it into gcSmallSpans. Caller holds gcHeapLock.
// Zeroing is deferred outside gcHeapLock via sp.dirty.
//
//go:nosplit
//go:nowritebarrierrec
func gcInitSmallSpanLocked(sp *gcSpan, cls int, ns uint8, dirty uint8) {
	elemSize := gcClassSize(cls)
	nelems := uint16(sp.spanBytes / elemSize)
	bw := uint8((nelems + 63) >> 6)
	sp.elemSize, sp.reqSize, sp.nelems, sp.nalloc, sp.freeCur = elemSize, elemSize, nelems, 0, 0
	sp.bumpCur, sp.bumpEnd = sp.base, unsafe.Add(sp.base, uintptr(nelems)*elemSize)
	sp.bitmapW, sp.kind, sp.class, sp.noscan = bw, gcSpanSmall, uint8(cls), ns
	sp.inPartial, sp.dead, sp.dirty, sp.idleCycles, sp.scavenged = 0, 0, dirty, 0, 0
	for w := uint8(0); w < bw; w++ {
		sp.allocBits[w], sp.markBits[w] = 0, 0
	}
	rtAtomicStore32(&sp.active, 1)
	gcLinkSpan(&gcSmallSpans, sp)
	gcLiveSpans++
}

// gcAcquireSmallSpan obtains a small span with free slots for (cls, ns).
// All OS page allocations (osAllocPages), span-index frees (osFreePages), and
// span memory zeroing execute strictly OUTSIDE gcHeapLock.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcAcquireSmallSpan(cls int, ns uint8) *gcSpan {
	spanBytes := gcSmallSpanBytes(cls)
	gcHeapLock.lock()
	if sp := gcPopPartialSpan(cls, ns); sp != nil {
		gcHeapLock.unlock()
		return sp
	}
	var sp *gcSpan
	if spanBytes == gcSmallSpan4K && gcIdleSmall4K != nil {
		sp = gcIdleSmall4K
		gcIdleSmall4K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall4KCount > 0 {
			gcIdleSmall4KCount--
		}
	} else if spanBytes == gcSmallSpan16K && gcIdleSmall16K != nil {
		sp = gcIdleSmall16K
		gcIdleSmall16K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall16KCount > 0 {
			gcIdleSmall16KCount--
		}
	} else if spanBytes == gcSmallSpan64K && gcIdleSmall64K != nil {
		sp = gcIdleSmall64K
		gcIdleSmall64K = sp.poolNext
		sp.poolNext = nil
		if gcIdleSmall64KCount > 0 {
			gcIdleSmall64KCount--
		}
	}
	if sp != nil {
		gcInitSmallSpanLocked(sp, cls, ns, 1)
		gcHeapLock.unlock()
		return sp
	}
	raw, excessPtr, excessBytes, dirty := gcCarveSmallSpanPagesLocked(spanBytes)
	sp = gcAllocSpanHdrUnlockedRefill()
	inMark := rtAtomicLoad32(&gcPhase) == gcPhaseMark
	var oldIdxBuf unsafe.Pointer
	var oldIdxBytes uintptr
	if !inMark {
		oldIdxBuf, oldIdxBytes = gcEnsureSpanIdxRoom()
		inMark = rtAtomicLoad32(&gcPhase) == gcPhaseMark
	}
	sp.base = raw
	sp.start = uintptr(raw)
	sp.limit = sp.start + spanBytes
	sp.spanBytes = spanBytes
	sp.registered = 0
	gcInitSmallSpanLocked(sp, cls, ns, dirty)
	if inMark {
		gcRegisterNewSpanDuringMarkLocked(sp)
	} else {
		gcRegisterSpanLocked(sp)
	}
	gcOSHeapBytes += uint64(spanBytes)
	gcHeapLock.unlock()

	if excessPtr != nil {
		osFreePages(excessPtr, excessBytes)
	}
	if oldIdxBuf != nil {
		osFreePages(oldIdxBuf, oldIdxBytes)
	}
	return sp
}

//go:nosplit
//go:nowritebarrierrec
func gcSetTLABRange(mp *mState, sp *gcSpan, bin int, baseP, endP unsafe.Pointer, elemSize uintptr, run uint16, dirty bool) {
	if run > 1 {
		gcSetTLABPtr(&mp.tlab[bin][0], unsafe.Add(baseP, elemSize))
		if dirty {
			endP = unsafe.Pointer(uintptr(endP) | 1)
		}
		gcSetTLABPtr(&mp.tlab[bin][1], endP)
		return
	}
	gcSetTLABPtr(&mp.tlab[bin][0], nil)
	gcSetTLABPtr(&mp.tlab[bin][1], nil)
	if sp.nalloc >= sp.nelems {
		mp.mcache[bin] = nil
	}
}

// gcCommitTLABRefill publishes the pre-committed counter increment and the new
// TLAB range [baseP+elemSize, endP) atomically under mp.tlabSeq so concurrent
// MemStats snapshots never observe an elevated local counter before the
// corresponding unused TLAB tail is visible, nor torn cross-span endpoints.
//
//go:nosplit
//go:nowritebarrierrec
func gcCommitTLABRefill(mp *mState, sp *gcSpan, bin int, baseP, endP unsafe.Pointer, elemSize uintptr, run uint16, runBytes uintptr, dirty bool) {
	if rtMultiM == 0 {
		gcLiveBytes += uint64(runBytes)
		gcTotalAlloc += uint64(runBytes)
		gcTotalAllocs += uint64(run)
		gcSetTLABRange(mp, sp, bin, baseP, endP, elemSize, run, dirty)
		return
	}
	seq := mp.tlabSeq
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+1)
	rtAtomicFence()
	gcStoreLocalU64(&mp.localLiveBytes, mp.localLiveBytes+uint64(runBytes))
	gcStoreLocalU64(&mp.localTotalAlloc, mp.localTotalAlloc+uint64(runBytes))
	gcStoreLocalU64(&mp.localAllocs, mp.localAllocs+uint64(run))
	gcSetTLABRange(mp, sp, bin, baseP, endP, elemSize, run, dirty)
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
	if mp.localLiveBytes >= gcLocalFlushThreshold {
		gcFlushLocalCounters(mp)
	}
}

// gcRefillTLABFromSpan commits up to maxRun contiguous free slots from sp into
// mp.tlab[bin], zeroing dirty scan spans (and <=4096B noscan spans on needZero
// refills) outside gcHeapLock while deferring uninit/>4096B dirty noscan zeroing
// via bit 0 of tlab[bin][1], returning (firstSlot, dirty).
//
//go:nosplit
//go:nowritebarrierrec
func gcRefillTLABFromSpan(mp *mState, sp *gcSpan, bin int, maxRun uint16, needZero bool) (unsafe.Pointer, bool) {
	elemSize := sp.elemSize
	inMark := rtAtomicLoad32(&gcPhase) == gcPhaseMark
	if inMark {
		maxRun = 1
	}

	// Path A: fresh or recycled bump-pointer span.
	if uintptr(sp.bumpCur) < uintptr(sp.bumpEnd) {
		startSlot := sp.freeCur
		avail := sp.nelems - startSlot
		run := avail
		if run > maxRun {
			run = maxRun
		}
		if run == 0 {
			return nil, false
		}
		baseP := sp.bumpCur
		runBytes := uintptr(run) * elemSize
		dirty := false
		if sp.dirty != 0 {
			if sp.noscan == 0 || (needZero && elemSize <= 4096) {
				memclrNoHeapPointers(baseP, runBytes)
			} else {
				dirty = true
			}
		}
		nextBump := unsafe.Add(baseP, runBytes)
		sp.bumpCur = nextBump
		sp.freeCur = startSlot + run
		if nextBump == sp.bumpEnd && sp.noscan == 0 {
			sp.dirty = 0
		}
		if inMark {
			gcSetSingleBitAtomic(&sp.markBits, startSlot)
			gcSetSingleBitAtomic(&sp.allocBits, startSlot)
		} else {
			gcSetBitRange(&sp.allocBits, startSlot, run)
		}
		sp.nalloc += run
		gcCommitTLABRefill(mp, sp, bin, baseP, nextBump, elemSize, run, runBytes, dirty)
		return baseP, dirty
	}

	// Path B: swept partial span (scan spans scrubbed at sweep; noscan lazy-zeroed).
	slot0, run, ok := gcSpanFindFreeRun(sp, maxRun)
	if !ok {
		return nil, false
	}
	baseP := unsafe.Add(sp.base, uintptr(slot0)*elemSize)
	runBytes := uintptr(run) * elemSize
	dirty := sp.noscan != 0 && sp.dirty != 0
	if dirty && needZero && elemSize <= 4096 {
		memclrNoHeapPointers(baseP, runBytes)
		dirty = false
	}
	if inMark {
		gcSetSingleBitAtomic(&sp.markBits, slot0)
		gcSetSingleBitAtomic(&sp.allocBits, slot0)
	} else {
		gcSetBitRange(&sp.allocBits, slot0, run)
	}
	sp.nalloc += run
	nextCur := slot0 + run
	if nextCur >= sp.nelems {
		nextCur = 0
	}
	sp.freeCur = nextCur
	gcCommitTLABRefill(mp, sp, bin, baseP, unsafe.Add(baseP, runBytes), elemSize, run, runBytes, dirty)
	return baseP, dirty
}

//go:nosplit
//go:nowritebarrierrec
func gcLoadNextTarget() uint64 {
	target := rtAtomicLoad64(&gcNextTarget)
	if target == 0 {
		gcHeapLock.lock()
		if gcNextTarget == 0 {
			gcUpdateTrigger()
		}
		target = gcNextTarget
		gcHeapLock.unlock()
	}
	return target
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcAllocSmallRefillNoTrigger(mp *mState, cls int, ns uint8, needZero, singleSlotIfProf bool) (unsafe.Pointer, bool) {
	elemSize := gcClassSize(cls)
	const maxU64 = ^uint64(0)
	target := gcLoadNextTarget()
	var tlabBytes uintptr
	if !gcIsNativeOS() {
		tlabBytes = gcTLABFreestandingBytes
	} else if elemSize < 128 {
		tlabBytes = gcTLABSmallBytes
	} else if elemSize <= 4096 {
		tlabBytes = gcTLABMedBytes
	} else {
		tlabBytes = elemSize * 2
	}
	if target != maxU64 {
		live := rtAtomicLoad64(&gcLiveBytes) + mp.localLiveBytes
		if target <= live {
			tlabBytes = elemSize
		} else if rem := target - live; rem < uint64(tlabBytes) {
			if rem <= uint64(elemSize) {
				tlabBytes = elemSize
			} else {
				tlabBytes = uintptr(rem)
			}
		}
	}
	if singleSlotIfProf && gcMProfRate() > 0 {
		// Internal no-trigger refills (rtAllocZeroed/select) do not charge
		// MemProfile; keep them single-slot so gcAllocObject never consumes an
		// uncharged TLAB and gcFlushTLABBin never credits uncharged tails.
		tlabBytes = elemSize
	}
	maxRun := uint16(tlabBytes / elemSize)
	if maxRun == 0 {
		maxRun = 1
	} else if maxRun > gcTLABMaxSlots {
		maxRun = gcTLABMaxSlots
	}

	bin := (cls << 1) | int(ns)
	rtAtomicStorePtr(&mp.tlab[bin][0], nil)
	rtAtomicStorePtr(&mp.tlab[bin][1], nil)
	gcMProfClearTLABCharged(mp, bin)
	sp := (*gcSpan)(mp.mcache[bin])
	if sp == nil || sp.nalloc >= sp.nelems {
		sp = gcAcquireSmallSpan(cls, ns)
		mp.mcache[bin] = unsafe.Pointer(sp)
	}
	p, dirty := gcRefillTLABFromSpan(mp, sp, bin, maxRun, needZero)
	if p != nil {
		return p, dirty
	}
	sp = gcAcquireSmallSpan(cls, ns)
	mp.mcache[bin] = unsafe.Pointer(sp)
	return gcRefillTLABFromSpan(mp, sp, bin, maxRun, needZero)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcAllocSmallRefill(mp *mState, cls int, ns uint8, canCollect, needZero bool) (unsafe.Pointer, bool) {
	if canCollect {
		gcSTWCheck()
		elemSize := gcClassSize(cls)
		const maxU64 = ^uint64(0)
		target := gcLoadNextTarget()
		if target != maxU64 {
			live := rtAtomicLoad64(&gcLiveBytes) + mp.localLiveBytes
			if live > maxU64-uint64(elemSize) || live+uint64(elemSize) >= target {
				if rtMultiM != 0 {
					gcFlushLocalCounters(mp)
				}
				gcMaybeTrigger(elemSize)
			}
		}
		if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
			gcAccountAssist(mp, elemSize)
		}
	}
	return gcAllocSmallRefillNoTrigger(mp, cls, ns, needZero, !canCollect)
}

//go:nosplit
//go:nowritebarrierrec
func gcAllocSmall(mp *mState, cls int, ns uint8) unsafe.Pointer {
	bin := (cls << 1) | int(ns)
	p, endRaw := mp.tlab[bin][0], uintptr(mp.tlab[bin][1])
	elemSize := gcClassSize(cls)
	if uintptr(p) < (endRaw &^ 1) {
		gcSetTLABPtr(&mp.tlab[bin][0], unsafe.Add(p, elemSize))
		if (endRaw & 1) != 0 {
			memclrNoHeapPointers(p, elemSize)
		}
		return p
	}
	p, dirty := gcAllocSmallRefillNoTrigger(mp, cls, ns, true, true)
	if dirty {
		memclrNoHeapPointers(p, elemSize)
	}
	return p
}

// gcAllocObjectNoTrigger allocates a zeroed GC-managed object without
// triggering an in-place collection cycle or parking for STW.
//
//go:nosplit
//go:nowritebarrierrec
func gcAllocObjectNoTrigger(size uintptr, noscan bool) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	mp := rtCurrentM()
	var ns uint8
	if noscan {
		ns = 1
	}
	if size <= gcMaxSmallSize {
		cls := gcSizeToClass(size)
		return gcAllocSmall(mp, cls, ns)
	}
	p, _ := gcAllocLarge(mp, size, ns, true)
	return p
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcAllocObjectSlow(mp *mState, size uintptr, noscan bool, mode uintptr) unsafe.Pointer {
	if mp == nil {
		mp = rtCurrentM()
	}
	var ns uint8
	if noscan {
		ns = 1
	}
	needZero := mode == 0 || !noscan
	canCollect := mp == nil || mp.locks == 0
	if size <= gcMaxSmallSize {
		cls := gcSizeToClass(size)
		elemSize := gcClassSize(cls)
		bin := (cls << 1) | int(ns)
		p, endRaw := mp.tlab[bin][0], uintptr(mp.tlab[bin][1])
		if uintptr(p) < (endRaw &^ 1) {
			gcSetTLABPtr(&mp.tlab[bin][0], unsafe.Add(p, elemSize))
			dirty := (endRaw & 1) != 0
			if needZero && dirty {
				memclrNoHeapPointers(p, size)
				dirty = false
			}
			if rate := gcMProfRate(); rate > 0 && (rate <= gcMProfDirectMaxRate || size > 512) {
				mp.tlabCharged &^= uint64(1) << uint(bin)
				if profSize := gcMProfSize(size, elemSize, noscan); gcMProfCharge(mp, profSize, rate, false) {
					gcMProfSample(mp, p, profSize, rate)
				}
			}
			if mode == 2 && dirty {
				return unsafe.Pointer(uintptr(p) | 1)
			}
			return p
		}
		p, dirty := gcAllocSmallRefill(mp, cls, ns, canCollect, needZero)
		if rtDSimOn && canCollect {
			dsimOnGCAllocSlow(mp, elemSize)
		}
		if needZero && dirty {
			memclrNoHeapPointers(p, size)
			dirty = false
		}
		if rate := gcMProfRate(); rate > 0 {
			profSize := gcMProfSize(size, elemSize, noscan)
			if rate <= gcMProfDirectMaxRate || size > 512 {
				if gcMProfCharge(mp, profSize, rate, false) {
					gcMProfSample(mp, p, profSize, rate)
				}
			} else {
				refillBytes := elemSize
				if cur, endR := mp.tlab[bin][0], uintptr(mp.tlab[bin][1])&^1; uintptr(cur) < endR {
					refillBytes += endR - uintptr(cur)
					mp.tlabCharged |= uint64(1) << uint(bin)
				}
				if gcMProfCharge(mp, gcMProfTLABScale(refillBytes, bin), rate, refillBytes > elemSize) {
					gcMProfSample(mp, p, profSize, rate)
				}
			}
		}
		if mode == 2 && dirty {
			return unsafe.Pointer(uintptr(p) | 1)
		}
		return p
	}
	if canCollect {
		gcSTWCheck()
	}
	if rtMultiM != 0 {
		gcFlushLocalCounters(mp)
	}
	spanBytes, ok := gcAlignPage(size)
	if !ok {
		rtOOM()
	}
	if canCollect {
		gcMaybeTrigger(spanBytes)
		if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
			gcAccountAssist(mp, spanBytes)
		}
	}
	p, dirty := gcAllocLarge(mp, size, ns, needZero)
	if rtDSimOn && canCollect {
		dsimOnGCAllocSlow(mp, spanBytes)
	}
	if rate := gcMProfRate(); rate > 0 {
		if profSize := gcMProfSize(size, spanBytes, noscan); gcMProfCharge(mp, profSize, rate, false) {
			gcMProfSample(mp, p, profSize, rate)
		}
	}
	if mode == 2 && dirty {
		return unsafe.Pointer(uintptr(p) | 1)
	}
	return p
}

// gcAllocObject is the lock-free per-M TLAB fast path for small (<= 512 B)
// zeroed allocations via register-pinned gTLS.mcache.
//
//go:nosplit
//go:nowritebarrierrec
func gcAllocObject(size uintptr, noscan bool) unsafe.Pointer {
	if size-1 < 512 {
		tlab := (*[gcNumBins][2]unsafe.Pointer)(gTLS.mcache)
		if tlab != nil && !gcMProfDirect() {
			cls := int(gcSmallClassTable[(size-1)>>3])
			bin := cls << 1
			if noscan {
				bin |= 1
			}
			p, end := tlab[bin][0], tlab[bin][1]
			if (uintptr(end)&1) == 0 && uintptr(p) < uintptr(end) {
				gcSetTLABPtr(&tlab[bin][0], unsafe.Add(p, uintptr(gcClassSizeTab[cls])))
				return p
			}
		}
	} else if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	return gcAllocObjectSlow(gTLS.m, size, noscan, 0)
}

// --- Exact TLAB Tail Rollback & Worker Retirement Flush ---

//go:nosplit
//go:nowritebarrierrec
func gcFlushTLABBin(mp *mState, bin int, directGlobal bool) {
	charged := gcMProfEnabled() && (mp.tlabCharged&(uint64(1)<<uint(bin))) != 0
	if charged {
		mp.tlabCharged &^= uint64(1) << uint(bin)
	}
	cur, end := mp.tlab[bin][0], unsafe.Pointer(uintptr(mp.tlab[bin][1])&^1)
	sp := (*gcSpan)(mp.mcache[bin])
	if cur == nil || end == nil || uintptr(cur) >= uintptr(end) || sp == nil {
		gcSetTLABPtr(&mp.tlab[bin][0], nil)
		gcSetTLABPtr(&mp.tlab[bin][1], nil)
		return
	}
	elemSize, cls := sp.elemSize, sp.class
	var curSlot, endSlot uint16
	if cls < gcNumSizeClasses {
		mul := uint64(gcClassDivMul[cls])
		curSlot = uint16((uint64(uintptr(cur)-sp.start) * mul) >> 32)
		endSlot = uint16((uint64(uintptr(end)-sp.start) * mul) >> 32)
	} else {
		curSlot = uint16((uintptr(cur) - sp.start) / elemSize)
		endSlot = uint16((uintptr(end) - sp.start) / elemSize)
	}
	if endSlot <= curSlot {
		gcSetTLABPtr(&mp.tlab[bin][0], nil)
		gcSetTLABPtr(&mp.tlab[bin][1], nil)
		return
	}
	unused := endSlot - curSlot
	gcClearBitRange(&sp.allocBits, curSlot, unused)
	gcClearBitRange(&sp.markBits, curSlot, unused)
	if sp.nalloc >= unused {
		sp.nalloc -= unused
	} else {
		sp.nalloc = 0
	}
	if end == sp.bumpCur {
		sp.bumpCur, sp.freeCur = cur, curSlot
	} else if curSlot < sp.freeCur {
		sp.freeCur = curSlot
	}
	unusedBytes := uint64(unused) * uint64(elemSize)
	if charged && mp.mprofRate > gcMProfDirectMaxRate && mp.mprofRate == gcMProfRate() {
		mp.mprofNextSample += int64(gcMProfTLABScale(uintptr(unusedBytes), bin))
	}
	if !directGlobal && rtMultiM != 0 {
		gcStatsLock.lock()
		seq := mp.tlabSeq
		rtAtomicStoreSeq32(&mp.tlabSeq, seq+1)
		rtAtomicFence()
		gcSetTLABPtr(&mp.tlab[bin][0], nil)
		gcSetTLABPtr(&mp.tlab[bin][1], nil)
		gcRollbackCounters(mp, unusedBytes, uint64(unused), false)
		rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
		gcStatsLock.unlock()
		return
	}
	gcSetTLABPtr(&mp.tlab[bin][0], nil)
	gcSetTLABPtr(&mp.tlab[bin][1], nil)
	gcRollbackCounters(mp, unusedBytes, uint64(unused), directGlobal)
}
