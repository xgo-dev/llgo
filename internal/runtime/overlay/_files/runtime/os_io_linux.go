//go:build llgo && linux

package runtime

import "unsafe"

// Minimal Linux direct-syscall write/exit hooks shared by full and
// freestanding minimal-IO runtime builds.

//go:noescape
//go:linkname rawSyscall5 llgointernal.syscall
func rawSyscall5(num, a1, a2, a3, a4, a5 uintptr) uintptr

//go:nosplit
//go:norace
func linuxSyscallErr(ret uintptr) bool {
	return ret >= ^uintptr(4095)
}

//go:nosplit
//go:norace
func linuxSysNrWrite() uintptr {
	switch GOARCH {
	case "amd64":
		return 1
	case "arm64":
		return 64
	default:
		return 4 // 386, arm
	}
}

//go:nosplit
//go:norace
func linuxSysNrExitGroup() uintptr {
	switch GOARCH {
	case "amd64":
		return 231
	case "arm64":
		return 94
	case "386":
		return 252
	default:
		return 248 // arm
	}
}

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	r := rawSyscall5(linuxSysNrWrite(), fd, uintptr(printNoEscape(p)), uintptr(n), 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int32(r)
}

//go:nosplit
//go:norace
func osRawExit(code int32) {
	rawSyscall5(linuxSysNrExitGroup(), uintptr(code), 0, 0, 0, 0)
}
