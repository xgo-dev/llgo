//go:build llgo && wasip1

package runtime

import "unsafe"

// Minimal WASI Preview 1 write/exit hooks shared by full and freestanding
// minimal-IO runtime builds.

type wasiIOVec struct {
	buf uint32
	len uint32
}

//go:noescape
//go:wasmimport wasi_snapshot_preview1 fd_write
func wasiFDWrite(fd uint32, iovs unsafe.Pointer, iovsLen uint32, nwritten *uint32) uint32

//go:wasmimport wasi_snapshot_preview1 proc_exit
func wasiProcExit(code uint32)

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	iov := wasiIOVec{buf: uint32(uintptr(printNoEscape(p))), len: uint32(n)}
	var written uint32
	if wasiFDWrite(uint32(fd), unsafe.Pointer(&iov), 1, &written) != 0 {
		return -1
	}
	return int32(written)
}

//go:nosplit
func osRawExit(code int32) { wasiProcExit(uint32(code)) }
