//go:build llgo && darwin && !freestanding

package runtime

import "unsafe"

const (
	darwinExtORdOnly   int32  = 0x0
	darwinExtONonBlock int32  = 0x4
	darwinExtOCloExec  int32  = 0x1000000
	darwinExtSIFMT     uint16 = 0xf000
	darwinExtSIFREG    uint16 = 0x8000
)

//go:noescape
//llgo:nonblocking
//go:linkname darwinExtOpen C.open
func darwinExtOpen(path *byte, flags int32, __llgo_va_list ...any) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinExtRead C.read
func darwinExtRead(fd int32, buf unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinExtClose C.close
func darwinExtClose(fd int32) int32

func rtExtExePath(dst *byte, capLen int) int {
	if dst == nil || capLen <= 1 {
		return -1
	}
	sz := uint32(capLen)
	if darwinNSGetExecutablePath(unsafe.Pointer(dst), &sz) != 0 {
		return -1
	}
	n := 0
	for n < capLen && *(*byte)(unsafe.Add(unsafe.Pointer(dst), uintptr(n))) != 0 {
		n++
	}
	if n == 0 || n >= capLen {
		return -1
	}
	return n
}

func rtExtOpenNonBlock(path *byte) int32 {
	return darwinExtOpen(path, darwinExtORdOnly|darwinExtONonBlock|darwinExtOCloExec, int32(0))
}

func rtExtRead(fd int32, buf unsafe.Pointer, n uintptr) int {
	return darwinExtRead(fd, buf, n)
}

func rtExtClose(fd int32) {
	_ = darwinExtClose(fd)
}

// rtExtFstatRegSize verifies fd refers to a regular file and returns its byte
// size. macOS 64-bit struct stat is 144 bytes with st_mode (uint16) at offset 4
// and st_size (int64) at offset 96 on both arm64 and amd64 ($INODE64).
func rtExtFstatRegSize(fd int32) (int64, bool) {
	var st [144]byte
	if darwinExtFstat(fd, unsafe.Pointer(&st[0])) != 0 {
		return 0, false
	}
	mode := *(*uint16)(unsafe.Pointer(&st[4]))
	if mode&darwinExtSIFMT != darwinExtSIFREG {
		return 0, false
	}
	sz := *(*int64)(unsafe.Pointer(&st[96]))
	return sz, true
}
