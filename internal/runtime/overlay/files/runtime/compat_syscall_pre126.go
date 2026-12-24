//go:build llgo && !freestanding && darwin && !go1.26

package runtime

// Go 1.24-1.25 Darwin syscall libc entrypoints (replaced by syscall.syscalln in Go 1.26+).

//go:linkname syscallRawSyscall syscall.rawSyscall
func syscallRawSyscall(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	_, _, _, _ = fn, a1, a2, a3
	return 0, 0, 78 // ENOSYS
}

//go:linkname syscallRawSyscall6 syscall.rawSyscall6
func syscallRawSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, err uintptr) {
	_, _, _, _, _, _, _ = fn, a1, a2, a3, a4, a5, a6
	return 0, 0, 78 // ENOSYS
}

//go:linkname syscallSyscall syscall.syscall
func syscallSyscall(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	return syscallRawSyscall(fn, a1, a2, a3)
}

//go:linkname syscallSyscallX syscall.syscallX
func syscallSyscallX(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	return syscallRawSyscall(fn, a1, a2, a3)
}
