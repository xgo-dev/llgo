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
//   2. TLAB Pre-Commit: Whenever uintptr(mp.tlab[bin][0]) < uintptr(mp.tlab[bin][1]),
//      mp.mcache[bin] points to the owning *gcSpan, every slot in [cur, end) is
//      already zeroed with its allocBits bit set and pre-accounted in sp.nalloc
//      and allocation counters, and gcPhase == gcPhaseOff.
//   3. Exact Rollback: Before GC mark/sweep, on M retirement, and in exact
//      single-M stats, unused tail slots [cur, end) are rolled back in allocBits,
//      nalloc, bumpCur/freeCur, and byte/object counters so zero objects are
//      miscounted or mis-scanned.

const (
	gcNumBins = gcNumSizeClasses * 2

	gcLocalFlushThreshold   uint64  = 65536 // Batch cross-M atomic counter flush at 64 KiB
	gcTLABSmallBytes        uintptr = 8192  // 8 KiB TLAB refill for <= 256 B classes
	gcTLABMedBytes          uintptr = 16384 // 16 KiB TLAB refill for 257..4096 B classes
	gcTLABFreestandingBytes uintptr = 2048  // Compact 2 KiB TLAB refill on freestanding heaps
	gcTLABMaxSlots          uint16  = 512   // Cap slots per refill so STW safepoints stay <1us
)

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
		if set {
			bits[w] |= mask
		} else {
			bits[w] &^= mask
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
		gcLiveBytes += uint64(bytes)
		gcTotalAlloc += uint64(bytes)
		gcTotalAllocs += objs
		return
	}
	seq := mp.tlabSeq
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+1)
	rtAtomicFence()
	mp.localLiveBytes += uint64(bytes)
	mp.localTotalAlloc += uint64(bytes)
	mp.localAllocs += objs
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
	if mp.localLiveBytes >= gcLocalFlushThreshold {
		gcFlushLocalCounters(mp)
	}
}

//go:nosplit
func gcSubClamp(p *uint64, rem uint64) {
	if *p >= rem {
		*p -= rem
	} else {
		*p = 0
	}
}

