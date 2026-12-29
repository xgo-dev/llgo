//go:build llgo && !freestanding && amd64 && !windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Wide-stack and large-sret System V AMD64 dispatch for runtime.reflectcall
// (> 16 stack words or > 256 B sret, up to 16.5 KiB). All width and sret tiers
// live inside a single coroutine-split entrypoint so only one $resume helper
// is emitted.

//go:noinline
func rtReflectCallDispatchWide(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape, sretKind uint8, p *rtReflectPackedArgs) {
	f0, f1, f2, f3 := rtReflectBitsToFloat64(p.floats[0]), rtReflectBitsToFloat64(p.floats[1]), rtReflectBitsToFloat64(p.floats[2]), rtReflectBitsToFloat64(p.floats[3])
	f4, f5, f6, f7 := rtReflectBitsToFloat64(p.floats[4]), rtReflectBitsToFloat64(p.floats[5]), rtReflectBitsToFloat64(p.floats[6]), rtReflectBitsToFloat64(p.floats[7])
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
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectInlineWords]uintptr) [rtReflectSRetTierMidWords]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectInlineWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		default:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectInlineWords]uintptr) [rtReflectSRetMaxWords]uintptr
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectInlineWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		}
	case rtReflectWideTier64:
		switch shape {
		case rtRetShapeSRet:
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		case rtRetShapeInt8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat3:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat4:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil, 0)
		default:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier64]uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier64]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil, 0)
		}
	case rtReflectWideTier256:
		switch shape {
		case rtRetShapeSRet:
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		case rtRetShapeInt8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat3:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat4:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil, 0)
		default:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier256]uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier256]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil, 0)
		}
	case rtReflectWideTier1088:
		switch shape {
		case rtRetShapeSRet:
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		case rtRetShapeInt8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat3:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat4:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil, 0)
		default:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideTier1088]uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideTier1088]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil, 0)
		}
	default:
		switch shape {
		case rtRetShapeSRet:
			switch sretKind {
			case rtReflectSRetKindMid:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			case rtReflectSRetKindMax:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			default:
				var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
				rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
			}
		case rtRetShapeInt8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, r3, r4, r5, r6, r7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, r3, r4, r5, r6, r7, 0, 0, 0, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat3:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, 0, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat4:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, 0, 0, 0, 0, nil, 0)
		case rtRetShapeFloat8:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) (float64, float64, float64, float64, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, 0, 0, 0, 0, 0, 0, 0, 0, rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7, nil, 0)
		default:
			var f func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, float64, float64, float64, float64, float64, float64, float64, float64, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], p.ints[4], p.ints[5], f0, f1, f2, f3, f4, f5, f6, f7, *(*[rtReflectWideMaxWords]uintptr)(buf))
			rtReflectFinishWideAMD64(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, 0, 0, 0, 0, 0, rf0, rf1, 0, 0, 0, 0, 0, 0, nil, 0)
		}
	}
}

func rtReflectFinishWideAMD64(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8,
	r0, r1, r2, r3, r4, r5, r6, r7 uintptr,
	rf0, rf1, rf2, rf3, rf4, rf5, rf6, rf7 float64,
	sretPtr unsafe.Pointer, sretCap uintptr,
) {
	switch shape {
	case rtRetShapeSRet:
		if !rtReflectUnpackSRetToGoABI(info.ftyp, sretPtr, sretCap, stackArgs, stackRetOffset, stackArgsSize, regArgs) {
			if stackArgsSize > stackRetOffset {
				rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, sretPtr, sretCap)
			} else {
				words := (*[rtReflectInlineSRetWords]uintptr)(sretPtr)
				for i := 0; i < len(regArgs.Ints); i++ {
					regArgs.Ints[i] = words[i]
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
