//go:build llgo && linux && 386

package runtime

import "unsafe"

const (
	sysNrExit             uintptr = 1
	sysNrRead             uintptr = 3
	sysNrWrite            uintptr = 4
	sysNrClose            uintptr = 6
	sysNrFcntl            uintptr = 55
	sysNrOldMmap          uintptr = 90
	sysNrMunmap           uintptr = 91
	sysNrSchedYield       uintptr = 158
	sysNrNanosleep        uintptr = 162
	sysNrMadvise          uintptr = 219
	sysNrFutex            uintptr = 240
	sysNrSchedGetaffinity uintptr = 242
	sysNrExitGroup        uintptr = 252
	sysNrEpollCtl         uintptr = 255
	sysNrClockGettime     uintptr = 265
	sysNrOpenat           uintptr = 295
	sysNrEpollPwait       uintptr = 319
	sysNrEventfd2         uintptr = 328
	sysNrEpollCreate1     uintptr = 329
	sysNrGetrandom        uintptr = 355
	sysNrMembarrier       uintptr = 375
)

// linuxEpollEvent matches Linux 386 struct epoll_event (12 bytes).
type linuxEpollEvent struct {
	events uint32
	data   [8]byte
}

type linux386MmapArg struct {
	addr   uintptr
	length uintptr
	prot   uintptr
	flags  uintptr
	fd     uintptr
	offset uintptr
}

//go:nosplit
func linuxRawAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	arg := linux386MmapArg{
		length: size,
		prot:   linuxProtRead | linuxProtWrite,
		flags:  linuxMapPriv | linuxMapAnon,
		fd:     ^uintptr(0),
	}
	r := rawSyscall5(sysNrOldMmap, uintptr(unsafe.Pointer(&arg)), 0, 0, 0, 0)
	if linuxSyscallErr(r) {
		return nil
	}
	return unsafe.Pointer(r)
}

//go:nosplit
func linuxEpollPwaitCall(epfd, evPtr, maxEv, timeout uintptr) uintptr {
	// With sigmask == 0, Linux kernel returns before reading arg 6 (sigsetsize),
	// keeping linux/386 within its 5-data-arg int 0x80 inline syscall limit.
	return rawSyscall5(sysNrEpollPwait, epfd, evPtr, maxEv, timeout, 0)
}

//go:nosplit
func linuxAllThreadsDirectSyscall(_, _, _, _, _, _, _ uintptr) (r1, r2, err uintptr) {
	return ^uintptr(0), ^uintptr(0), linuxENOTSUP
}
