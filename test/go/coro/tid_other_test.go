//go:build !linux && !windows && !(darwin && !llgo) && !(llgo && unix)

package coro_test

func coroOSThreadID() uint64 {
	return 0
}
