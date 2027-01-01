//go:build llgo && llgo_dsim && darwin && !embedded && !wasm

package runtime

import "unsafe"

// Raw Darwin ulock wait/wake used internally by the deterministic simulator
// token controller so it never recurses through intercepted osFutexWait/Wake.

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	if addr == nil || timeoutNs == 0 {
		return
	}
	var timeoutUS uint32
	if timeoutNs > 0 {
		us := uint64(timeoutNs+999) / 1000
		if us == 0 {
			us = 1
		}
		if us > 0xFFFFFFFF {
			us = 0xFFFFFFFF
		}
		timeoutUS = uint32(us)
	}
	darwinUlockWait(darwinULCompareAndWait|darwinULFNoErrno, unsafe.Pointer(addr), uint64(val), timeoutUS)
}

//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWake(addr *uint32, count int32) {
	if addr == nil || count <= 0 {
		return
	}
	op := darwinULCompareAndWait | darwinULFNoErrno
	if count > 64 {
		darwinUlockWake(op|darwinULFWakeAll, unsafe.Pointer(addr), 0)
		return
	}
	for i := int32(0); i < count; i++ {
		darwinUlockWake(op, unsafe.Pointer(addr), 0)
	}
}
