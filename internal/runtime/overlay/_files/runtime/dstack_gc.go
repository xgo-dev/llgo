//go:build llgo && !(embedded && gc_nogc) && !(embedded && sched_none)

package runtime

import "unsafe"

// gcScanDStackFrames precisely scans all live GC pointer words in a
// goroutine's Per-G LIFO dstack frame chain using each frame's 64-bit bitmap.
//
//go:nosplit
//go:nowritebarrierrec
func gcScanDStackFrames(top *dstackFrame) {
	const ptrSz = unsafe.Sizeof(unsafe.Pointer(nil))
	for f := top; f != nil; f = f.prev {
		bm := f.bitmap
		if bm == 0 {
			continue
		}
		payload := unsafe.Add(unsafe.Pointer(f), dstackFrameHeaderSize)
		baseOff := uintptr(f.nwords>>16) * ptrSz
		for bm != 0 {
			bit := gcTrailingZeros64(bm)
			bm &^= uint64(1) << uint64(bit)
			p := *(*unsafe.Pointer)(unsafe.Add(payload, baseOff+uintptr(bit)*ptrSz))
			if p != nil {
				gcShade(p)
			}
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcScanDStackMain() {
	if gcDStackMain != nil && gcDStackMain.top != nil {
		gcScanDStackFrames(gcDStackMain.top)
	}
}
