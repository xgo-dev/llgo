//go:build llgo && linux && (amd64 || arm64) && !freestanding

package runtime

import "unsafe"

const (
	linuxExtATFdCwd   uintptr = ^uintptr(99) // -100
	linuxExtORdOnly   uintptr = 0x0
	linuxExtONonBlock uintptr = 0x800
	linuxExtOCloExec  uintptr = 0x80000
	linuxExtSIFMT     uint32  = 0xf000
	linuxExtSIFREG    uint32  = 0x8000
)

var linuxProcSelfExe = [15]byte{'/', 'p', 'r', 'o', 'c', '/', 's', 'e', 'l', 'f', '/', 'e', 'x', 'e', 0}

func rtExtExePath(dst *byte, capLen int) int {
	if dst == nil || capLen <= 1 {
		return -1
	}
	r := rawSyscall5(sysNrExtReadlinkat, linuxExtATFdCwd, uintptr(unsafe.Pointer(&linuxProcSelfExe[0])), uintptr(unsafe.Pointer(dst)), uintptr(capLen-1), 0)
	if linuxSyscallErr(r) || r == 0 || int(r) >= capLen {
		return -1
	}
	*(*byte)(unsafe.Add(unsafe.Pointer(dst), r)) = 0
	return int(r)
}

func rtExtOpenNonBlock(path *byte) int32 {
	r := rawSyscall5(sysNrExtOpenat, linuxExtATFdCwd, uintptr(unsafe.Pointer(path)), linuxExtORdOnly|linuxExtONonBlock|linuxExtOCloExec, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int32(r)
}

func rtExtRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	r := rawSyscall5(sysNrExtRead, uintptr(fd), uintptr(buf), n, 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int(r)
}

func rtExtClose(fd int32) {
	rawSyscall5(sysNrClose, uintptr(fd), 0, 0, 0, 0)
}

func rtExtFstatRegSize(fd int32) (int64, bool) {
	var st [144]byte
	r := rawSyscall5(sysNrExtFstat, uintptr(fd), uintptr(unsafe.Pointer(&st[0])), 0, 0, 0)
	if linuxSyscallErr(r) {
		return 0, false
	}
	mode := *(*uint32)(unsafe.Pointer(&st[linuxExtStatModeOff]))
	if mode&linuxExtSIFMT != linuxExtSIFREG {
		return 0, false
	}
	sz := *(*int64)(unsafe.Pointer(&st[linuxExtStatSizeOff]))
	return sz, true
}
