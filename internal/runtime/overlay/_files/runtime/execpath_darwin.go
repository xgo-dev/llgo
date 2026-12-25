//go:build llgo && darwin && !freestanding

package runtime

import "unsafe"

// Populate os.executablePath from dyld on macOS using _NSGetExecutablePath.

//go:noescape
//llgo:nonblocking
//go:linkname darwinNSGetExecutablePath C._NSGetExecutablePath
func darwinNSGetExecutablePath(buf unsafe.Pointer, bufsize *uint32) int32

func init() {
	rtInitMainThread()
	if osExecutablePath != "" {
		return
	}
	var stackBuf [1024]byte
	sz := uint32(len(stackBuf))
	if darwinNSGetExecutablePath(unsafe.Pointer(&stackBuf[0]), &sz) == 0 {
		osExecutablePath = rtCStringToGo(&stackBuf[0])
		return
	}
	if sz == 0 || sz > 65536 {
		return
	}
	heapBuf := rtAllocZeroed(uintptr(sz))
	if darwinNSGetExecutablePath(heapBuf, &sz) == 0 {
		osExecutablePath = rtCStringToGo((*byte)(heapBuf))
	}
}
