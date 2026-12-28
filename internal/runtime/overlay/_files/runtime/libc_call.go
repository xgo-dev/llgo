//go:build llgo && (darwin || linux) && !freestanding

package runtime

import "unsafe"

// Lowered directly by internal/lower/cgo_funcval.go into a bare CCC
// indirect call without nested InC/exitsyscall transitions so asmcgocall owns
// the single balanced syscall entry, errno capture, and normal/unwind exit.
//
//go:noinline
//go:nosplit
func rtRawCCallPtrInt32(fn, arg unsafe.Pointer) int32 {
	_, _ = fn, arg
	return 0
}

func rtExitSyscallIfNotExited(exited *bool) {
	if !*exited {
		exitsyscall()
	}
}

// asmcgocall invokes C function pointer fn(arg) while parked in syscall state
// so GC and STW can proceed, re-entrant //export callbacks recover the M,
// unwind panics restore Go state via defer, and errno is preserved across
// exitsyscall.
func asmcgocall(fn, arg unsafe.Pointer) int32 {
	if fn == nil {
		rtRuntimeErrorPanic("runtime.asmcgocall: nil function")
	}
	exited := false
	entersyscall()
	defer rtExitSyscallIfNotExited(&exited)
	res := rtRawCCallPtrInt32(fn, arg)
	saved, ok := rtSaveLibcErrno()
	exited = true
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
