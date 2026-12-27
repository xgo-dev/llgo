//go:build llgo && windows && !freestanding && 386

package runtime

import "unsafe"

// Exact-arity x86 stdcall dispatcher for windows/386 where callee cleans stack.

//llgo:stdcall
type winStd0 func() uintptr

//llgo:stdcall
type winStd1 func(uintptr) uintptr

//llgo:stdcall
type winStd2 func(uintptr, uintptr) uintptr

//llgo:stdcall
type winStd3 func(uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd4 func(uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd5 func(uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd6 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd7 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd8 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd9 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd10 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd11 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd12 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd13 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd14 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd15 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd16 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd17 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//llgo:stdcall
type winStd18 func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr

//go:nosplit
func winSyscallCallN(fn, n uintptr, a *[20]uintptr) uintptr {
	p := unsafe.Pointer(fn)
	switch n {
	case 0:
		return (*(*winStd0)(unsafe.Pointer(&p)))()
	case 1:
		return (*(*winStd1)(unsafe.Pointer(&p)))(a[0])
	case 2:
		return (*(*winStd2)(unsafe.Pointer(&p)))(a[0], a[1])
	case 3:
		return (*(*winStd3)(unsafe.Pointer(&p)))(a[0], a[1], a[2])
	case 4:
		return (*(*winStd4)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3])
	case 5:
		return (*(*winStd5)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4])
	case 6:
		return (*(*winStd6)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5])
	case 7:
		return (*(*winStd7)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6])
	case 8:
		return (*(*winStd8)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7])
	case 9:
		return (*(*winStd9)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8])
	case 10:
		return (*(*winStd10)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9])
	case 11:
		return (*(*winStd11)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10])
	case 12:
		return (*(*winStd12)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11])
	case 13:
		return (*(*winStd13)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11], a[12])
	case 14:
		return (*(*winStd14)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11], a[12], a[13])
	case 15:
		return (*(*winStd15)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11], a[12], a[13], a[14])
	case 16:
		return (*(*winStd16)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11], a[12], a[13], a[14], a[15])
	case 17:
		return (*(*winStd17)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11], a[12], a[13], a[14], a[15], a[16])
	case 18:
		return (*(*winStd18)(unsafe.Pointer(&p)))(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11], a[12], a[13], a[14], a[15], a[16], a[17])
	default:
		return 0
	}
}
