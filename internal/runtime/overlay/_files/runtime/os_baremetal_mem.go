//go:build llgo && embedded && !avr && !xtensa

package runtime

import "unsafe"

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
		block := wordSz * 8
		for i+block <= n {
			w0 := *(*uintptr)(unsafe.Add(src, i))
			w1 := *(*uintptr)(unsafe.Add(src, i+wordSz))
			w2 := *(*uintptr)(unsafe.Add(src, i+2*wordSz))
			w3 := *(*uintptr)(unsafe.Add(src, i+3*wordSz))
			w4 := *(*uintptr)(unsafe.Add(src, i+4*wordSz))
			w5 := *(*uintptr)(unsafe.Add(src, i+5*wordSz))
			w6 := *(*uintptr)(unsafe.Add(src, i+6*wordSz))
			w7 := *(*uintptr)(unsafe.Add(src, i+7*wordSz))
			*(*uintptr)(unsafe.Add(dst, i)) = w0
			*(*uintptr)(unsafe.Add(dst, i+wordSz)) = w1
			*(*uintptr)(unsafe.Add(dst, i+2*wordSz)) = w2
			*(*uintptr)(unsafe.Add(dst, i+3*wordSz)) = w3
			*(*uintptr)(unsafe.Add(dst, i+4*wordSz)) = w4
			*(*uintptr)(unsafe.Add(dst, i+5*wordSz)) = w5
			*(*uintptr)(unsafe.Add(dst, i+6*wordSz)) = w6
			*(*uintptr)(unsafe.Add(dst, i+7*wordSz)) = w7
			i += block
		}
		if i+4*wordSz <= n {
			w0 := *(*uintptr)(unsafe.Add(src, i))
			w1 := *(*uintptr)(unsafe.Add(src, i+wordSz))
			w2 := *(*uintptr)(unsafe.Add(src, i+2*wordSz))
			w3 := *(*uintptr)(unsafe.Add(src, i+3*wordSz))
			*(*uintptr)(unsafe.Add(dst, i)) = w0
			*(*uintptr)(unsafe.Add(dst, i+wordSz)) = w1
			*(*uintptr)(unsafe.Add(dst, i+2*wordSz)) = w2
			*(*uintptr)(unsafe.Add(dst, i+3*wordSz)) = w3
			i += 4 * wordSz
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
		block := wordSz * 8
		for rem >= block {
			rem -= block
			w0 := *(*uintptr)(unsafe.Add(src, rem))
			w1 := *(*uintptr)(unsafe.Add(src, rem+wordSz))
			w2 := *(*uintptr)(unsafe.Add(src, rem+2*wordSz))
			w3 := *(*uintptr)(unsafe.Add(src, rem+3*wordSz))
			w4 := *(*uintptr)(unsafe.Add(src, rem+4*wordSz))
			w5 := *(*uintptr)(unsafe.Add(src, rem+5*wordSz))
			w6 := *(*uintptr)(unsafe.Add(src, rem+6*wordSz))
			w7 := *(*uintptr)(unsafe.Add(src, rem+7*wordSz))
			*(*uintptr)(unsafe.Add(dst, rem)) = w0
			*(*uintptr)(unsafe.Add(dst, rem+wordSz)) = w1
			*(*uintptr)(unsafe.Add(dst, rem+2*wordSz)) = w2
			*(*uintptr)(unsafe.Add(dst, rem+3*wordSz)) = w3
			*(*uintptr)(unsafe.Add(dst, rem+4*wordSz)) = w4
			*(*uintptr)(unsafe.Add(dst, rem+5*wordSz)) = w5
			*(*uintptr)(unsafe.Add(dst, rem+6*wordSz)) = w6
			*(*uintptr)(unsafe.Add(dst, rem+7*wordSz)) = w7
		}
		if rem >= 4*wordSz {
			rem -= 4 * wordSz
			w0 := *(*uintptr)(unsafe.Add(src, rem))
			w1 := *(*uintptr)(unsafe.Add(src, rem+wordSz))
			w2 := *(*uintptr)(unsafe.Add(src, rem+2*wordSz))
			w3 := *(*uintptr)(unsafe.Add(src, rem+3*wordSz))
			*(*uintptr)(unsafe.Add(dst, rem)) = w0
			*(*uintptr)(unsafe.Add(dst, rem+wordSz)) = w1
			*(*uintptr)(unsafe.Add(dst, rem+2*wordSz)) = w2
			*(*uintptr)(unsafe.Add(dst, rem+3*wordSz)) = w3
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
