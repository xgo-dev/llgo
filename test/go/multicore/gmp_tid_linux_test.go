//go:build linux

package multicore

import "syscall"

func gmpCurrentOSThreadID() uintptr {
	return uintptr(syscall.Gettid())
}
