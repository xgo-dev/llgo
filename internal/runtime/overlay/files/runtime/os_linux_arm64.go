//go:build llgo && linux && arm64

package runtime

const (
	sysNrEpollCreate1     uintptr = 20
	sysNrEpollCtl         uintptr = 21
	sysNrEpollPwait       uintptr = 22
	sysNrFcntl            uintptr = 25
	sysNrClose            uintptr = 57
	sysNrWrite            uintptr = 64
	sysNrExitGroup        uintptr = 94
	sysNrNanosleep        uintptr = 101
	sysNrClockGettime     uintptr = 113
	sysNrSchedGetaffinity uintptr = 123
	sysNrSchedYield       uintptr = 124
	sysNrMunmap           uintptr = 215
	sysNrMmap             uintptr = 222
	sysNrGetrandom        uintptr = 278
)

// linuxEpollEvent matches Linux arm64 struct epoll_event (16 bytes).
type linuxEpollEvent struct {
	events uint32
	_      uint32
	data   [8]byte
}
