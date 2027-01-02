//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Precise Go-heap pointer bitmaps, unified STW/concurrent heap object scanner,
// and lightweight STW2 pause-breakdown telemetry.
//
// Small scan spans (ns == 0) reserve an inline 1-bit-per-Go-word pointer bitmap
// at the tail of their own OS page run (zero extra OS mappings, zero overhead
// for noscan spans). Free slots default to all-1s so untyped allocations
// (rtAllocZeroed, makeClosure, rtti == nil) require zero fast-path bitmap work,
// while typed allocations (gcAlloc/makeslice/growslice/convT with rtti != nil)
// write exact pointer bits before publishing the object. Large scan spans store
// their element *rtABIType directly on gcSpan and tile rtti.gcData during mark.

const (
	gcPtrSize  uintptr = unsafe.Sizeof(unsafe.Pointer(nil))
	gcPtrShift uint    = 2 + uint(gcPtrSize>>3) // 2 on 32-bit (4B), 3 on 64-bit/Wasm32 (8B)

	abiKindGCProg          uint8 = 1 << 6
	abiTFlagGCMaskOnDemand uint8 = 1 << 4
)

var (
	// STW2 pause-breakdown telemetry (all atomic uint64, zero GC-heap pointers).
	gcSTW2RescanNs uint64
	gcSTW2DrainNs  uint64
	gcSTW2SweepNs  uint64
	gcSTW2Cycles   uint64
)

// rtTypeHasFlatGCData reports whether rt carries a flat pointer bitmap (not a
// GC program or on-demand mask).
//
//go:nosplit
//go:nowritebarrierrec
func rtTypeHasFlatGCData(rt *rtABIType) bool {
	return rt != nil && rt.ptrBytes > 0 && rt.gcData != nil &&
		(rt.kind&abiKindGCProg) == 0 && (rt.tflag&abiTFlagGCMaskOnDemand) == 0
}

// rtTypeNeedsSmallHeapBits reports whether a small scan allocation with element
// type rt needs non-pointer bits cleared in sp.heapBits. Free slots default to
// all-1s and trailing slot padding is always zeroed, so pure-pointer element
// types (*T, []*T, any, []any, func()) require zero bitmap writes.
//
//go:nosplit
//go:nowritebarrierrec
func rtTypeNeedsSmallHeapBits(rt *rtABIType) bool {
	if !rtTypeHasFlatGCData(rt) || rt.size == 0 {
		return false
	}
	if rt.ptrBytes == rt.size && (rt.size&(gcPtrSize-1)) == 0 && rt.size <= 8*gcPtrSize {
		nWords := rt.size >> uint(gcPtrShift)
		allMask := byte(0xff)
		if nWords < 8 {
			allMask = byte((uint(1) << uint(nWords)) - 1)
		}
		if (*rt.gcData & allMask) == allMask {
			return false
		}
	}
	return true
}

//go:nosplit
//go:nowritebarrierrec
func gcTypePtrWords(rt *rtABIType) uintptr {
	w := rt.ptrBytes >> uint(gcPtrShift)
	if (rt.ptrBytes & (gcPtrSize - 1)) != 0 {
		w++
	}
	return w
}

//go:nosplit
//go:nowritebarrierrec
func gcSmallHeapBitsBytes(spanBytes uintptr) uintptr {
	return spanBytes >> uint(gcPtrShift+3)
}

//go:nosplit
//go:nowritebarrierrec
func gcHeapBitsWord(hb *uint64, idx uintptr) *uint64 {
	return (*uint64)(unsafe.Add(unsafe.Pointer(hb), idx*unsafe.Sizeof(uint64(0))))
}

