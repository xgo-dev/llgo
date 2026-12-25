//go:build llgo && linux

package runtime

import "unsafe"

// Linux OS substrate: 100% direct Linux kernel syscalls via llgo.syscall
// (zero glibc/musl dependency, zero C.* calls).

const (
	linuxProtRead  = 1
	linuxProtWrite = 2
	linuxMapPriv   = 0x02
	linuxMapAnon   = 0x20

	linuxClockRealtime  = 0
	linuxClockMonotonic = 1
)

type linuxTimespec struct {
	sec  int
	nsec int
}

var linuxScratchTS linuxTimespec

//go:linkname rawSyscall5 llgo.syscall
func rawSyscall5(num, a1, a2, a3, a4, a5 uintptr) uintptr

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
func osNanotime() int64 {
	rawSyscall5(sysNrClockGettime, linuxClockMonotonic, uintptr(unsafe.Pointer(&linuxScratchTS)), 0, 0, 0)
	return int64(linuxScratchTS.sec)*1_000_000_000 + int64(linuxScratchTS.nsec)
}

//go:nosplit
func osWalltimeNs() int64 {
	rawSyscall5(sysNrClockGettime, linuxClockRealtime, uintptr(unsafe.Pointer(&linuxScratchTS)), 0, 0, 0)
	return int64(linuxScratchTS.sec)*1_000_000_000 + int64(linuxScratchTS.nsec)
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

func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	linuxScratchTS.sec = int(ns / 1_000_000_000)
	linuxScratchTS.nsec = int(ns % 1_000_000_000)
	rawSyscall5(sysNrNanosleep, uintptr(unsafe.Pointer(&linuxScratchTS)), 0, 0, 0, 0)
}

func osYield() {
	rawSyscall5(sysNrSchedYield, 0, 0, 0, 0, 0)
}

//go:nosplit
func osExit(code int32) {
	rawSyscall5(sysNrExitGroup, uintptr(code), 0, 0, 0, 0)
}

func osFcntl(fd, cmd, arg int32) (int32, int32) {
	r := rawSyscall5(sysNrFcntl, uintptr(fd), uintptr(cmd), uintptr(arg), 0, 0)
	if linuxSyscallErr(r) {
		return -1, int32(-int(r))
	}
	return int32(r), 0
}

func osPageSize() int { return 4096 }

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
