//go:build llgo && !freestanding && !arm64 && !amd64 && !wasm

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Wide-stack and large-sret generic native dispatch for runtime.reflectcall
// (such as linux/386 and linux/arm). Passing 3 leading words (for sret, where
// r0 or [esp+0] holds the sret pointer) or 4 leading words (for non-sret)
// followed by a trailing [N]uintptr array places the flat word stream
// contiguously across registers and stack on both 386 and ARM32 EABI. All
// tiers live inside a single coroutine-split entrypoint so only one $resume
// helper is emitted.

//go:noinline
func rtReflectCallDispatchWide(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape, sretKind uint8, p *rtReflectPackedArgs) {
	var buf unsafe.Pointer
	if len(p.stkDyn) > 0 {
		buf = unsafe.Pointer(&p.stkDyn[0])
	} else {
		buf = unsafe.Pointer(&p.stk[0])
	}
	switch len(p.stkDyn) {
	case 0:
		switch sretKind {
		case rtReflectSRetKindMid:
			var f func(uintptr, uintptr, uintptr, [rtReflectInlineWords]uintptr) [rtReflectSRetTierMidWords]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectInlineWords]uintptr)(buf))
			rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		default:
			var f func(uintptr, uintptr, uintptr, [rtReflectInlineWords]uintptr) [rtReflectSRetMaxWords]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectInlineWords]uintptr)(buf))
			rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		}
	case rtReflectWideTier64:
		if shape == rtRetShapeSRet {
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier64]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier64]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier64]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		} else if GOARCH == "386" {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		} else {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		}
	case rtReflectWideTier256:
		if shape == rtRetShapeSRet {
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier256]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier256]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier256]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		} else if GOARCH == "386" {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		} else {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		}
	case rtReflectWideTier1088:
		if shape == rtRetShapeSRet {
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier1088]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier1088]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideTier1088]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		} else if GOARCH == "386" {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		} else {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		}
	default:
		if shape == rtRetShapeSRet {
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideMaxWords]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideMaxWords]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], *(*[rtReflectWideMaxWords]uintptr)(buf))
				rtReflectFinishWideGenericSRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		} else if GOARCH == "386" {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
				intBuf := [3]uintptr{r0, r1, r2}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		} else {
			switch shape {
			case rtRetShapeFloat1:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, uintptr, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [1]uint64{rtReflectFloat64ToBits(rf0)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			case rtRetShapeFloat2:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, uintptr, float64, float64)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				fltBuf := [2]uint64{rtReflectFloat64ToBits(rf0), rtReflectFloat64ToBits(rf1)}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], fltBuf[:])
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, uintptr)
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				r0, r1, r2, r3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
				intBuf := [4]uintptr{r0, r1, r2, r3}
				rtReflectFinishWideGenericRegs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, intBuf[:], nil)
			}
		}
	}
}

func rtReflectFinishWideGenericSRet(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, info rtReflectSigInfo,
	sretPtr unsafe.Pointer, sretCap uintptr,
) {
	if !rtReflectUnpackSRetToGoABI(info.ftyp, sretPtr, sretCap, stackArgs, stackRetOffset, stackArgsSize, regArgs) {
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, sretPtr, sretCap)
		} else {
			ints := regArgs.Ints[:]
			words := (*[rtReflectInlineSRetWords]uintptr)(sretPtr)
			for i := 0; i < len(ints) && i < len(words); i++ {
				ints[i] = words[i]
			}
		}
	}
}

func rtReflectFinishWideGenericRegs(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, info rtReflectSigInfo,
	intRegs []uintptr, fltRegs []uint64,
) {
	if rtReflectUnpackRegsToGoABI(info.ftyp, intRegs, fltRegs, stackArgs, stackRetOffset, stackArgsSize, regArgs) {
		return
	}
	ints := regArgs.Ints[:]
	for i := 0; i < len(ints) && i < len(intRegs); i++ {
		ints[i] = intRegs[i]
	}
	floats := regArgs.Floats[:]
	for i := 0; i < len(floats) && i < len(fltRegs); i++ {
		floats[i] = fltRegs[i]
	}
	if stackArgsSize > stackRetOffset {
		if info.retIntWords == 0 && len(fltRegs) > 0 {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&fltRegs[0]), uintptr(len(fltRegs))*8)
		} else if len(intRegs) > 0 {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&intRegs[0]), uintptr(len(intRegs))*unsafe.Sizeof(uintptr(0)))
		}
	}
}
