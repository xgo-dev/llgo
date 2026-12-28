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
// overflow/byval args on stack. Returns of <= 3 integer words and <= 4 float
// words occupy rax/rdx/rcx and xmm0/xmm1/st0/st1 directly; >= 4 integer return
// words, >= 5 float return words, or > 64 B aggregates use an sret pointer in
// rdi (reducing the remaining integer argument registers to 5: rsi..r9).

func rtReflectCallDispatch(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8) {
	usesSRet := shape == rtRetShapeSRet || shape == rtRetShapeInt8 || shape == rtRetShapeFloat8
	maxIntRegs := 6
	if usesSRet {
		maxIntRegs = 5
	}

	var packed rtReflectPackedArgs
	packed.maxIntRegs = maxIntRegs
	packed.maxFloatRegs = 8

	if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &packed) {
		rtReflectPackAMD64Fallback(regArgs, stackArgs, stackRetOffset, info, maxIntRegs, &packed)
	}
	if packed.overflow {
		rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 16-word buffer")
		return
	}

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
			uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(
			packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3], packed.ints[4],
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
			uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, r4, r5, r6, r7 := f(
			packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3], packed.ints[4],
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		buf := [8]uintptr{r0, r1, r2, r3, r4, r5, r6, r7}
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2], regArgs.Ints[3] = r0, r1, r2, r3
			regArgs.Ints[4], regArgs.Ints[5], regArgs.Ints[6], regArgs.Ints[7] = r4, r5, r6, r7
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
			}
		}

	case rtRetShapeFloat3:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2 := f(
			packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3], packed.ints[4], packed.ints[5],
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		intBuf := [3]uintptr{r0, r1, r2}
		fltBuf := [3]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1), rtReflectFloat64ToBits(rf2)}
		if rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			return
		}
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2] = r0, r1, r2
		regArgs.Floats[0], regArgs.Floats[1], regArgs.Floats[2] = fltBuf[0], fltBuf[1], fltBuf[2]
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&fltBuf[0]), unsafe.Sizeof(fltBuf))
		}

	case rtRetShapeFloat4:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2, rf3 := f(
			packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3], packed.ints[4], packed.ints[5],
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		intBuf := [3]uintptr{r0, r1, r2}
		fltBuf := [4]uint64{
			rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1),
			rtReflectFloat64ToBits(rf2), rtReflectFloat64ToBits(rf3),
		}
		if rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			return
		}
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2] = r0, r1, r2
		regArgs.Floats[0], regArgs.Floats[1], regArgs.Floats[2], regArgs.Floats[3] = fltBuf[0], fltBuf[1], fltBuf[2], fltBuf[3]
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&fltBuf[0]), unsafe.Sizeof(fltBuf))
		}

	case rtRetShapeFloat8:
		var f func(
			uintptr, uintptr, uintptr, uintptr, uintptr,
			float64, float64, float64, float64, float64, float64, float64, float64,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) (float64, float64, float64, float64, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(
			packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3], packed.ints[4],
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		buf := [8]uint64{
			rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1),
			rtReflectFloat64ToBits(rf2), rtReflectFloat64ToBits(rf3),
			rtReflectFloat64ToBits(rf4), rtReflectFloat64ToBits(rf5),
			rtReflectFloat64ToBits(rf6), rtReflectFloat64ToBits(rf7),
		}
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			for i := 0; i < 8; i++ {
				regArgs.Floats[i] = buf[i]
			}
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
			}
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
			packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3], packed.ints[4], packed.ints[5],
			f0, f1, f2, f3, f4, f5, f6, f7,
			stk[0], stk[1], stk[2], stk[3], stk[4], stk[5], stk[6], stk[7],
			stk[8], stk[9], stk[10], stk[11], stk[12], stk[13], stk[14], stk[15],
		)
		intBuf := [3]uintptr{r0, r1, r2}
		fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
		if rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			return
		}
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2] = r0, r1, r2
		regArgs.Floats[0], regArgs.Floats[1] = fltBuf[0], fltBuf[1]
		if stackArgsSize > stackRetOffset {
			if info.retIntWords == 0 && info.retFloatWords > 0 {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&fltBuf[0]), unsafe.Sizeof(fltBuf))
			} else {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&intBuf[0]), unsafe.Sizeof(intBuf))
			}
		}
	}
}

func rtReflectPackAMD64Fallback(regArgs *abi.RegArgs, stackArgs unsafe.Pointer, stackRetOffset uint32, info rtReflectSigInfo, maxIntRegs int, dst *rtReflectPackedArgs) {
	*dst = rtReflectPackedArgs{maxIntRegs: maxIntRegs, maxFloatRegs: 8}
	for i := 0; i < maxIntRegs; i++ {
		dst.ints[i] = regArgs.Ints[i]
	}
	for i := 0; i < 8; i++ {
		dst.floats[i] = regArgs.Floats[i]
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
