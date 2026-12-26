//go:build llgo && linux

package runtime

import "unsafe"

// Linux OS substrate: 100% direct Linux kernel syscalls via llgo.syscall
// (zero glibc/musl dependency, zero C.* calls).

const (
	linuxProtRead     = 1
	linuxProtWrite    = 2
	linuxMapPriv      = 0x02
	linuxMapAnon      = 0x20
	linuxMadvDontNeed = 4

	linuxClockRealtime  = 0
	linuxClockMonotonic = 1

	linuxFutexWaitPrivate = 128
	linuxFutexWakePrivate = 129

	linuxWorkerStackSize uintptr = 2 << 20
)

type linuxTimespec struct {
	sec  int
	nsec int
}

var linuxBootTS linuxTimespec

//go:noescape
//go:linkname rawSyscall5 llgo.syscall
func rawSyscall5(num, a1, a2, a3, a4, a5 uintptr) uintptr

//go:nosplit
func linuxTSPtr() *linuxTimespec {
	if mp := gTLS.m; mp != nil {
		return (*linuxTimespec)(unsafe.Pointer(&mp.scratchTS[0]))
	}
	return &linuxBootTS
}

//go:nosplit
func linuxSyscallErr(ret uintptr) bool {
	return ret >= ^uintptr(4095)
}

//go:nosplit
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	r := rawSyscall5(sysNrWrite, fd, uintptr(p), uintptr(n), 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int32(r)
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 20 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		rawSyscall5(sysNrMunmap, uintptr(p), size, 0, 0, 0)
	}
}

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		rawSyscall5(sysNrMadvise, uintptr(p), size, linuxMadvDontNeed, 0, 0)
	}
}

//go:nosplit
func osNanotime() int64 {
	ts := linuxTSPtr()
	rawSyscall5(sysNrClockGettime, linuxClockMonotonic, uintptr(unsafe.Pointer(ts)), 0, 0, 0)
	return int64(ts.sec)*1_000_000_000 + int64(ts.nsec)
}

//go:nosplit
func osWalltimeNs() int64 {
	ts := linuxTSPtr()
	rawSyscall5(sysNrClockGettime, linuxClockRealtime, uintptr(unsafe.Pointer(ts)), 0, 0, 0)
	return int64(ts.sec)*1_000_000_000 + int64(ts.nsec)
}

func osGetRandom(dst *byte, n uintptr) {
	var off uintptr
	for off < n {
		r := rawSyscall5(sysNrGetrandom, uintptr(unsafe.Add(unsafe.Pointer(dst), off)), n-off, 0, 0, 0)
		if linuxSyscallErr(r) || r == 0 {
			break
		}
		off += r
	}
}

//go:nosplit
func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	ts := linuxTSPtr()
	ts.sec = int(ns / 1_000_000_000)
	ts.nsec = int(ns % 1_000_000_000)
	rawSyscall5(sysNrNanosleep, uintptr(unsafe.Pointer(ts)), 0, 0, 0, 0)
}

//go:nosplit
func osYield() {
	rawSyscall5(sysNrSchedYield, 0, 0, 0, 0, 0)
}

//go:nosplit
func osExit(code int32) {
	rawSyscall5(sysNrExitGroup, uintptr(code), 0, 0, 0, 0)
}

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) {
	r := rawSyscall5(sysNrFcntl, uintptr(fd), uintptr(cmd), uintptr(arg), 0, 0)
	if linuxSyscallErr(r) {
		return -1, int32(-int(r))
	}
	return int32(r), 0
}

func osPageSize() int { return 4096 }

//go:nosplit
func osNumCPU() int {
	var mask [16]uint64
	r := rawSyscall5(sysNrSchedGetaffinity, 0, unsafe.Sizeof(mask), uintptr(unsafe.Pointer(&mask[0])), 0, 0)
	if linuxSyscallErr(r) || r == 0 {
		return 1
	}
	n := 0
	for i := 0; i < len(mask); i++ {
		v := mask[i]
		for v != 0 {
			v &= v - 1
			n++
		}
	}
	if n < 1 {
		return 1
	}
	return n
}

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	if addr == nil || timeoutNs == 0 {
		return
	}
	var tsPtr uintptr
	if timeoutNs > 0 {
		ts := linuxTSPtr()
		ts.sec = int(timeoutNs / 1_000_000_000)
		ts.nsec = int(timeoutNs % 1_000_000_000)
		tsPtr = uintptr(unsafe.Pointer(ts))
	}
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWaitPrivate, uintptr(val), tsPtr, 0)
}

//go:nosplit
func osFutexWake(addr *uint32, count int32) {
	if addr == nil || count <= 0 {
		return
	}
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWakePrivate, uintptr(count), 0, 0)
}

//go:nosplit
func osSupportsThreads() bool { return unsafe.Sizeof(uintptr(0)) >= 8 }
