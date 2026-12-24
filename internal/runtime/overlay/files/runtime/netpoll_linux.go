//go:build llgo && linux

package runtime

import "unsafe"

// Linux edge-triggered epoll netpoll backend using 100% direct Linux kernel
// syscalls (SYS_epoll_create1, SYS_epoll_ctl, SYS_epoll_pwait via llgo.syscall;
// zero libc / zero C.* calls across amd64, arm64, 386, arm).

const (
	linuxEpollIn      uint32 = 0x00000001
	linuxEpollOut     uint32 = 0x00000004
	linuxEpollErr     uint32 = 0x00000008
	linuxEpollHup     uint32 = 0x00000010
	linuxEpollRdhup   uint32 = 0x00002000
	linuxEpollET      uint32 = 0x80000000
	linuxEpollCloexec        = 0x80000
	linuxEpollCtlAdd         = 1
	linuxEpollCtlDel         = 2
)

var linuxEpfd int32 = -1

//go:nosplit
func netpollInit() {
	if linuxEpfd >= 0 {
		return
	}
	r := rawSyscall5(sysNrEpollCreate1, linuxEpollCloexec, 0, 0, 0, 0)
	if linuxSyscallErr(r) {
		return
	}
	linuxEpfd = int32(r)
}

//go:nosplit
func netpollIsPollDescriptor(fd uintptr) bool {
	return linuxEpfd >= 0 && fd == uintptr(linuxEpfd)
}

//go:nosplit
func netpollOpen(fd uintptr, pd *pollDesc) int32 {
	if linuxEpfd < 0 {
		netpollInit()
		if linuxEpfd < 0 {
			return 1
		}
	}
	var ev linuxEpollEvent
	ev.events = linuxEpollIn | linuxEpollOut | linuxEpollRdhup | linuxEpollET
	*(*uintptr)(unsafe.Pointer(&ev.data[0])) = uintptr(unsafe.Pointer(pd))
	r := rawSyscall5(sysNrEpollCtl, uintptr(linuxEpfd), linuxEpollCtlAdd, fd, uintptr(unsafe.Pointer(&ev)), 0)
	if linuxSyscallErr(r) {
		return int32(-int(r))
	}
	return 0
}

//go:nosplit
func netpollClose(fd uintptr) int32 {
	if linuxEpfd < 0 {
		return 0
	}
	var ev linuxEpollEvent
	r := rawSyscall5(sysNrEpollCtl, uintptr(linuxEpfd), linuxEpollCtlDel, fd, uintptr(unsafe.Pointer(&ev)), 0)
	if linuxSyscallErr(r) {
		return int32(-int(r))
	}
	return 0
}

//go:nosplit
func netpollArm(pd *pollDesc, mode int) {
	_, _ = pd, mode
}

//go:nosplit
func netpollBreak() {}

//go:nosplit
func netpollPoll(delayNs int64) int {
	if linuxEpfd < 0 {
		return 0
	}
	var timeoutMs int64 = -1
	if delayNs == 0 {
		timeoutMs = 0
	} else if delayNs > 0 {
		timeoutMs = delayNs / 1_000_000
		if timeoutMs == 0 {
			timeoutMs = 1
		}
		if timeoutMs > 0x7FFFFFFF {
			timeoutMs = 0x7FFFFFFF
		}
	}

	var events [64]linuxEpollEvent
	r := linuxEpollPwaitCall(uintptr(linuxEpfd), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), uintptr(timeoutMs))
	if linuxSyscallErr(r) || r == 0 {
		return 0
	}
	n := int(r)
	woken := 0
	for i := 0; i < n; i++ {
		ev := &events[i]
		pdPtr := *(*uintptr)(unsafe.Pointer(&ev.data[0]))
		if pdPtr == 0 {
			continue
		}
		pd := (*pollDesc)(unsafe.Pointer(pdPtr))
		var mode int
		if (ev.events & (linuxEpollIn | linuxEpollRdhup | linuxEpollHup | linuxEpollErr)) != 0 {
			mode += 'r'
		}
		if (ev.events & (linuxEpollOut | linuxEpollHup | linuxEpollErr)) != 0 {
			mode += 'w'
		}
		if mode != 0 {
			rtPollReady(pd, mode)
			woken++
		}
	}
	return woken
}
