//go:build llgo && embedded && !avr

package runtime

import "unsafe"

// 4 KiB fallback static SRAM pool for non-AVR bare-metal builds without linker
// script heap symbols.
var bmFallbackHeap [4096]byte

// Compiler-generated bulk memory calls (e.g. LLVM lowering llvm.memcpy/memmove/memset
// to C library or ARM EABI __aeabi_mem* calls on freestanding targets without libc).
// Defined as weak so a board or libc providing optimized assembly routines cleanly
// overrides them. The LLVM backend attaches "no-builtins" to every embedded C and
// ARM EABI memory intrinsic definition so -O2 LoopIdiomRecognize/LibCallSimplifier
// never folds these bodies or thunks into self-recursive calls.

//go:linkname bmMemcpy C.memcpy
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemcpy(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer {
	if n == 0 || dst == src || dst == nil || src == nil {
		return dst
	}
	wordSz := unsafe.Sizeof(uintptr(0))
	mask := wordSz - 1
	i := uintptr(0)
	// Use word-at-a-time loads/stores only when dst and src share alignment mod wordSz,
	// preserving strict alignment safety on targets such as thumbv6m (Cortex-M0).
	if n >= wordSz && (uintptr(dst)&mask) == (uintptr(src)&mask) {
		for i < n && ((uintptr(dst)+i)&mask) != 0 {
			*(*byte)(unsafe.Add(dst, i)) = *(*byte)(unsafe.Add(src, i))
			i++
		}
		for i+wordSz <= n {
			*(*uintptr)(unsafe.Add(dst, i)) = *(*uintptr)(unsafe.Add(src, i))
			i += wordSz
		}
	}
	for i < n {
		*(*byte)(unsafe.Add(dst, i)) = *(*byte)(unsafe.Add(src, i))
		i++
	}
	return dst
}

//go:linkname bmMemmove C.memmove
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemmove(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer {
	if n == 0 || dst == src || dst == nil || src == nil {
		return dst
	}
	d := uintptr(dst)
	s := uintptr(src)
	if d < s || d >= s+n {
		return bmMemcpy(dst, src, n)
	}
	wordSz := unsafe.Sizeof(uintptr(0))
	mask := wordSz - 1
	rem := n
	if rem >= wordSz && ((d+rem)&mask) == ((s+rem)&mask) {
		for rem > 0 && ((d+rem)&mask) != 0 {
			rem--
			*(*byte)(unsafe.Add(dst, rem)) = *(*byte)(unsafe.Add(src, rem))
		}
		for rem >= wordSz {
			rem -= wordSz
			*(*uintptr)(unsafe.Add(dst, rem)) = *(*uintptr)(unsafe.Add(src, rem))
		}
	}
	for rem > 0 {
		rem--
		*(*byte)(unsafe.Add(dst, rem)) = *(*byte)(unsafe.Add(src, rem))
	}
	return dst
}

//go:linkname bmMemset C.memset
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemset(dst unsafe.Pointer, c int32, n uintptr) unsafe.Pointer {
	if n == 0 || dst == nil {
		return dst
	}
	b := byte(c)
	wordSz := unsafe.Sizeof(uintptr(0))
	mask := wordSz - 1
	i := uintptr(0)
	if n >= wordSz {
		for i < n && ((uintptr(dst)+i)&mask) != 0 {
			*(*byte)(unsafe.Add(dst, i)) = b
			i++
		}
		w := uintptr(b)
		w |= w << 8
		w |= w << 16
		w |= w << (wordSz * 4)
		for i+wordSz <= n {
			*(*uintptr)(unsafe.Add(dst, i)) = w
			i += wordSz
		}
	}
	for i < n {
		*(*byte)(unsafe.Add(dst, i)) = b
		i++
	}
	return dst
}

// ARM EABI compiler-generated memory helpers emitted by LLVM on thumb*-none-eabi.

//go:linkname bmAEABIMemcpy C.__aeabi_memcpy
//llgointernal:weak
//go:nosplit
func bmAEABIMemcpy(dst, src unsafe.Pointer, n uintptr) {
	bmMemcpy(dst, src, n)
}

//go:linkname bmAEABIMemcpy4 C.__aeabi_memcpy4
//llgointernal:weak
//go:nosplit
func bmAEABIMemcpy4(dst, src unsafe.Pointer, n uintptr) {
	bmMemcpy(dst, src, n)
}

//go:linkname bmAEABIMemcpy8 C.__aeabi_memcpy8
//llgointernal:weak
//go:nosplit
func bmAEABIMemcpy8(dst, src unsafe.Pointer, n uintptr) {
	bmMemcpy(dst, src, n)
}

//go:linkname bmAEABIMemmove C.__aeabi_memmove
//llgointernal:weak
//go:nosplit
func bmAEABIMemmove(dst, src unsafe.Pointer, n uintptr) {
	bmMemmove(dst, src, n)
}

//go:linkname bmAEABIMemmove4 C.__aeabi_memmove4
//llgointernal:weak
//go:nosplit
func bmAEABIMemmove4(dst, src unsafe.Pointer, n uintptr) {
	bmMemmove(dst, src, n)
}

//go:linkname bmAEABIMemmove8 C.__aeabi_memmove8
//llgointernal:weak
//go:nosplit
func bmAEABIMemmove8(dst, src unsafe.Pointer, n uintptr) {
	bmMemmove(dst, src, n)
}

//go:linkname bmAEABIMemset C.__aeabi_memset
//llgointernal:weak
//go:nosplit
func bmAEABIMemset(dst unsafe.Pointer, n uintptr, c int32) {
	bmMemset(dst, c, n)
}

//go:linkname bmAEABIMemset4 C.__aeabi_memset4
//llgointernal:weak
//go:nosplit
func bmAEABIMemset4(dst unsafe.Pointer, n uintptr, c int32) {
	bmMemset(dst, c, n)
}

//go:linkname bmAEABIMemset8 C.__aeabi_memset8
//llgointernal:weak
//go:nosplit
func bmAEABIMemset8(dst unsafe.Pointer, n uintptr, c int32) {
	bmMemset(dst, c, n)
}

//go:linkname bmAEABIMemclr C.__aeabi_memclr
//llgointernal:weak
//go:nosplit
func bmAEABIMemclr(dst unsafe.Pointer, n uintptr) {
	bmMemset(dst, 0, n)
}

//go:linkname bmAEABIMemclr4 C.__aeabi_memclr4
//llgointernal:weak
//go:nosplit
func bmAEABIMemclr4(dst unsafe.Pointer, n uintptr) {
	bmMemset(dst, 0, n)
}

//go:linkname bmAEABIMemclr8 C.__aeabi_memclr8
//llgointernal:weak
//go:nosplit
func bmAEABIMemclr8(dst unsafe.Pointer, n uintptr) {
	bmMemset(dst, 0, n)
}
