//go:build xtensa

package tinygogc

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

// Xtensa counterpart of z_memmove_riscv32.go: gc_tinygo.go calls llgoMemmove
// in the heap-growth and realloc paths, where the byte-loop newlib memmove
// would dominate; the word-block C routine lives in the runtime archive
// (compiled from _wrap/memmove_riscv32.c via memmoveLLGoFiles).
//
//go:linkname llgoMemmove C.llgoMemmove
func llgoMemmove(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer

func llgoMemcpy(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer {
	c.Memcpy(dst, src, n)
	return dst
}
