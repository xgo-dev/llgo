//go:build llgo && embedded && !avr && xtensa

package runtime

import "unsafe"

// On Xtensa newlib ships an assembly memcpy/memset but only a generic
// byte-loop memmove. Keep the libc memcpy/memset (do not define weak
// memcpy/memset here), and override only memmove: non-overlapping copies go
// through libc memcpy, while overlapping copies use the unrolled backward
// path below.

//go:noescape
//go:linkname xtMemcpy C.memcpy
func xtMemcpy(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer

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
		return xtMemcpy(dst, src, n)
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