// gcFillHeapBitsAllOnes initializes a freshly allocated or recycled small scan
// span's inline heapBits tail to all-1s outside gcHeapLock. Callers hold
// exclusive ownership of sp with nalloc == 0 (all allocBits == 0), so plain
// stores allow vectorization without racing any concurrent marker.
//
//go:nosplit
//go:nowritebarrierrec
func gcFillHeapBitsAllOnes(sp *gcSpan) {
	if sp == nil || sp.heapBits == nil {
		return
	}
	hbWords := gcSmallHeapBitsBytes(sp.spanBytes) >> 3
	for i := uintptr(0); i < hbWords; i++ {
		*gcHeapBitsWord(sp.heapBits, i) = ^uint64(0)
	}
}

// gcHeapBitsUpdateRange sets or clears count bits starting at startWord in hb
// using single-writer relaxed atomic 64-bit word updates so concurrent markers
// reading sibling slots in the same bitmap word never observe torn writes.
//
//go:nosplit
//go:nowritebarrierrec
func gcHeapBitsUpdateRange(hb *uint64, startWord, count uintptr, set bool) {
	for s, rem := startWord, count; rem > 0; {
		w := s >> 6
		lo := s & 63
		take := 64 - lo
		if take > rem {
			take = rem
		}
		mask := ^uint64(0)
		if take < 64 {
			mask = ((uint64(1) << uint(take)) - 1) << uint(lo)
		}
		wp := gcHeapBitsWord(hb, w)
		old := rtAtomicLoadRelaxed64(wp)
		if set {
			if (old & mask) != mask {
				rtAtomicStoreRelaxed64(wp, old|mask)
			}
		} else if (old & mask) != 0 {
			rtAtomicStoreRelaxed64(wp, old&^mask)
		}
		s += take
		rem -= take
	}
}

// gcHeapBitsSetSlotOnes resets a swept dead slot's heapBits back to all-1s so
// subsequent untyped allocations reuse the slot with zero bitmap writes.
//
//go:nosplit
//go:nowritebarrierrec
func gcHeapBitsSetSlotOnes(sp *gcSpan, slot uint16) {
	if sp == nil || sp.heapBits == nil {
		return
	}
	startWord := (uintptr(slot) * sp.elemSize) >> uint(gcPtrShift)
	slotWords := sp.elemSize >> uint(gcPtrShift)
	gcHeapBitsUpdateRange(sp.heapBits, startWord, slotWords, true)
}

