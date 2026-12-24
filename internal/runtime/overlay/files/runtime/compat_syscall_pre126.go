//go:build llgo && !freestanding && darwin && !go1.26

package runtime

// Go 1.24-1.25 Darwin syscall libc entrypoints (replaced by syscall.syscalln in Go 1.26+).

//go:linkname sysDarwinSyscallN llgo.rt.darwinSyscallN
func sysDarwinSyscallN(fn uintptr, args *uintptr, nargs uintptr, r1, r2 *uintptr) uintptr

//go:linkname syscallRawSyscall syscall.rawSyscall
func syscallRawSyscall(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	args := [3]uintptr{a1, a2, a3}
	err = sysDarwinSyscallN(fn, &args[0], 3, &r1, &r2)
	return r1, r2, err
}

//go:linkname syscallRawSyscall6 syscall.rawSyscall6
func syscallRawSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, err uintptr) {
	args := [6]uintptr{a1, a2, a3, a4, a5, a6}
	err = sysDarwinSyscallN(fn, &args[0], 6, &r1, &r2)
	return r1, r2, err
}

//go:linkname syscallSyscall syscall.syscall
func syscallSyscall(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	args := [3]uintptr{a1, a2, a3}
	err = sysDarwinSyscallN(fn, &args[0], 3, &r1, &r2)
	return r1, r2, err
}

//go:linkname syscallSyscallX syscall.syscallX
func syscallSyscallX(fn, a1, a2, a3 uintptr) (r1, r2, err uintptr) {
	return syscallSyscall(fn, a1, a2, a3)
}
