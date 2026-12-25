//go:build llgo

package runtime

import "unsafe"

// Weak linkable fallback definitions for internal/runtime/atomic.* functions.
// Unmodified GOROOT sync/atomic/asm.s tail-jumps into internal/runtime/atomic.*
// without importing internal/runtime/atomic in Go source. Marking these
// definitions //llgointernal:weak ensures programs importing only sync/atomic link
// cleanly across all targets (darwin/arm64, linux/amd64, linux/arm64,
// windows/amd64, linux/386, wasip1/wasm, bare-metal), while programs that also
// import internal/runtime/atomic resolve to its strong definitions with zero
// duplicate-symbol conflicts.

const rtAtomicPtrSize = unsafe.Sizeof(uintptr(0))

//go:nosplit
func rtAtomicByteWord(ptr *uint8) (*uint32, uint32) {
	addr := uintptr(unsafe.Pointer(ptr))
	word := (*uint32)(unsafe.Pointer(addr &^ 3))
	shift := uint32((addr & 3) * 8)
	return word, shift
}

// --- 32-bit operations ---

//llgointernal:weak
//go:linkname internalAtomicLoad internal/runtime/atomic.Load
//go:nosplit
func internalAtomicLoad(ptr *uint32) uint32 {
	return rtAtomicLoad32(ptr)
}

//llgointernal:weak
//go:linkname internalAtomicLoadint32 internal/runtime/atomic.Loadint32
//go:nosplit
func internalAtomicLoadint32(ptr *int32) int32 {
	return int32(rtAtomicLoad32((*uint32)(unsafe.Pointer(ptr))))
}

//llgointernal:weak
//go:linkname internalAtomicLoadAcq internal/runtime/atomic.LoadAcq
//go:nosplit
func internalAtomicLoadAcq(ptr *uint32) uint32 {
	return rtAtomicLoad32(ptr)
}

//llgointernal:weak
//go:linkname internalAtomicStore internal/runtime/atomic.Store
//go:nosplit
func internalAtomicStore(ptr *uint32, val uint32) {
	_ = rtAtomicXchg32(ptr, val)
}

//llgointernal:weak
//go:linkname internalAtomicStoreint32 internal/runtime/atomic.Storeint32
//go:nosplit
func internalAtomicStoreint32(ptr *int32, val int32) {
	_ = rtAtomicXchg32((*uint32)(unsafe.Pointer(ptr)), uint32(val))
}

//llgointernal:weak
//go:linkname internalAtomicStoreRel internal/runtime/atomic.StoreRel
//go:nosplit
func internalAtomicStoreRel(ptr *uint32, val uint32) {
	rtAtomicStore32(ptr, val)
}

//llgointernal:weak
//go:linkname internalAtomicXadd internal/runtime/atomic.Xadd
//go:nosplit
func internalAtomicXadd(ptr *uint32, delta int32) uint32 {
	return uint32(rtAtomicXadd32(ptr, delta))
}

//llgointernal:weak
//go:linkname internalAtomicXaddint32 internal/runtime/atomic.Xaddint32
//go:nosplit
func internalAtomicXaddint32(ptr *int32, delta int32) int32 {
	return rtAtomicXadd32((*uint32)(unsafe.Pointer(ptr)), delta)
}

//llgointernal:weak
//go:linkname internalAtomicXchg internal/runtime/atomic.Xchg
//go:nosplit
func internalAtomicXchg(ptr *uint32, newVal uint32) uint32 {
	return rtAtomicXchg32(ptr, newVal)
}

//llgointernal:weak
//go:linkname internalAtomicXchgint32 internal/runtime/atomic.Xchgint32
//go:nosplit
func internalAtomicXchgint32(ptr *int32, newVal int32) int32 {
	return int32(rtAtomicXchg32((*uint32)(unsafe.Pointer(ptr)), uint32(newVal)))
}

//llgointernal:weak
//go:linkname internalAtomicCas internal/runtime/atomic.Cas
//go:nosplit
func internalAtomicCas(ptr *uint32, oldVal, newVal uint32) bool {
	return rtAtomicCas32(ptr, oldVal, newVal)
}

//llgointernal:weak
//go:linkname internalAtomicCasint32 internal/runtime/atomic.Casint32
//go:nosplit
func internalAtomicCasint32(ptr *int32, oldVal, newVal int32) bool {
	return rtAtomicCas32((*uint32)(unsafe.Pointer(ptr)), uint32(oldVal), uint32(newVal))
}

