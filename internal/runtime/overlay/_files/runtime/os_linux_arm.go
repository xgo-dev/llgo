//go:build llgo && linux && arm

package runtime

const (
	sysNrExit             uintptr = 1
	sysNrRead             uintptr = 3
	sysNrWrite            uintptr = 4
	sysNrClose            uintptr = 6
	sysNrFcntl            uintptr = 55
	sysNrMunmap           uintptr = 91
	sysNrSchedYield       uintptr = 158
	sysNrNanosleep        uintptr = 162
	sysNrMmap             uintptr = 192
	sysNrMadvise          uintptr = 220
	sysNrFutex            uintptr = 240
	sysNrSchedGetaffinity uintptr = 242
	sysNrExitGroup        uintptr = 248
	sysNrEpollCtl         uintptr = 251
	sysNrClockGettime     uintptr = 263
	sysNrOpenat           uintptr = 322
	sysNrEpollPwait       uintptr = 346
	sysNrEventfd2         uintptr = 356
	sysNrEpollCreate1     uintptr = 357
	sysNrGetrandom        uintptr = 384
	sysNrMembarrier       uintptr = 389
)

// linuxEpollEvent matches Linux arm struct epoll_event (16 bytes).
type linuxEpollEvent struct {
	events uint32
	_      uint32
	data   [8]byte
}
