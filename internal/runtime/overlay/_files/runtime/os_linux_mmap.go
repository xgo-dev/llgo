//go:build llgo && linux && !386

package runtime

import "unsafe"

//go:linkname rawSyscall6 llgointernal.syscall
func rawSyscall6(num, a1, a2, a3, a4, a5, a6 uintptr) uintptr

//go:nosplit
func linuxRawAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	r := rawSyscall6(sysNrMmap, 0, size, linuxProtRead|linuxProtWrite, linuxMapPriv|linuxMapAnon, ^uintptr(0), 0)
	if linuxSyscallErr(r) {
		return nil
	}
	return unsafe.Pointer(r)
}

//go:nosplit
func linuxEpollPwaitCall(epfd, evPtr, maxEv, timeout uintptr) uintptr {
	return rawSyscall6(sysNrEpollPwait, epfd, evPtr, maxEv, timeout, 0, 0)
}

//go:nosplit
func linuxAllThreadsDirectSyscall(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, err uintptr) {
	r := rawSyscall6(trap, a1, a2, a3, a4, a5, a6)
	if linuxSyscallErr(r) {
		return ^uintptr(0), 0, -r
	}
	return r, 0, 0
}
