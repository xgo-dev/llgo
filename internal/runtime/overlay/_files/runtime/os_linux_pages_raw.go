//go:build llgo && linux && !llgo_sanitizer

package runtime

import "unsafe"

// Non-sanitizer Linux page management via direct kernel syscalls (zero libc).

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	return linuxRawAllocPages(size)
}

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		rawSyscall5(sysNrMunmap, uintptr(p), size, 0, 0, 0)
	}
}

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		rawSyscall5(sysNrMadvise, uintptr(p), size, linuxMadvDontNeed, 0, 0)
	}
}
