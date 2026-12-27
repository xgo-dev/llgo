//go:build llgo && !linux && !windows && !wasm

package multicore

import _ "unsafe"

//llgo:nonblocking
//go:linkname gmpPthreadSelf C.pthread_self
func gmpPthreadSelf() uintptr

func gmpCurrentOSThreadID() uintptr {
	return gmpPthreadSelf()
}
