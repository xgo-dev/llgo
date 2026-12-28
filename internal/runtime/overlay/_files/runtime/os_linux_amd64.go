//go:build llgo && linux && amd64

package runtime

const (
	sysNrRead             uintptr = 0
	sysNrWrite            uintptr = 1
	sysNrClose            uintptr = 3
	sysNrMmap             uintptr = 9
	sysNrMunmap           uintptr = 11
	sysNrSchedYield       uintptr = 24
	sysNrMadvise          uintptr = 28
	sysNrNanosleep        uintptr = 35
	sysNrClone            uintptr = 56
	sysNrExit             uintptr = 60
	sysNrFcntl            uintptr = 72
	sysNrFutex            uintptr = 202
	sysNrSchedGetaffinity uintptr = 204
	sysNrClockGettime     uintptr = 228
	sysNrExitGroup        uintptr = 231
	sysNrEpollCtl         uintptr = 233
	sysNrOpenat           uintptr = 257
	sysNrEpollPwait       uintptr = 281
	sysNrEventfd2         uintptr = 290
	sysNrEpollCreate1     uintptr = 291
	sysNrGetrandom        uintptr = 318
	sysNrMembarrier       uintptr = 324
)

// linuxEpollEvent matches Linux amd64 packed struct epoll_event (12 bytes).
type linuxEpollEvent struct {
	events uint32
	data   [8]byte
}

// vdsoGettimeofdaySym is read by GOROOT syscall/asm_linux_amd64.s
// (syscall.gettimeofday). Leaving it zero takes the direct SYS_gettimeofday
// kernel syscall fallback without requiring vDSO ELF symbol resolution.
//
//go:linkname vdsoGettimeofdaySym runtime.vdsoGettimeofdaySym
var vdsoGettimeofdaySym uintptr
