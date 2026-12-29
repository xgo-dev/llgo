//go:build llgo && !freestanding && amd64 && windows

package runtime

import (
	"internal/abi"
	"unsafe"
)

// Wide-stack and large-sret Win64 dispatch for runtime.reflectcall (> 16 stack
// words up to 128 stack words, or > 256 B sret up to 16.5 KiB).
//
// Under Win64 ABI, passing a > 64 B array byval puts a hidden pointer into a
// single stack slot, whereas passing 64-byte [8]uintptr blocks (<= 64 B scalar
// aggregates) places 8 contiguous 8-byte words directly onto the outgoing Win64
// stack frame starting at [rsp+32]. Sixteen [8]uintptr blocks span 128 stack
// words (132 total Win64 slots; every > 64 B byval aggregate only consumes 1
// slot on Win64). All combinations live inside a single coroutine-split
// entrypoint so only one $resume helper is emitted.

type rtWin64Blk8 [8]uintptr

//go:noinline
func rtReflectCallDispatchWide(fn, stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32, regArgs *abi.RegArgs, info rtReflectSigInfo, shape, sretKind uint8, p *rtReflectPackedArgs) {
	usesSRet := shape == rtRetShapeSRet || shape == rtRetShapeInt8 || shape == rtRetShapeFloat8
	i0, i1, i2, i3 := p.ints[0], p.ints[1], p.ints[2], p.ints[3]
	f0 := rtReflectBitsToFloat64(p.floats[0])
	f1 := rtReflectBitsToFloat64(p.floats[1])
	f2 := rtReflectBitsToFloat64(p.floats[2])
	f3 := rtReflectBitsToFloat64(p.floats[3])

	var inlinePad [rtReflectWin64WideWords]uintptr
	var b *[16]rtWin64Blk8
	if len(p.stkDyn) > 0 {
		b = (*[16]rtWin64Blk8)(unsafe.Pointer(&p.stkDyn[0]))
	} else {
		copy(inlinePad[:len(p.stk)], p.stk[:])
		b = (*[16]rtWin64Blk8)(unsafe.Pointer(&inlinePad[0]))
	}

	if usesSRet {
		mask := p.winFloatMask & 7
		switch sretKind {
		case rtReflectSRetKindMid:
			var res [rtReflectSRetTierMidWords]uintptr
			switch mask {
			case 0:
				var f func(uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, i1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 1:
				var f func(float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, i1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 2:
				var f func(uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, f1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 3:
				var f func(float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, f1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 4:
				var f func(uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, i1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 5:
				var f func(float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, i1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 6:
				var f func(uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, f1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			default:
				var f func(float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetTierMidWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, f1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			}
			rtReflectFinishWideWin64SRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		case rtReflectSRetKindMax:
			var res [rtReflectSRetMaxWords]uintptr
			switch mask {
			case 0:
				var f func(uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, i1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 1:
				var f func(float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, i1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 2:
				var f func(uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, f1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 3:
				var f func(float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, f1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 4:
				var f func(uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, i1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 5:
				var f func(float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, i1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 6:
				var f func(uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, f1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			default:
				var f func(float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectSRetMaxWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, f1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			}
			rtReflectFinishWideWin64SRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		default:
			var res [rtReflectInlineSRetWords]uintptr
			switch mask {
			case 0:
				var f func(uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, i1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 1:
				var f func(float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, i1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 2:
				var f func(uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, f1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 3:
				var f func(float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, f1, i2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 4:
				var f func(uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, i1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 5:
				var f func(float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, i1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			case 6:
				var f func(uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(i0, f1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			default:
				var f func(float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) [rtReflectInlineSRetWords]uintptr
				*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
				res = f(f0, f1, f2, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
			}
			rtReflectFinishWideWin64SRet(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, unsafe.Pointer(&res[0]), unsafe.Sizeof(res))
		}
		if len(p.winScratchDyn) > 0 {
			KeepAlive(p.winScratchDyn)
		}
		return
	}

	mask := p.winFloatMask & 15
	switch shape {
	case rtRetShapeFloat3:
		var r0, r1, r2 uintptr
		var rf0, rf1, rf2 float64
		switch mask {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 7:
			var f func(float64, float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 8:
			var f func(uintptr, uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 9:
			var f func(float64, uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 10:
			var f func(uintptr, float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 11:
			var f func(float64, float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 12:
			var f func(uintptr, uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, i1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 13:
			var f func(float64, uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, i1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 14:
			var f func(uintptr, float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(i0, f1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		default:
			var f func(float64, float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2 = f(f0, f1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		}
		rtReflectFinishWideWin64Regs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, rf0, rf1, rf2, 0)
	case rtRetShapeFloat4:
		var r0, r1, r2 uintptr
		var rf0, rf1, rf2, rf3 float64
		switch mask {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 7:
			var f func(float64, float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 8:
			var f func(uintptr, uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 9:
			var f func(float64, uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 10:
			var f func(uintptr, float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 11:
			var f func(float64, float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 12:
			var f func(uintptr, uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, i1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 13:
			var f func(float64, uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, i1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 14:
			var f func(uintptr, float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(i0, f1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		default:
			var f func(float64, float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1, rf2, rf3 = f(f0, f1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		}
		rtReflectFinishWideWin64Regs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, rf0, rf1, rf2, rf3)
	default:
		var r0, r1, r2 uintptr
		var rf0, rf1 float64
		switch mask {
		case 0:
			var f func(uintptr, uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 1:
			var f func(float64, uintptr, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 2:
			var f func(uintptr, float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 3:
			var f func(float64, float64, uintptr, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, i2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 4:
			var f func(uintptr, uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 5:
			var f func(float64, uintptr, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 6:
			var f func(uintptr, float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 7:
			var f func(float64, float64, float64, uintptr, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, f2, i3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 8:
			var f func(uintptr, uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 9:
			var f func(float64, uintptr, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 10:
			var f func(uintptr, float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 11:
			var f func(float64, float64, uintptr, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, i2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 12:
			var f func(uintptr, uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, i1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 13:
			var f func(float64, uintptr, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, i1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		case 14:
			var f func(uintptr, float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(i0, f1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		default:
			var f func(float64, float64, float64, float64, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8, rtWin64Blk8) (uintptr, uintptr, uintptr, float64, float64)
			*(*unsafe.Pointer)(unsafe.Pointer(&f)) = fn
			r0, r1, r2, rf0, rf1 = f(f0, f1, f2, f3, b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
		}
		rtReflectFinishWideWin64Regs(stackArgs, stackArgsSize, stackRetOffset, regArgs, info, shape, r0, r1, r2, rf0, rf1, 0, 0)
	}
	if len(p.winScratchDyn) > 0 {
		KeepAlive(p.winScratchDyn)
	}
}

func rtReflectFinishWideWin64SRet(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8,
	sretPtr unsafe.Pointer, sretCap uintptr,
) {
	if !rtReflectUnpackSRetToGoABI(info.ftyp, sretPtr, sretCap, stackArgs, stackRetOffset, stackArgsSize, regArgs) {
		if stackArgsSize > stackRetOffset {
			rtReflectStoreStackBytes(stackArgs, stackRetOffset, stackArgsSize, sretPtr, sretCap)
		} else if shape == rtRetShapeFloat8 {
			words := (*[rtReflectInlineSRetWords]uintptr)(sretPtr)
			for i := 0; i < 8 && i < len(regArgs.Floats); i++ {
				regArgs.Floats[i] = uint64(words[i])
			}
		} else {
			words := (*[rtReflectInlineSRetWords]uintptr)(sretPtr)
			for i := 0; i < len(regArgs.Ints); i++ {
				regArgs.Ints[i] = words[i]
			}
		}
	}
}

func rtReflectFinishWideWin64Regs(
	stackArgs unsafe.Pointer, stackArgsSize, stackRetOffset uint32,
	regArgs *abi.RegArgs, info rtReflectSigInfo, shape uint8,
	r0, r1, r2 uintptr,
	rf0, rf1, rf2, rf3 float64,
) {
	intBuf := [3]uintptr{r0, r1, r2}
	switch shape {
	case rtRetShapeFloat3:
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
