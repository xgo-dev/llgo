//go:build linux

package concurrency_test

import "syscall"

func osThreadID() uint64 {
	return uint64(syscall.Gettid())
}
