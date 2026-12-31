//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Lock-free per-M TLAB fast paths for uninitialized pointer-free (noscan)
// allocations. Callers must overwrite every byte exposed to Go code (or clear
// any uncopied tail when gcAllocNoScanRaw reports dirty == true).

// gcAllocNoScanUninit allocates a pointer-free object without zeroing dirty
// spans or TLAB slots; pure leaf fast path with tail-call slow fallback.
//
//go:nosplit
//go:nowritebarrierrec
func gcAllocNoScanUninit(size uintptr) unsafe.Pointer {
	if size-1 < 512 {
		tlab := (*[2][gcNumBins]unsafe.Pointer)(gTLS.mcache)
		if tlab != nil && !gcMProfDirect() {
			cls := int(gcSmallClassTable[(size-1)>>3])
			bin := (cls << 1) | 1
			p := tlab[0][bin]
			if uintptr(p) < (uintptr(tlab[1][bin]) &^ 1) {
				gcSetTLABPtr(&tlab[0][bin], unsafe.Add(p, uintptr(gcClassSizeTab[cls])))
				return p
			}
		}
	} else if size == 0 {
		return unsafe.Pointer(&gcZeroBase)
	}
	return gcAllocObjectSlow(gTLS.m, size, true, 1)
}

// gcAllocNoScanRaw allocates a pointer-free object without zeroing dirty spans
// or TLAB slots, returning (ptr, dirty) for callers that clear an uncopied tail.
//
//go:nosplit
//go:nowritebarrierrec
func gcAllocNoScanRaw(size uintptr) (unsafe.Pointer, bool) {
	if size-1 < 512 {
		tlab := (*[2][gcNumBins]unsafe.Pointer)(gTLS.mcache)
		if tlab != nil && !gcMProfDirect() {
			cls := int(gcSmallClassTable[(size-1)>>3])
			bin := (cls << 1) | 1
			p := tlab[0][bin]
			endRaw := uintptr(tlab[1][bin])
			if uintptr(p) < (endRaw &^ 1) {
				gcSetTLABPtr(&tlab[0][bin], unsafe.Add(p, uintptr(gcClassSizeTab[cls])))
				return p, (endRaw & 1) != 0
			}
		}
	} else if size == 0 {
		return unsafe.Pointer(&gcZeroBase), false
	}
	raw := gcAllocObjectSlow(gTLS.m, size, true, 2)
	return unsafe.Pointer(uintptr(raw) &^ 1), (uintptr(raw) & 1) != 0
}
