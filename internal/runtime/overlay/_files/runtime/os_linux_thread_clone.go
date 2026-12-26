//go:build llgo && linux && !llgo_sanitizer

package runtime

import "unsafe"

// Zero-libc Linux worker thread creation via raw clone(2) syscall trampoline.
// Used for all non-sanitizer Linux builds (including freestanding CRTNone).

const (
	linuxCloneVM         uintptr = 0x00000100
	linuxCloneFS         uintptr = 0x00000200
	linuxCloneFiles      uintptr = 0x00000400
	linuxCloneSighand    uintptr = 0x00000800
	linuxCloneFlagThread uintptr = 0x00010000
	linuxCloneSysvsem    uintptr = 0x00040000
	linuxCloneSetTLS     uintptr = 0x00080000
	linuxCloneFlags      uintptr = linuxCloneVM | linuxCloneFS | linuxCloneFiles |
		linuxCloneSighand | linuxCloneFlagThread | linuxCloneSysvsem | linuxCloneSetTLS

	linuxWorkerTLSSize uintptr = 8192
)

// linuxCloneThread is lowered directly to an inline raw clone syscall
// trampoline on linux/amd64 and linux/arm64 (zero libc). On 32-bit Linux it
// returns ^uintptr(0) so osThreadStart falls back gracefully to single-M mode.
//
//go:noinline
//go:nosplit
func linuxCloneThread(flags, stackTop, tlsPtr uintptr) uintptr {
	_, _, _ = flags, stackTop, tlsPtr
	return ^uintptr(0)
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	if fn == nil || unsafe.Sizeof(uintptr(0)) < 8 {
		return false
	}
	stack := osAllocPages(linuxWorkerStackSize)
	if stack == nil {
		return false
	}
	tlsRaw := osAllocPages(linuxWorkerTLSSize)
	if tlsRaw == nil {
		osFreePages(stack, linuxWorkerStackSize)
		return false
	}
	// Place the thread pointer at the midpoint of the 8 KiB zeroed TLS block so
	// both amd64 Variant II (negative initial-exec offsets + self-pointer at %fs:0)
	// and arm64 Variant I (positive initial-exec offsets from tpidr_el0) reside
	// inside dedicated zeroed per-thread memory.
	tp := uintptr(tlsRaw) + linuxWorkerTLSSize/2
	*(*uintptr)(unsafe.Pointer(tp)) = tp

	// Write [fn @0, arg @8] onto the 16-byte aligned top of the new child stack.
	stackTop := uintptr(stack) + linuxWorkerStackSize - 16
	*(*uintptr)(unsafe.Pointer(stackTop)) = uintptr(fn)
	*(*uintptr)(unsafe.Pointer(stackTop + 8)) = uintptr(arg)

	r := linuxCloneThread(linuxCloneFlags, stackTop, tp)
	if linuxSyscallErr(r) {
		osFreePages(tlsRaw, linuxWorkerTLSSize)
		osFreePages(stack, linuxWorkerStackSize)
		return false
	}
	return true
}
