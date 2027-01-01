//go:build llgo && !freestanding && linux

package runtime

import "unsafe"

// Linux zero-libc POSIX signal and ITIMER_PROF primitives using 100% direct
// Linux kernel syscalls via rawSyscall5 (llgointernal.syscall).

const (
	osSigSARestart int32 = 0x10000000

	linuxSigONonblock uintptr = 0x00800
	linuxSigOCloexec  uintptr = 0x80000
)

type linuxItimervalT struct {
	intervalSec  int
	intervalUsec int
	valueSec     int
	valueUsec    int
}

//go:nosplit
func linuxSigNrRead() uintptr {
	switch GOARCH {
	case "amd64":
		return 0
	case "arm64":
		return 63
	default:
		return 3 // 386, arm
	}
}

//go:nosplit
func linuxSigNrPipe2() uintptr {
	switch GOARCH {
	case "amd64":
		return 293
	case "arm64":
		return 59
	case "386":
		return 331
	default:
		return 359 // arm
	}
}

//go:nosplit
func linuxSigNrSetitimer() uintptr {
	switch GOARCH {
	case "amd64":
		return 38
	case "arm64":
		return 103
	default:
		return 104 // 386, arm
	}
}

//go:nosplit
func osSigActionGetHandler(buf *rtSigActionBuf) uintptr {
	return (*linuxKernelSigactionT)(unsafe.Pointer(buf)).handler
}

// linuxSigreturnPtr is lowered directly to an inline prologue-free
// SYS_rt_sigreturn trampoline on linux/amd64, where the kernel requires
// SA_RESTORER for rt_sigaction. Other Linux architectures use the kernel vDSO
// trampoline and return 0.
//
//go:noinline
//go:nosplit
func linuxSigreturnPtr() uintptr { return 0 }

//go:nosplit
func osSigActionMake(buf *rtSigActionBuf, handler uintptr, flags int32) {
	memclrNoHeapPointers(unsafe.Pointer(buf), unsafe.Sizeof(rtSigActionBuf{}))
	a := (*linuxKernelSigactionT)(unsafe.Pointer(buf))
	a.handler = handler
	a.flags = uintptr(uint32(flags))
	if handler != rtSigDFL && handler != rtSigIGN {
		if restorer := linuxSigreturnPtr(); restorer != 0 {
			a.flags |= uintptr(uint32(osSigSARestorer))
			a.restorer = restorer
		}
	}
}

//go:nosplit
func osSigaction(sig int32, act, oldact *rtSigActionBuf) int32 {
	r := rawSyscall5(linuxSigNrRtSigaction(), uintptr(sig), uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(oldact)), 8, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return 0
}

//go:nosplit
func osSigPipe(fds *[2]int32) int32 {
	r := rawSyscall5(linuxSigNrPipe2(), uintptr(unsafe.Pointer(&fds[0])), linuxSigONonblock|linuxSigOCloexec, 0, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return 0
}

//go:nosplit
func osSigRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	r := rawSyscall5(linuxSigNrRead(), uintptr(fd), uintptr(buf), n, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int(r)
}

//go:nosplit
func osSigClose(fd int32) int32 {
	r := rawSyscall5(sysNrClose, uintptr(fd), 0, 0, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return 0
}

//go:nosplit
//go:norace
func osSigUnblockAndRaise(sig int32) {
	linuxUnblockAndRaise(sig)
}

func osSetItimerProf(usec int) {
	sec := usec / 1_000_000
	rem := usec % 1_000_000
	it := linuxItimervalT{
		intervalSec:  sec,
		intervalUsec: rem,
		valueSec:     sec,
		valueUsec:    rem,
	}
	_ = rawSyscall5(linuxSigNrSetitimer(), 2, uintptr(unsafe.Pointer(&it)), 0, 0, 0)
}
