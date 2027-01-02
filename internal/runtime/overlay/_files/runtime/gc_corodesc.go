//go:build llgo && !(embedded && gc_nogc)

package runtime

import "unsafe"

// Zero-data precise coroutine frame pointer-bitmap descriptors attached
// directly in each frame's 16B cframeHeader.meta (zero writable per-function
// descriptor globals, zero dynamic relocations, zero resumePC hash table):
//   - Fast path (>99% of coroutines): desc is an odd uintptr (spillMask<<1)|1
//     holding up to 26 spill-word pointer bits directly after coroFrameHeader;
//     stored inline in cframeHeader.meta bits 6..31 with zero locks or globals.
//   - Wide fallback (>26 pointer spill words): desc is the 4-byte-aligned
//     address of a deduplicated read-only constant rtti.corodesc.* blob
//     ([uint32 nWords, bitmap bytes...]); interned once into an unmanaged
//     uintptr table and referenced by its 26-bit index in cframeHeader.meta.

const (
	cframeMetaHasDesc   uint32  = 1 << 4
	cframeMetaIsExt     uint32  = 1 << 5
	cframeMetaDescShift uint32  = 6
	cframeWideMaxIndex  uintptr = 1 << 26
	coroFrameHdrWords   uintptr = unsafe.Sizeof(coroFrameHeader{}) / unsafe.Sizeof(unsafe.Pointer(nil))
)

const _ uintptr = cframeHdrSize - unsafe.Sizeof(cframeHeader{})

var (
	// Unmanaged table of read-only wide coroutine descriptor addresses.
	gcCoroWideBoot [gcCoroWideBootCap]uintptr
	gcCoroWidePtr  *uintptr
	gcCoroWideLen  uintptr
	gcCoroWideCap  uintptr
	gcCoroWideOSB  uintptr

	// Diagnostic counters for precise vs conservative coroutine frame scans.
	gcCoroPreciseScans  uint64
	gcCoroFallbackScans uint64
)

// coroAllocFrameDesc allocates a zeroed coroutine frame and records its
// precise GC pointer-bitmap descriptor directly in cframeHeader.meta.
//
//go:nosplit
//go:nowritebarrierrec
func coroAllocFrameDesc(size uintptr, desc uintptr) unsafe.Pointer {
	frame := coroAllocFrame(size)
	if desc != 0 {
		chdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
		if (desc & 1) != 0 {
			chdr.meta = (chdr.meta & cframeClassMask) | cframeMetaHasDesc | (uint32(desc>>1) << cframeMetaDescShift)
		} else {
			coroAttachWideDesc(chdr, desc)
		}
	}
	return frame
}

// coroAttachWideDesc interns a 4-byte-aligned read-only wide descriptor
// address into the unmanaged table and writes its 26-bit index into chdr.meta.
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func coroAttachWideDesc(chdr *cframeHeader, descAddr uintptr) {
	if descAddr == 0 {
		return
	}
	const elemSz = unsafe.Sizeof(uintptr(0))
	gcRootRegLock.lock()
	if gcCoroWidePtr == nil {
		gcCoroWidePtr = &gcCoroWideBoot[0]
		gcCoroWideCap = uintptr(len(gcCoroWideBoot))
	}
	idx := ^uintptr(0)
	for i := uintptr(0); i < gcCoroWideLen; i++ {
		if *(*uintptr)(unsafe.Add(unsafe.Pointer(gcCoroWidePtr), i*elemSz)) == descAddr {
			idx = i
			break
		}
	}
	var oldBuf unsafe.Pointer
	var oldBytes uintptr
	if idx == ^uintptr(0) {
		if gcCoroWideLen >= cframeWideMaxIndex {
			gcRootRegLock.unlock()
			return
		}
		if gcCoroWideLen >= gcCoroWideCap {
			var nb unsafe.Pointer
			nb, gcCoroWideCap, gcCoroWideOSB, oldBuf, oldBytes = gcGrowUnmanagedTable(
				unsafe.Pointer(gcCoroWidePtr), gcCoroWideLen, gcCoroWideCap, gcCoroWideOSB, elemSz)
			gcCoroWidePtr = (*uintptr)(nb)
		}
		idx = gcCoroWideLen
		*(*uintptr)(unsafe.Add(unsafe.Pointer(gcCoroWidePtr), idx*elemSz)) = descAddr
		gcCoroWideLen++
	}
	gcRootRegLock.unlock()
	if oldBuf != nil {
		osFreePages(oldBuf, oldBytes)
	}
	chdr.meta = (chdr.meta & cframeClassMask) | cframeMetaHasDesc | cframeMetaIsExt | (uint32(idx) << cframeMetaDescShift)
}

// cframeLookupHeaderSTW returns the cframeHeader strictly at frame - 16 if
// frame is a live pool or oversized cframe allocated by coroAllocFrame.
// Strictly read-only and lock-free (called during STW root scan & checkmark).
//
//go:nosplit
func cframeLookupHeaderSTW(frame unsafe.Pointer) *cframeHeader {
	minAddr := uintptr(rtAtomicLoadPtr(&cframeMinAddr))
	if frame == nil || minAddr == 0 {
		return nil
	}
	addr := uintptr(frame)
	if addr < minAddr+cframeHdrSize || addr >= uintptr(rtAtomicLoadPtr(&cframeMaxAddr)) {
		return nil
	}
	if cframeInSlabFast(addr) {
		hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
		if hdr.magic == cframeMagicPool {
			return hdr
		}
		return nil
	}
	for s := cframeSlabs; s != nil; s = s.next {
		if addr >= uintptr(s.base)+cframeSlabHdrSize+cframeHdrSize && addr < s.limit {
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicPool {
				return hdr
			}
			return nil
		}
	}
	for n := cframeLargeHead; n != nil; n = n.next {
		if unsafe.Add(unsafe.Pointer(n), cframeLargeHdrSize) == frame {
			hdr := (*cframeHeader)(unsafe.Add(frame, -int(cframeHdrSize)))
			if hdr.magic == cframeMagicLarge {
				return hdr
			}
			return nil
		}
	}
	return nil
}

// gcCoroWideDescInfo resolves a 26-bit wide descriptor index to its total
// word count and pointer-bitmap byte slice base.
//
//go:nosplit
func gcCoroWideDescInfo(idx uintptr) (uintptr, unsafe.Pointer) {
	if gcCoroWidePtr == nil || idx >= gcCoroWideLen {
		return 0, nil
	}
	addr := *(*uintptr)(unsafe.Add(unsafe.Pointer(gcCoroWidePtr), idx*unsafe.Sizeof(uintptr(0))))
	if addr == 0 {
		return 0, nil
	}
	raw := unsafe.Pointer(addr)
	return uintptr(*(*uint32)(raw)), unsafe.Add(raw, 4)
}

// rtReadGCCoroScanStats exports precise vs fallback coroutine frame scan counts.
//
//go:nosplit
func rtReadGCCoroScanStats(precise, fallback *uint64) {
	if precise != nil {
		*precise = rtAtomicLoad64(&gcCoroPreciseScans)
	}
	if fallback != nil {
		*fallback = rtAtomicLoad64(&gcCoroFallbackScans)
	}
}
