//go:build llgo && llgo_dsim && linux && !embedded && !wasm

package runtime

import "unsafe"

// Raw Linux futex wait/wake used internally by the deterministic simulator
// token controller so it never recurses through intercepted osFutexWait/Wake.

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	if addr == nil || timeoutNs == 0 {
		return
	}
	if timeoutNs > 0 {
		var ts linuxTimespec
		ts.sec = int(timeoutNs / 1_000_000_000)
		ts.nsec = int(timeoutNs % 1_000_000_000)
		rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWaitPrivate, uintptr(val), uintptr(unsafe.Pointer(&ts)), 0)
		return
	}
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWaitPrivate, uintptr(val), 0, 0)
}

//go:nosplit
//go:nowritebarrierrec
func dsimOSFutexWake(addr *uint32, count int32) {
	if addr == nil || count <= 0 {
		return
	}
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWakePrivate, uintptr(count), 0, 0)
}
