//go:build llgo && !freestanding && amd64 && windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Windows x64 (Win64) dispatch for runtime.reflectcall.
//
// Win64 assigns registers strictly by parameter position (rcx/xmm0, rdx/xmm1,
// r8/xmm2, r9/xmm3; only 4 register slots total) rather than independent int
// and float banks like System V AMD64. Passing a synthetic (6*int, 8*float)
// signature would misplace interleaved float/int arguments on Win64; instead,
// forward the integer register args + overflow/stack slots directly and
// panic cleanly if floating-point register arguments are present until a
// position-indexed Win64 trampoline is added.

func rtReflectCallDispatch(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8) {
	if info.argFloatWords > 0 {
		rtRuntimeErrorPanic("runtime.reflectcall: floating-point arguments are not yet supported on windows/amd64")
		return
	}
	for i := 0; i < len(regArgs.Floats); i++ {
		if regArgs.Floats[i] != 0 {
			rtRuntimeErrorPanic("runtime.reflectcall: floating-point arguments are not yet supported on windows/amd64")
			return
		}
	}

	usesSRet := shape == rtRetShapeSRet
	maxIntRegs := 4
	if usesSRet {
		maxIntRegs = 3
	}

	var packed rtReflectPackedArgs
	packed.maxIntRegs = maxIntRegs
	packed.win64 = true

	if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &packed) {
		rtReflectPackWin64Fallback(regArgs, stackArgs, stackRetOffset, info, maxIntRegs, &packed)
	}
	if packed.hasFloatOnWin {
		rtRuntimeErrorPanic("runtime.reflectcall: floating-point arguments are not yet supported on windows/amd64")
		return
	}
	if packed.overflow {
		rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
		return
	}
	stk := &packed.stk

	if usesSRet {
		var f func(
			uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(
			packed.ints[0], packed.ints[1], packed.ints[2],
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
		return
	}

	var f func(
		uintptr, uintptr, uintptr, uintptr,
		uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	) uintptr
	*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
	r0 := f(
		packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3],
		stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
		stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
	)
	regArgs.Ints[0] = r0
	if stackArgsSize > stackRetOffset {
		buf := [1]uintptr{r0}
		rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
	}
}

func rtReflectPackWin64Fallback(regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32, info rtReflectSigInfo, maxIntRegs int, dst *rtReflectPackedArgs) {
	*dst = rtReflectPackedArgs{maxIntRegs: maxIntRegs, win64: true}
	for i := 0; i < maxIntRegs; i++ {
		dst.ints[i] = regArgs.Ints[i]
	}
	hasHighInts := info.argIntWords > maxIntRegs
	if !hasHighInts {
		for i := maxIntRegs; i < len(regArgs.Ints); i++ {
			if regArgs.Ints[i] != 0 {
				hasHighInts = true
				break
			}
		}
	}
	nHigh := len(regArgs.Ints) - maxIntRegs
	if stackRetOffset == 0 {
		for i := 0; i < nHigh; i++ {
			dst.stk[i] = regArgs.Ints[maxIntRegs+i]
		}
	} else if hasHighInts {
		for i := 0; i < nHigh; i++ {
			dst.stk[i] = regArgs.Ints[maxIntRegs+i]
		}
		var tail [16]uintptr
		rtReflectLoadStackWords(stackArgs, stackRetOffset, &tail)
		tailWords := int((uintptr(stackRetOffset) + unsafe.Sizeof(uintptr(0)) - 1) / unsafe.Sizeof(uintptr(0)))
		if nHigh+tailWords > len(dst.stk) {
			dst.overflow = true
			return
		}
		for i := 0; i < tailWords; i++ {
			dst.stk[nHigh+i] = tail[i]
		}
	} else {
		rtReflectLoadStackWords(stackArgs, stackRetOffset, &dst.stk)
	}
}
