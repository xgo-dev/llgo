//go:build xtensa

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// On Xtensa newlib's memcpy and memset are the fast assembly implementations
// (16-byte loop blocks), but its memmove comes from the generic C file and
// is a byte loop (~7 cycles/byte measured on the ESP32-S3 memmove bench).
// z_slice.go calls llgoMemmove for copy(), append() and friends, so route it
// to the word-block implementation in _wrap/memmove_riscv32.c (compiled into
// the runtime through memmoveLLGoFiles); llgoMemcpy keeps the newlib routine.
//
//go:linkname llgoMemmove C.llgoMemmove
func llgoMemmove(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer

func llgoMemcpy(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer {
	c.Memcpy(dst, src, n)
	return dst
}
