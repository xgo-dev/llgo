//go:build llgo && windows && !freestanding && !go1.26

package runtime

import "unsafe"

// Go 1.24-1.25 syscall/dll_windows.go declares bodyless loadlibrary,
// loadsystemlibrary, and getprocaddress implemented in runtime.

const winLoadLibrarySearchSystem32 = uint32(0x00000800)

func winInitSyscallDLLHooks() {}

//go:linkname winSyscallLoadLibrary syscall.loadlibrary
func winSyscallLoadLibrary(filename *uint16) (handle uintptr, err uintptr) {
	entersyscall()
	winSetLastError(0)
	handle = winLoadLibraryExW(unsafe.Pointer(filename), 0, 0)
	if handle == 0 {
		err = uintptr(winGetLastError())
	}
	exitsyscall()
	return handle, err
}

//go:linkname winSyscallLoadSystemLibrary syscall.loadsystemlibrary
func winSyscallLoadSystemLibrary(filename *uint16) (handle uintptr, err uintptr) {
	entersyscall()
	winSetLastError(0)
	handle = winLoadLibraryExW(unsafe.Pointer(filename), 0, winLoadLibrarySearchSystem32)
	if handle == 0 {
		err = uintptr(winGetLastError())
	}
	exitsyscall()
	return handle, err
}

//go:linkname winSyscallGetProcAddressFn syscall.getprocaddress
func winSyscallGetProcAddressFn(handle uintptr, procname *uint8) (proc uintptr, err uintptr) {
	entersyscall()
	winSetLastError(0)
	p := winGetProcAddress(handle, unsafe.Pointer(procname))
	if p == nil {
		err = uintptr(winGetLastError())
	} else {
		proc = uintptr(p)
	}
	exitsyscall()
	return proc, err
}
