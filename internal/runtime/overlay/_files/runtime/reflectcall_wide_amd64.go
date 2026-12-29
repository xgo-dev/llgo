//go:build llgo && !freestanding && amd64 && !windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Wide-stack System V AMD64 dispatch for runtime.reflectcall (> 16 stack
// words, up to 1024 words / 8 KiB).

func rtReflectCallDispatchWideAMD64(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8, packed *rtReflectPackedArgs) {
	switch {
	case packed.stkBytes <= 64*8:
		var w [64]uintptr
		memmove(unsafe.Pointer(&w[0]), unsafe.Pointer(&packed.stkDyn[0]), packed.stkBytes)
		rtReflectCallWideAMD64_64(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, packed, &w)
	case packed.stkBytes <= 256*8:
		var w [256]uintptr
		memmove(unsafe.Pointer(&w[0]), unsafe.Pointer(&packed.stkDyn[0]), packed.stkBytes)
		rtReflectCallWideAMD64_256(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, packed, &w)
	default:
		var w [1024]uintptr
		memmove(unsafe.Pointer(&w[0]), unsafe.Pointer(&packed.stkDyn[0]), packed.stkBytes)
		rtReflectCallWideAMD64_1024(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, packed, &w)
	}
}

func rtReflectFinishWideAMD64(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8,
	r0, r1, r2, r3, r4, r5, r6, r7 uintptr,
	rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 float64,
	sretBuf *[32]uintptr,
) {
	switch shape {
	case rtRetShapeSRet:
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&sretBuf[0]), unsafe.Sizeof(*sretBuf), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&sretBuf[0]), unsafe.Sizeof(*sretBuf))
			} else {
				for i := 0; i < len(regArgs.Ints); i++ {
					regArgs.Ints[i] = sretBuf[i]
				}
			}
		}
	case rtRetShapeInt8:
		buf := [8]uintptr{r0, r1, r2, r3, r4, r5, r6, r7}
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2], regArgs.Ints[3] = r0, r1, r2, r3
			regArgs.Ints[4], regArgs.Ints[5], regArgs.Ints[6], regArgs.Ints[7] = r4, r5, r6, r7
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
			}
		}
	case rtRetShapeFloat3:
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
		intBuf := [3]uintptr{r0, r1, r2}
		fltBuf := [4]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1), rtReflectFloat64ToBits(rf2), rtReflectFloat64ToBits(rf3)}
		if rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			return
		}
		regArgs.Ints[0], regArgs.Ints[1], regArgs.Ints[2] = r0, r1, r2
		regArgs.Floats[0], regArgs.Floats[1], regArgs.Floats[2], regArgs.Floats[3] = fltBuf[0], fltBuf[1], fltBuf[2], fltBuf[3]
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&fltBuf[0]), unsafe.Sizeof(fltBuf))
		}
	case rtRetShapeFloat8:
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

func rtReflectCallWideAMD64_64(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8, p *rtReflectPackedArgs, w *[64]uintptr) {
	f0, f1, f2, f3 := rtReflectBitsToFloat64(p.floats[0]), rtReflectBitsToFloat64(p.floats[1]), rtReflectBitsToFloat64(p.floats[2]), rtReflectBitsToFloat64(p.floats[3])
	f4, f5, f6, f7 := rtReflectBitsToFloat64(p.floats[4]), rtReflectBitsToFloat64(p.floats[5]), rtReflectBitsToFloat64(p.floats[6]), rtReflectBitsToFloat64(p.floats[7])
	switch shape {
	case rtRetShapeSRet:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [64]uintptr) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, &res)
	case rtRetShapeInt8:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [64]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil)
	case rtRetShapeFloat3:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [64]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil)
	case rtRetShapeFloat4:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [64]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil)
	case rtRetShapeFloat8:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [64]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil)
	default:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [64]uintptr) (uintptr, uintptr, uintptr, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil)
	}
}

func rtReflectCallWideAMD64_256(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8, p *rtReflectPackedArgs, w *[256]uintptr) {
	f0, f1, f2, f3 := rtReflectBitsToFloat64(p.floats[0]), rtReflectBitsToFloat64(p.floats[1]), rtReflectBitsToFloat64(p.floats[2]), rtReflectBitsToFloat64(p.floats[3])
	f4, f5, f6, f7 := rtReflectBitsToFloat64(p.floats[4]), rtReflectBitsToFloat64(p.floats[5]), rtReflectBitsToFloat64(p.floats[6]), rtReflectBitsToFloat64(p.floats[7])
	switch shape {
	case rtRetShapeSRet:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [256]uintptr) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, &res)
	case rtRetShapeInt8:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [256]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil)
	case rtRetShapeFloat3:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [256]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil)
	case rtRetShapeFloat4:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [256]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil)
	case rtRetShapeFloat8:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [256]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil)
	default:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [256]uintptr) (uintptr, uintptr, uintptr, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil)
	}
}

func rtReflectCallWideAMD64_1024(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8, p *rtReflectPackedArgs, w *[1024]uintptr) {
	f0, f1, f2, f3 := rtReflectBitsToFloat64(p.floats[0]), rtReflectBitsToFloat64(p.floats[1]), rtReflectBitsToFloat64(p.floats[2]), rtReflectBitsToFloat64(p.floats[3])
	f4, f5, f6, f7 := rtReflectBitsToFloat64(p.floats[4]), rtReflectBitsToFloat64(p.floats[5]), rtReflectBitsToFloat64(p.floats[6]), rtReflectBitsToFloat64(p.floats[7])
	switch shape {
	case rtRetShapeSRet:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [1024]uintptr) [32]uintptr
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, &res)
	case rtRetShapeInt8:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [1024]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil)
	case rtRetShapeFloat3:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [1024]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil)
	case rtRetShapeFloat4:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [1024]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil)
	case rtRetShapeFloat8:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [1024]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil)
	default:
		var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [1024]uintptr) (uintptr, uintptr, uintptr, float64, float64)
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *w)
		rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil)
	}
}
