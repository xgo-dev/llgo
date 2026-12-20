// Copyright 2014 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style license.
// See LICENSES/Go-BSD-3-Clause.txt at this module root for license terms.

package runtime

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
	"github.com/xgo-dev/llgo/runtime/internal/clite/time"
	"github.com/xgo-dev/llgo/runtime/internal/runtime/math"
	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

//go:linkname srand C.srand
func srand(uint32)

// Fastrand exposes the core random source to the public runtime compatibility
// package. Compiler-lowered maps and channels call fastrand directly.
func Fastrand() uint32 {
	return fastrand()
}

// Fastrand64 exposes the core 64-bit random source to the public runtime
// compatibility package.
func Fastrand64() uint64 {
	return fastrand64()
}

func init() {
	srand(uint32(time.Time(nil)))
	hashkey[0] = uintptr(fastrand()) | 1
	hashkey[1] = uintptr(fastrand()) | 1
	hashkey[2] = uintptr(fastrand()) | 1
	hashkey[3] = uintptr(fastrand()) | 1
	initAESHash()
}

/* TODO(xsw):
func fastrand() uint32 {
	mp := getg().m
	// Implement wyrand: https://github.com/wangyi-fudan/wyhash
	// Only the platform that math.Mul64 can be lowered
	// by the compiler should be in this list.
	if goarch.IsAmd64|goarch.IsArm64|goarch.IsPpc64|
		goarch.IsPpc64le|goarch.IsMips64|goarch.IsMips64le|
		goarch.IsS390x|goarch.IsRiscv64|goarch.IsLoong64 == 1 {
		mp.fastrand += 0xa0761d6478bd642f
		hi, lo := math.Mul64(mp.fastrand, mp.fastrand^0xe7037ed1a0b428db)
		return uint32(hi ^ lo)
	}

	// Implement xorshift64+: 2 32-bit xorshift sequences added together.
	// Shift triplet [17,7,16] was calculated as indicated in Marsaglia's
	// Xorshift paper: https://www.jstatsoft.org/article/view/v008i14/xorshift.pdf
	// This generator passes the SmallCrush suite, part of TestU01 framework:
	// http://simul.iro.umontreal.ca/testu01/tu01.html
	t := (*[2]uint32)(unsafe.Pointer(&mp.fastrand))
	s1, s0 := t[0], t[1]
	s1 ^= s1 << 17
	s1 = s1 ^ s0 ^ s1>>7 ^ s0>>16
	t[0], t[1] = s0, s1
	return s0 + s1
}
*/

//go:nosplit
func add(p unsafe.Pointer, x uintptr) unsafe.Pointer {
	return unsafe.Pointer(uintptr(p) + x)
}

// implementation of new builtin
// compiler (both frontend and SSA backend) knows the signature
// of this function.
func newobject(typ *_type) unsafe.Pointer {
	return allocZTyped(typ.Size_, uintptr(typ.Align_), typ.Pointers())
}

// TODO
func roundupsize(size uintptr) uintptr {
	// if size < _MaxSmallSize {
	// 	if size <= smallSizeMax-8 {
	// 		return uintptr(class_to_size[size_to_class8[divRoundUp(size, smallSizeDiv)]])
	// 	} else {
	// 		return uintptr(class_to_size[size_to_class128[divRoundUp(size-smallSizeMax, largeSizeDiv)]])
	// 	}
	// }
	// if size+_PageSize < size {
	// 	return size
	// }
	// return alignUp(size, _PageSize)
	return size
}

// newarray allocates an array of n elements of type typ.
func newarray(typ *_type, n int) unsafe.Pointer {
	if n == 1 {
		return newobject(typ)
	}
	mem, overflow := math.MulUintptr(typ.Size_, uintptr(n))
	if overflow || mem > maxAlloc || n < 0 {
		panic(plainError("runtime: allocation size out of range"))
	}
	return allocZTyped(mem, uintptr(typ.Align_), typ.Pointers())
}

const (
	// _64bit = 1 on 64-bit systems, 0 on 32-bit systems
	_64bit       = 1 << (^uintptr(0) >> 63) / 2
	heapAddrBits = (_64bit)*48 + (1-_64bit)*(32)
	maxAlloc     = (1 << heapAddrBits) - (1-_64bit)*1
)

func memclrHasPointers(ptr unsafe.Pointer, n uintptr) {
	// LLGo's collectors do not require a deletion barrier.
	MemclrNoHeapPointers(ptr, n)
}

// MemclrNoHeapPointers clears memory for maps and the standard runtime's
// memclrNoHeapPointers linkname wrapper.
//
//go:nosplit
func MemclrNoHeapPointers(ptr unsafe.Pointer, n uintptr) {
	const wordSize = unsafe.Sizeof(uintptr(0))
	// Match memoryHookBlockWords in the memmove hook. Both loops are unrolled.
	const blockWords = 8

	if n == 0 {
		return
	}
	if (uintptr(ptr)|n)&(wordSize-1) != 0 {
		c.Memset(ptr, 0, n)
		return
	}
	// Pointer-bearing clears use this hook too. At every aligned size,
	// unordered stores zero whole words without tearing or adding fences.
	if n <= 2*wordSize {
		atomic.StoreUnordered((*uintptr)(ptr), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, n-wordSize)), uintptr(0))
		return
	}
	offset := uintptr(0)
	for n-offset >= blockWords*wordSize {
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+wordSize)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+2*wordSize)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+3*wordSize)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+4*wordSize)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+5*wordSize)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+6*wordSize)), uintptr(0))
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset+7*wordSize)), uintptr(0))
		offset += blockWords * wordSize
	}
	for ; offset < n; offset += wordSize {
		atomic.StoreUnordered((*uintptr)(unsafe.Add(ptr, offset)), uintptr(0))
	}
}

//go:noinline
func throw(s string) {
	print("fatal error: ", s, "\n")
	exitPanic()
}

func atomicOr8(ptr *uint8, v uint8) uint8 {
	return (uint8)(atomic.Or((*uint)(unsafe.Pointer(ptr)), uint(v)))
}

//go:linkname noescape llgo.noescape
func noescape(p unsafe.Pointer) unsafe.Pointer {
	x := uintptr(p)
	return unsafe.Pointer(x ^ 0)
}
