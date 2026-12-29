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
	needWide := sretKind != rtReflectSRetKindInline ||
		(nReg == 0 && uintptr(stackRetOffset) > unsafe.Sizeof(args)) ||
		nReg > len(args)

	if needWide {
		var packed rtReflectPackedArgs
		headWords := 4
		if shape == rtRetShapeSRet {
			headWords = 3
		}
		ws := unsafe.Sizeof(uintptr(0))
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
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&res[0]), unsafe.Sizeof(res), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			} else {
				for i := 0; i < nReg; i++ {
					ints[i] = res[i]
				}
			}
		}
		return
	}

	var f func(
		uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	) (uintptr, uintptr)
	*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
	r0, r1 := f(
		args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
		args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
	)
	if nReg >= 1 {
		ints[0] = r0
	}
	if nReg >= 2 {
		ints[1] = r1
	}
	if stackArgsSize > stackRetOffset {
		buf := [2]uintptr{r0, r1}
		rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
	}
}
