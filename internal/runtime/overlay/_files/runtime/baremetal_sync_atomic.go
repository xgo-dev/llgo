//go:build llgo && freestanding && embedded

package runtime

import "unsafe"

// Bare-metal sync/atomic linkname definitions replacing GOROOT sync/atomic/asm.s.
// Unmodified sync/atomic/doc*.go declares these bodyless; linking directly to
// runtime's atomic primitives works uniformly across ARM Thumb-only (Cortex-M),
// RV32 (ESP32-C3), AVR, and other bare-metal targets without Plan 9 assembly.

//go:linkname bmSyncAtomicSwapInt32 sync/atomic.SwapInt32
//go:nosplit
func bmSyncAtomicSwapInt32(addr *int32, new int32) int32 {
	return internalAtomicXchgint32(addr, new)
}

//go:linkname bmSyncAtomicSwapUint32 sync/atomic.SwapUint32
//go:nosplit
func bmSyncAtomicSwapUint32(addr *uint32, new uint32) uint32 {
	return internalAtomicXchg(addr, new)
}

//go:linkname bmSyncAtomicSwapInt64 sync/atomic.SwapInt64
//go:nosplit
func bmSyncAtomicSwapInt64(addr *int64, new int64) int64 {
	return internalAtomicXchgint64(addr, new)
}

//go:linkname bmSyncAtomicSwapUint64 sync/atomic.SwapUint64
//go:nosplit
func bmSyncAtomicSwapUint64(addr *uint64, new uint64) uint64 {
	return internalAtomicXchg64(addr, new)
}

//go:linkname bmSyncAtomicSwapUintptr sync/atomic.SwapUintptr
//go:nosplit
func bmSyncAtomicSwapUintptr(addr *uintptr, new uintptr) uintptr {
	return internalAtomicXchguintptr(addr, new)
}

//go:linkname bmSyncAtomicCasInt32 sync/atomic.CompareAndSwapInt32
//go:nosplit
func bmSyncAtomicCasInt32(addr *int32, old, new int32) bool {
	return internalAtomicCasint32(addr, old, new)
}

//go:linkname bmSyncAtomicCasUint32 sync/atomic.CompareAndSwapUint32
//go:nosplit
func bmSyncAtomicCasUint32(addr *uint32, old, new uint32) bool {
	return internalAtomicCas(addr, old, new)
}

//go:linkname bmSyncAtomicCasUintptr sync/atomic.CompareAndSwapUintptr
//go:nosplit
func bmSyncAtomicCasUintptr(addr *uintptr, old, new uintptr) bool {
	return internalAtomicCasuintptr(addr, old, new)
}

//go:linkname bmSyncAtomicCasInt64 sync/atomic.CompareAndSwapInt64
//go:nosplit
func bmSyncAtomicCasInt64(addr *int64, old, new int64) bool {
	return internalAtomicCasint64(addr, old, new)
}

//go:linkname bmSyncAtomicCasUint64 sync/atomic.CompareAndSwapUint64
//go:nosplit
func bmSyncAtomicCasUint64(addr *uint64, old, new uint64) bool {
	return internalAtomicCas64(addr, old, new)
}

//go:linkname bmSyncAtomicAddInt32 sync/atomic.AddInt32
//go:nosplit
func bmSyncAtomicAddInt32(addr *int32, delta int32) int32 {
	return internalAtomicXaddint32(addr, delta)
}

//go:linkname bmSyncAtomicAddUint32 sync/atomic.AddUint32
//go:nosplit
func bmSyncAtomicAddUint32(addr *uint32, delta uint32) uint32 {
	return internalAtomicXadd(addr, int32(delta))
}

//go:linkname bmSyncAtomicAddUintptr sync/atomic.AddUintptr
//go:nosplit
func bmSyncAtomicAddUintptr(addr *uintptr, delta uintptr) uintptr {
	return internalAtomicXadduintptr(addr, delta)
}

//go:linkname bmSyncAtomicAddInt64 sync/atomic.AddInt64
//go:nosplit
func bmSyncAtomicAddInt64(addr *int64, delta int64) int64 {
	return internalAtomicXaddint64(addr, delta)
}

