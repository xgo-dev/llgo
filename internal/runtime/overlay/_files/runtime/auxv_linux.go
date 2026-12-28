//go:build llgo && linux && !freestanding

package runtime

import "unsafe"

// Linux ELF auxiliary vector loader via direct kernel syscalls (zero libc).
// Populates runtime.getAuxv() for golang.org/x/sys/unix.Auxv and Linux CPU
// feature discovery.

const (
	linuxAtFDCWD = ^uintptr(99) // -100
	linuxAtNull  = 0
)

var linuxProcSelfAuxv = [...]byte{
	'/', 'p', 'r', 'o', 'c', '/', 's', 'e', 'l', 'f', '/', 'a', 'u', 'x', 'v', 0,
}

var (
	linuxAuxvState uint32 // 0=uninit, 1=loading, 2=ready
	linuxAuxvBuf   [128]uintptr
	linuxAuxvLen   int
)

func linuxEnsureAuxv() []uintptr {
	if rtAtomicLoad32(&linuxAuxvState) == 2 {
		return linuxAuxvBuf[:linuxAuxvLen]
	}
	if rtAtomicCas32(&linuxAuxvState, 0, 1) {
		fd := rawSyscall5(sysNrOpenat, linuxAtFDCWD, uintptr(unsafe.Pointer(&linuxProcSelfAuxv[0])), 0, 0, 0)
		if !linuxSyscallErr(fd) {
			total := uintptr(0)
			maxBytes := unsafe.Sizeof(linuxAuxvBuf)
			for total < maxBytes {
				n := rawSyscall5(sysNrRead, fd, uintptr(unsafe.Add(unsafe.Pointer(&linuxAuxvBuf[0]), total)), maxBytes-total, 0, 0)
				if linuxSyscallErr(n) || n == 0 {
					break
				}
				total += n
			}
			rawSyscall5(sysNrClose, fd, 0, 0, 0, 0)
			words := int(total / unsafe.Sizeof(uintptr(0)))
			nPairs := 0
			for i := 0; i+1 < words; i += 2 {
				if linuxAuxvBuf[i] == linuxAtNull {
					break
				}
				nPairs = i + 2
			}
			linuxAuxvLen = nPairs
		}
		rtAtomicStore32(&linuxAuxvState, 2)
		return linuxAuxvBuf[:linuxAuxvLen]
	}
	for rtAtomicLoad32(&linuxAuxvState) != 2 {
		osYield()
	}
	return linuxAuxvBuf[:linuxAuxvLen]
}

func getAuxv() []uintptr {
	return linuxEnsureAuxv()
}
