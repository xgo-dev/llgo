//go:build unix

package sys

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// PageSize returns the host OS virtual-memory page granularity in bytes.
func PageSize() int {
	if ps := os.Getpagesize(); ps > 0 {
		return ps
	}
	return 4096
}

// OSAlloc maps an anonymous read/write memory region rounded up to host pages.
func OSAlloc(size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("sys: OSAlloc non-positive size %d", size)
	}
	ps := PageSize()
	aligned := (size + ps - 1) &^ (ps - 1)
	b, err := syscall.Mmap(-1, 0, aligned, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, fmt.Errorf("sys: mmap(%d): %w", aligned, err)
	}
	return b, nil
}

// OSFree unmaps a region previously returned by OSAlloc.
func OSFree(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if err := syscall.Munmap(b); err != nil {
		return fmt.Errorf("sys: munmap(%d): %w", len(b), err)
	}
	return nil
}

// WriteFD writes p directly to file descriptor fd via syscall.Write.
func WriteFD(fd int, p []byte) (int, error) {
	return syscall.Write(fd, p)
}

var monoOrigin = time.Now()

// MonotonicNanos returns a monotonically non-decreasing nanosecond clock reading.
func MonotonicNanos() int64 {
	return time.Since(monoOrigin).Nanoseconds()
}
