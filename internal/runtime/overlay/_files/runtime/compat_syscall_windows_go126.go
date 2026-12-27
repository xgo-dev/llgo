//go:build llgo && windows && !freestanding && go1.26

package runtime

import "unsafe"

// Go 1.26+ syscall/dll_windows.go loads DLLs through syscall.__LoadLibraryExW
// and syscall.__GetProcAddress (populated by the linker from
// //go:cgo_import_dynamic in cmd/go). Populate both weak-aliased globals from
// kernel32.dll at runtime init before syscall.init runs.

//go:linkname winSyscallLoadLibraryExW syscall.__LoadLibraryExW
var winSyscallLoadLibraryExW unsafe.Pointer

//go:linkname winSyscallGetProcAddress syscall.__GetProcAddress
var winSyscallGetProcAddress unsafe.Pointer

var (
	winLoadLibraryExWSym = [15]byte{'L', 'o', 'a', 'd', 'L', 'i', 'b', 'r', 'a', 'r', 'y', 'E', 'x', 'W', 0}
	winGetProcAddressSym = [15]byte{'G', 'e', 't', 'P', 'r', 'o', 'c', 'A', 'd', 'd', 'r', 'e', 's', 's', 0}
)

func winInitSyscallDLLHooks() {
	k32 := winGetModuleHandleA(unsafe.Pointer(&winKernel32DLLName[0]))
	if k32 == 0 {
		return
	}
	if p := winGetProcAddress(k32, unsafe.Pointer(&winLoadLibraryExWSym[0])); p != nil {
		winSyscallLoadLibraryExW = p
	}
	if p := winGetProcAddress(k32, unsafe.Pointer(&winGetProcAddressSym[0])); p != nil {
		winSyscallGetProcAddress = p
	}
}
