//go:build llgo && windows && !freestanding && (amd64 || arm64)

package runtime

import "unsafe"

// Zero-allocation Win64 / Windows-ARM64 stdcall dispatcher. On 64-bit Windows,
// stdcall uses the exact same caller-cleaned C calling convention as CCGo, so
// invoking fn via a per-M scratch function value executes directly inside the
// caller's entersyscall/exitsyscall window without clobbering GetLastError().

//go:nosplit
func winSyscallCallN(fn, n uintptr, a *[20]uintptr) uintptr {
	fv := &winBootFV.fn
	pp := &winBootPtr
	if mp := gTLS.m; mp != nil {
		fv = &mp.scratchFV
		pp = &mp.scratchPtr
	}
	prevCtx := gTLS.closureCtx
	*fv = fn
	*pp = unsafe.Pointer(fv)
	var r uintptr
	switch {
	case n <= 4:
		f := *(*func(uintptr, uintptr, uintptr, uintptr) uintptr)(unsafe.Pointer(pp))
		*pp = nil
		r = f(a[0], a[1], a[2], a[3])
	case n <= 8:
		f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr)(unsafe.Pointer(pp))
		*pp = nil
		r = f(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7])
	case n <= 12:
		f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr)(unsafe.Pointer(pp))
		*pp = nil
		r = f(a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9], a[10], a[11])
	default:
		f := *(*func(
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
			uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr,
		) uintptr)(unsafe.Pointer(pp))
		*pp = nil
		r = f(
			a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], a[8], a[9],
			a[10], a[11], a[12], a[13], a[14], a[15], a[16], a[17], a[18], a[19],
		)
	}
	gTLS.closureCtx = prevCtx
	return r
}

// winRawVoidCall2 invokes a 2-argument Win64 C/stdcall function pointer without
// entering Go's C-call fence (used for RtlRestoreContext inside ehWinUnwind).
//
//go:nosplit
func winRawVoidCall2(fn, a0, a1 uintptr) {
	fv := &winBootFV.fn
	pp := &winBootPtr
	if mp := gTLS.m; mp != nil {
		fv = &mp.scratchFV
		pp = &mp.scratchPtr
	}
	*fv = fn
	*pp = unsafe.Pointer(fv)
	f := *(*func(uintptr, uintptr))(unsafe.Pointer(pp))
	*pp = nil
	f(a0, a1)
}
