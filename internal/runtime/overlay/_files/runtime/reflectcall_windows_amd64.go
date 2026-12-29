//go:build llgo && !freestanding && amd64 && windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Windows x64 (Win64) position-indexed dispatch for runtime.reflectcall.
//
// Win64 assigns argument registers strictly by parameter position
// (rcx/xmm0, rdx/xmm1, r8/xmm2, r9/xmm3; 4 register slots total, or 3 when a
// hidden sret pointer occupies rcx). A 4-bit (or 3-bit for sret) float-slot
// mask selects the exact native Win64 signature directly inside
// rtReflectCallDispatch in pure Go with zero assembly, supporting arbitrary
// mixes of int/pointer/float32/float64/complex arguments and all LLVM
// RetCC_X86_64_C return shapes without introducing extra $resume helpers.

func rtReflectCallDispatch(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8) {
	usesSRet := shape == rtRetShapeSRet || shape == rtRetShapeInt8 || shape == rtRetShapeFloat8
	maxIntRegs := 4
	if usesSRet {
		maxIntRegs = 3
	}

	var packed rtReflectPackedArgs
	packed.maxIntRegs = maxIntRegs
	packed.win64 = true
	packed.nativeC = info.nativeC

	if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &packed) {
		rtReflectPackWin64Fallback(regArgs, stackArgs, stackRetOffset, info, maxIntRegs, &packed)
	}
	if packed.overflow {
		rtRuntimeErrorPanic("runtime.reflectcall: stack argument frame exceeds 128-word Win64 buffer")
		return
	}
	var sretKind uint8
	if usesSRet {
		sretKind = rtReflectClassifySRet(info, stackArgsSize, stackRetOffset)
		if sretKind == rtReflectSRetKindOver {
			rtRuntimeErrorPanic("runtime.reflectcall: stack return frame exceeds 16 KiB buffer")
			return
		}
	}
	if len(packed.stkDyn) > 0 || sretKind != rtReflectSRetKindInline {
		rtReflectCallDispatchWide(fn, stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, sretKind, &packed)
		return
	}

	i0, i1, i2, i3 := packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3]
	f0 := rtReflectBitsToFloat64(packed.floats[0])
	f1 := rtReflectBitsToFloat64(packed.floats[1])
	f2 := rtReflectBitsToFloat64(packed.floats[2])
	f3 := rtReflectBitsToFloat64(packed.floats[3])
	s := &packed.stk

	if usesSRet {
		var res [32]uintptr
		switch packed.winFloatMask & 7 {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, i1, i2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, i1, i2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, f1, i2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, f1, i2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, i1, f2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, i1, f2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, f1, f2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		default:
			var f func(float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) [32]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, f1, f2, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		}
		if len(packed.winScratchDyn) > 0 {
			KeepAlive(packed.winScratchDyn)
		}
		if !rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&res[0]), unsafe.Sizeof(res), stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			} else if shape == rtRetShapeFloat8 {
				for i := 0; i < 8 && i < len(regArgs.Floats); i++ {
					regArgs.Floats[i] = uint64(res[i])
				}
			} else {
				for i := 0; i < len(regArgs.Ints); i++ {
					regArgs.Ints[i] = res[i]
				}
			}
		}
		return
	}

	mask := packed.winFloatMask & 15
	switch shape {
	case rtRetShapeFloat3:
		var r0, r1, r2 uintptr
		var rf0, rf1, rf2 float64
		switch mask {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 7:
			var f func(float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 8:
			var f func(uintptr, uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 9:
			var f func(float64, uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 10:
			var f func(uintptr, float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 11:
			var f func(float64, float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 12:
			var f func(uintptr, uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 13:
			var f func(float64, uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 14:
			var f func(uintptr, float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		default:
			var f func(float64, float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		}
		if len(packed.winScratchDyn) > 0 {
			KeepAlive(packed.winScratchDyn)
		}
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
		var r0, r1, r2 uintptr
		var rf0, rf1, rf2, rf3 float64
		switch mask {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 7:
			var f func(float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 8:
			var f func(uintptr, uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 9:
			var f func(float64, uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 10:
			var f func(uintptr, float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 11:
			var f func(float64, float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 12:
			var f func(uintptr, uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 13:
			var f func(float64, uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 14:
			var f func(uintptr, float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		default:
			var f func(float64, float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		}
		if len(packed.winScratchDyn) > 0 {
			KeepAlive(packed.winScratchDyn)
		}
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
	default:
		var r0, r1, r2 uintptr
		var rf0, rf1 float64
		switch mask {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, i2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 7:
			var f func(float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, f2, i3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 8:
			var f func(uintptr, uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 9:
			var f func(float64, uintptr, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 10:
			var f func(uintptr, float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 11:
			var f func(float64, float64, uintptr, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, i2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 12:
			var f func(uintptr, uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 13:
			var f func(float64, uintptr, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		case 14:
			var f func(uintptr, float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		default:
			var f func(float64, float64, float64, float64, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, f2, f3, s[0], s[1], s[2], s[3], s[4], s[5], s[6], s[7], s[8], s[9], s[10], s[11], s[12], s[13], s[14], s[15])
		}
		if len(packed.winScratchDyn) > 0 {
			KeepAlive(packed.winScratchDyn)
		}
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
			dst.pushStackWord(regArgs.Ints[maxIntRegs+i])
		}
	} else if hasHighInts {
		for i := 0; i < nHigh; i++ {
			dst.pushStackWord(regArgs.Ints[maxIntRegs+i])
		}
		dst.pushStackBytes(stackArgs, uintptr(stackRetOffset))
	} else {
		dst.pushStackBytes(stackArgs, uintptr(stackRetOffset))
	}
}