//llgointernal:weak
//go:linkname internalAtomicCasRel internal/runtime/atomic.CasRel
//go:nosplit
func internalAtomicCasRel(ptr *uint32, oldVal, newVal uint32) bool {
	return rtAtomicCas32(ptr, oldVal, newVal)
}

//llgointernal:weak
//go:linkname internalAtomicAnd internal/runtime/atomic.And
//go:nosplit
func internalAtomicAnd(ptr *uint32, val uint32) {
	for {
		old := rtAtomicLoad32(ptr)
		if rtAtomicCas32(ptr, old, old&val) {
			return
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicOr internal/runtime/atomic.Or
//go:nosplit
func internalAtomicOr(ptr *uint32, val uint32) {
	for {
		old := rtAtomicLoad32(ptr)
		if rtAtomicCas32(ptr, old, old|val) {
			return
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicAnd32 internal/runtime/atomic.And32
//go:nosplit
func internalAtomicAnd32(ptr *uint32, val uint32) uint32 {
	for {
		old := rtAtomicLoad32(ptr)
		if rtAtomicCas32(ptr, old, old&val) {
			return old
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicOr32 internal/runtime/atomic.Or32
//go:nosplit
func internalAtomicOr32(ptr *uint32, val uint32) uint32 {
	for {
		old := rtAtomicLoad32(ptr)
		if rtAtomicCas32(ptr, old, old|val) {
			return old
		}
	}
}

// --- 64-bit operations ---

//llgointernal:weak
//go:linkname internalAtomicLoad64 internal/runtime/atomic.Load64
//go:nosplit
func internalAtomicLoad64(ptr *uint64) uint64 {
	return rtAtomicLoad64(ptr)
}

//llgointernal:weak
//go:linkname internalAtomicLoadint64 internal/runtime/atomic.Loadint64
//go:nosplit
func internalAtomicLoadint64(ptr *int64) int64 {
	return int64(rtAtomicLoad64((*uint64)(unsafe.Pointer(ptr))))
}

//llgointernal:weak
//go:linkname internalAtomicLoadAcq64 internal/runtime/atomic.LoadAcq64
//go:nosplit
func internalAtomicLoadAcq64(ptr *uint64) uint64 {
	return rtAtomicLoad64(ptr)
}

//llgointernal:weak
//go:linkname internalAtomicStore64 internal/runtime/atomic.Store64
//go:nosplit
func internalAtomicStore64(ptr *uint64, val uint64) {
	_ = rtAtomicXchg64(ptr, val)
}

//llgointernal:weak
//go:linkname internalAtomicStoreint64 internal/runtime/atomic.Storeint64
//go:nosplit
func internalAtomicStoreint64(ptr *int64, val int64) {
	_ = rtAtomicXchg64((*uint64)(unsafe.Pointer(ptr)), uint64(val))
}

//llgointernal:weak
//go:linkname internalAtomicStoreRel64 internal/runtime/atomic.StoreRel64
//go:nosplit
func internalAtomicStoreRel64(ptr *uint64, val uint64) {
	rtAtomicStore64(ptr, val)
}

//llgointernal:weak
//go:linkname internalAtomicXadd64 internal/runtime/atomic.Xadd64
//go:nosplit
func internalAtomicXadd64(ptr *uint64, delta int64) uint64 {
	return uint64(rtAtomicXadd64(ptr, delta))
}

//llgointernal:weak
//go:linkname internalAtomicXaddint64 internal/runtime/atomic.Xaddint64
//go:nosplit
func internalAtomicXaddint64(ptr *int64, delta int64) int64 {
	return rtAtomicXadd64((*uint64)(unsafe.Pointer(ptr)), delta)
}

//llgointernal:weak
//go:linkname internalAtomicXchg64 internal/runtime/atomic.Xchg64
//go:nosplit
func internalAtomicXchg64(ptr *uint64, newVal uint64) uint64 {
	return rtAtomicXchg64(ptr, newVal)
}

//llgointernal:weak
//go:linkname internalAtomicXchgint64 internal/runtime/atomic.Xchgint64
//go:nosplit
func internalAtomicXchgint64(ptr *int64, newVal int64) int64 {
	return int64(rtAtomicXchg64((*uint64)(unsafe.Pointer(ptr)), uint64(newVal)))
}

//llgointernal:weak
//go:linkname internalAtomicCas64 internal/runtime/atomic.Cas64
//go:nosplit
func internalAtomicCas64(ptr *uint64, oldVal, newVal uint64) bool {
	return rtAtomicCas64(ptr, oldVal, newVal)
}

//llgointernal:weak
//go:linkname internalAtomicCasint64 internal/runtime/atomic.Casint64
//go:nosplit
func internalAtomicCasint64(ptr *int64, oldVal, newVal int64) bool {
	return rtAtomicCas64((*uint64)(unsafe.Pointer(ptr)), uint64(oldVal), uint64(newVal))
}

//llgointernal:weak
//go:linkname internalAtomicAnd64 internal/runtime/atomic.And64
//go:nosplit
func internalAtomicAnd64(ptr *uint64, val uint64) uint64 {
	for {
		old := rtAtomicLoad64(ptr)
		if rtAtomicCas64(ptr, old, old&val) {
			return old
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicOr64 internal/runtime/atomic.Or64
//go:nosplit
func internalAtomicOr64(ptr *uint64, val uint64) uint64 {
	for {
		old := rtAtomicLoad64(ptr)
		if rtAtomicCas64(ptr, old, old|val) {
			return old
		}
	}
}

// --- pointer & uintptr operations ---

//llgointernal:weak
//go:linkname internalAtomicLoadp internal/runtime/atomic.Loadp
//go:nosplit
func internalAtomicLoadp(ptr unsafe.Pointer) unsafe.Pointer {
	return rtAtomicLoadPtr((*unsafe.Pointer)(ptr))
}

//llgointernal:weak
//go:linkname internalAtomicStorepNoWB internal/runtime/atomic.StorepNoWB
//go:nosplit
func internalAtomicStorepNoWB(ptr, val unsafe.Pointer) {
	_ = rtAtomicXchgPtr((*unsafe.Pointer)(ptr), val)
}

//llgointernal:weak
//go:linkname internalAtomicCasp1 internal/runtime/atomic.Casp1
//go:nosplit
func internalAtomicCasp1(ptr *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	return rtAtomicCasPtr(ptr, oldVal, newVal)
}

//llgointernal:weak
//go:linkname internalAtomicLoaduintptr internal/runtime/atomic.Loaduintptr
//go:nosplit
func internalAtomicLoaduintptr(ptr *uintptr) uintptr {
	if rtAtomicPtrSize == 8 {
		return uintptr(rtAtomicLoad64((*uint64)(unsafe.Pointer(ptr))))
	}
	return uintptr(rtAtomicLoad32((*uint32)(unsafe.Pointer(ptr))))
}

//llgointernal:weak
//go:linkname internalAtomicLoaduint internal/runtime/atomic.Loaduint
//go:nosplit
func internalAtomicLoaduint(ptr *uint) uint {
	if rtAtomicPtrSize == 8 {
		return uint(rtAtomicLoad64((*uint64)(unsafe.Pointer(ptr))))
	}
	return uint(rtAtomicLoad32((*uint32)(unsafe.Pointer(ptr))))
}

//llgointernal:weak
//go:linkname internalAtomicLoadAcquintptr internal/runtime/atomic.LoadAcquintptr
//go:nosplit
func internalAtomicLoadAcquintptr(ptr *uintptr) uintptr {
	return internalAtomicLoaduintptr(ptr)
}

//llgointernal:weak
//go:linkname internalAtomicStoreuintptr internal/runtime/atomic.Storeuintptr
//go:nosplit
func internalAtomicStoreuintptr(ptr *uintptr, val uintptr) {
	if rtAtomicPtrSize == 8 {
		_ = rtAtomicXchg64((*uint64)(unsafe.Pointer(ptr)), uint64(val))
		return
	}
	_ = rtAtomicXchg32((*uint32)(unsafe.Pointer(ptr)), uint32(val))
}

//llgointernal:weak
//go:linkname internalAtomicStoreReluintptr internal/runtime/atomic.StoreReluintptr
//go:nosplit
func internalAtomicStoreReluintptr(ptr *uintptr, val uintptr) {
	if rtAtomicPtrSize == 8 {
		rtAtomicStore64((*uint64)(unsafe.Pointer(ptr)), uint64(val))
		return
	}
	rtAtomicStore32((*uint32)(unsafe.Pointer(ptr)), uint32(val))
}

//llgointernal:weak
//go:linkname internalAtomicXadduintptr internal/runtime/atomic.Xadduintptr
//go:nosplit
func internalAtomicXadduintptr(ptr *uintptr, delta uintptr) uintptr {
	if rtAtomicPtrSize == 8 {
		return uintptr(rtAtomicXadd64((*uint64)(unsafe.Pointer(ptr)), int64(delta)))
	}
	return uintptr(rtAtomicXadd32((*uint32)(unsafe.Pointer(ptr)), int32(delta)))
}

//llgointernal:weak
//go:linkname internalAtomicXchguintptr internal/runtime/atomic.Xchguintptr
//go:nosplit
func internalAtomicXchguintptr(ptr *uintptr, newVal uintptr) uintptr {
	if rtAtomicPtrSize == 8 {
		return uintptr(rtAtomicXchg64((*uint64)(unsafe.Pointer(ptr)), uint64(newVal)))
	}
	return uintptr(rtAtomicXchg32((*uint32)(unsafe.Pointer(ptr)), uint32(newVal)))
}

//llgointernal:weak
//go:linkname internalAtomicCasuintptr internal/runtime/atomic.Casuintptr
//go:nosplit
func internalAtomicCasuintptr(ptr *uintptr, oldVal, newVal uintptr) bool {
	if rtAtomicPtrSize == 8 {
		return rtAtomicCas64((*uint64)(unsafe.Pointer(ptr)), uint64(oldVal), uint64(newVal))
	}
	return rtAtomicCas32((*uint32)(unsafe.Pointer(ptr)), uint32(oldVal), uint32(newVal))
}

//llgointernal:weak
//go:linkname internalAtomicAnduintptr internal/runtime/atomic.Anduintptr
//go:nosplit
func internalAtomicAnduintptr(ptr *uintptr, val uintptr) uintptr {
	if rtAtomicPtrSize == 8 {
		return uintptr(internalAtomicAnd64((*uint64)(unsafe.Pointer(ptr)), uint64(val)))
	}
	return uintptr(internalAtomicAnd32((*uint32)(unsafe.Pointer(ptr)), uint32(val)))
}

//llgointernal:weak
//go:linkname internalAtomicOruintptr internal/runtime/atomic.Oruintptr
//go:nosplit
func internalAtomicOruintptr(ptr *uintptr, val uintptr) uintptr {
	if rtAtomicPtrSize == 8 {
		return uintptr(internalAtomicOr64((*uint64)(unsafe.Pointer(ptr)), uint64(val)))
	}
	return uintptr(internalAtomicOr32((*uint32)(unsafe.Pointer(ptr)), uint32(val)))
}

// --- 8-bit operations ---

//llgointernal:weak
//go:linkname internalAtomicLoad8 internal/runtime/atomic.Load8
//go:nosplit
func internalAtomicLoad8(ptr *uint8) uint8 {
	word, shift := rtAtomicByteWord(ptr)
	return uint8(rtAtomicLoad32(word) >> shift)
}

//llgointernal:weak
//go:linkname internalAtomicStore8 internal/runtime/atomic.Store8
//go:nosplit
func internalAtomicStore8(ptr *uint8, val uint8) {
	word, shift := rtAtomicByteWord(ptr)
	mask := uint32(0xff) << shift
	v := uint32(val) << shift
	for {
		old := rtAtomicLoad32(word)
		if rtAtomicCas32(word, old, (old&^mask)|v) {
			return
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicXchg8 internal/runtime/atomic.Xchg8
//go:nosplit
func internalAtomicXchg8(ptr *uint8, newVal uint8) uint8 {
	word, shift := rtAtomicByteWord(ptr)
	mask := uint32(0xff) << shift
	v := uint32(newVal) << shift
	for {
		old := rtAtomicLoad32(word)
		if rtAtomicCas32(word, old, (old&^mask)|v) {
			return uint8(old >> shift)
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicAnd8 internal/runtime/atomic.And8
//go:nosplit
func internalAtomicAnd8(ptr *uint8, val uint8) {
	word, shift := rtAtomicByteWord(ptr)
	mask := (uint32(val) << shift) | ^(uint32(0xff) << shift)
	for {
		old := rtAtomicLoad32(word)
		if rtAtomicCas32(word, old, old&mask) {
			return
		}
	}
}

//llgointernal:weak
//go:linkname internalAtomicOr8 internal/runtime/atomic.Or8
//go:nosplit
func internalAtomicOr8(ptr *uint8, val uint8) {
	word, shift := rtAtomicByteWord(ptr)
	bits := uint32(val) << shift
	for {
		old := rtAtomicLoad32(word)
		if rtAtomicCas32(word, old, old|bits) {
			return
		}
	}
}
