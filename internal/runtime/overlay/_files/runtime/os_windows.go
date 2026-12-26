//go:build llgo && windows

package runtime

import "unsafe"

// Windows OS substrate: direct Win32 DLL stdcall bindings (zero MSVCRT/UCRT).

const (
	winMemCommit        = 0x00001000
	winMemReserve       = 0x00002000
	winMemRelease       = 0x00008000
	winMemReset         = 0x00080000
	winPageReadWrite    = 0x04
	winStdOutputHandle  = ^uint32(10) // -11
	winStdErrorHandle   = ^uint32(11) // -12
	winBcryptSystemPref = 0x00000002
)

type winFiletime struct {
	low  uint32
	high uint32
}

type winSystemInfo struct {
	arch              uint16
	reserved          uint16
	pageSize          uint32
	minAppAddr        uintptr
	maxAppAddr        uintptr
	activeProcMask    uintptr
	numberOfProcs     uint32
	processorType     uint32
	allocGranularity  uint32
	processorLevel    uint16
	processorRevision uint16
}

//llgo:nonblocking
//go:linkname winVirtualAlloc stdcall.VirtualAlloc
func winVirtualAlloc(addr unsafe.Pointer, size uintptr, allocType, protect uint32) unsafe.Pointer

//llgo:nonblocking
//go:linkname winVirtualFree stdcall.VirtualFree
func winVirtualFree(addr unsafe.Pointer, size uintptr, freeType uint32) int32

//llgo:nonblocking
//go:linkname winGetStdHandle stdcall.GetStdHandle
func winGetStdHandle(stdHandle uint32) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winWriteFile stdcall.WriteFile
func winWriteFile(h uintptr, buf unsafe.Pointer, n uint32, written *uint32, overlapped unsafe.Pointer) int32

//go:noescape
//llgo:nonblocking
//go:linkname winQueryPerfCounter stdcall.QueryPerformanceCounter
func winQueryPerfCounter(counter *int64) int32

//go:noescape
//llgo:nonblocking
//go:linkname winQueryPerfFreq stdcall.QueryPerformanceFrequency
func winQueryPerfFreq(freq *int64) int32

//go:noescape
//llgo:nonblocking
//go:linkname winGetSystemTimeAsFileTime stdcall.GetSystemTimeAsFileTime
func winGetSystemTimeAsFileTime(ft *winFiletime)

//llgo:nonblocking
//go:linkname winSleep stdcall.Sleep
func winSleep(ms uint32)

//llgo:nonblocking
//go:linkname winSwitchToThread stdcall.SwitchToThread
func winSwitchToThread() int32

//llgo:nonblocking
//go:linkname winExitProcess stdcall.ExitProcess
func winExitProcess(code uint32)

//go:noescape
//llgo:nonblocking
//go:linkname winGetSystemInfo stdcall.GetSystemInfo
func winGetSystemInfo(info *winSystemInfo)

//go:noescape
//llgo:nonblocking
//go:linkname winBCryptGenRandom stdcall.BCryptGenRandom
func winBCryptGenRandom(alg unsafe.Pointer, buf unsafe.Pointer, cb uint32, flags uint32) int32

//go:nosplit
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	var h uintptr
	if fd == 1 {
		h = winGetStdHandle(winStdOutputHandle)
	} else {
		h = winGetStdHandle(winStdErrorHandle)
	}
	var written uint32
	if winWriteFile(h, p, uint32(n), &written, nil) == 0 {
		return -1
	}
	return int32(written)
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	return winVirtualAlloc(nil, size, winMemCommit|winMemReserve, winPageReadWrite)
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 20 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	_ = size
	if p != nil {
		winVirtualFree(p, 0, winMemRelease)
	}
}

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		winVirtualAlloc(p, size, winMemReset, winPageReadWrite)
	}
}

//go:nosplit
func osNanotime() int64 {
	var c, f int64
	winQueryPerfCounter(&c)
	winQueryPerfFreq(&f)
	if f <= 0 {
		return c
	}
	sec := c / f
	rem := c % f
	return sec*1_000_000_000 + (rem*1_000_000_000)/f
}

//go:nosplit
func osWalltimeNs() int64 {
	var ft winFiletime
	winGetSystemTimeAsFileTime(&ft)
	// Windows FILETIME epoch is 1601-01-01 in 100ns ticks; Unix epoch is 1970-01-01.
	const unixEpochTicks int64 = 116444736000000000
	ticks := (int64(ft.high) << 32) | int64(ft.low)
	return (ticks - unixEpochTicks) * 100
}

func osGetRandom(dst *byte, n uintptr) {
	if n > 0 && dst != nil {
		winBCryptGenRandom(nil, unsafe.Pointer(dst), uint32(n), winBcryptSystemPref)
	}
}

//go:nosplit
func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	ms := uint32(ns / 1_000_000)
	if ms == 0 {
		ms = 1
	}
	winSleep(ms)
}

//go:nosplit
func osYield() { winSwitchToThread() }

//go:nosplit
func osExit(code int32) { winExitProcess(uint32(code)) }

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) {
	_, _, _ = fd, cmd, arg
	return -1, 1
}

func osPageSize() int {
	var info winSystemInfo
	winGetSystemInfo(&info)
	if info.pageSize > 0 {
		return int(info.pageSize)
	}
	return 4096
}

//go:nosplit
func osNumCPU() int {
	var info winSystemInfo
	winGetSystemInfo(&info)
	if info.numberOfProcs > 0 {
		return int(info.numberOfProcs)
	}
	return 1
}

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	_, _ = addr, val
	if timeoutNs > 0 {
		osSleepNs(timeoutNs)
	} else {
		osYield()
	}
}

//go:nosplit
func osFutexWake(addr *uint32, count int32) { _, _ = addr, count }

//go:nosplit
func osSupportsThreads() bool { return false }

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	_, _ = fn, arg
	return false
}

//go:nosplit
func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) {
	_ = curFP
	return 0, 0
}
