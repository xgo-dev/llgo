//go:build llgo && linux && llgo_sanitizer

package runtime

import "unsafe"

// Sanitizer-mode (-asan / -race) Linux worker thread creation via pthread_create.
// AddressSanitizer and ThreadSanitizer intercept pthread_create to allocate full
// libc/sanitizer TLS blocks, register threads with ASan/LSan/TSan registries,
// initialize ASan FakeStack and TSan ThreadState, and establish happens-before
// edges; raw clone(2) threads bypass those interceptors and fault in sanitizer
// instrumentation.

const linuxPthreadCreateDetached int32 = 1

// linuxPthreadAttr is oversized (128 bytes, 8-byte aligned) to accommodate
// pthread_attr_t across glibc and musl on all Linux architectures (56 bytes on
// x86_64, 64 bytes on aarch64, 36 bytes on 32-bit).
type linuxPthreadAttr struct {
	opaque [16]uint64
}

//go:linkname linuxThreadNoEscape internal/abi.NoEscape
func linuxThreadNoEscape(p unsafe.Pointer) unsafe.Pointer

// Intentionally omits //go:noescape: startRoutine and arg remain live on the
// newly created thread after pthread_create returns. Only the synchronous
// stack-local tid and attr pointers are shielded via linuxThreadNoEscape.
//
//llgo:nonblocking
//go:linkname linuxPthreadCreate C.pthread_create
func linuxPthreadCreate(thread *uintptr, attr unsafe.Pointer, startRoutine, arg unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname linuxPthreadDetach C.pthread_detach
func linuxPthreadDetach(thread uintptr) int32

//go:noescape
//llgo:nonblocking
//go:linkname linuxPthreadAttrInit C.pthread_attr_init
func linuxPthreadAttrInit(attr *linuxPthreadAttr) int32

//go:noescape
//llgo:nonblocking
//go:linkname linuxPthreadAttrSetStackSize C.pthread_attr_setstacksize
func linuxPthreadAttrSetStackSize(attr *linuxPthreadAttr, stacksize uintptr) int32

//go:noescape
//llgo:nonblocking
//go:linkname linuxPthreadAttrSetDetachState C.pthread_attr_setdetachstate
func linuxPthreadAttrSetDetachState(attr *linuxPthreadAttr, detachstate int32) int32

//go:noescape
//llgo:nonblocking
//go:linkname linuxPthreadAttrDestroy C.pthread_attr_destroy
func linuxPthreadAttrDestroy(attr *linuxPthreadAttr) int32

//go:nosplit
func linuxUsesLibcPthread() bool {
	return true
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	if fn == nil || unsafe.Sizeof(uintptr(0)) < 8 {
		return false
	}
	var attr linuxPthreadAttr
	if linuxPthreadAttrInit(&attr) != 0 {
		return false
	}
	if linuxPthreadAttrSetStackSize(&attr, rtEffectiveWorkerStackSize(linuxWorkerStackSize)) != 0 {
		_ = linuxPthreadAttrDestroy(&attr)
		return false
	}
	detachedByAttr := linuxPthreadAttrSetDetachState(&attr, linuxPthreadCreateDetached) == 0
	var tid uintptr
	rc := linuxPthreadCreate(
		(*uintptr)(linuxThreadNoEscape(unsafe.Pointer(&tid))),
		linuxThreadNoEscape(unsafe.Pointer(&attr)),
		fn,
		arg,
	)
	_ = linuxPthreadAttrDestroy(&attr)
	if rc != 0 {
		return false
	}
	if !detachedByAttr && tid != 0 {
		_ = linuxPthreadDetach(tid)
	}
	return true
}

//go:nosplit
func osThreadExit() {}
