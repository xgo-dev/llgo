//go:build llgo && embedded && avr

package runtime

import "unsafe"

// Compact SRAM fallback pool for 16-bit AVR targets (e.g. ATmega328P with
// 2 KiB SRAM) when linker-script heap bounds are absent.
var bmFallbackHeap [64]byte

// AVR C ABI bulk memory libcalls: on AVR, size_t is 16-bit (uint16) and C int
// is 16-bit (int16), matching LLVM's lowered memcpy/memmove/memset libcalls
// and external C callers.

//go:linkname bmMemcpy C.memcpy
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemcpy(dst, src unsafe.Pointer, n uint16) unsafe.Pointer {
	if n == 0 || dst == src || dst == nil || src == nil {
		return dst
	}
	for i := uint16(0); i < n; i++ {
		*(*byte)(unsafe.Add(dst, uintptr(i))) = *(*byte)(unsafe.Add(src, uintptr(i)))
	}
	return dst
}

//go:linkname bmMemmove C.memmove
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemmove(dst, src unsafe.Pointer, n uint16) unsafe.Pointer {
	if n == 0 || dst == src || dst == nil || src == nil {
		return dst
	}
	d := uintptr(dst)
	s := uintptr(src)
	if d < s || d >= s+uintptr(n) {
		return bmMemcpy(dst, src, n)
	}
	for rem := n; rem > 0; {
		rem--
		*(*byte)(unsafe.Add(dst, uintptr(rem))) = *(*byte)(unsafe.Add(src, uintptr(rem)))
	}
	return dst
}

//go:linkname bmMemset C.memset
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemset(dst unsafe.Pointer, c int16, n uint16) unsafe.Pointer {
	if n == 0 || dst == nil {
		return dst
	}
	b := byte(c)
	for i := uint16(0); i < n; i++ {
		*(*byte)(unsafe.Add(dst, uintptr(i))) = b
	}
	return dst
}
