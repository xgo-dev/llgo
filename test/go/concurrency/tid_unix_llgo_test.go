//go:build llgo && unix && !linux

package concurrency_test

import _ "unsafe"

//llgo:nonblocking
//go:linkname concPthreadSelf C.pthread_self
func concPthreadSelf() uintptr

func osThreadID() uint64 {
	return uint64(concPthreadSelf())
}
