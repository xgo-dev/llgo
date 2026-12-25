//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Windows x64 external C thread cleanup hook via Win32 FlsAlloc + FlsSetValue
// (kernel32.dll). Registers rtExtThreadDestructor so exiting foreign Win32
// threads detach and recycle their unmanaged mState cleanly.

const (
	gcExtFlsUninit  uint32 = 0
	gcExtFlsReady   uint32 = 1
	gcExtFlsFailed  uint32 = 2
	winFlsOutOfIdxs uint32 = 0xFFFFFFFF
)

var (
	gcExtKeyLock  rtMutex
	gcExtKeyState uint32
	gcExtWinFls   uint32
)

//llgo:nonblocking
//go:linkname winFlsAlloc stdcall.FlsAlloc
func winFlsAlloc(cb unsafe.Pointer) uint32

//llgo:nonblocking
//go:linkname winFlsSetValue stdcall.FlsSetValue
func winFlsSetValue(idx uint32, val unsafe.Pointer) int32

//go:nosplit
func rtExtThreadRegisterKey(mpRaw unsafe.Pointer) {
	if mpRaw == nil {
		return
	}
	st := rtAtomicLoadSeq32(&gcExtKeyState)
	if st == gcExtFlsUninit {
		gcExtKeyLock.lock()
		st = rtAtomicLoadSeq32(&gcExtKeyState)
		if st == gcExtFlsUninit {
			dtor := rtExtThreadDtorCodePtr()
			idx := winFlsAlloc(dtor)
			if dtor != nil && idx != winFlsOutOfIdxs {
				gcExtWinFls = idx
				st = gcExtFlsReady
			} else {
				st = gcExtFlsFailed
			}
			rtAtomicStoreSeq32(&gcExtKeyState, st)
		}
		gcExtKeyLock.unlock()
	}
	if st == gcExtFlsReady {
		_ = winFlsSetValue(gcExtWinFls, mpRaw)
	}
}