//go:linkname bmSyncAtomicAddUint64 sync/atomic.AddUint64
//go:nosplit
func bmSyncAtomicAddUint64(addr *uint64, delta uint64) uint64 {
	return internalAtomicXadd64(addr, int64(delta))
}

//go:linkname bmSyncAtomicLoadInt32 sync/atomic.LoadInt32
//go:nosplit
func bmSyncAtomicLoadInt32(addr *int32) int32 {
	return internalAtomicLoadint32(addr)
}

//go:linkname bmSyncAtomicLoadUint32 sync/atomic.LoadUint32
//go:nosplit
func bmSyncAtomicLoadUint32(addr *uint32) uint32 {
	return internalAtomicLoad(addr)
}

//go:linkname bmSyncAtomicLoadInt64 sync/atomic.LoadInt64
//go:nosplit
func bmSyncAtomicLoadInt64(addr *int64) int64 {
	return internalAtomicLoadint64(addr)
}

//go:linkname bmSyncAtomicLoadUint64 sync/atomic.LoadUint64
//go:nosplit
func bmSyncAtomicLoadUint64(addr *uint64) uint64 {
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
	internalAtomicStoreint32(addr, val)
}

//go:linkname bmSyncAtomicStoreUint32 sync/atomic.StoreUint32
//go:nosplit
func bmSyncAtomicStoreUint32(addr *uint32, val uint32) {
	internalAtomicStore(addr, val)
}

//go:linkname bmSyncAtomicStoreInt64 sync/atomic.StoreInt64
//go:nosplit
func bmSyncAtomicStoreInt64(addr *int64, val int64) {
	internalAtomicStoreint64(addr, val)
}

//go:linkname bmSyncAtomicStoreUint64 sync/atomic.StoreUint64
//go:nosplit
func bmSyncAtomicStoreUint64(addr *uint64, val uint64) {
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
	return int32(internalAtomicAnd32((*uint32)(unsafe.Pointer(addr)), uint32(mask)))
}

//go:linkname bmSyncAtomicAndUint32 sync/atomic.AndUint32
//go:nosplit
func bmSyncAtomicAndUint32(addr *uint32, mask uint32) uint32 {
	return internalAtomicAnd32(addr, mask)
}

//go:linkname bmSyncAtomicAndUintptr sync/atomic.AndUintptr
//go:nosplit
func bmSyncAtomicAndUintptr(addr *uintptr, mask uintptr) uintptr {
	return internalAtomicAnduintptr(addr, mask)
}

//go:linkname bmSyncAtomicAndInt64 sync/atomic.AndInt64
//go:nosplit
func bmSyncAtomicAndInt64(addr *int64, mask int64) int64 {
	return int64(internalAtomicAnd64((*uint64)(unsafe.Pointer(addr)), uint64(mask)))
}

//go:linkname bmSyncAtomicAndUint64 sync/atomic.AndUint64
//go:nosplit
func bmSyncAtomicAndUint64(addr *uint64, mask uint64) uint64 {
	return internalAtomicAnd64(addr, mask)
}

//go:linkname bmSyncAtomicOrInt32 sync/atomic.OrInt32
//go:nosplit
func bmSyncAtomicOrInt32(addr *int32, mask int32) int32 {
	return int32(internalAtomicOr32((*uint32)(unsafe.Pointer(addr)), uint32(mask)))
}

//go:linkname bmSyncAtomicOrUint32 sync/atomic.OrUint32
//go:nosplit
func bmSyncAtomicOrUint32(addr *uint32, mask uint32) uint32 {
	return internalAtomicOr32(addr, mask)
}

//go:linkname bmSyncAtomicOrUintptr sync/atomic.OrUintptr
//go:nosplit
func bmSyncAtomicOrUintptr(addr *uintptr, mask uintptr) uintptr {
	return internalAtomicOruintptr(addr, mask)
}

//go:linkname bmSyncAtomicOrInt64 sync/atomic.OrInt64
//go:nosplit
func bmSyncAtomicOrInt64(addr *int64, mask int64) int64 {
	return int64(internalAtomicOr64((*uint64)(unsafe.Pointer(addr)), uint64(mask)))
}

//go:linkname bmSyncAtomicOrUint64 sync/atomic.OrUint64
//go:nosplit
func bmSyncAtomicOrUint64(addr *uint64, mask uint64) uint64 {
	return internalAtomicOr64(addr, mask)
}
