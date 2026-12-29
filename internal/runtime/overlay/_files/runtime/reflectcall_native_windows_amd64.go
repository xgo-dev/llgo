//go:build llgo && !freestanding && amd64 && windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

//llgo:cdecl
type rtWin64SRet0 func(uintptr, uintptr, uintptr) [2]uintptr

//llgo:cdecl
type rtWin64SRet1 func(float64, uintptr, uintptr) [2]uintptr

//llgo:cdecl
type rtWin64SRet2 func(uintptr, float64, uintptr) [2]uintptr

//llgo:cdecl
type rtWin64SRet3 func(float64, float64, uintptr) [2]uintptr

//llgo:cdecl
type rtWin64SRet4 func(uintptr, uintptr, float64) [2]uintptr

//llgo:cdecl
type rtWin64SRet5 func(float64, uintptr, float64) [2]uintptr

//llgo:cdecl
type rtWin64SRet6 func(uintptr, float64, float64) [2]uintptr

//llgo:cdecl
type rtWin64SRet7 func(float64, float64, float64) [2]uintptr

//llgo:cdecl
type rtWin64Int0 func(uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:cdecl
type rtWin64Int1 func(float64, uintptr, uintptr, uintptr) uintptr

//llgo:cdecl
type rtWin64Int2 func(uintptr, float64, uintptr, uintptr) uintptr

//llgo:cdecl
type rtWin64Int3 func(float64, float64, uintptr, uintptr) uintptr

//llgo:cdecl
type rtWin64Int4 func(uintptr, uintptr, float64, uintptr) uintptr

//llgo:cdecl
type rtWin64Int5 func(float64, uintptr, float64, uintptr) uintptr

//llgo:cdecl
type rtWin64Int6 func(uintptr, float64, float64, uintptr) uintptr

//llgo:cdecl
type rtWin64Int7 func(float64, float64, float64, uintptr) uintptr

//llgo:cdecl
type rtWin64Int8 func(uintptr, uintptr, uintptr, float64) uintptr

//llgo:cdecl
type rtWin64Int9 func(float64, uintptr, uintptr, float64) uintptr

//llgo:cdecl
type rtWin64Int10 func(uintptr, float64, uintptr, float64) uintptr

//llgo:cdecl
type rtWin64Int11 func(float64, float64, uintptr, float64) uintptr

//llgo:cdecl
type rtWin64Int12 func(uintptr, uintptr, float64, float64) uintptr

//llgo:cdecl
type rtWin64Int13 func(float64, uintptr, float64, float64) uintptr

//llgo:cdecl
type rtWin64Int14 func(uintptr, float64, float64, float64) uintptr

//llgo:cdecl
type rtWin64Int15 func(float64, float64, float64, float64) uintptr

//llgo:cdecl
type rtWin64F32_0 func(uintptr, uintptr, uintptr, uintptr) float32

//llgo:cdecl
type rtWin64F32_1 func(float64, uintptr, uintptr, uintptr) float32

//llgo:cdecl
type rtWin64F32_2 func(uintptr, float64, uintptr, uintptr) float32

//llgo:cdecl
type rtWin64F32_3 func(float64, float64, uintptr, uintptr) float32

//llgo:cdecl
type rtWin64F32_4 func(uintptr, uintptr, float64, uintptr) float32

//llgo:cdecl
type rtWin64F32_5 func(float64, uintptr, float64, uintptr) float32

//llgo:cdecl
type rtWin64F32_6 func(uintptr, float64, float64, uintptr) float32

//llgo:cdecl
type rtWin64F32_7 func(float64, float64, float64, uintptr) float32

//llgo:cdecl
type rtWin64F32_8 func(uintptr, uintptr, uintptr, float64) float32

//llgo:cdecl
type rtWin64F32_9 func(float64, uintptr, uintptr, float64) float32

//llgo:cdecl
type rtWin64F32_10 func(uintptr, float64, uintptr, float64) float32

//llgo:cdecl
type rtWin64F32_11 func(float64, float64, uintptr, float64) float32

//llgo:cdecl
type rtWin64F32_12 func(uintptr, uintptr, float64, float64) float32

//llgo:cdecl
type rtWin64F32_13 func(float64, uintptr, float64, float64) float32

//llgo:cdecl
type rtWin64F32_14 func(uintptr, float64, float64, float64) float32

//llgo:cdecl
type rtWin64F32_15 func(float64, float64, float64, float64) float32

//llgo:cdecl
type rtWin64F64_0 func(uintptr, uintptr, uintptr, uintptr) float64

//llgo:cdecl
type rtWin64F64_1 func(float64, uintptr, uintptr, uintptr) float64

//llgo:cdecl
type rtWin64F64_2 func(uintptr, float64, uintptr, uintptr) float64

//llgo:cdecl
type rtWin64F64_3 func(float64, float64, uintptr, uintptr) float64

//llgo:cdecl
type rtWin64F64_4 func(uintptr, uintptr, float64, uintptr) float64

//llgo:cdecl
type rtWin64F64_5 func(float64, uintptr, float64, uintptr) float64

//llgo:cdecl
type rtWin64F64_6 func(uintptr, float64, float64, uintptr) float64

//llgo:cdecl
type rtWin64F64_7 func(float64, float64, float64, uintptr) float64

//llgo:cdecl
type rtWin64F64_8 func(uintptr, uintptr, uintptr, float64) float64

//llgo:cdecl
type rtWin64F64_9 func(float64, uintptr, uintptr, float64) float64

//llgo:cdecl
type rtWin64F64_10 func(uintptr, float64, uintptr, float64) float64

//llgo:cdecl
type rtWin64F64_11 func(float64, float64, uintptr, float64) float64

//llgo:cdecl
type rtWin64F64_12 func(uintptr, uintptr, float64, float64) float64

//llgo:cdecl
type rtWin64F64_13 func(float64, uintptr, float64, float64) float64

//llgo:cdecl
type rtWin64F64_14 func(uintptr, float64, float64, float64) float64

//llgo:cdecl
type rtWin64F64_15 func(float64, float64, float64, float64) float64

// rtReflectCallNativeC packs Go reflect arguments in Go state, invokes raw
// //llgo:cdecl code pointer fn through a native Win64 C-ABI indirect call
// (whose InC/exitsyscall transition is emitted strictly around the call by
// lowerCCall), and unpacks return values back in Go state.
func rtReflectCallNativeC(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, retKind uint8) {
	maxSlots := 4
	if retKind == rtNativeRetSRet16 {
		maxSlots = 3
	}
	var packed rtReflectPackedArgs
	packed.maxIntRegs = maxSlots
	packed.win64 = true
	packed.nativeC = true
	if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &packed) || packed.overflow {
		rtRuntimeErrorPanic("runtime.reflectcall: unsupported native C ABI argument packing")
		return
	}

	i0, i1, i2, i3 := packed.ints[0], packed.ints[1], packed.ints[2], packed.ints[3]
	f0 := rtReflectBitsToFloat64(packed.floats[0])
	f1 := rtReflectBitsToFloat64(packed.floats[1])
	f2 := rtReflectBitsToFloat64(packed.floats[2])
	f3 := rtReflectBitsToFloat64(packed.floats[3])

	if retKind == rtNativeRetSRet16 {
		var res [2]uintptr
		switch packed.winFloatMask & 7 {
		case 0:
			var f rtWin64SRet0
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, i1, i2)
		case 1:
			var f rtWin64SRet1
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, i1, i2)
		case 2:
			var f rtWin64SRet2
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, f1, i2)
		case 3:
			var f rtWin64SRet3
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, f1, i2)
		case 4:
			var f rtWin64SRet4
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, i1, f2)
		case 5:
			var f rtWin64SRet5
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, i1, f2)
		case 6:
			var f rtWin64SRet6
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(i0, f1, f2)
		default:
			var f rtWin64SRet7
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res = f(f0, f1, f2)
		}
		rtReflectUnpackSRetToGoABI(info.ftyp, unsafe.Pointer(&res[0]), unsafe.Sizeof(res), stackArgs, stackRetOffset, stackArgsSize, regArgs)
		return
	}

	mask := packed.winFloatMask & 15
	switch retKind {
	case rtNativeRetVoid, rtNativeRetInt1:
		var r0 uintptr
		switch mask {
		case 0:
			var f rtWin64Int0
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, i1, i2, i3)
		case 1:
			var f rtWin64Int1
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, i1, i2, i3)
		case 2:
			var f rtWin64Int2
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, f1, i2, i3)
		case 3:
			var f rtWin64Int3
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, f1, i2, i3)
		case 4:
			var f rtWin64Int4
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, i1, f2, i3)
		case 5:
			var f rtWin64Int5
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, i1, f2, i3)
		case 6:
			var f rtWin64Int6
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, f1, f2, i3)
		case 7:
			var f rtWin64Int7
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, f1, f2, i3)
		case 8:
			var f rtWin64Int8
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, i1, i2, f3)
		case 9:
			var f rtWin64Int9
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, i1, i2, f3)
		case 10:
			var f rtWin64Int10
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, f1, i2, f3)
		case 11:
			var f rtWin64Int11
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, f1, i2, f3)
		case 12:
			var f rtWin64Int12
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, i1, f2, f3)
		case 13:
			var f rtWin64Int13
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, i1, f2, f3)
		case 14:
			var f rtWin64Int14
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(i0, f1, f2, f3)
		default:
			var f rtWin64Int15
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0 = f(f0, f1, f2, f3)
		}
		if retKind == rtNativeRetInt1 {
			intBuf := [1]uintptr{r0}
			rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], nil, stackArgs, stackRetOffset, stackArgsSize, regArgs)
		}
	case rtNativeRetFloat32:
		var rf float32
		switch mask {
		case 0:
			var f rtWin64F32_0
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, i2, i3)
		case 1:
			var f rtWin64F32_1
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, i2, i3)
		case 2:
			var f rtWin64F32_2
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, i2, i3)
		case 3:
			var f rtWin64F32_3
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, i2, i3)
		case 4:
			var f rtWin64F32_4
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, f2, i3)
		case 5:
			var f rtWin64F32_5
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, f2, i3)
		case 6:
			var f rtWin64F32_6
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, f2, i3)
		case 7:
			var f rtWin64F32_7
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, f2, i3)
		case 8:
			var f rtWin64F32_8
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, i2, f3)
		case 9:
			var f rtWin64F32_9
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, i2, f3)
		case 10:
			var f rtWin64F32_10
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, i2, f3)
		case 11:
			var f rtWin64F32_11
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, i2, f3)
		case 12:
			var f rtWin64F32_12
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, f2, f3)
		case 13:
			var f rtWin64F32_13
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, f2, f3)
		case 14:
			var f rtWin64F32_14
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, f2, f3)
		default:
			var f rtWin64F32_15
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, f2, f3)
		}
		fltBuf := [1]uint64{rtReflectFloat32ToBits(rf)}
		rtReflectUnpackRegsToGoABI(info.ftyp, nil, fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs)
	case rtNativeRetFloat64:
		var rf float64
		switch mask {
		case 0:
			var f rtWin64F64_0
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, i2, i3)
		case 1:
			var f rtWin64F64_1
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, i2, i3)
		case 2:
			var f rtWin64F64_2
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, i2, i3)
		case 3:
			var f rtWin64F64_3
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, i2, i3)
		case 4:
			var f rtWin64F64_4
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, f2, i3)
		case 5:
			var f rtWin64F64_5
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, f2, i3)
		case 6:
			var f rtWin64F64_6
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, f2, i3)
		case 7:
			var f rtWin64F64_7
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, f2, i3)
		case 8:
			var f rtWin64F64_8
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, i2, f3)
		case 9:
			var f rtWin64F64_9
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, i2, f3)
		case 10:
			var f rtWin64F64_10
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, i2, f3)
		case 11:
			var f rtWin64F64_11
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, i2, f3)
		case 12:
			var f rtWin64F64_12
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, i1, f2, f3)
		case 13:
			var f rtWin64F64_13
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, i1, f2, f3)
		case 14:
			var f rtWin64F64_14
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(i0, f1, f2, f3)
		default:
			var f rtWin64F64_15
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf = f(f0, f1, f2, f3)
		}
		fltBuf := [1]uint64{rtReflectFloat64ToBits(rf)}
		rtReflectUnpackRegsToGoABI(info.ftyp, nil, fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs)
	default:
		rtRuntimeErrorPanic("runtime.reflectcall: unsupported native C ABI return shape")
	}
}