// gcWriteSmallHeapBitsTiled clears [startWord, startWord+slotWords) and tiles
// rt.gcData across every element of a slice/array or oversized small struct.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWriteSmallHeapBitsTiled(hb *uint64, startWord, slotWords, size uintptr, rt *rtABIType) {
	elemSize := rt.size
	single := size == elemSize
	if !single && (elemSize&(gcPtrSize-1)) != 0 {
		return
	}
	gcHeapBitsUpdateRange(hb, startWord, slotWords, false)
	ptrWords := gcTypePtrWords(rt)
	if ptrWords > slotWords {
		ptrWords = slotWords
	}
	if !single {
		elemWords := elemSize >> uint(gcPtrShift)
		if ptrWords > elemWords {
			ptrWords = elemWords
		}
	}
	nBytes := (ptrWords + 7) >> 3
	gcData := unsafe.Pointer(rt.gcData)
	var elemOff uintptr
	if !single && ptrWords <= 64 {
		var elemPat uint64
		for b := uintptr(0); b < nBytes; b++ {
			elemPat |= uint64(*(*byte)(unsafe.Add(gcData, b))) << uint(b<<3)
		}
		if ptrWords < 64 {
			elemPat &= (uint64(1) << uint(ptrWords)) - 1
		}
		if elemPat == 0 {
			for ; elemOff <= size && elemSize <= size-elemOff; elemOff += elemSize {
			}
		} else if elemSize == gcPtrSize && elemPat == 1 {
			count := size >> uint(gcPtrShift)
			if count > slotWords {
				count = slotWords
			}
			gcHeapBitsUpdateRange(hb, startWord, count, true)
			elemOff = count << uint(gcPtrShift)
		} else {
			curW := startWord >> 6
			var curAcc uint64
			for ; elemOff <= size && elemSize <= size-elemOff; elemOff += elemSize {
				dstBit := startWord + (elemOff >> uint(gcPtrShift))
				wIdx := dstBit >> 6
				bitOff := uint(dstBit & 63)
				if wIdx != curW {
					if curAcc != 0 {
						wp := gcHeapBitsWord(hb, curW)
						rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
						curAcc = 0
					}
					curW = wIdx
				}
				curAcc |= elemPat << bitOff
				if bitOff != 0 && uintptr(bitOff)+ptrWords > 64 {
					hi := elemPat >> (64 - bitOff)
					if curAcc != 0 {
						wp := gcHeapBitsWord(hb, curW)
						rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
					}
					curW = wIdx + 1
					curAcc = hi
				}
			}
			if curAcc != 0 {
				wp := gcHeapBitsWord(hb, curW)
				rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
			}
		}
	} else {
		curW := startWord >> 6
		var curAcc uint64
		for ; elemOff <= size && elemSize <= size-elemOff; elemOff += elemSize {
			elemBase := startWord + (elemOff >> uint(gcPtrShift))
			for b := uintptr(0); b < nBytes; b++ {
				v := *(*byte)(unsafe.Add(gcData, b))
				if v == 0 {
					continue
				}
				remBits := ptrWords - (b << 3)
				if remBits < 8 {
					v &= (byte(1) << uint(remBits)) - 1
					if v == 0 {
						continue
					}
				}
				dstBit := elemBase + (b << 3)
				wIdx := dstBit >> 6
				bitOff := uint(dstBit & 63)
				if wIdx != curW {
					if curAcc != 0 {
						wp := gcHeapBitsWord(hb, curW)
						rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
						curAcc = 0
					}
					curW = wIdx
				}
				curAcc |= uint64(v) << bitOff
				if bitOff > 56 {
					hi := uint64(v) >> (64 - bitOff)
					if curAcc != 0 {
						wp := gcHeapBitsWord(hb, curW)
						rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
					}
					curW = wIdx + 1
					curAcc = hi
				}
			}
			if single {
				if curAcc != 0 {
					wp := gcHeapBitsWord(hb, curW)
					rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
				}
				return
			}
		}
		if curAcc != 0 {
			wp := gcHeapBitsWord(hb, curW)
			rtAtomicStoreRelaxed64(wp, rtAtomicLoadRelaxed64(wp)|curAcc)
		}
	}
	if elemOff < size {
		remStart := startWord + (elemOff >> uint(gcPtrShift))
		remEnd := startWord + ((size + gcPtrSize - 1) >> uint(gcPtrShift))
		if remEnd > startWord+slotWords {
			remEnd = startWord + slotWords
		}
		if remEnd > remStart {
			gcHeapBitsUpdateRange(hb, remStart, remEnd-remStart, true)
		}
	}
}

