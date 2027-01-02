//go:build llgo && freestanding && embedded

package runtime

import "unsafe"

// Bare-metal sync/atomic linkname definitions replacing GOROOT sync/atomic/asm.s.
// Unmodified sync/atomic/doc*.go declares these bodyless; wrapping read-modify-write
// and multi-word accesses in board-overridable bmCriticalEnter/bmCriticalExit
// critical sections provides interrupt safety across Cortex-M0/M3, RV32IMC (-a),
// AVR, and other single-core MCUs without Plan 9 assembly or libatomic libcalls.

//go:linkname bmSyncAtomicSwapInt32 sync/atomic.SwapInt32
//go:nosplit
func bmSyncAtomicSwapInt32(addr *int32, new int32) int32 {
	st := bmCriticalEnter()
	old := internalAtomicXchgint32(addr, new)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicSwapUint32 sync/atomic.SwapUint32
//go:nosplit
func bmSyncAtomicSwapUint32(addr *uint32, new uint32) uint32 {
	st := bmCriticalEnter()
	old := internalAtomicXchg(addr, new)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicSwapInt64 sync/atomic.SwapInt64
//go:nosplit
func bmSyncAtomicSwapInt64(addr *int64, new int64) int64 {
	st := bmCriticalEnter()
	old := internalAtomicXchgint64(addr, new)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicSwapUint64 sync/atomic.SwapUint64
//go:nosplit
func bmSyncAtomicSwapUint64(addr *uint64, new uint64) uint64 {
	st := bmCriticalEnter()
	old := internalAtomicXchg64(addr, new)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicSwapUintptr sync/atomic.SwapUintptr
//go:nosplit
func bmSyncAtomicSwapUintptr(addr *uintptr, new uintptr) uintptr {
	st := bmCriticalEnter()
	old := internalAtomicXchguintptr(addr, new)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicCasInt32 sync/atomic.CompareAndSwapInt32
//go:nosplit
func bmSyncAtomicCasInt32(addr *int32, old, new int32) bool {
	st := bmCriticalEnter()
	ok := internalAtomicCasint32(addr, old, new)
	bmCriticalExit(st)
	return ok
}

//go:linkname bmSyncAtomicCasUint32 sync/atomic.CompareAndSwapUint32
//go:nosplit
func bmSyncAtomicCasUint32(addr *uint32, old, new uint32) bool {
	st := bmCriticalEnter()
	ok := internalAtomicCas(addr, old, new)
	bmCriticalExit(st)
	return ok
}

//go:linkname bmSyncAtomicCasUintptr sync/atomic.CompareAndSwapUintptr
//go:nosplit
func bmSyncAtomicCasUintptr(addr *uintptr, old, new uintptr) bool {
	st := bmCriticalEnter()
	ok := internalAtomicCasuintptr(addr, old, new)
	bmCriticalExit(st)
	return ok
}

//go:linkname bmSyncAtomicCasInt64 sync/atomic.CompareAndSwapInt64
//go:nosplit
func bmSyncAtomicCasInt64(addr *int64, old, new int64) bool {
	st := bmCriticalEnter()
	ok := internalAtomicCasint64(addr, old, new)
	bmCriticalExit(st)
	return ok
}

//go:linkname bmSyncAtomicCasUint64 sync/atomic.CompareAndSwapUint64
//go:nosplit
func bmSyncAtomicCasUint64(addr *uint64, old, new uint64) bool {
	st := bmCriticalEnter()
	ok := internalAtomicCas64(addr, old, new)
	bmCriticalExit(st)
	return ok
}

//go:linkname bmSyncAtomicAddInt32 sync/atomic.AddInt32
//go:nosplit
func bmSyncAtomicAddInt32(addr *int32, delta int32) int32 {
	st := bmCriticalEnter()
	v := internalAtomicXaddint32(addr, delta)
	bmCriticalExit(st)
	return v
}

//go:linkname bmSyncAtomicAddUint32 sync/atomic.AddUint32
//go:nosplit
func bmSyncAtomicAddUint32(addr *uint32, delta uint32) uint32 {
	st := bmCriticalEnter()
	v := internalAtomicXadd(addr, int32(delta))
	bmCriticalExit(st)
	return v
}

//go:linkname bmSyncAtomicAddUintptr sync/atomic.AddUintptr
//go:nosplit
func bmSyncAtomicAddUintptr(addr *uintptr, delta uintptr) uintptr {
	st := bmCriticalEnter()
	v := internalAtomicXadduintptr(addr, delta)
	bmCriticalExit(st)
	return v
}

//go:linkname bmSyncAtomicAddInt64 sync/atomic.AddInt64
//go:nosplit
func bmSyncAtomicAddInt64(addr *int64, delta int64) int64 {
	st := bmCriticalEnter()
	v := internalAtomicXaddint64(addr, delta)
	bmCriticalExit(st)
	return v
}

//go:linkname bmSyncAtomicAddUint64 sync/atomic.AddUint64
//go:nosplit
func bmSyncAtomicAddUint64(addr *uint64, delta uint64) uint64 {
	st := bmCriticalEnter()
	v := internalAtomicXadd64(addr, int64(delta))
	bmCriticalExit(st)
	return v
}

//go:linkname bmSyncAtomicLoadInt32 sync/atomic.LoadInt32
//go:nosplit
func bmSyncAtomicLoadInt32(addr *int32) int32 {
	if unsafe.Sizeof(uintptr(0)) < 4 {
		st := bmCriticalEnter()
		v := internalAtomicLoadint32(addr)
		bmCriticalExit(st)
		return v
	}
	return internalAtomicLoadint32(addr)
}

//go:linkname bmSyncAtomicLoadUint32 sync/atomic.LoadUint32
//go:nosplit
func bmSyncAtomicLoadUint32(addr *uint32) uint32 {
	if unsafe.Sizeof(uintptr(0)) < 4 {
		st := bmCriticalEnter()
		v := internalAtomicLoad(addr)
		bmCriticalExit(st)
		return v
	}
	return internalAtomicLoad(addr)
}

//go:linkname bmSyncAtomicLoadInt64 sync/atomic.LoadInt64
//go:nosplit
func bmSyncAtomicLoadInt64(addr *int64) int64 {
	if unsafe.Sizeof(uintptr(0)) < 8 {
		st := bmCriticalEnter()
		v := internalAtomicLoadint64(addr)
		bmCriticalExit(st)
		return v
	}
	return internalAtomicLoadint64(addr)
}

//go:linkname bmSyncAtomicLoadUint64 sync/atomic.LoadUint64
//go:nosplit
func bmSyncAtomicLoadUint64(addr *uint64) uint64 {
	if unsafe.Sizeof(uintptr(0)) < 8 {
		st := bmCriticalEnter()
		v := internalAtomicLoad64(addr)
		bmCriticalExit(st)
		return v
	}
	return internalAtomicLoad64(addr)
}

//go:linkname bmSyncAtomicLoadUintptr sync/atomic.LoadUintptr
//go:nosplit
func bmSyncAtomicLoadUintptr(addr *uintptr) uintptr {
	return internalAtomicLoaduintptr(addr)
}

//go:linkname bmSyncAtomicLoadPointer sync/atomic.LoadPointer
//go:nosplit
func bmSyncAtomicLoadPointer(addr *unsafe.Pointer) unsafe.Pointer {
	return internalAtomicLoadp(unsafe.Pointer(addr))
}

//go:linkname bmSyncAtomicStoreInt32 sync/atomic.StoreInt32
//go:nosplit
func bmSyncAtomicStoreInt32(addr *int32, val int32) {
	if unsafe.Sizeof(uintptr(0)) < 4 {
		st := bmCriticalEnter()
		internalAtomicStoreint32(addr, val)
		bmCriticalExit(st)
		return
	}
	internalAtomicStoreint32(addr, val)
}

//go:linkname bmSyncAtomicStoreUint32 sync/atomic.StoreUint32
//go:nosplit
func bmSyncAtomicStoreUint32(addr *uint32, val uint32) {
	if unsafe.Sizeof(uintptr(0)) < 4 {
		st := bmCriticalEnter()
		internalAtomicStore(addr, val)
		bmCriticalExit(st)
		return
	}
	internalAtomicStore(addr, val)
}

//go:linkname bmSyncAtomicStoreInt64 sync/atomic.StoreInt64
//go:nosplit
func bmSyncAtomicStoreInt64(addr *int64, val int64) {
	if unsafe.Sizeof(uintptr(0)) < 8 {
		st := bmCriticalEnter()
		internalAtomicStoreint64(addr, val)
		bmCriticalExit(st)
		return
	}
	internalAtomicStoreint64(addr, val)
}

//go:linkname bmSyncAtomicStoreUint64 sync/atomic.StoreUint64
//go:nosplit
func bmSyncAtomicStoreUint64(addr *uint64, val uint64) {
	if unsafe.Sizeof(uintptr(0)) < 8 {
		st := bmCriticalEnter()
		internalAtomicStore64(addr, val)
		bmCriticalExit(st)
		return
	}
	internalAtomicStore64(addr, val)
}

//go:linkname bmSyncAtomicStoreUintptr sync/atomic.StoreUintptr
//go:nosplit
func bmSyncAtomicStoreUintptr(addr *uintptr, val uintptr) {
	internalAtomicStoreuintptr(addr, val)
}

//go:linkname bmSyncAtomicAndInt32 sync/atomic.AndInt32
//go:nosplit
func bmSyncAtomicAndInt32(addr *int32, mask int32) int32 {
	st := bmCriticalEnter()
	old := int32(internalAtomicAnd32((*uint32)(unsafe.Pointer(addr)), uint32(mask)))
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicAndUint32 sync/atomic.AndUint32
//go:nosplit
func bmSyncAtomicAndUint32(addr *uint32, mask uint32) uint32 {
	st := bmCriticalEnter()
	old := internalAtomicAnd32(addr, mask)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicAndUintptr sync/atomic.AndUintptr
//go:nosplit
func bmSyncAtomicAndUintptr(addr *uintptr, mask uintptr) uintptr {
	st := bmCriticalEnter()
	old := internalAtomicAnduintptr(addr, mask)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicAndInt64 sync/atomic.AndInt64
//go:nosplit
func bmSyncAtomicAndInt64(addr *int64, mask int64) int64 {
	st := bmCriticalEnter()
	old := int64(internalAtomicAnd64((*uint64)(unsafe.Pointer(addr)), uint64(mask)))
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicAndUint64 sync/atomic.AndUint64
//go:nosplit
func bmSyncAtomicAndUint64(addr *uint64, mask uint64) uint64 {
	st := bmCriticalEnter()
	old := internalAtomicAnd64(addr, mask)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicOrInt32 sync/atomic.OrInt32
//go:nosplit
func bmSyncAtomicOrInt32(addr *int32, mask int32) int32 {
	st := bmCriticalEnter()
	old := int32(internalAtomicOr32((*uint32)(unsafe.Pointer(addr)), uint32(mask)))
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicOrUint32 sync/atomic.OrUint32
//go:nosplit
func bmSyncAtomicOrUint32(addr *uint32, mask uint32) uint32 {
	st := bmCriticalEnter()
	old := internalAtomicOr32(addr, mask)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicOrUintptr sync/atomic.OrUintptr
//go:nosplit
func bmSyncAtomicOrUintptr(addr *uintptr, mask uintptr) uintptr {
	st := bmCriticalEnter()
	old := internalAtomicOruintptr(addr, mask)
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicOrInt64 sync/atomic.OrInt64
//go:nosplit
func bmSyncAtomicOrInt64(addr *int64, mask int64) int64 {
	st := bmCriticalEnter()
	old := int64(internalAtomicOr64((*uint64)(unsafe.Pointer(addr)), uint64(mask)))
	bmCriticalExit(st)
	return old
}

//go:linkname bmSyncAtomicOrUint64 sync/atomic.OrUint64
//go:nosplit
func bmSyncAtomicOrUint64(addr *uint64, mask uint64) uint64 {
	st := bmCriticalEnter()
	old := internalAtomicOr64(addr, mask)
	bmCriticalExit(st)
	return old
}
