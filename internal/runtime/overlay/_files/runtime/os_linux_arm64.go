//go:build llgo && linux && arm64

package runtime

const (
	sysNrEventfd2         uintptr = 19
	sysNrEpollCreate1     uintptr = 20
	sysNrEpollCtl         uintptr = 21
	sysNrEpollPwait       uintptr = 22
	sysNrFcntl            uintptr = 25
	sysNrOpenat           uintptr = 56
	sysNrClose            uintptr = 57
	sysNrRead             uintptr = 63
	sysNrWrite            uintptr = 64
	sysNrExit             uintptr = 93
	sysNrExitGroup        uintptr = 94
	sysNrFutex            uintptr = 98
	sysNrNanosleep        uintptr = 101
	sysNrClockGettime     uintptr = 113
	sysNrSchedGetaffinity uintptr = 123
	sysNrSchedYield       uintptr = 124
	sysNrMunmap           uintptr = 215
	sysNrClone            uintptr = 220
	sysNrMmap             uintptr = 222
	sysNrMadvise          uintptr = 233
	sysNrGetrandom        uintptr = 278
	sysNrMembarrier       uintptr = 283
)

// linuxEpollEvent matches Linux arm64 struct epoll_event (16 bytes).
type linuxEpollEvent struct {
	events uint32
	_      uint32
	data   [8]byte
}
