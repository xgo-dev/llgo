//go:build llgo && darwin

package runtime

import "unsafe"

// macOS (darwin) OS substrate: calls Apple's stable libSystem.B.dylib ABI
// directly via //go:linkname C.<sym> with //llgo:nonblocking (zero custom C glue).

const (
	darwinProtRead  = 1
	darwinProtWrite = 2
	darwinMapPriv   = 0x0002
	darwinMapAnon   = 0x1000

	darwinClockRealtime  = 0
	darwinClockMonotonic = 6

	darwinSCPagesize      = 29
	darwinSCNProcessorsOn = 58
)

type darwinTimespec struct {
	sec  int64
	nsec int64
}

//llgo:nonblocking
//go:linkname darwinWrite C.write
func darwinWrite(fd int32, p unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinMmap C.mmap
func darwinMmap(addr unsafe.Pointer, length uintptr, prot, flags, fd int32, offset int64) unsafe.Pointer

//llgo:nonblocking
//go:linkname darwinMunmap C.munmap
func darwinMunmap(addr unsafe.Pointer, length uintptr) int32

//llgo:nonblocking
//go:linkname darwinClockGettime C.clock_gettime
func darwinClockGettime(clkID int32, tp *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinGetentropy C.getentropy
func darwinGetentropy(buf unsafe.Pointer, buflen uintptr) int32

//llgo:nonblocking
//go:linkname darwinExit C._exit
func darwinExit(code int32)

//llgo:nonblocking
//go:linkname darwinNanosleep C.nanosleep
func darwinNanosleep(req, rem *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinSchedYield C.sched_yield
func darwinSchedYield() int32

//llgo:nonblocking
//go:linkname darwinFcntl C.fcntl
func darwinFcntl(fd, cmd int32, __llgo_va_list ...any) int32

//llgo:nonblocking
//go:linkname darwinSysconf C.sysconf
func darwinSysconf(name int32) int64

//go:nosplit
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	return int32(darwinWrite(int32(fd), p, uintptr(n)))
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	p := darwinMmap(nil, size, darwinProtRead|darwinProtWrite, darwinMapPriv|darwinMapAnon, -1, 0)
	if uintptr(p) == ^uintptr(0) {
		return nil
	}
	return p
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 20 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		darwinMunmap(p, size)
	}
}

//go:nosplit
func osNanotime() int64 {
	var ts darwinTimespec
	darwinClockGettime(darwinClockMonotonic, &ts)
	return ts.sec*1_000_000_000 + ts.nsec
}

//go:nosplit
func osWalltimeNs() int64 {
	var ts darwinTimespec
	darwinClockGettime(darwinClockRealtime, &ts)
	return ts.sec*1_000_000_000 + ts.nsec
}

func osGetRandom(dst *byte, n uintptr) {
	var off uintptr
	for off < n {
		chunk := n - off
		if chunk > 256 {
			chunk = 256
		}
		darwinGetentropy(unsafe.Add(unsafe.Pointer(dst), off), chunk)
		off += chunk
	}
}

func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	req := darwinTimespec{sec: ns / 1_000_000_000, nsec: ns % 1_000_000_000}
	darwinNanosleep(&req, nil)
}

func osYield() { darwinSchedYield() }

//go:nosplit
func osExit(code int32) { darwinExit(code) }

func osFcntl(fd, cmd, arg int32) (int32, int32) {
	r := darwinFcntl(fd, cmd, arg)
	if r < 0 {
		return -1, 1
	}
	return r, 0
}

func osPageSize() int {
	if v := darwinSysconf(darwinSCPagesize); v > 0 {
		return int(v)
	}
	return 16384
}

func osNumCPU() int {
	if v := darwinSysconf(darwinSCNProcessorsOn); v > 0 {
		return int(v)
	}
	return 1
}
