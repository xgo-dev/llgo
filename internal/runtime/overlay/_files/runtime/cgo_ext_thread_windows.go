//go:build llgo && windows && amd64

package runtime

import "unsafe"

// Windows x64 external C thread cleanup hook via Win32 FlsAlloc + FlsSetValue
// (kernel32.dll). Registers rtExtThreadDestructor before publishing an external
// mState's TLS pointer into rtAllM; returns false on any failure so
// rtAttachForeignM fails closed instead of risking a dangling mp.tls scan.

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
func rtRegisterExtThreadExitHook(mpRaw unsafe.Pointer) bool {
	if mpRaw == nil {
		return false
	}
	st := rtAtomicLoadSeq32(&gcExtKeyState)
	if st == gcExtFlsUninit {
		gcExtKeyLock.lock()
		st = rtAtomicLoadSeq32(&gcExtKeyState)
		if st == gcExtFlsUninit {
			dtor := rtExtThreadDtorCodePtr()
			if dtor != nil {
				if idx := winFlsAlloc(dtor); idx != winFlsOutOfIdxs {
					gcExtWinFls = idx
					st = gcExtFlsReady
				} else {
					st = gcExtFlsFailed
				}
			} else {
				st = gcExtFlsFailed
			}
			rtAtomicStoreSeq32(&gcExtKeyState, st)
		}
		gcExtKeyLock.unlock()
	}
	if st != gcExtFlsReady {
		return false
	}
	return winFlsSetValue(gcExtWinFls, mpRaw) != 0
}
