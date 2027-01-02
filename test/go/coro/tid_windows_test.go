//go:build windows

package coro_test

import "syscall"

var coroKernel32GetCurrentThreadID = syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentThreadId")

func coroOSThreadID() uint64 {
	r1, _, _ := coroKernel32GetCurrentThreadID.Call()
	return uint64(r1)
}