// gcSetSmallHeapBits writes exact pointer bits for a freshly allocated small
// scan object at p using mp.mcache[bin] in O(1) without a span-directory lookup.
//
//go:nosplit
//go:nowritebarrierrec
func gcSetSmallHeapBits(p unsafe.Pointer, size uintptr, rt *rtABIType) {
	cls := gcSizeToClass(size)
	bin := cls << 1
	var sp *gcSpan
	if mp := gTLS.m; mp != nil {
		if cand := (*gcSpan)(mp.mcache[bin]); cand != nil && uintptr(p) >= cand.start && uintptr(p) < cand.limit {
			sp = cand
		}
	}
	if sp == nil {
		gcHeapLock.lock()
		sp = gcFindSpan(uintptr(p))
		gcHeapLock.unlock()
	}
	if sp == nil || sp.heapBits == nil {
		return
	}
	startWord := (uintptr(p) - sp.start) >> uint(gcPtrShift)
	slotWords := sp.elemSize >> uint(gcPtrShift)
	if slotWords <= 64 && (size == rt.size || ((rt.size&(gcPtrSize-1)) == 0 && rt.size <= 64*gcPtrSize)) {
		ptrWords := gcTypePtrWords(rt)
		if ptrWords > slotWords {
			ptrWords = slotWords
		}
		if size != rt.size {
			elemWords := rt.size >> uint(gcPtrShift)
			if ptrWords > elemWords {
				ptrWords = elemWords
			}
		}
		var elemPat uint64
		if ptrWords <= 8 {
			elemPat = uint64(*rt.gcData)
			if ptrWords < 8 {
				elemPat &= (uint64(1) << uint(ptrWords)) - 1
			}
		} else {
			nBytes := (ptrWords + 7) >> 3
			gcData := unsafe.Pointer(rt.gcData)
			for b := uintptr(0); b < nBytes; b++ {
				elemPat |= uint64(*(*byte)(unsafe.Add(gcData, b))) << uint(b<<3)
			}
			if ptrWords < 64 {
				elemPat &= (uint64(1) << uint(ptrWords)) - 1
			}
		}
		var pat uint64
		if size == rt.size {
			pat = elemPat
		} else {
			elemWords := rt.size >> uint(gcPtrShift)
			nWords := size >> uint(gcPtrShift)
			if nWords > slotWords {
				nWords = slotWords
			}
			off := uintptr(0)
			for ; off+elemWords <= nWords; off += elemWords {
				pat |= elemPat << uint(off)
			}
			if off < nWords {
				pat |= ((uint64(1) << uint(nWords-off)) - 1) << uint(off)
			}
		}
		slotMask := ^uint64(0)
		if slotWords < 64 {
			slotMask = (uint64(1) << uint(slotWords)) - 1
		}
		if pat == slotMask {
			return
		}
		wIdx := startWord >> 6
		bitOff := uint(startWord & 63)
		if uintptr(bitOff)+slotWords <= 64 {
			mask := slotMask << bitOff
			wp := gcHeapBitsWord(sp.heapBits, wIdx)
			rtAtomicStoreRelaxed64(wp, (rtAtomicLoadRelaxed64(wp)&^mask)|(pat<<bitOff))
			return
		}
		loCount := uint(64) - bitOff
		hiCount := uint(slotWords) - loCount
		loMask := ^uint64(0) << bitOff
		hiMask := (uint64(1) << hiCount) - 1
		wp0 := gcHeapBitsWord(sp.heapBits, wIdx)
		wp1 := gcHeapBitsWord(sp.heapBits, wIdx+1)
		rtAtomicStoreRelaxed64(wp0, (rtAtomicLoadRelaxed64(wp0)&^loMask)|(pat<<bitOff))
		rtAtomicStoreRelaxed64(wp1, (rtAtomicLoadRelaxed64(wp1)&^hiMask)|(pat>>loCount))
		return
	}
	gcWriteSmallHeapBitsTiled(sp.heapBits, startWord, slotWords, size, rt)
}

// gcAllocLargeCore allocates a large (> 32 KiB) GC-managed span with trigger
// pacing, mutator assist, and optional element RTTI. MemProfile sampling is
// performed by its //go:noinline caller (gcAllocObjectSlow or
// gcAllocLargeWithTrigger) so sampled stacks always skip exact allocator frames
// regardless of tail-call optimization at -O0 or -O2.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcAllocLargeCore(mp *mState, size uintptr, noscan bool, mode uintptr, elemType unsafe.Pointer) (unsafe.Pointer, uintptr, bool) {
	var ns uint8
	if noscan {
		ns = 1
	}
	needZero := mode == 0 || !noscan
	canCollect := mp == nil || mp.locks == 0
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
	p, dirty := gcAllocLarge(mp, size, ns, needZero, elemType)
	if rtDSimOn && canCollect {
		dsimOnGCAllocSlow(mp, spanBytes)
	}
	return p, spanBytes, dirty
}

