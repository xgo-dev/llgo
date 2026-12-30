//go:build llgo && embedded && baremetal_stdio

package runtime

import "unsafe"

//go:linkname bmLibcWrite C.write
//go:noescape
func bmLibcWrite(fd int32, p unsafe.Pointer, n uintptr) int32

//go:linkname bmLibcExit C._exit
func bmLibcExit(code int32)

//go:nosplit
func bmDefaultWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if p == nil || n <= 0 {
		return 0
	}
	return bmLibcWrite(int32(fd), p, uintptr(n))
}

//go:nosplit
func bmDefaultAbort(code int32) {
	bmLibcExit(code)
	for {
	}
}
