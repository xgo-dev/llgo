//go:build llgo && linux && arm64 && !freestanding

package runtime

import (
	"internal/cpu"
	"unsafe"
)

// Linux arm64 CPU feature initialization: reads AT_HWCAP from /proc/self/auxv
// via direct kernel syscalls (zero libc) and invokes internal/cpu.doinit during
// runtime.init so internal/cpu.ARM64 flags (including HasATOMICS/LSE, AES,
// SHA2, CRC32) are populated before stdlib sync/atomic and crypto initializers.

const (
	linuxAtFDCWD = ^uintptr(99) // -100
	linuxAtNull  = 0
	linuxAtHWCap = 16
)

var linuxProcSelfAuxv = [...]byte{
	'/', 'p', 'r', 'o', 'c', '/', 's', 'e', 'l', 'f', '/', 'a', 'u', 'x', 'v', 0,
}

//go:linkname cpuDoinit internal/cpu.doinit
func cpuDoinit()

//go:linkname cpuProcessOptions internal/cpu.processOptions
func cpuProcessOptions(env string)

func linuxReadAuxvHWCap() (uint, bool) {
	fd := rawSyscall5(sysNrOpenat, linuxAtFDCWD, uintptr(unsafe.Pointer(&linuxProcSelfAuxv[0])), 0, 0, 0)
	if linuxSyscallErr(fd) {
		return 0, false
	}
	var buf [128]uintptr
	total := uintptr(0)
	maxBytes := unsafe.Sizeof(buf)
	for total < maxBytes {
		n := rawSyscall5(sysNrRead, fd, uintptr(unsafe.Add(unsafe.Pointer(&buf[0]), total)), maxBytes-total, 0, 0)
		if linuxSyscallErr(n) || n == 0 {
			break
		}
		total += n
	}
	rawSyscall5(sysNrClose, fd, 0, 0, 0, 0)
	words := int(total / unsafe.Sizeof(uintptr(0)))
	for i := 0; i+1 < words; i += 2 {
		tag := buf[i]
		val := buf[i+1]
		if tag == linuxAtNull {
			break
		}
		if tag == linuxAtHWCap {
			return uint(val), true
		}
	}
	return 0, false
}

func init() {
	if hwcap, ok := linuxReadAuxvHWCap(); ok {
		cpu.HWCap = hwcap
	}
	cpuDoinit()
	godebugEnsureEnv()
	if godebugEnvVal != "" {
		cpuProcessOptions(godebugEnvVal)
	}
}
