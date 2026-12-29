//go:build llgo && linux && !llgo_sanitizer

package runtime

import "unsafe"

// Linux worker thread creation for non-sanitizer builds:
//   - On dynamic hosted Linux builds driven via clang (glibc >= 2.34 in
//     libc.so, glibc < 2.34 via -Wl,--no-as-needed -lpthread, and musl in
//     libc.so), the weak C.pthread_* symbols resolve to libc/libpthread so
//     every worker M and sysmon thread receives a valid libc pthread_t TCB and
//     2 MiB detached stack (required when unpinned goroutines migrate to worker
//     Ms and call C/libc APIs such as pthread_join, pthread_create,
//     pthread_self, errno, locale, or C++ thread_local). Direct-LD dynamic
//     links rely on the caller's explicit library inputs for libc/libpthread.
//   - On static hosted Linux builds with CGo/C-interop (-static/--static/
//     -static-pie + HasCInterop), planLinux pulls all six pthread_* archive
//     members via -u on both clang-driver and direct-LD paths so workers still
//     receive a full libc TCB and 2 MiB detached stack.
//   - On freestanding CRTNone Linux builds (zero libc) and static pure-Go
//     builds (without CGo/C-interop), the weak symbols resolve to nil and
//     osThreadStart falls back to the zero-libc raw clone(2) syscall trampoline
//     with a 2 MiB stack and an 8 KiB LLGo TLS block.

