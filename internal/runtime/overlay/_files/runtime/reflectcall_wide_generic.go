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
		} else {
			var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier64]uintptr) (uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier64]uintptr)(buf))
			rtReflectFinishWideGeneric2I(stackArgs, stackArgsSize, stackRetOffset, regArgs, r0, r1)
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
		} else {
			var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier256]uintptr) (uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier256]uintptr)(buf))
			rtReflectFinishWideGeneric2I(stackArgs, stackArgsSize, stackRetOffset, regArgs, r0, r1)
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
		} else {
			var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideTier1088]uintptr) (uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideTier1088]uintptr)(buf))
			rtReflectFinishWideGeneric2I(stackArgs, stackArgsSize, stackRetOffset, regArgs, r0, r1)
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
		} else {
			var f func(uintptr, uintptr, uintptr, uintptr, [rtReflectWideMaxWords]uintptr) (uintptr, uintptr)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1 := f(p.ints[0], p.ints[1], p.ints[2], p.ints[3], *(*[rtReflectWideMaxWords]uintptr)(buf))
			rtReflectFinishWideGeneric2I(stackArgs, stackArgsSize, stackRetOffset, regArgs, r0, r1)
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

func rtReflectFinishWideGeneric2I(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, r0, r1 uintptr,
) {
	ints := regArgs.Ints[:]
	if len(ints) >= 1 {
		ints[0] = r0
	}
	if len(ints) >= 2 {
		ints[1] = r1
	}
	if stackArgsSize > stackRetOffset {
		buf := [2]uintptr{r0, r1}
		rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, unsafe.Pointer(&buf[0]), unsafe.Sizeof(buf))
	}
}
