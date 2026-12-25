//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// POSIX external C thread cleanup hook via pthread_key_create +
// pthread_setspecific. Registers rtExtThreadDestructor once before publishing
// an external mState's TLS pointer into rtAllM; returns false on any failure
// so rtAttachForeignM fails closed instead of risking a dangling mp.tls scan.

const (
	gcExtKeyUninit uint32 = 0
	gcExtKeyReady  uint32 = 1
	gcExtKeyFailed uint32 = 2
)

var (
	gcExtKeyLock  rtMutex
	gcExtKeyState uint32
	gcExtPosixKey uintptr
)

//go:noescape
//llgo:nonblocking
//go:linkname posixPthreadKeyCreate C.pthread_key_create
func posixPthreadKeyCreate(key *uintptr, dtor unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname posixPthreadSetSpecific C.pthread_setspecific
func posixPthreadSetSpecific(key uintptr, val unsafe.Pointer) int32

//go:nosplit
func rtRegisterExtThreadExitHook(mpRaw unsafe.Pointer) bool {
	if mpRaw == nil {
		return false
	}
	st := rtAtomicLoadSeq32(&gcExtKeyState)
	if st == gcExtKeyUninit {
		gcExtKeyLock.lock()
		st = rtAtomicLoadSeq32(&gcExtKeyState)
		if st == gcExtKeyUninit {
			dtor := rtExtThreadDtorCodePtr()
			if dtor != nil && posixPthreadKeyCreate(&gcExtPosixKey, dtor) == 0 {
				st = gcExtKeyReady
			} else {
				st = gcExtKeyFailed
			}
			rtAtomicStoreSeq32(&gcExtKeyState, st)
		}
		gcExtKeyLock.unlock()
	}
	if st != gcExtKeyReady {
		return false
	}
	return posixPthreadSetSpecific(gcExtPosixKey, mpRaw) == 0
}
