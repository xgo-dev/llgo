//go:build darwin

package dag

import (
	"encoding/binary"
	"syscall"
)

func detectHostMemoryLimitBytes() int64 {
	val, err := syscall.Sysctl("hw.memsize")
	if err != nil {
		return 0
	}
	// syscall.Sysctl strips a single trailing NUL byte from the 8-byte uint64
	// buffer when the high byte is zero (any host under 72 PiB RAM).
	if len(val) != 7 && len(val) != 8 {
		return 0
	}
	var raw [8]byte
	copy(raw[:], val)
	n := binary.LittleEndian.Uint64(raw[:])
	if n == 0 || n > (1<<62) {
		return 0
	}
	return int64(n)
}