// gcRollbackOne rolls back rem from a per-M local counter, spilling any
// remainder into global while the caller holds gcStatsLock (clamping at zero).
//
//go:nosplit
func gcRollbackOne(local, global *uint64, rem uint64) {
	if *local >= rem {
		*local -= rem
		return
	}
	left := rem - *local
	*local = 0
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
func gcInitSmallSpanLocked(sp *gcSpan, cls int, ns uint8, dirty uint8) {
	elemSize := gcClassSize(cls)
	nelems := uint16(sp.spanBytes / elemSize)
	bw := uint8((nelems + 63) >> 6)
	sp.elemSize = elemSize
	sp.reqSize = elemSize
	sp.nelems = nelems
	sp.nalloc = 0
	sp.freeCur = 0
	sp.bumpCur = sp.base
	sp.bumpEnd = unsafe.Add(sp.base, uintptr(nelems)*elemSize)
	sp.bitmapW = bw
	sp.kind = gcSpanSmall
	sp.class = uint8(cls)
	sp.noscan = ns
	sp.inPartial = 0
	sp.dead = 0
	sp.dirty = dirty
	sp.idleCycles = 0
	sp.scavenged = 0
	for w := uint8(0); w < bw; w++ {
		sp.allocBits[w] = 0
		sp.markBits[w] = 0
	}
	gcLinkSpan(&gcSmallSpans, sp)
	gcLiveSpans++
}

// gcAcquireSmallSpan obtains a small span with free slots for (cls, ns).
// All OS page allocations (osAllocPages), span-index frees (osFreePages), and
// span memory zeroing execute strictly OUTSIDE gcHeapLock.
//
//go:noinline
//go:nosplit
func gcAcquireSmallSpan(cls int, ns uint8) *gcSpan {
	spanBytes := gcSmallSpanBytes(cls)
	gcHeapLock.lock()
	if sp := gcPopPartialSpan(cls, ns); sp != nil {
		gcHeapLock.unlock()
		return sp
	}
	var sp *gcSpan
	if spanBytes == gcSmallSpan16K && gcIdleSmall16K != nil {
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
	gcHeapLock.unlock()

	// Cold miss: map fresh OS pages strictly outside gcHeapLock.
	raw := osAllocPages(spanBytes)
	if raw == nil {
		rtOOM()
	}
	var dirty uint8
	if !gcIsNativeOS() {
		dirty = 1
	}

	gcHeapLock.lock()
	sp = gcAllocSpanHdrUnlockedRefill()
	oldIdxBuf, oldIdxBytes := gcEnsureSpanIdxRoom()
	sp.base = raw
	sp.start = uintptr(raw)
	sp.limit = sp.start + spanBytes
	sp.spanBytes = spanBytes
	sp.registered = 0
	gcInitSmallSpanLocked(sp, cls, ns, dirty)
	gcRegisterSpanLocked(sp)
	gcOSHeapBytes += uint64(spanBytes)
	gcHeapLock.unlock()

	if oldIdxBuf != nil {
		osFreePages(oldIdxBuf, oldIdxBytes)
	}
	return sp
}

//go:nosplit
func gcSetTLABRange(mp *mState, sp *gcSpan, bin int, baseP, endP unsafe.Pointer, elemSize uintptr, run uint16) {
	if run > 1 {
		mp.tlab[bin][0] = unsafe.Add(baseP, elemSize)
		mp.tlab[bin][1] = endP
		return
	}
	mp.tlab[bin][0] = nil
	mp.tlab[bin][1] = nil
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
func gcCommitTLABRefill(mp *mState, sp *gcSpan, bin int, baseP, endP unsafe.Pointer, elemSize uintptr, run uint16, runBytes uintptr) {
	if rtMultiM == 0 {
		gcLiveBytes += uint64(runBytes)
		gcTotalAlloc += uint64(runBytes)
		gcTotalAllocs += uint64(run)
		gcSetTLABRange(mp, sp, bin, baseP, endP, elemSize, run)
		return
	}
	seq := mp.tlabSeq
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+1)
	rtAtomicFence()
	mp.localLiveBytes += uint64(runBytes)
	mp.localTotalAlloc += uint64(runBytes)
	mp.localAllocs += uint64(run)
	gcSetTLABRange(mp, sp, bin, baseP, endP, elemSize, run)
	rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
	if mp.localLiveBytes >= gcLocalFlushThreshold {
		gcFlushLocalCounters(mp)
	}
}

// gcRefillTLABFromSpan commits up to maxRun contiguous free slots from sp into
// mp.tlab[bin], lazy-zeroing dirty recycled spans outside gcHeapLock, and
// returns the first allocated slot (or nil if sp has no free slots left).
//
//go:nosplit
func gcRefillTLABFromSpan(mp *mState, sp *gcSpan, bin int, maxRun uint16) unsafe.Pointer {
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
			return nil
		}
		baseP := sp.bumpCur
		runBytes := uintptr(run) * elemSize
		if sp.dirty != 0 {
			memclrNoHeapPointers(baseP, runBytes)
		}
		nextBump := unsafe.Add(baseP, runBytes)
		sp.bumpCur = nextBump
		sp.freeCur = startSlot + run
		if nextBump == sp.bumpEnd {
			sp.dirty = 0
		}
		gcSetBitRange(&sp.allocBits, startSlot, run)
		if inMark {
			gcSetBitRange(&sp.markBits, startSlot, run)
		}
		sp.nalloc += run
		gcCommitTLABRefill(mp, sp, bin, baseP, nextBump, elemSize, run, runBytes)
		return baseP
	}

	// Path B: swept partial span (sp.dirty == 0; dead slots already scrubbed).
	slot0, run, ok := gcSpanFindFreeRun(sp, maxRun)
	if !ok {
		return nil
	}
	baseP := unsafe.Add(sp.base, uintptr(slot0)*elemSize)
	runBytes := uintptr(run) * elemSize
	gcSetBitRange(&sp.allocBits, slot0, run)
	if inMark {
		gcSetBitRange(&sp.markBits, slot0, run)
	}
	sp.nalloc += run
	nextCur := slot0 + run
	if nextCur >= sp.nelems {
		nextCur = 0
	}
	sp.freeCur = nextCur
	gcCommitTLABRefill(mp, sp, bin, baseP, unsafe.Add(baseP, runBytes), elemSize, run, runBytes)
	return baseP
}

