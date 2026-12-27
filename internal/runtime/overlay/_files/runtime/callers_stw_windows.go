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
}

var (
	rtWinSTWSnapActive uint32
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
	raw := rtAtomicLoadPtr(&rtWinSTWSnapPtr)
	if raw == nil || !ehBacktraceSupported() {
		return
	}
	slot := (*rtWinSTWSlot)(unsafe.Add(raw, uintptr(mp.id)*unsafe.Sizeof(rtWinSTWSlot{})))
	n := ehBacktrace(2, &slot.pcs[0], nil, rtWinSTWMaxFrames, 0)
	slot.n = int32(n)
	mp.stwFP = 1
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
func rtWalkSTWMStack(mp *mState, dst *uintptr, maxN int) int {
	if mp == nil || dst == nil || maxN <= 0 || mp.stwFP == 0 || mp.id < 0 || mp.id >= rtMaxM {
		return 0
	}
	raw := rtAtomicLoadPtr(&rtWinSTWSnapPtr)
	if raw == nil {
		return 0
	}
	slot := (*rtWinSTWSlot)(unsafe.Add(raw, uintptr(mp.id)*unsafe.Sizeof(rtWinSTWSlot{})))
	n := int(slot.n)
	if n <= 0 {
		return 0
	}
	if n > maxN {
		n = maxN
	}
	memmove(unsafe.Pointer(dst), unsafe.Pointer(&slot.pcs[0]), uintptr(n)*unsafe.Sizeof(uintptr(0)))
	return n
}
