//go:build llgo && linux

package runtime

const linuxENOTSUP uintptr = 0x5f

// syscallRuntimeDoAllThreadsSyscall satisfies GOROOT syscall.AllThreadsSyscall
// and syscall.AllThreadsSyscall6 on Linux. Binaries linked against libc/pthread
// (where C libraries may spawn threads unknown to the Go runtime) or running
// multiple OS threads without a controlled thread-signal registry return
// ENOTSUP matching Go's cgo contract; single-thread zero-libc binaries execute
// the syscall directly.
//
//go:linkname syscallRuntimeDoAllThreadsSyscall syscall.runtime_doAllThreadsSyscall
//go:uintptrescapes
func syscallRuntimeDoAllThreadsSyscall(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2, err uintptr) {
	if linuxUsesLibcPthread() || rtAtomicLoad32(&rtMultiM) != 0 {
		return ^uintptr(0), ^uintptr(0), linuxENOTSUP
	}
	return linuxAllThreadsDirectSyscall(trap, a1, a2, a3, a4, a5, a6)
}
