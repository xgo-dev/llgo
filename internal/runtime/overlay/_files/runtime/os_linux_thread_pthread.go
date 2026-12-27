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

var (
	linuxSpawnLock rtMutex
	linuxSpawnAttr linuxPthreadAttr
	linuxSpawnTID  uintptr
)

//llgo:nonblocking
//go:linkname linuxPthreadCreate C.pthread_create
func linuxPthreadCreate(thread *uintptr, attr unsafe.Pointer, startRoutine, arg unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname linuxPthreadDetach C.pthread_detach
func linuxPthreadDetach(thread uintptr) int32

//llgo:nonblocking
//go:linkname linuxPthreadAttrInit C.pthread_attr_init
func linuxPthreadAttrInit(attr *linuxPthreadAttr) int32

//llgo:nonblocking
//go:linkname linuxPthreadAttrSetStackSize C.pthread_attr_setstacksize
func linuxPthreadAttrSetStackSize(attr *linuxPthreadAttr, stacksize uintptr) int32

//llgo:nonblocking
//go:linkname linuxPthreadAttrSetDetachState C.pthread_attr_setdetachstate
func linuxPthreadAttrSetDetachState(attr *linuxPthreadAttr, detachstate int32) int32

//llgo:nonblocking
//go:linkname linuxPthreadAttrDestroy C.pthread_attr_destroy
func linuxPthreadAttrDestroy(attr *linuxPthreadAttr) int32

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	if fn == nil || unsafe.Sizeof(uintptr(0)) < 8 {
		return false
	}
	linuxSpawnLock.lock()
	var attrPtr unsafe.Pointer
	detachedByAttr := false
	if linuxPthreadAttrInit(&linuxSpawnAttr) == 0 {
		_ = linuxPthreadAttrSetStackSize(&linuxSpawnAttr, linuxWorkerStackSize)
		if linuxPthreadAttrSetDetachState(&linuxSpawnAttr, linuxPthreadCreateDetached) == 0 {
			detachedByAttr = true
		}
		attrPtr = unsafe.Pointer(&linuxSpawnAttr)
	}
	linuxSpawnTID = 0
	rc := linuxPthreadCreate(&linuxSpawnTID, attrPtr, fn, arg)
	if attrPtr != nil {
		_ = linuxPthreadAttrDestroy(&linuxSpawnAttr)
	}
	if rc == 0 && !detachedByAttr && linuxSpawnTID != 0 {
		_ = linuxPthreadDetach(linuxSpawnTID)
	}
	linuxSpawnLock.unlock()
	return rc == 0
}
