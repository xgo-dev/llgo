//go:build linux

package coro_test

import "syscall"

func coroOSThreadID() uint64 {
	return uint64(syscall.Gettid())
}