//go:noinline
//go:nosplit
func gcAllocSmallRefill(mp *mState, cls int, ns uint8, canCollect bool) unsafe.Pointer {
	if canCollect {
		gcSTWCheck()
	}
	elemSize := gcClassSize(cls)
	const maxU64 = ^uint64(0)
	target := rtAtomicLoad64(&gcNextTarget)
	if target == 0 {
		gcHeapLock.lock()
		if gcNextTarget == 0 {
			gcUpdateTrigger()
		}
		target = gcNextTarget
		gcHeapLock.unlock()
	}
	if canCollect && target != maxU64 {
		live := rtAtomicLoad64(&gcLiveBytes) + mp.localLiveBytes
		if live > maxU64-uint64(elemSize) || live+uint64(elemSize) >= target {
			if rtMultiM != 0 {
				gcFlushLocalCounters(mp)
			}
			gcMaybeTrigger(elemSize)
			target = rtAtomicLoad64(&gcNextTarget)
		}
	}

	var tlabBytes uintptr
	if !gcIsNativeOS() {
		tlabBytes = gcTLABFreestandingBytes
	} else if elemSize <= 256 {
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
	if !canCollect && gcMProfRate() > 0 {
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
	p := gcRefillTLABFromSpan(mp, sp, bin, maxRun)
	if p != nil {
		return p
	}
	sp = gcAcquireSmallSpan(cls, ns)
	mp.mcache[bin] = unsafe.Pointer(sp)
	return gcRefillTLABFromSpan(mp, sp, bin, maxRun)
}

//go:nosplit
func gcAllocSmall(mp *mState, cls int, ns uint8) unsafe.Pointer {
	bin := (cls << 1) | int(ns)
	p, end := mp.tlab[bin][0], mp.tlab[bin][1]
	if uintptr(p) < uintptr(end) {
		mp.tlab[bin][0] = unsafe.Add(p, gcClassSize(cls))
		return p
	}
	return gcAllocSmallRefill(mp, cls, ns, false)
}

// gcAllocObjectNoTrigger allocates a zeroed GC-managed object without
// triggering an in-place collection cycle or parking for STW.
//
//go:nosplit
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
	return gcAllocLarge(mp, size, ns)
}

//go:noinline
//go:nosplit
func gcAllocObjectSlow(mp *mState, size uintptr, noscan bool) unsafe.Pointer {
	if mp == nil {
		mp = rtCurrentM()
	}
	var ns uint8
	if noscan {
		ns = 1
	}
	canCollect := mp == nil || mp.locks == 0
	if size <= gcMaxSmallSize {
		cls := gcSizeToClass(size)
		elemSize := gcClassSize(cls)
		bin := (cls << 1) | int(ns)
		p, end := mp.tlab[bin][0], mp.tlab[bin][1]
		if uintptr(p) < uintptr(end) {
			mp.tlab[bin][0] = unsafe.Add(p, elemSize)
			if rate := gcMProfRate(); rate > 0 && (rate <= gcMProfDirectMaxRate || size > 512) {
				mp.tlabCharged &^= uint64(1) << uint(bin)
				if profSize := gcMProfSize(size, elemSize, noscan); gcMProfCharge(mp, profSize, rate, false) {
					gcMProfSample(mp, p, profSize, rate)
				}
			}
			return p
		}
		p = gcAllocSmallRefill(mp, cls, ns, canCollect)
		if rate := gcMProfRate(); rate > 0 {
			profSize := gcMProfSize(size, elemSize, noscan)
			if rate <= gcMProfDirectMaxRate || size > 512 {
				if gcMProfCharge(mp, profSize, rate, false) {
					gcMProfSample(mp, p, profSize, rate)
				}
			} else {
				refillBytes := elemSize
				if cur, end := mp.tlab[bin][0], mp.tlab[bin][1]; uintptr(cur) < uintptr(end) {
					refillBytes += uintptr(end) - uintptr(cur)
					mp.tlabCharged |= uint64(1) << uint(bin)
				}
				if gcMProfCharge(mp, gcMProfTLABScale(refillBytes, bin), rate, refillBytes > elemSize) {
					gcMProfSample(mp, p, profSize, rate)
				}
			}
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
	}
	p := gcAllocLarge(mp, size, ns)
	if rate := gcMProfRate(); rate > 0 {
		if profSize := gcMProfSize(size, spanBytes, noscan); gcMProfCharge(mp, profSize, rate, false) {
			gcMProfSample(mp, p, profSize, rate)
		}
	}
	return p
}

// gcAllocObjectMultiM is the multi-M per-thread TLAB fast path. Kept
// //go:noinline so LLVM SimplifyCFG cannot speculatively hoist Darwin TLV
// calls (gTLS.m) onto gcAllocObject's single-M fast path.
//
//go:noinline
//go:nosplit
func gcAllocObjectMultiM(size uintptr, noscan bool) unsafe.Pointer {
	mp := gTLS.m
	if mp != nil && size <= 512 && !gcMProfDirect() {
		cls := int(gcSmallClassTable[((size-1)>>3)&63])
		bin := cls << 1
		if noscan {
			bin |= 1
		}
		p := mp.tlab[bin][0]
		end := mp.tlab[bin][1]
		if uintptr(p) < uintptr(end) {
			mp.tlab[bin][0] = unsafe.Add(p, uintptr(gcClassSizeTab[cls]))
			return p
		}
	}
	return gcAllocObjectSlow(mp, size, noscan)
}

// gcAllocObject is the lock-free per-M TLAB fast path for small allocations
// (<= 512 B, both scan and noscan): zero locks, zero atomics, zero global
// counter touches, straight-line bump pointer on gMainM.tlab[bin] in single-M
// mode (zero Darwin TLV call) and tail-call dispatch to gcAllocObjectMultiM
// once multi-M is enabled.
//
//go:nosplit
func gcAllocObject(size uintptr, noscan bool) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	if rtSingleMainM == 0 {
		return gcAllocObjectMultiM(size, noscan)
	}
	if size <= 512 && !gcMProfDirect() {
		cls := int(gcSmallClassTable[((size-1)>>3)&63])
		bin := cls << 1
		if noscan {
			bin |= 1
		}
		p := gMainM.tlab[bin][0]
		end := gMainM.tlab[bin][1]
		if uintptr(p) < uintptr(end) {
			gMainM.tlab[bin][0] = unsafe.Add(p, uintptr(gcClassSizeTab[cls]))
			return p
		}
	}
	return gcAllocObjectSlow(&gMainM, size, noscan)
}

// --- Exact TLAB Tail Rollback & Worker Retirement Flush ---

//go:nosplit
func gcFlushTLABBin(mp *mState, bin int, directGlobal bool) {
	charged := gcMProfEnabled() && (mp.tlabCharged&(uint64(1)<<uint(bin))) != 0
	if charged {
		mp.tlabCharged &^= uint64(1) << uint(bin)
	}
	cur := mp.tlab[bin][0]
	end := mp.tlab[bin][1]
	if cur == nil || end == nil || uintptr(cur) >= uintptr(end) {
		mp.tlab[bin][0] = nil
		mp.tlab[bin][1] = nil
		return
	}
	sp := (*gcSpan)(mp.mcache[bin])
	if sp == nil {
		mp.tlab[bin][0] = nil
		mp.tlab[bin][1] = nil
		return
	}
	elemSize := sp.elemSize
	curSlot := uint16((uintptr(cur) - sp.start) / elemSize)
	endSlot := uint16((uintptr(end) - sp.start) / elemSize)
	if endSlot <= curSlot {
		mp.tlab[bin][0] = nil
		mp.tlab[bin][1] = nil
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
		sp.bumpCur = cur
		sp.freeCur = curSlot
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
		mp.tlab[bin][0] = nil
		mp.tlab[bin][1] = nil
		gcRollbackCounters(mp, unusedBytes, uint64(unused), false)
		rtAtomicStoreSeq32(&mp.tlabSeq, seq+2)
		gcStatsLock.unlock()
		return
	}
	mp.tlab[bin][0] = nil
	mp.tlab[bin][1] = nil
	gcRollbackCounters(mp, unusedBytes, uint64(unused), directGlobal)
}

// gcFlushAllTLABs flushes all local counters, rolls back every M's unused TLAB
// tails into exact span bitmaps/counters, and detaches all per-M mcache spans.
// Caller MUST be inside STW (or single-M).
//
//go:nosplit
func gcFlushAllTLABs() {
	gcFlushAllLocalCounters()
	flushedAny := false
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		for bin := 0; bin < gcNumBins; bin++ {
			gcFlushTLABBin(mp, bin, true)
			mp.mcache[bin] = nil
		}
		flushedAny = true
	}
	if !flushedAny {
		if mp := gTLS.m; mp != nil {
			for bin := 0; bin < gcNumBins; bin++ {
				gcFlushTLABBin(mp, bin, true)
				mp.mcache[bin] = nil
			}
		}
	}
}

// gcFlushAndReleaseMCache rolls back mp's unused TLAB tails, returns all
// non-full spans in mp.mcache to gcPartialSpans so zero spans leak on worker
// retirement or foreign-thread exit, and flushes mp's local allocation counters.
//
//go:nosplit
func gcFlushAndReleaseMCache(mp *mState) {
	if mp == nil {
		return
	}
	hasAny := false
	for bin := 0; bin < gcNumBins; bin++ {
		if mp.tlab[bin][0] != nil || mp.mcache[bin] != nil {
			gcFlushTLABBin(mp, bin, false)
			if mp.mcache[bin] != nil {
				hasAny = true
			}
		}
	}
	if hasAny {
		gcHeapLock.lock()
		for bin := 0; bin < gcNumBins; bin++ {
			sp := (*gcSpan)(mp.mcache[bin])
			if sp == nil {
				continue
			}
			mp.mcache[bin] = nil
			if sp.nalloc < sp.nelems {
				gcPushPartialSpan(sp)
			}
		}
		gcHeapLock.unlock()
	}
	if rtMultiM != 0 {
		gcFlushLocalCounters(mp)
	}
}
