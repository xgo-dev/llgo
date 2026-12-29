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
	_ = info
	var args [16]uintptr
	ints := regArgs.Ints[:]
	nReg := len(ints)
	if nReg > len(args) {
		nReg = len(args)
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
		) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(
			args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7],
			args[8], args[9], args[10], args[11], args[12], args[13], args[14], args[15],
		)
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		} else {
			for i := 0; i < nReg; i++ {
				ints[i] = res[i]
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
