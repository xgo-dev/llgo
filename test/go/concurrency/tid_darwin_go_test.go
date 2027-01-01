//go:build darwin && !llgo

package concurrency_test

import "syscall"

func osThreadID() uint64 {
	r1, _, _ := syscall.Syscall(syscall.SYS_THREAD_SELFID, 0, 0, 0)
	return uint64(r1)
}
