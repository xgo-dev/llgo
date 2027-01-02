//go:build darwin && !llgo

package coro_test

import "syscall"

func coroOSThreadID() uint64 {
	r1, _, _ := syscall.Syscall(syscall.SYS_THREAD_SELFID, 0, 0, 0)
	return uint64(r1)
}
