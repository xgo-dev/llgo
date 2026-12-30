//go:build llgo && embedded && !baremetal_stdio

package runtime

import "unsafe"

//go:nosplit
func bmDefaultWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_, _, _ = fd, p, n
	return n
}

//go:nosplit
func bmDefaultAbort(code int32) {
	_ = code
	for {
	}
}
