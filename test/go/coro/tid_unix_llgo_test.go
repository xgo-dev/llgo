//go:build llgo && unix && !linux

package coro_test

import _ "unsafe"

//llgo:nonblocking
//go:linkname coroPthreadSelf C.pthread_self
func coroPthreadSelf() uintptr

func coroOSThreadID() uint64 {
	return uint64(coroPthreadSelf())
}
