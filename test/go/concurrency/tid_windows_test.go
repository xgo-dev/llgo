//go:build windows

package concurrency_test

import "syscall"

var kernel32GetCurrentThreadID = syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentThreadId")

func osThreadID() uint64 {
	r1, _, _ := kernel32GetCurrentThreadID.Call()
	return uint64(r1)
}