const (
	linuxPthreadCreateDetached int32 = 1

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

// linuxPthreadAttr is oversized (128 bytes, 8-byte aligned) to accommodate
// pthread_attr_t across glibc and musl on all Linux architectures (56 bytes on
// x86_64, 64 bytes on aarch64, 36 bytes on 32-bit).
type linuxPthreadAttr struct {
	opaque [16]uint64
}

//llgo:cdecl
type linuxPthreadCreateFn func(thread *uintptr, attr unsafe.Pointer, startRoutine, arg unsafe.Pointer) int32

//llgo:cdecl
type linuxPthreadDetachFn func(thread uintptr) int32

//llgo:cdecl
type linuxPthreadAttrInitFn func(attr *linuxPthreadAttr) int32

//llgo:cdecl
type linuxPthreadAttrSetStackSizeFn func(attr *linuxPthreadAttr, stacksize uintptr) int32

//llgo:cdecl
type linuxPthreadAttrSetDetachStateFn func(attr *linuxPthreadAttr, detachstate int32) int32

//llgo:cdecl
type linuxPthreadAttrDestroyFn func(attr *linuxPthreadAttr) int32

//go:linkname linuxThreadNoEscape internal/abi.NoEscape
func linuxThreadNoEscape(p unsafe.Pointer) unsafe.Pointer

// Intentionally omits //go:noescape: startRoutine and arg remain live on the
// newly created thread after pthread_create returns. Only the synchronous
// stack-local tid and attr pointers are shielded via linuxThreadNoEscape.
//
//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadCreate C.pthread_create
func linuxWeakPthreadCreate(thread *uintptr, attr unsafe.Pointer, startRoutine, arg unsafe.Pointer) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadDetach C.pthread_detach
func linuxWeakPthreadDetach(thread uintptr) int32

//go:noescape
//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrInit C.pthread_attr_init
func linuxWeakPthreadAttrInit(attr *linuxPthreadAttr) int32

//go:noescape
//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrSetStackSize C.pthread_attr_setstacksize
func linuxWeakPthreadAttrSetStackSize(attr *linuxPthreadAttr, stacksize uintptr) int32

//go:noescape
//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrSetDetachState C.pthread_attr_setdetachstate
func linuxWeakPthreadAttrSetDetachState(attr *linuxPthreadAttr, detachstate int32) int32

//go:noescape
//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrDestroy C.pthread_attr_destroy
func linuxWeakPthreadAttrDestroy(attr *linuxPthreadAttr) int32

// Static symbol slots for weak libc pthread probes. Storing the native C
// function addresses in package globals emits direct extern_weak symbol
// relocations without triggering callback flags, wrapper thunks, or indirect
// calls inside osThreadStart.
var (
	linuxWeakPthreadCreateRef             linuxPthreadCreateFn             = linuxWeakPthreadCreate
	linuxWeakPthreadDetachRef             linuxPthreadDetachFn             = linuxWeakPthreadDetach
	linuxWeakPthreadAttrInitRef           linuxPthreadAttrInitFn           = linuxWeakPthreadAttrInit
	linuxWeakPthreadAttrSetStackSizeRef   linuxPthreadAttrSetStackSizeFn   = linuxWeakPthreadAttrSetStackSize
	linuxWeakPthreadAttrSetDetachStateRef linuxPthreadAttrSetDetachStateFn = linuxWeakPthreadAttrSetDetachState
	linuxWeakPthreadAttrDestroyRef        linuxPthreadAttrDestroyFn        = linuxWeakPthreadAttrDestroy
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
func linuxPthreadStart(fn, arg unsafe.Pointer) bool {
	// Require stack-size attributes and at least one detach mechanism so we
	// never silently spawn a worker M on an undersized libc default stack
	// (e.g. 128 KiB on musl) or leak an undetached thread.
	if linuxWeakPthreadAttrInitRef == nil ||
		linuxWeakPthreadAttrSetStackSizeRef == nil ||
		linuxWeakPthreadAttrDestroyRef == nil ||
		(linuxWeakPthreadAttrSetDetachStateRef == nil && linuxWeakPthreadDetachRef == nil) {
		return false
	}
	var attr linuxPthreadAttr
	if linuxWeakPthreadAttrInit(&attr) != 0 {
		return false
	}
	if linuxWeakPthreadAttrSetStackSize(&attr, rtEffectiveWorkerStackSize(linuxWorkerStackSize)) != 0 {
		_ = linuxWeakPthreadAttrDestroy(&attr)
		return false
	}
	detachedByAttr := false
	if linuxWeakPthreadAttrSetDetachStateRef != nil &&
		linuxWeakPthreadAttrSetDetachState(&attr, linuxPthreadCreateDetached) == 0 {
		detachedByAttr = true
	} else if linuxWeakPthreadDetachRef == nil {
		_ = linuxWeakPthreadAttrDestroy(&attr)
		return false
	}
	var tid uintptr
	rc := linuxWeakPthreadCreate(
		(*uintptr)(linuxThreadNoEscape(unsafe.Pointer(&tid))),
		linuxThreadNoEscape(unsafe.Pointer(&attr)),
		fn,
		arg,
	)
	_ = linuxWeakPthreadAttrDestroy(&attr)
	if rc != 0 {
		return false
	}
	if !detachedByAttr && tid != 0 {
		_ = linuxWeakPthreadDetach(tid)
	}
	return true
}

//go:nosplit
func linuxCloneStart(fn, arg unsafe.Pointer) bool {
	stackSz := rtEffectiveWorkerStackSize(linuxWorkerStackSize)
	stack := osAllocPages(stackSz)
	if stack == nil {
		return false
	}
	tlsRaw := osAllocPages(linuxWorkerTLSSize)
	if tlsRaw == nil {
		osFreePages(stack, stackSz)
		return false
	}
	// Place the thread pointer at the midpoint of the 8 KiB zeroed TLS block so
	// both amd64 Variant II (negative initial-exec offsets + self-pointer at %fs:0)
	// and arm64 Variant I (positive initial-exec offsets from tpidr_el0) reside
	// inside dedicated zeroed per-thread memory.
	tp := uintptr(tlsRaw) + linuxWorkerTLSSize/2
	*(*uintptr)(unsafe.Pointer(tp)) = tp

	// Write [fn @0, arg @8] onto the 16-byte aligned top of the new child stack.
	stackTop := uintptr(stack) + stackSz - 16
	*(*uintptr)(unsafe.Pointer(stackTop)) = uintptr(fn)
	*(*uintptr)(unsafe.Pointer(stackTop + 8)) = uintptr(arg)

	r := linuxCloneThread(linuxCloneFlags, stackTop, tp)
	if linuxSyscallErr(r) {
		osFreePages(tlsRaw, linuxWorkerTLSSize)
		osFreePages(stack, stackSz)
		return false
	}
	return true
}

//go:nosplit
func linuxUsesLibcPthread() bool {
	return linuxWeakPthreadCreateRef != nil
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	if fn == nil || unsafe.Sizeof(uintptr(0)) < 8 {
		return false
	}
	if linuxWeakPthreadCreateRef != nil {
		return linuxPthreadStart(fn, arg)
	}
	return linuxCloneStart(fn, arg)
}

//go:nosplit
func osThreadExit() {
	if !linuxUsesLibcPthread() {
		rawSyscall5(sysNrExit, 0, 0, 0, 0, 0)
	}
}
