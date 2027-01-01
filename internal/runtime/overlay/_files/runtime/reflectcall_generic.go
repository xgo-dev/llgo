//go:build llgo && !freestanding && !arm64 && !amd64 && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Generic fallback dispatch for runtime.reflectcall on non-arm64/non-amd64
// native targets (such as linux/386 and linux/arm), avoiding constant indexing
// into regArgs.Ints/Floats which have length 0 on stack-only ABI targets.

func rtReflectCallDispatch(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8) {
	var sretKind uint8
	if shape == rtRetShapeSRet {
		sretKind = rtReflectClassifySRet(info, stackArgsSize, stackRetOffset)
		if sretKind == rtReflectSRetKindOver {
			rtRuntimeErrorPanic("runtime.reflectcall: stack return frame exceeds 16 KiB buffer")
			return
		}
	}

	var args [rtReflectInlineWords]uintptr
	ints := regArgs.Ints[:]
	nReg := len(ints)
	ws := unsafe.Sizeof(uintptr(0))

	// On 386 (stack-only C ABI), pack all Go arguments into a single flat
	// declaration-ordered 32-bit word stream so sub-word scalars (byte/bool/
	// int16) occupy 4-byte stack slots and >64B aggregates pack contiguously.
	if GOARCH == "386" {
		var flat rtReflectPackedArgs
		if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &flat) {
			flat = rtReflectPackedArgs{}
			if stackArgs != nil && stackRetOffset > 0 {
				flat.pushStackBytes(stackArgs, uintptr(stackRetOffset))
			}
		}
		if flat.overflow {
			rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16 KiB buffer")
			return
		}
		if len(flat.stkDyn) > 0 || sretKind != rtReflectSRetKindInline {
			var wide rtReflectPackedArgs
			headWords := 4
			if shape == rtRetShapeSRet {
				headWords = 3
			}
			headBytes := uintptr(headWords) * ws
			var src unsafe.Pointer
			if len(flat.stkDyn) > 0 {
				src = unsafe.Pointer(&flat.stkDyn[0])
			} else {
				src = unsafe.Pointer(&flat.stk[0])
			}
			n := flat.stkBytes
			if n <= headBytes {
				if n > 0 {
					memmove(unsafe.Pointer(&wide.ints[0]), src, n)
				}
			} else {
				memmove(unsafe.Pointer(&wide.ints[0]), src, headBytes)
				wide.pushStackBytes(unsafe.Add(src, headBytes), n-headBytes)
			}
			if wide.overflow {
				rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16 KiB buffer")
				return
			}
			rtReflectCallDispatchWide(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, sretKind, &wide)
			return
		}
		args = flat.stk
	} else {
		needWide := sretKind != rtReflectSRetKindInline ||
			(nReg == 0 && uintptr(stackRetOffset) > unsafe.Sizeof(args)) ||
			nReg > len(args)

		if needWide {
			var packed rtReflectPackedArgs
			headWords := 4
			if shape == rtRetShapeSRet {
				headWords = 3
			}
			headBytes := uintptr(headWords) * ws
			if nReg > 0 {
				for i := 0; i < nReg; i++ {
					if i < headWords {
						packed.ints[i] = ints[i]
					} else {
						packed.pushStackWord(ints[i])
					}
				}
				if stackArgs != nil && stackRetOffset > 0 {
					packed.pushStackBytes(stackArgs, uintptr(stackRetOffset))
				}
			} else if stackArgs != nil && stackRetOffset > 0 {
				n := uintptr(stackRetOffset)
				if n <= headBytes {
					memmove(unsafe.Pointer(&packed.ints[0]), stackArgs, n)
				} else {
					memmove(unsafe.Pointer(&packed.ints[0]), stackArgs, headBytes)
					packed.pushStackBytes(unsafe.Add(stackArgs, headBytes), n-headBytes)
				}
			}
			if packed.overflow {
				rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16 KiB buffer")
				return
			}
			rtReflectCallDispatchWide(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, sretKind, &packed)
			return
		}

		for i := 0; i < nReg; i++ {
			args[i] = ints[i]
		}
		if nReg == 0 && stackRetOffset > 0 {
			rtReflectLoadStackWords(stackArgs, stackRetOffset, &args)
		}
	}

	if shape == rtRetShapeSRet {
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) [rtReflectInlineSRetWords]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(
			args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
			args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
		)
		rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		return
	}

	if GOARCH == "386" {
		switch shape {
		case rtRetShapeFloat1:
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			) (uintptr, uintptr, uintptr, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0 := f(
				args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
				args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
			)
			intBuf := [3]uintptr{r0, r1, r2}
			fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
			rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			return
		case rtRetShapeFloat2:
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(
				args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
				args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
			)
			intBuf := [3]uintptr{r0, r1, r2}
			fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
			rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			return
		default:
			var f func(
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
				uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			) (uintptr, uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2 := f(
				args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
				args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
			)
			intBuf := [3]uintptr{r0, r1, r2}
			rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			return
		}
	}

	switch shape {
	case rtRetShapeFloat1:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, rf0 := f(
			args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
			args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
		)
		intBuf := [4]uintptr{r0, r1, r2, r3}
		fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
		rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
	case rtRetShapeFloat2:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, rf0, rf1 := f(
			args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
			args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
		)
		intBuf := [4]uintptr{r0, r1, r2, r3}
		fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
		rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
	default:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3 := f(
			args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
			args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
		)
		intBuf := [4]uintptr{r0, r1, r2, r3}
		rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
	}
}
