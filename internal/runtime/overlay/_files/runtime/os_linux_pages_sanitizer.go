//go:build llgo && linux && llgo_sanitizer

package runtime

import "unsafe"

// Sanitizer-mode (-asan / -race) Linux page management via libc mmap/munmap/
// madvise so libtsan/libasan/libmsan intercept every page allocation, unmap,
// and scavenge and wipe stale shadow memory when virtual addresses are reused
// across threads.

//llgo:nonblocking
//go:linkname linuxLibcMmap C.mmap
func linuxLibcMmap(addr unsafe.Pointer, length uintptr, prot, flags, fd int32, offset int) unsafe.Pointer

//llgo:nonblocking
//go:linkname linuxLibcMunmap C.munmap
func linuxLibcMunmap(addr unsafe.Pointer, length uintptr) int32

//llgo:nonblocking
//go:linkname linuxLibcMadvise C.madvise
func linuxLibcMadvise(addr unsafe.Pointer, length uintptr, advice int32) int32

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	p := linuxLibcMmap(nil, size, linuxProtRead|linuxProtWrite, linuxMapPriv|linuxMapAnon, -1, 0)
	if uintptr(p) == ^uintptr(0) {
		return nil
	}
	return p
}

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		linuxLibcMunmap(p, size)
	}
}

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		linuxLibcMadvise(p, size, linuxMadvDontNeed)
	}
}
