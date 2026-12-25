//go:build llgo && linux && !(embedded && sched_none)

package runtime

import "unsafe"

// Dedicated timespec owned exclusively by the single sysmon thread so sysmon
// never touches gTLS.m or races on linuxBootTS.
var rtSysmonTS linuxTimespec

//go:nosplit
func rtSysmonSupported() bool { return unsafe.Sizeof(uintptr(0)) >= 8 }

//go:nosplit
func rtSysmonFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	if addr == nil || timeoutNs == 0 {
		return
	}
	var tsPtr uintptr
	if timeoutNs > 0 {
		rtSysmonTS.sec = int(timeoutNs / 1_000_000_000)
		rtSysmonTS.nsec = int(timeoutNs % 1_000_000_000)
		tsPtr = uintptr(unsafe.Pointer(&rtSysmonTS))
	}
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWaitPrivate, uintptr(val), tsPtr, 0)
}