// gcAllocLargeWithTrigger allocates a large (> 32 KiB) GC-managed span with
// trigger pacing, mutator assist, optional element RTTI, and MemProfile sampling.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcAllocLargeWithTrigger(mp *mState, size uintptr, noscan bool, mode uintptr, elemType unsafe.Pointer) unsafe.Pointer {
	extraSkip := int(mode >> 2)
	mode &= 3
	if mp == nil {
		mp = rtCurrentM()
	}
	p, spanBytes, dirty := gcAllocLargeCore(mp, size, noscan, mode, elemType)
	if rate := gcMProfRate(); rate > 0 {
		if profSize := gcMProfSize(size, spanBytes, noscan); gcMProfCharge(mp, profSize, rate, false) {
			gcMProfSample(mp, p, profSize, rate, extraSkip)
		}
	}
	if mode == 2 && dirty {
		return unsafe.Pointer(uintptr(p) | 1)
	}
	return p
}

// --- Single Unified Object Scanner (STW + Concurrent Mark) ---

//go:nosplit
//go:nowritebarrierrec
func gcScanPtrWord(mp *mState, addr unsafe.Pointer, concurrent bool, markedOut *uint64) {
	if concurrent {
		if p := rtAtomicLoadPtr((*unsafe.Pointer)(addr)); p != nil {
			gcMarkShadeOne(mp, p, markedOut)
		}
		return
	}
	if p := *(*unsafe.Pointer)(addr); p != nil {
		gcShade(p)
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcScanRangeWords(mp *mState, base unsafe.Pointer, size uintptr, concurrent bool, markedOut *uint64) {
	if base == nil || size < gcPtrSize {
		return
	}
	rem := uintptr(base) & (gcPtrSize - 1)
	var off uintptr
	if rem != 0 {
		off = gcPtrSize - rem
	}
	for off <= size && size-off >= gcPtrSize {
		gcScanPtrWord(mp, unsafe.Add(base, off), concurrent, markedOut)
		off += gcPtrSize
	}
}

// gcScanTypedTiledRange scans pointer words within [start, end) of a typed
// large object or array/slice backing store using rt.gcData, preserving exact
// pointer precision across 32 KiB oblet boundaries with zero duplicate scans.
//
//go:nosplit
//go:nowritebarrierrec
func gcScanTypedTiledRange(mp *mState, base unsafe.Pointer, start, end, totalSize uintptr, rt *rtABIType, concurrent bool, markedOut *uint64) {
	elemSize := rt.size
	if elemSize == 0 || end <= start || end < gcPtrSize {
		return
	}
	single := totalSize == elemSize
	if !single && (elemSize&(gcPtrSize-1)) != 0 {
		gcScanRangeWords(mp, unsafe.Add(base, start), end-start, concurrent, markedOut)
		return
	}
	ptrWords := gcTypePtrWords(rt)
	if !single {
		elemWords := elemSize >> uint(gcPtrShift)
		if ptrWords > elemWords {
			ptrWords = elemWords
		}
	}
	nBytes := (ptrWords + 7) >> 3
	gcData := unsafe.Pointer(rt.gcData)
	elemOff := (start / elemSize) * elemSize
	maxOff := end - gcPtrSize
	for elemOff < end && elemOff <= totalSize && elemSize <= totalSize-elemOff {
		var wStart uintptr
		if start > elemOff {
			wStart = (start - elemOff) >> uint(gcPtrShift)
		}
		for bi := wStart >> 3; bi < nBytes; bi++ {
			baseWord := bi << 3
			byteOff := elemOff + (baseWord << uint(gcPtrShift))
			if byteOff > maxOff {
				break
			}
			bm := *(*byte)(unsafe.Add(gcData, bi))
			if bm == 0 {
				continue
			}
			if baseWord < wStart {
				bm &^= (byte(1) << uint(wStart-baseWord)) - 1
			}
			if remBits := ptrWords - baseWord; remBits < 8 {
				bm &= (byte(1) << uint(remBits)) - 1
			}
			for bm != 0 {
				bit := uintptr(gcTrailingZeros64(uint64(bm)))
				bm &^= byte(1) << uint(bit)
				off := elemOff + ((baseWord + bit) << uint(gcPtrShift))
				if off > maxOff {
					break
				}
				if off >= start {
					gcScanPtrWord(mp, unsafe.Add(base, off), concurrent, markedOut)
				}
			}
		}
		if single {
			return
		}
		elemOff += elemSize
	}
	if elemOff < end {
		tailStart := elemOff
		if start > tailStart {
			tailStart = start
		}
		if tailStart < end {
			gcScanRangeWords(mp, unsafe.Add(base, tailStart), end-tailStart, concurrent, markedOut)
		}
	}
}

// gcScanSpanObject is the single unified object scanner shared by STW mark
// (gcScanObjectSlot) and concurrent mark (gcMarkScanOne), supporting inline
// small-span heapBits and 32 KiB oblet-chunked typed/untyped large scans.
//
//go:nosplit
//go:nowritebarrierrec
func gcScanSpanObject(mp *mState, sp *gcSpan, slot uint32, concurrent bool, markedOut *uint64) uintptr {
	if sp.noscan != 0 {
		return 0
	}
	if sp.kind == gcSpanSmall {
		elemSize := sp.elemSize
		base := unsafe.Add(sp.base, uintptr(slot)*elemSize)
		if sp.heapBits == nil {
			gcScanRangeWords(mp, base, elemSize, concurrent, markedOut)
			return elemSize
		}
		startWord := (uintptr(slot) * elemSize) >> uint(gcPtrShift)
		slotWords := elemSize >> uint(gcPtrShift)
		wIdx := startWord >> 6
		bitOff := uint(startWord & 63)
		if slotWords <= 64 {
			bits := rtAtomicLoadRelaxed64(gcHeapBitsWord(sp.heapBits, wIdx)) >> bitOff
			if uintptr(bitOff)+slotWords > 64 {
				bits |= rtAtomicLoadRelaxed64(gcHeapBitsWord(sp.heapBits, wIdx+1)) << (64 - bitOff)
			}
			if slotWords < 64 {
				bits &= (uint64(1) << uint(slotWords)) - 1
			}
			for bits != 0 {
				b := uintptr(gcTrailingZeros64(bits))
				bits &= bits - 1
				gcScanPtrWord(mp, unsafe.Add(base, b<<uint(gcPtrShift)), concurrent, markedOut)
			}
			return elemSize
		}
		rem := slotWords
		objWord := uintptr(0)
		for rem > 0 {
			take := uintptr(64 - bitOff)
			if take > rem {
				take = rem
			}
			bits := rtAtomicLoadRelaxed64(gcHeapBitsWord(sp.heapBits, wIdx)) >> bitOff
			if take < 64 {
				bits &= (uint64(1) << uint(take)) - 1
			}
			for bits != 0 {
				b := uintptr(gcTrailingZeros64(bits))
				bits &= bits - 1
				gcScanPtrWord(mp, unsafe.Add(base, (objWord+b)<<uint(gcPtrShift)), concurrent, markedOut)
			}
			objWord += take
			rem -= take
			wIdx++
			bitOff = 0
		}
		return elemSize
	}

	scanSize := sp.elemSize
	if sp.reqSize > 0 && sp.reqSize < scanSize {
		scanSize = sp.reqSize
	}
	start := uintptr(slot) << uint(gcObletShift)
	if start >= scanSize {
		return 0
	}
	if slot == 0 && scanSize > gcObletBytes {
		lastOblet := uint32((scanSize - 1) >> uint(gcObletShift))
		for idx := uint32(1); idx <= lastOblet; idx++ {
			if concurrent {
				gcWorkPushLocal(mp, sp, idx)
			} else {
				gcMarkPush(sp, idx)
			}
		}
	}
	end := start + gcObletBytes
	if end > scanSize {
		end = scanSize
	}
	if sp.elemType != nil {
		rt := (*rtABIType)(sp.elemType)
		if rt.ptrBytes == 0 {
			return 0
		}
		if rtTypeHasFlatGCData(rt) && rt.size > 0 && scanSize >= rt.size {
			gcScanTypedTiledRange(mp, sp.base, start, end, scanSize, rt, concurrent, markedOut)
			return end - start
		}
	}
	gcScanRangeWords(mp, unsafe.Add(sp.base, start), end-start, concurrent, markedOut)
	return end - start
}

// --- STW2 Pause-Breakdown Telemetry ---

//go:nosplit
//go:nowritebarrierrec
func gcRecordSTW2Breakdown(rescanStart, drainStart, sweepStart, sweepEnd int64) {
	if drainStart > rescanStart {
		rtAtomicXadd64(&gcSTW2RescanNs, drainStart-rescanStart)
	}
	if sweepStart > drainStart {
		rtAtomicXadd64(&gcSTW2DrainNs, sweepStart-drainStart)
	}
	if sweepEnd > sweepStart {
		rtAtomicXadd64(&gcSTW2SweepNs, sweepEnd-sweepStart)
	}
	rtAtomicXadd64(&gcSTW2Cycles, 1)
}

// gcRecordSTW2Timing records STW2 wall duration, mark wall duration, and
// CPU-equivalent GC cycle accounting for the GC CPU limiter.
//
//go:nosplit
//go:nowritebarrierrec
func gcRecordSTW2Timing(stw2Start int64, forced bool) {
	stw2End := osNanotime()
	var stw2Dur uint64
	if stw2End > stw2Start {
		stw2Dur = uint64(stw2End - stw2Start)
		rtAtomicStore64(&gcConcLastSTW2Ns, stw2Dur)
		rtAtomicXadd64(&gcConcTotalSTW2Ns, int64(stw2Dur))
	}
	var markWall uint64
	if gcConcCycleStartNs > 0 && stw2End > gcConcCycleStartNs {
		markWall = uint64(stw2End - gcConcCycleStartNs)
		rtAtomicStore64(&gcConcLastMarkNs, markWall)
	}
	stw1Dur := rtAtomicLoad64(&gcConcLastSTW1Ns)
	bgCPU := markWall >> 2
	if rtNumProcs() <= 2 {
		bgCPU = markWall >> 1
	}
	gcCPUNs := stw1Dur + stw2Dur + bgCPU
	if markWall > 0 && gcCPUNs > markWall {
		gcCPUNs = markWall
	}
	effStart := max(stw2End-int64(gcCPUNs), gcConcCycleStartNs)
	gcLimiterRecordCycle(effStart, stw2End, rtAtomicLoad64(&gcNumCycles), forced)
}

// rtReadGCSTW2Stats exports cumulative STW2 pause-breakdown counters (cycles,
// total STW2 ns, root rescan ns, remaining mark drain ns, and sweep ns).
//
//go:nosplit
func rtReadGCSTW2Stats(cycles, totalNs, rescanNs, drainNs, sweepNs *uint64) {
	if cycles != nil {
		*cycles = rtAtomicLoad64(&gcSTW2Cycles)
	}
	if totalNs != nil {
		*totalNs = rtAtomicLoad64(&gcConcTotalSTW2Ns)
	}
	if rescanNs != nil {
		*rescanNs = rtAtomicLoad64(&gcSTW2RescanNs)
	}
	if drainNs != nil {
		*drainNs = rtAtomicLoad64(&gcSTW2DrainNs)
	}
	if sweepNs != nil {
		*sweepNs = rtAtomicLoad64(&gcSTW2SweepNs)
	}
}
