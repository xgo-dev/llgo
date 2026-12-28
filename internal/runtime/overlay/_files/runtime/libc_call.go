//go:build llgo && (darwin || linux) && !freestanding

package runtime

import "unsafe"

//llgo:cdecl
type rtPackedCallFn func(unsafe.Pointer) int32

// asmcgocall invokes C function pointer fn(arg) while parked in syscall state
// so GC and STW can proceed and re-entrant //export callbacks recover the M.
func asmcgocall(fn, arg unsafe.Pointer) int32 {
	if fn == nil {
		rtRuntimeErrorPanic("runtime.asmcgocall: nil function")
	}
	call := *(*rtPackedCallFn)(unsafe.Pointer(&fn))
	entersyscall()
	res := call(arg)
	saved, ok := rtSaveLibcErrno()
	exitsyscall()
	if ok {
		rtRestoreLibcErrno(saved)
	}
	return res
}

// libcCall invokes C function pointer fn(arg) via asmcgocall.
func libcCall(fn, arg unsafe.Pointer) int32 {
	return asmcgocall(fn, arg)
}
