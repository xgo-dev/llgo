//go:build llgo && linux && 386

package runtime

import "unsafe"

const (
	sysNrWrite            uintptr = 4
	sysNrFcntl            uintptr = 55
	sysNrOldMmap          uintptr = 90
	sysNrMunmap           uintptr = 91
	sysNrSchedYield       uintptr = 158
	sysNrNanosleep        uintptr = 162
	sysNrSchedGetaffinity uintptr = 242
	sysNrExitGroup        uintptr = 252
	sysNrClockGettime     uintptr = 265
	sysNrGetrandom        uintptr = 355
)

type linux386MmapArg struct {
	addr   uintptr
	length uintptr
	prot   uintptr
	flags  uintptr
	fd     uintptr
	offset uintptr
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	arg := linux386MmapArg{
		length: size,
		prot:   linuxProtRead | linuxProtWrite,
		flags:  linuxMapPriv | linuxMapAnon,
		fd:     ^uintptr(0),
	}
	r := rawSyscall5(sysNrOldMmap, uintptr(unsafe.Pointer(&arg)), 0, 0, 0, 0)
	if linuxSyscallErr(r) {
		return nil
	}
	return unsafe.Pointer(r)
}
