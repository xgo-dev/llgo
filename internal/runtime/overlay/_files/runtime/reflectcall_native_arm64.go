//go:build llgo && !freestanding && arm64

package runtime

import (
	"internal/abi"
	"unsafe"
)

//llgo:cdecl
type rtNativeCArm64VoidFn func(
	uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	float64, float64, float64, float64, float64, float64, float64, float64,
)

//llgo:cdecl
type rtNativeCArm64Int1Fn func(
	uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	float64, float64, float64, float64, float64, float64, float64, float64,
) uintptr

//llgo:cdecl
type rtNativeCArm64Int2Fn func(
	uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	float64, float64, float64, float64, float64, float64, float64, float64,
) [2]uintptr

//llgo:cdecl
type rtNativeCArm64F32Fn func(
	uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	float64, float64, float64, float64, float64, float64, float64, float64,
) float32

//llgo:cdecl
type rtNativeCArm64F64Fn func(
	uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
	float64, float64, float64, float64, float64, float64, float64, float64,
) float64

// rtReflectCallNativeC packs Go reflect arguments in Go state, invokes raw
// //llgo:cdecl code pointer fn through a native C-ABI indirect call (whose
// InC/exitsyscall transition is emitted strictly around the call by lowerCCall),
// and unpacks return values back in Go state.
func rtReflectCallNativeC(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, retKind uint8) {
	var packed rtReflectPackedArgs
	packed.maxIntRegs = 8
	packed.maxFloatRegs = 8
	packed.darwinARM64 = GOOS == "darwin" || GOOS == "ios"
	packed.nativeC = true
	if !rtPackReflectCallArgs(info, regArgs, stackArgs, stackRetOffset, &packed) || packed.overflow {
		rtRuntimeErrorPanic("runtime.reflectcall: unsupported native C ABI argument packing")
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

	switch retKind {
	case rtNativeRetVoid:
		var f rtNativeCArm64VoidFn
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		f(a0, a1, a2, a3, a4, a5, a6, a7, f0, f1, f2, f3, f4, f5, f6, f7)
	case rtNativeRetInt1:
		var f rtNativeCArm64Int1Fn
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		r0 := f(a0, a1, a2, a3, a4, a5, a6, a7, f0, f1, f2, f3, f4, f5, f6, f7)
		intBuf := [1]uintptr{r0}
		rtReflectUnpackRegsToGoABI(info.ftyp, intBuf[:], nil, stackArgs, stackRetOffset, stackArgsSize, regArgs)
	case rtNativeRetInt2:
		var f rtNativeCArm64Int2Fn
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		res := f(a0, a1, a2, a3, a4, a5, a6, a7, f0, f1, f2, f3, f4, f5, f6, f7)
		rtReflectUnpackRegsToGoABI(info.ftyp, res[:], nil, stackArgs, stackRetOffset, stackArgsSize, regArgs)
	case rtNativeRetFloat32:
		var f rtNativeCArm64F32Fn
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf := f(a0, a1, a2, a3, a4, a5, a6, a7, f0, f1, f2, f3, f4, f5, f6, f7)
		fltBuf := [1]uint64{rtReflectFloat32ToBits(rf)}
		rtReflectUnpackRegsToGoABI(info.ftyp, nil, fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs)
	case rtNativeRetFloat64:
		var f rtNativeCArm64F64Fn
		*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
		rf := f(a0, a1, a2, a3, a4, a5, a6, a7, f0, f1, f2, f3, f4, f5, f6, f7)
		fltBuf := [1]uint64{rtReflectFloat64ToBits(rf)}
		rtReflectUnpackRegsToGoABI(info.ftyp, nil, fltBuf[:], stackArgs, stackRetOffset, stackArgsSize, regArgs)
	default:
		rtRuntimeErrorPanic("runtime.reflectcall: unsupported native C ABI return shape")
	}
}
