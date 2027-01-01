//go:build llgo && !freestanding && windows && !(embedded && sched_none)

package runtime

import "unsafe"

// Windows creator-PC capture and STW-parked per-M backtrace snapshots via
// Win64 RtlVirtualUnwind (ehBacktrace).

const rtWinSTWMaxFrames = 128

type rtWinSTWSlot struct {
	n   int32
	_   int32
	pcs [rtWinSTWMaxFrames]uintptr
	fps [rtWinSTWMaxFrames]uintptr
}

var (
	rtWinSTWSnapActive uint32
	rtWinSTWSnapBusy   uint32
	rtWinSTWSnapPtr    unsafe.Pointer
	rtWinSTWSnapBytes  uintptr
)

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtCaptureCreatorPC() uintptr {
	if !ehBacktraceSupported() {
		return 0
	}
	var pc uintptr
	// Skip ehBacktrace (0), rtCaptureCreatorPC (1), newproc/newprocFunc (2).
	if ehBacktrace(3, &pc, nil, 1, 0) > 0 {
		return pc
	}
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func rtSTWSnapPrepare() {
	need, ok := rtAlignUp(uintptr(rtMaxM)*unsafe.Sizeof(rtWinSTWSlot{}), 4096)
	if !ok {
		return
	}
	raw := osAllocPages(need)
	if raw == nil {
		return
	}
	rtWinSTWSnapBytes = need
	rtAtomicStorePtr(&rtWinSTWSnapPtr, raw)
	rtAtomicStoreSeq32(&rtWinSTWSnapActive, 1)
}

//go:nosplit
//go:nowritebarrierrec
func rtSTWSnapRelease() {
	rtAtomicStoreSeq32(&rtWinSTWSnapActive, 0)
	spins := 0
	for rtAtomicLoadSeq32(&rtWinSTWSnapBusy) != 0 {
		spins++
		if spins < 64 {
			rtProcPause()
		} else {
			osYield()
		}
	}
	raw := rtAtomicXchgPtr(&rtWinSTWSnapPtr, nil)
	bytes := rtWinSTWSnapBytes
	rtWinSTWSnapBytes = 0
	if raw != nil && bytes > 0 {
		osFreePages(raw, bytes)
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtSaveSTWFrame(mp *mState) {
	if mp == nil || mp.id < 0 || mp.id >= rtMaxM || rtAtomicLoadRelaxed32(&rtWinSTWSnapActive) == 0 {
		return
	}
	rtAtomicXadd32(&rtWinSTWSnapBusy, 1)
	if rtAtomicLoadSeq32(&rtWinSTWSnapActive) == 0 {
		rtAtomicXadd32(&rtWinSTWSnapBusy, -1)
		return
	}
	raw := rtAtomicLoadPtr(&rtWinSTWSnapPtr)
	if raw == nil || !ehBacktraceSupported() {
		rtAtomicXadd32(&rtWinSTWSnapBusy, -1)
		return
	}
	slot := (*rtWinSTWSlot)(unsafe.Add(raw, uintptr(mp.id)*unsafe.Sizeof(rtWinSTWSlot{})))
	var fpPtr *uintptr
	if ehWrapMaxFP(mp) != 0 {
		fpPtr = &slot.fps[0]
	}
	n := ehBacktraceWithFP(2, &slot.pcs[0], nil, fpPtr, rtWinSTWMaxFrames, 0)
	if fpPtr != nil && n > 0 {
		n = ehFilterSingleBodyPCs(mp, &slot.pcs[0], nil, fpPtr, n)
	}
	slot.n = int32(n)
	mp.stwFP = 1
	rtAtomicXadd32(&rtWinSTWSnapBusy, -1)
}

//go:nosplit
//go:nowritebarrierrec
func rtClearSTWFrame(mp *mState) {
	if mp != nil {
		mp.stwFP = 0
	}
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func rtWinPCLNFindEntryNoAlloc(pc uintptr) (pclnRawEntry, bool) {
	if pc == 0 {
		return pclnRawEntry{}, false
	}
	if raw := rtAtomicLoadPtr(&rtPCLNTablePtr); raw != nil {
		if e := rtPCLNBSearch((*rtPCLNTable)(raw), pc); e != nil {
			return *e, true
		}
		return pclnRawEntry{}, false
	}
	start, end := rtPCLNStart(), rtPCLNEnd()
	entSz := unsafe.Sizeof(pclnDiskEntry{})
	if start == 0 || end <= start {
		return pclnRawEntry{}, false
	}
	count := int((end - start) / entSz)
	var best pclnRawEntry
	found := false
	for i := 0; i < count; i++ {
		e, ok := rtPCLNDecodeDiskEntry(start + uintptr(i)*entSz)
		if !ok {
			continue
		}
		if (e.fnSize == 0 && pc == e.fnAddr) || (e.fnSize != 0 && pc >= e.fnAddr && pc < e.fnAddr+uintptr(e.fnSize)) {
			if !found || e.fnSize > best.fnSize {
				best = e
				found = true
			}
		}
	}
	return best, found
}

//go:nosplit
//go:nowritebarrierrec
func rtWinPCLNEntryNamesEqual(a, b pclnRawEntry) bool {
	if a.payload == nil || b.payload == nil {
		return false
	}
	var bufA, bufB [pclnStrBufCap]byte
	nA := pclnFormatFuncName(&bufA, uintptr(a.payload))
	nB := pclnFormatFuncName(&bufB, uintptr(b.payload))
	if nA != nB || nA <= 0 {
		return false
	}
	for i := 0; i < nA; i++ {
		if bufA[i] != bufB[i] {
			return false
		}
	}
	return true
}

//go:nosplit
//go:nowritebarrierrec
func rtWalkSTWMStack(mp *mState, dst *uintptr, flags *byte, maxN int, dropMarked bool) int {
	_ = dropMarked
	if mp == nil || dst == nil || maxN <= 0 || mp.stwFP == 0 || mp.id < 0 || mp.id >= rtMaxM {
		return 0
	}
	raw := rtAtomicLoadPtr(&rtWinSTWSnapPtr)
	if raw == nil {
		return 0
	}
	slot := (*rtWinSTWSlot)(unsafe.Add(raw, uintptr(mp.id)*unsafe.Sizeof(rtWinSTWSlot{})))
	total := int(slot.n)
	if total <= 0 {
		return 0
	}
	if total > rtWinSTWMaxFrames {
		total = rtWinSTWMaxFrames
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	base := unsafe.Pointer(dst)
	fbase := unsafe.Pointer(flags)
	var prevOutline pclnRawEntry
	hasPrevOutline := false
	out := 0
	for i := 0; i < total && out < maxN; i++ {
		pc := slot.pcs[i]
		if pc == 0 {
			continue
		}
		q := pc
		if q > 1 {
			q--
		}
		if pe, ok := rtWinPCLNFindEntryNoAlloc(q); ok {
			if pe.flags&pclnFlagSkip != 0 {
				continue
			}
			if hasPrevOutline {
				hasPrevOutline = false
				if rtWinPCLNEntryNamesEqual(pe, prevOutline) {
					continue
				}
			}
			if pe.flags&pclnFlagOutline != 0 {
				prevOutline = pe
				hasPrevOutline = true
			}
		} else {
			hasPrevOutline = false
		}
		*(*uintptr)(unsafe.Add(base, uintptr(out)*ptrSz)) = pc
		if fbase != nil {
			*(*byte)(unsafe.Add(fbase, uintptr(out))) = 0
		}
		out++
	}
	return out
}
