//go:build llgo && linux && !llgo_sanitizer

package runtime

import "unsafe"

// Linux worker thread creation for non-sanitizer builds:
//   - On hosted Linux builds linked against libc (glibc / musl), weak-linked
//     C.pthread_create resolves to libc's pthread_create so every worker M and
//     sysmon thread receives a valid libc pthread_t TCB (required when unpinned
//     goroutines migrate to worker Ms and call C/glibc APIs such as
//     pthread_join, pthread_create, pthread_self, errno, locale, or C++
//     thread_local).
//   - On freestanding CRTNone Linux builds (zero libc), the weak symbols
//     resolve to nil and osThreadStart falls back to the zero-libc raw clone(2)
//     syscall trampoline with an 8 KiB LLGo TLS block.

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

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadCreate C.pthread_create
func linuxWeakPthreadCreate(thread *uintptr, attr unsafe.Pointer, startRoutine, arg unsafe.Pointer) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadDetach C.pthread_detach
func linuxWeakPthreadDetach(thread uintptr) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrInit C.pthread_attr_init
func linuxWeakPthreadAttrInit(attr *linuxPthreadAttr) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrSetStackSize C.pthread_attr_setstacksize
func linuxWeakPthreadAttrSetStackSize(attr *linuxPthreadAttr, stacksize uintptr) int32

//llgointernal:weak
//llgo:nonblocking
//go:linkname linuxWeakPthreadAttrSetDetachState C.pthread_attr_setdetachstate
func linuxWeakPthreadAttrSetDetachState(attr *linuxPthreadAttr, detachstate int32) int32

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

	linuxSpawnLock rtMutex
	linuxSpawnAttr linuxPthreadAttr
	linuxSpawnTID  uintptr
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
	linuxSpawnLock.lock()
	var attrPtr unsafe.Pointer
	detachedByAttr := false
	if linuxWeakPthreadAttrInitRef != nil &&
		linuxWeakPthreadAttrDestroyRef != nil &&
		linuxWeakPthreadAttrInit(&linuxSpawnAttr) == 0 {
		if linuxWeakPthreadAttrSetStackSizeRef != nil {
			_ = linuxWeakPthreadAttrSetStackSize(&linuxSpawnAttr, linuxWorkerStackSize)
		}
		if linuxWeakPthreadAttrSetDetachStateRef != nil &&
			linuxWeakPthreadAttrSetDetachState(&linuxSpawnAttr, linuxPthreadCreateDetached) == 0 {
			detachedByAttr = true
		}
		attrPtr = unsafe.Pointer(&linuxSpawnAttr)
	}
	linuxSpawnTID = 0
	rc := linuxWeakPthreadCreate(&linuxSpawnTID, attrPtr, fn, arg)
	if attrPtr != nil {
		_ = linuxWeakPthreadAttrDestroy(&linuxSpawnAttr)
	}
	if rc == 0 && !detachedByAttr && linuxSpawnTID != 0 && linuxWeakPthreadDetachRef != nil {
		_ = linuxWeakPthreadDetach(linuxSpawnTID)
	}
	linuxSpawnLock.unlock()
	return rc == 0
}

//go:nosplit
func linuxCloneStart(fn, arg unsafe.Pointer) bool {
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
