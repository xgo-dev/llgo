//go:build llgo

package runtime

import "unsafe"

//go:nosplit
//go:nowritebarrierrec
func gcPush(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
//go:nowritebarrierrec
func gcPush1(tls, frame unsafe.Pointer) {
	t, f := (*tlsState)(tls), (*shadowFrame)(frame)
	f.nslots, f.nranges, f.prev = 1, 0, t.gcFrame
	t.gcFrame = f
}

//go:nosplit
//go:nowritebarrierrec
func gcPush2(tls, frame unsafe.Pointer) {
	t, f := (*tlsState)(tls), (*shadowFrame)(frame)
	f.nslots, f.nranges, f.prev = 2, 0, t.gcFrame
	t.gcFrame = f
}

//go:nosplit
//go:nowritebarrierrec
func gcPush3(tls, frame unsafe.Pointer) {
	t, f := (*tlsState)(tls), (*shadowFrame)(frame)
	f.nslots, f.nranges, f.prev = 3, 0, t.gcFrame
	t.gcFrame = f
}

//go:nosplit
//go:nowritebarrierrec
func gcPush4(tls, frame unsafe.Pointer) {
	t, f := (*tlsState)(tls), (*shadowFrame)(frame)
	f.nslots, f.nranges, f.prev = 4, 0, t.gcFrame
	t.gcFrame = f
}

//go:nosplit
//go:nowritebarrierrec
func gcPushN(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
//go:nowritebarrierrec
func gcPop(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	t.gcFrame = f.prev
}

// rtMemclrHasPointers zeroes a pointer-bearing GC-managed memory range while
// preserving the Yuasa deletion barrier during concurrent marking.
//
//go:nosplit
func rtMemclrHasPointers(ptr unsafe.Pointer, n uintptr) {
	if ptr == nil || n == 0 {
		return
	}
	if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrierRange(ptr, n)
	}
	memclrNoHeapPointers(ptr, n)
}

// rtAtomicStorePtrWB performs an atomic Release pointer store into a
// GC-managed heap slot with a hybrid Yuasa+Dijkstra write barrier during
// concurrent marking.
//
//go:nosplit
func rtAtomicStorePtrWB(dst *unsafe.Pointer, val unsafe.Pointer) {
	if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrier(unsafe.Pointer(dst), val)
	}
	rtAtomicStorePtr(dst, val)
}

// rtAtomicStoreRelaxedPtrWB performs a relaxed atomic pointer store into a
// GC-managed heap slot with a hybrid Yuasa+Dijkstra write barrier during
// concurrent marking.
//
//go:nosplit
func rtAtomicStoreRelaxedPtrWB(dst *unsafe.Pointer, val unsafe.Pointer) {
	if rtAtomicLoadRelaxed32(&gcPhase) == gcPhaseMark {
		gcWriteBarrier(unsafe.Pointer(dst), val)
	}
	rtAtomicStoreRelaxedPtr(dst, val)
}
