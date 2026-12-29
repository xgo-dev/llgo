//go:build llgo && !freestanding && windows && (386 || amd64 || arm64)

package runtime

import "unsafe"

// Guarded stack-memory reads and fault-recovery test hook for Windows CPU
// profiling using kernel32.dll ReadProcessMemory so stale or unmapped stack
// addresses terminate unwinding cleanly without faulting the sampler thread.

const (
	winProfMaxStack    = rtProfMaxStack
	winProfMaxFPStride = uintptr(1 << 20)
)

//go:noescape
//llgo:nonblocking
//go:linkname winReadProcessMemory stdcall.ReadProcessMemory
func winReadProcessMemory(proc uintptr, addr uintptr, buf unsafe.Pointer, size uintptr, read *uintptr) int32

//go:nosplit
func winProfReadBytes(proc, addr uintptr, dst unsafe.Pointer, size uintptr) bool {
	if addr == 0 || dst == nil || size == 0 {
		return false
	}
	var read uintptr
	return winReadProcessMemory(proc, addr, dst, size, &read) != 0 && read == size
}

//go:nosplit
func winProfValidateRange(proc, lo, size uintptr) bool {
	if lo == 0 || size == 0 || size > winProfMaxFPStride {
		return false
	}
	hi := lo + size
	if hi <= lo {
		return false
	}
	var probe byte
	addr := lo
	for {
		if !winProfReadBytes(proc, addr, unsafe.Pointer(&probe), 1) {
			return false
		}
		nextPage := (addr &^ uintptr(4095)) + 4096
		if nextPage <= addr || nextPage >= hi {
			break
		}
		addr = nextPage
	}
	return winProfReadBytes(proc, hi-1, unsafe.Pointer(&probe), 1)
}

//go:nosplit
func winProfReadUintptr(proc, addr uintptr) (uintptr, bool) {
	wordSz := unsafe.Sizeof(uintptr(0))
	if addr == 0 || (addr&(wordSz-1)) != 0 {
		return 0, false
	}
	var word uintptr
	if !winProfReadBytes(proc, addr, unsafe.Pointer(&word), wordSz) {
		return 0, false
	}
	return word, true
}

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
	return winProfTestFaultRecoveryArch()
}
