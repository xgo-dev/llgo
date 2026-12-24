//go:build llgo && !freestanding && amd64 && !windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

// AMD64 System V (Linux/Darwin/BSD) dispatch for runtime.reflectcall.
//
// On System V AMD64, LLVM's default C calling convention passes integer args
// 0..5 in rdi, rsi, rdx, rcx, r8, r9, float args 0..7 in xmm0..xmm7, and
// overflow/byval args on stack. Returns of <= 3 integer words and <= 2 float
// words occupy rax/rdx/rcx and xmm0/xmm1 directly; >= 4 integer return words
// or > 64 B aggregates use an sret pointer in rdi.

func rtReflectCallDispatch(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8) {
	a0, a1, a2 := regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2]
	a3, a4, a5 := regArgs.Ints[3], regArgs.Ints[4], regArgs.Ints[5]

	f0 := rtReflectBitsToFloat64(regArgs.Floats[0])
	f1 := rtReflectBitsToFloat64(regArgs.Floats[1])
	f2 := rtReflectBitsToFloat64(regArgs.Floats[2])
	f3 := rtReflectBitsToFloat64(regArgs.Floats[3])
	f4 := rtReflectBitsToFloat64(regArgs.Floats[4])
	f5 := rtReflectBitsToFloat64(regArgs.Floats[5])
	f6 := rtReflectBitsToFloat64(regArgs.Floats[6])
	f7 := rtReflectBitsToFloat64(regArgs.Floats[7])

	hasHighInts := info.argIntWords > 6 || regArgs.Ints[6] != 0 || regArgs.Ints[7] != 0 || regArgs.Ints[8] != 0
	hasHighFloats := info.argFloatWords > 8
	if !hasHighFloats {
		for i := 8; i < len(regArgs.Floats); i++ {
			if regArgs.Floats[i] != 0 {
				hasHighFloats = true
				break
			}
		}
	}
	if hasHighInts && hasHighFloats {
		rtRuntimeErrorPanic("runtime.reflectcall: simultaneous int (>6) and float (>8) register overflow unsupported")
		return
	}

	var stk [16]uintptr
	if hasHighFloats {
		nFl := len(regArgs.Floats) - 8
		if info.argFloatWords > 8 && info.argFloatWords-8 < nFl {
			nFl = info.argFloatWords - 8
		}
		for i := 0; i < nFl; i++ {
			stk[i] = uintptr(regArgs.Floats[8+i])
		}
		if stackRetOffset > 0 {
			var tail [16]uintptr
			rtReflectLoadStackWords(stackArgs, stackRetOffset, &tail)
			tailWords := int((uintptr(stackRetOffset) + unsafe.Sizeof(uintptr(0)) - 1) / unsafe.Sizeof(uintptr(0)))
			if nFl+tailWords > len(stk) {
				rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
				return
			}
			for i := 0; i < tailWords; i++ {
				stk[nFl+i] = tail[i]
			}
		}
	} else if stackRetOffset == 0 {
		stk[0] = regArgs.Ints[6]
		stk[1] = regArgs.Ints[7]
		stk[2] = regArgs.Ints[8]
	} else if hasHighInts {
		stk[0] = regArgs.Ints[6]
		stk[1] = regArgs.Ints[7]
		stk[2] = regArgs.Ints[8]
		var tail [16]uintptr
		rtReflectLoadStackWords(stackArgs, stackRetOffset, &tail)
		tailWords := int((uintptr(stackRetOffset) + unsafe.Sizeof(uintptr(0)) - 1) / unsafe.Sizeof(uintptr(0)))
		if 3+tailWords > len(stk) {
			rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
			return
		}
		for i := 0; i < tailWords; i++ {
			stk[3+i] = tail[i]
		}
	} else {
		rtReflectLoadStackWords(stackArgs, stackRetOffset, &stk)
	}

	switch shape {
	case rtRetShapeSRet:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(
			a0, a1, a2, a3, a4, a5,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		} else {
			for i := 0; i < len(regArgs.Ints); i++ {
				regArgs.Ints[i] = res[i]
			}
		}

	case rtRetShapeInt8:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, r4, r5, r6, r7 := f(
			a0, a1, a2, a3, a4, a5,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2], regArgs.Ints[3] = r0, r1, r2, r3
		regArgs.Ints[4], regArgs.Ints[5], regArgs.Ints[6], regArgs.Ints[7] = r4, r5, r6, r7
		if stackArgsSize > stackRetOffset {
			buf := [8]uintptr{r0, r1, r2, r3, r4, r5, r6, r7}
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
		}

	default:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1 := f(
			a0, a1, a2, a3, a4, a5,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2] = r0, r1, r2
		regArgs.Floats[0] = rtReflectFloat64ToBits(rf0)
		regArgs.Floats[1] = rtReflectFloat64ToBits(rf1)
		if stackArgsSize > stackRetOffset {
			if info.retIntWords == 0 && info.retFloatWords > 0 {
				buf := [2]uint64{regArgs.Floats[0], regArgs.Floats[1]}
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
			} else {
				buf := [3]uintptr{r0, r1, r2}
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
			}
		}
	}
}
