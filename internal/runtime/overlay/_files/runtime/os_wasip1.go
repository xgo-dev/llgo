//go:build llgo && wasip1

package runtime

import "unsafe"

// WASI Preview 1 OS substrate via standard //go:wasmimport (zero C runtime).

type wasiIOVec struct {
	buf uint32
	len uint32
}

//go:noescape
//go:wasmimport wasi_snapshot_preview1 fd_write
func wasiFDWrite(fd uint32, iovs unsafe.Pointer, iovsLen uint32, nwritten *uint32) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 clock_time_get
func wasiClockTimeGet(id uint32, precision uint64, outTime *uint64) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 random_get
func wasiRandomGet(buf unsafe.Pointer, bufLen uint32) uint32

//go:wasmimport wasi_snapshot_preview1 proc_exit
func wasiProcExit(code uint32)

//go:wasmimport wasi_snapshot_preview1 sched_yield
func wasiSchedYield() uint32

const wasiPageSize = 65536

var wasiLinearHeap [1 << 20]byte
var wasiHeapOff uintptr

//go:nosplit
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	iov := wasiIOVec{buf: uint32(uintptr(p)), len: uint32(n)}
	var written uint32
	if wasiFDWrite(uint32(fd), unsafe.Pointer(&iov), 1, &written) != 0 {
		return -1
	}
	return int32(written)
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	aligned := (size + 15) &^ 15
	if aligned < size || aligned > uintptr(len(wasiLinearHeap))-wasiHeapOff {
		return nil
	}
	p := unsafe.Pointer(&wasiLinearHeap[wasiHeapOff])
	wasiHeapOff += aligned
	return p
}

//go:nosplit
func osAllocChunkSize() uintptr { return wasiPageSize }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osNanotime() int64 {
	var t uint64
	wasiClockTimeGet(1, 1, &t)
	return int64(t)
}

//go:nosplit
func osWalltimeNs() int64 {
	var t uint64
	wasiClockTimeGet(0, 1, &t)
	return int64(t)
}

func osGetRandom(dst *byte, n uintptr) {
	if n > 0 && dst != nil {
		wasiRandomGet(unsafe.Pointer(dst), uint32(n))
	}
}

//go:nosplit
func osSleepNs(ns int64) { _ = ns }

//go:nosplit
func osYield() { wasiSchedYield() }

//go:nosplit
func osExit(code int32) { wasiProcExit(uint32(code)) }

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) { _, _, _ = fd, cmd, arg; return -1, 1 }

func osPageSize() int { return 65536 }

//go:nosplit
func osNumCPU() int { return 1 }

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) { _, _, _ = addr, val, timeoutNs }

//go:nosplit
func osFutexWake(addr *uint32, count int32) { _, _ = addr, count }

//go:nosplit
func osSupportsThreads() bool { return false }

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool { _, _ = fn, arg; return false }
