//go:build !unix

package sys

import (
	"fmt"
	"os"
	"time"
)

// PageSize returns the host virtual-memory page granularity in bytes.
func PageSize() int {
	if ps := os.Getpagesize(); ps > 0 {
		return ps
	}
	return 4096
}

// OSAlloc allocates a zeroed page-aligned byte slice on non-Unix targets.
func OSAlloc(size int) ([]byte, error) {
	if size <= 0 {
		return nil, fmt.Errorf("sys: OSAlloc non-positive size %d", size)
	}
	ps := PageSize()
	aligned := (size + ps - 1) &^ (ps - 1)
	return make([]byte, aligned), nil
}

// OSFree is a no-op release on non-Unix fallback targets.
func OSFree(b []byte) error {
	return nil
}

// WriteFD writes p to standard descriptors (1=stdout, 2=stderr) on non-Unix targets.
func WriteFD(fd int, p []byte) (int, error) {
	switch fd {
	case 1:
		return os.Stdout.Write(p)
	case 2:
		return os.Stderr.Write(p)
	default:
		return 0, fmt.Errorf("sys: WriteFD(%d) unsupported on non-Unix target", fd)
	}
}

var monoOrigin = time.Now()

// MonotonicNanos returns a monotonically non-decreasing nanosecond clock reading.
func MonotonicNanos() int64 {
	return time.Since(monoOrigin).Nanoseconds()
}
