//go:build llgo && embedded && sched_none

package runtime

import "unsafe"

// Single-core bare-metal atomic primitives and zero-overhead no-op rtMutex for
// -scheduler=none builds (no OS threads, no futex, no multi-M state).

var rtMultiM uint32

type rtMutex struct {
	state uint32
}

//go:nosplit
func (mu *rtMutex) lock() { _ = mu }

//go:nosplit
func (mu *rtMutex) lockWithM(mp *mState) { _, _ = mu, mp }

//go:nosplit
func (mu *rtMutex) unlock() { _ = mu }

//go:nosplit
func (mu *rtMutex) unlockWithM(mp *mState) { _, _ = mu, mp }

//go:nosplit
func rtAtomicLoad32(p *uint32) uint32 { return *p }

//go:nosplit
func rtAtomicLoadRelaxed32(p *uint32) uint32 { return *p }

//go:nosplit
func rtAtomicStore32(p *uint32, v uint32) { *p = v }

//go:nosplit
func rtAtomicStoreSeq32(p *uint32, v uint32) { *p = v }

//go:nosplit
func rtAtomicStoreRelaxed32(p *uint32, v uint32) { *p = v }

//go:nosplit
func rtAtomicCas32(p *uint32, oldVal, newVal uint32) bool {
	if *p != oldVal {
		return false
	}
	*p = newVal
	return true
}

//go:nosplit
func rtAtomicXadd32(p *uint32, delta int32) int32 {
	v := int32(*p) + delta
	*p = uint32(v)
	return v
}

//go:nosplit
func rtAtomicXchg32(p *uint32, newVal uint32) uint32 {
	old := *p
	*p = newVal
	return old
}

//go:nosplit
func rtAtomicLoad64(p *uint64) uint64 { return *p }

//go:nosplit
func rtAtomicLoadSeq64(p *uint64) uint64 { return *p }

//go:nosplit
func rtAtomicLoadRelaxed64(p *uint64) uint64 { return *p }

//go:nosplit
func rtAtomicStore64(p *uint64, v uint64) { *p = v }

//go:nosplit
func rtAtomicStoreSeq64(p *uint64, v uint64) { *p = v }

//go:nosplit
func rtAtomicStoreRelaxed64(p *uint64, v uint64) { *p = v }

//go:nosplit
func rtAtomicCas64(p *uint64, oldVal, newVal uint64) bool {
	if *p != oldVal {
		return false
	}
	*p = newVal
	return true
}

//go:nosplit
func rtAtomicXadd64(p *uint64, delta int64) int64 {
	v := int64(*p) + delta
	*p = uint64(v)
	return v
}

//go:nosplit
func rtAtomicXchg64(p *uint64, newVal uint64) uint64 {
	old := *p
	*p = newVal
	return old
}

//go:nosplit
func rtAtomicLoadPtr(p *unsafe.Pointer) unsafe.Pointer { return *p }

//go:nosplit
func rtAtomicLoadRelaxedPtr(p *unsafe.Pointer) unsafe.Pointer { return *p }

//go:nosplit
//go:nowritebarrierrec
func rtAtomicStorePtr(p *unsafe.Pointer, v unsafe.Pointer) { *p = v }

//go:nosplit
//go:nowritebarrierrec
func rtAtomicStoreRelaxedPtr(p *unsafe.Pointer, v unsafe.Pointer) { *p = v }

//go:nosplit
//go:nowritebarrierrec
func rtAtomicCasPtr(p *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	if *p != oldVal {
		return false
	}
	*p = newVal
	return true
}

//go:nosplit
//go:nowritebarrierrec
func rtAtomicXchgPtr(p *unsafe.Pointer, newVal unsafe.Pointer) unsafe.Pointer {
	old := *p
	*p = newVal
	return old
}

//go:nosplit
func rtAtomicFence() {}

//go:nosplit
func rtProcPause() {}

//go:nosplit
func rtSpinPause(n int) { _ = n }

//go:linkname atomicStorePointer sync/atomic.StorePointer
//go:nosplit
func atomicStorePointer(addr *unsafe.Pointer, val unsafe.Pointer) {
	if addr == nil {
		return
	}
	*addr = val
}

//go:linkname atomicSwapPointer sync/atomic.SwapPointer
//go:nosplit
func atomicSwapPointer(addr *unsafe.Pointer, newVal unsafe.Pointer) unsafe.Pointer {
	if addr == nil {
		return nil
	}
	st := bmCriticalEnter()
	old := *addr
	*addr = newVal
	bmCriticalExit(st)
	return old
}

//go:linkname atomicCompareAndSwapPointer sync/atomic.CompareAndSwapPointer
//go:nosplit
func atomicCompareAndSwapPointer(addr *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	if addr == nil {
		return false
	}
	st := bmCriticalEnter()
	if *addr != oldVal {
		bmCriticalExit(st)
		return false
	}
	*addr = newVal
	bmCriticalExit(st)
	return true
}

//go:linkname internalAtomicStorePointer internal/runtime/atomic.storePointer
//go:nosplit
func internalAtomicStorePointer(addr *unsafe.Pointer, val unsafe.Pointer) {
	atomicStorePointer(addr, val)
}

//go:linkname internalAtomicCasPointer internal/runtime/atomic.casPointer
//go:nosplit
func internalAtomicCasPointer(addr *unsafe.Pointer, oldVal, newVal unsafe.Pointer) bool {
	return atomicCompareAndSwapPointer(addr, oldVal, newVal)
}

//go:linkname atomicProcPin sync/atomic.runtime_procPin
//go:nosplit
func atomicProcPin() int { return 0 }

//go:linkname atomicProcUnpin sync/atomic.runtime_procUnpin
//go:nosplit
func atomicProcUnpin() {}
