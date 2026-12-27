//go:build llgo && !freestanding && arm64

package runtime

import (
	"internal/abi"
	"unsafe"
)

// ARM64 AAPCS64 dispatch for runtime.reflectcall.
//
// LLGo compiles Go functions with LLVM's default AAPCS64 calling convention:
//   - Integer args 0..7 in x0..x7, float args 0..7 in d0..d7, overflow/byval on stack.
//   - Aggregate returns <= 64 B directly in x0..x7 / d0..d7; > 64 B via sret in x8.
// Using normal Go indirect function calls automatically sets gTLS.closureCtx via
// runtime.setClosureCtx(fn), dereferences *funcval, and allows Stage 5 stackless
// coroutine suspension if the reflected callee blocks on channels/mutexes/timers.

func rtReflectCallDispatch(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8) {
	var packed rtReflectPackedArgs
	packed.maxIntRegs = 8
	packed.maxFloatRegs = 8
	packed.darwinARM64 = GOOS == "darwin" || GOOS == "ios"

	if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &packed) {
		rtReflectPackARM64Fallback(regArgs, stackArgs, stackRetOffset, info, &packed)
	}
	if packed.overflow {
		rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
		return
	}

	a0, a1, a2, a3 := packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3]
	a4, a5, a6, a7 := packed.ints[4], packed.ints[5], packed.ints[6], packed.ints[7]

	f0 := rtReflectBitsToFloat64(packed.floats[0])
	f1 := rtReflectBitsToFloat64(packed.floats[1])
	f2 := rtReflectBitsToFloat64(packed.floats[2])
	f3 := rtReflectBitsToFloat64(packed.floats[3])
	f4 := rtReflectBitsToFloat64(packed.floats[4])
	f5 := rtReflectBitsToFloat64(packed.floats[5])
	f6 := rtReflectBitsToFloat64(packed.floats[6])
	f7 := rtReflectBitsToFloat64(packed.floats[7])
	stk := &packed.stk

	switch shape {
	case rtRetShapeSRet:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(
			a0, a1, a2, a3, a4, a5, a6, a7,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&res[0]), unsafe.Sizeof(res), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			} else {
				for i := 0; i < len(regArgs.Ints); i++ {
					regArgs.Ints[i] = res[i]
				}
			}
		}

	case rtRetShapeInt8:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, r4, r5, r6, r7 := f(
			a0, a1, a2, a3, a4, a5, a6, a7,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		buf := [8]uintptr{r0, r1, r2, r3, r4, r5, r6, r7}
		if info.retHasPad && rtReflectUnpackRegsToGoABI(info.ftyp, buf[:], nil, stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			return
		}
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2], regArgs.Ints[3] = r0, r1, r2, r3
		regArgs.Ints[4], regArgs.Ints[5], regArgs.Ints[6], regArgs.Ints[7] = r4, r5, r6, r7
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
		}

	case rtRetShapeFloat8:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (float64, float64, float64, float64, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(
			a0, a1, a2, a3, a4, a5, a6, a7,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		regArgs.Floats[0] = rtReflectFloat64ToBits(rf0)
		regArgs.Floats[1] = rtReflectFloat64ToBits(rf1)
		regArgs.Floats[2] = rtReflectFloat64ToBits(rf2)
		regArgs.Floats[3] = rtReflectFloat64ToBits(rf3)
		regArgs.Floats[4] = rtReflectFloat64ToBits(rf4)
		regArgs.Floats[5] = rtReflectFloat64ToBits(rf5)
		regArgs.Floats[6] = rtReflectFloat64ToBits(rf6)
		regArgs.Floats[7] = rtReflectFloat64ToBits(rf7)
		if stackArgsSize > stackRetOffset {
			buf := [8]uint64{
				regArgs.Floats[0], regArgs.Floats[1], regArgs.Floats[2], regArgs.Floats[3],
				regArgs.Floats[4], regArgs.Floats[5], regArgs.Floats[6], regArgs.Floats[7],
			}
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
		}

	default:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, rf0, rf1, rf2, rf3 := f(
			a0, a1, a2, a3, a4, a5, a6, a7,
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		intBuf := [4]uintptr{r0, r1, r2, r3}
		fltBuf := [4]uint64{
			rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1),
			rtReflectFloat64ToBits(rf2), rtReflectFloat64ToBits(rf3),
		}
		if info.retHasPad && rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			return
		}
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2], regArgs.Ints[3] = r0, r1, r2, r3
		regArgs.Floats[0], regArgs.Floats[1], regArgs.Floats[2], regArgs.Floats[3] = fltBuf[0], fltBuf[1], fltBuf[2], fltBuf[3]
		if stackArgsSize > stackRetOffset {
			if info.retIntWords == 0 && info.retFloatWords > 0 {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&fltBuf[0]), unsafe.Sizeof(fltBuf))
			} else {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&intBuf[0]), unsafe.Sizeof(intBuf))
			}
		}
	}
}

func rtReflectPackARM64Fallback(regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32, info rtReflectSigInfo, dst *rtReflectPackedArgs) {
	*dst = rtReflectPackedArgs{maxIntRegs: 8, maxFloatRegs: 8}
	for i := 0; i < 8; i++ {
		dst.ints[i] = regArgs.Ints[i]
		dst.floats[i] = regArgs.Floats[i]
	}
	hasHighInts := info.argIntWords > 8
	if !hasHighInts {
		for i := 8; i < len(regArgs.Ints); i++ {
			if regArgs.Ints[i] != 0 {
				hasHighInts = true
				break
			}
		}
	}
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
		rtRuntimeErrorPanic("runtime.reflectcall: simultaneous int (>8) and float (>8) register overflow unsupported")
		return
	}
	if hasHighFloats {
		nFl := len(regArgs.Floats) - 8
		if info.argFloatWords > 8 && info.argFloatWords-8 < nFl {
			nFl = info.argFloatWords - 8
		}
		for i := 0; i < nFl; i++ {
			dst.stk[i] = uintptr(regArgs.Floats[8+i])
		}
		if stackRetOffset > 0 {
			var tail [16]uintptr
			rtReflectLoadStackWords(stackArgs, stackRetOffset, &tail)
			tailWords := int((uintptr(stackRetOffset) + unsafe.Sizeof(uintptr(0)) - 1) / unsafe.Sizeof(uintptr(0)))
			if nFl+tailWords > len(dst.stk) {
				dst.overflow = true
				return
			}
			for i := 0; i < tailWords; i++ {
				dst.stk[nFl+i] = tail[i]
			}
		}
		return
	}
	if stackRetOffset == 0 {
		for i := 0; i < 8; i++ {
			dst.stk[i] = regArgs.Ints[8+i]
		}
	} else if hasHighInts {
		for i := 0; i < 8; i++ {
			dst.stk[i] = regArgs.Ints[8+i]
		}
		var tail [16]uintptr
		rtReflectLoadStackWords(stackArgs, stackRetOffset, &tail)
		tailWords := int((uintptr(stackRetOffset) + unsafe.Sizeof(uintptr(0)) - 1) / unsafe.Sizeof(uintptr(0)))
		if 8+tailWords > len(dst.stk) {
			dst.overflow = true
			return
		}
		for i := 0; i < tailWords; i++ {
			dst.stk[8+i] = tail[i]
		}
	} else {
		rtReflectLoadStackWords(stackArgs, stackRetOffset, &dst.stk)
	}
}
