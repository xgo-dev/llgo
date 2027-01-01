//go:build llgo && !darwin && !linux && !windows && !wasip1 && !embedded && !(js && wasm && !wasm_emscripten)

package runtime

import "unsafe"

// Freestanding JS/Wasm and bare-metal embedded OS substrate (zero C runtime).

//go:nosplit
func osOnWasmMemoryGrow() {}

func osWasmArgs() []string { return nil }

func osWasmEnvs() []string { return nil }

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_, _, _ = fd, p, n
	return n
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	return wasmAllocPages(size)
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 16 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osNanotime() int64 { return 0 }

//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 { return osNanotime() }

//go:nosplit
func osWalltime() (int64, int32) { return 0, 0 }

//go:nosplit
func osWalltimeNs() int64 { return 0 }

func osGetRandom(dst *byte, n uintptr) {
	var s uint64 = 0x9e3779b97f4a7c15
	for i := uintptr(0); i < n; i++ {
		s ^= s >> 12
		s ^= s << 25
		s ^= s >> 27
		*(*byte)(unsafe.Add(unsafe.Pointer(dst), i)) = byte(s * 0x2545f4914f6cdd1d)
	}
}

//go:nosplit
func osSleepNs(ns int64) { _ = ns }

//go:nosplit
func osYield() {}

//go:nosplit
func osExit(code int32) { _ = code }

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) { _, _, _ = fd, cmd, arg; return -1, 1 }

func osPageSize() int { return 4096 }

//go:nosplit
func osNumCPU() int { return 1 }

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) { _, _, _ = addr, val, timeoutNs }

//go:nosplit
func osFutexWake(addr *uint32, count int32) { _, _ = addr, count }

//go:nosplit
func osSupportsThreads() bool { return false }

//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	if !initOnly {
		rtAtomicFence()
	}
	return false
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool { _, _ = fn, arg; return false }

//go:nosplit
func osThreadExit() {}

//go:nosplit
func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) { _ = curFP; return 0, 0 }

//go:linkname fsMulti3 C.__multi3
//llgointernal:weak
//go:nosplit
func fsMulti3(out *[2]uint64, aLo, aHi, bLo, bHi uint64) {
	a0 := aLo & 0xffffffff
	a1 := aLo >> 32
	b0 := bLo & 0xffffffff
	b1 := bLo >> 32
	p00 := a0 * b0
	p01 := a0 * b1
	p10 := a1 * b0
	p11 := a1 * b1
	mid := (p00 >> 32) + (p01 & 0xffffffff) + (p10 & 0xffffffff)
	out[0] = (p00 & 0xffffffff) | (mid << 32)
	out[1] = p11 + (p01 >> 32) + (p10 >> 32) + (mid >> 32) + aLo*bHi + aHi*bLo
}
