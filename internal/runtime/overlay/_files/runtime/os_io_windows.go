//go:build llgo && windows

package runtime

import "unsafe"

// Minimal Windows Win32 stdcall write/exit hooks shared by full and
// freestanding minimal-IO runtime builds.

const (
	winStdOutputHandle = ^uint32(10) // -11
	winStdErrorHandle  = ^uint32(11) // -12
)

//llgo:nonblocking
//go:linkname winGetStdHandle stdcall.GetStdHandle
func winGetStdHandle(stdHandle uint32) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winWriteFile stdcall.WriteFile
func winWriteFile(h uintptr, buf unsafe.Pointer, n uint32, written *uint32, overlapped unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname winExitProcess stdcall.ExitProcess
func winExitProcess(code uint32)

//go:nosplit
//go:norace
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
func osRawExit(code int32) { winExitProcess(uint32(code)) }
