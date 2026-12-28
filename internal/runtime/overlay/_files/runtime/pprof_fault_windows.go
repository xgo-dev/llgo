//go:build llgo && !freestanding && windows && (386 || amd64 || arm64)

package runtime

import "unsafe"

// Guarded frame-pointer stack walking for Windows CPU profiling using
// kernel32.dll ReadProcessMemory so stale or invalid frame pointers terminate
// the sample cleanly without faulting the sampler thread.

const (
	winProfMaxStack    = 64
	winProfMaxFPStride = uintptr(1 << 20)
)

//go:noescape
//llgo:nonblocking
//go:linkname winReadProcessMemory stdcall.ReadProcessMemory
func winReadProcessMemory(proc uintptr, addr uintptr, buf unsafe.Pointer, size uintptr, read *uintptr) int32

//go:nosplit
func winProfWalkFrames(dst *[winProfMaxStack]uintptr, n int, fp uintptr) int {
	proc := winGetCurrentProcess()
	wordSz := unsafe.Sizeof(uintptr(0))
	alignMask := wordSz - 1
	for fp != 0 && n < len(dst) {
		if (fp & alignMask) != 0 {
			break
		}
		var words [2]uintptr
		var read uintptr
		if winReadProcessMemory(proc, fp, unsafe.Pointer(&words[0]), 2*wordSz, &read) == 0 || read != 2*wordSz {
			break
		}
		prev := words[0]
		ret := words[1]
		if ret < 4096 {
			break
		}
		dst[n] = ret
		n++
		if prev <= fp || prev-fp > winProfMaxFPStride || (prev&alignMask) != 0 {
			break
		}
		fp = prev
	}
	return n
}

//go:linkname winCPUProfileTestFaultRecovery C.llgo_cpu_profile_test_fault_recovery
//go:nosplit
func winCPUProfileTestFaultRecovery() int32 {
	var stk [winProfMaxStack]uintptr
	stk[0] = 1
	// Exercise both unaligned and unmapped frame pointers to verify guarded
	// ReadProcessMemory walking returns only the interrupted PC without faulting.
	n := winProfWalkFrames(&stk, 1, 1)
	if n != 1 {
		return int32(n)
	}
	n = winProfWalkFrames(&stk, 1, 0x1000)
	return int32(n)
}
