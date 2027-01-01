//go:build llgo && darwin

package runtime

import "unsafe"

// Minimal macOS (darwin) write/exit hooks shared by full and freestanding
// minimal-IO runtime builds.

//go:noescape
//llgo:nonblocking
//go:linkname darwinWrite C.write
func darwinWrite(fd int32, p unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinExit C._exit
func darwinExit(code int32)

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	return int32(darwinWrite(int32(fd), p, uintptr(n)))
}

//go:nosplit
//go:norace
func osRawExit(code int32) { darwinExit(code) }
