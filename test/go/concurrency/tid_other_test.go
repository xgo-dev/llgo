//go:build !linux && !windows && !(darwin && !llgo) && !(llgo && unix)

package concurrency_test

func osThreadID() uint64 {
	return 0
}
