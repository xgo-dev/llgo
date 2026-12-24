package sys

import (
	"fmt"

	"github.com/xgo-dev/llgo/target"
)

// LinkMode describes how the OS system layer invokes kernel/OS primitives.
type LinkMode uint8

const (
	LinkModeDirectSyscall LinkMode = iota + 1 // Linux direct kernel syscalls (zero libc)
	LinkModeLibSystem                         // Darwin libSystem.B.dylib direct ABI symbols
	LinkModeWin32DLL                          // Windows kernel32.dll / ntdll.dll stdcall imports
	LinkModeWasmImport                        // Wasm //go:wasmimport host primitives
)

// EHModel classifies the target's exception-unwinding strategy.
type EHModel uint8

const (
	EHDWARF EHModel = iota + 1 // Itanium DWARF / Darwin __unwind_info
	EHSEH                      // Windows SEH
	EHSJLJ                     // Portable setjmp/longjmp (Wasm / embedded)
)

// LinuxSyscalls lists the minimal direct kernel syscall numbers used by the
// zero-libc Linux runtime substrate.
type LinuxSyscalls struct {
	Mmap         uintptr
	Munmap       uintptr
	Madvise      uintptr
	Futex        uintptr
	Clone        uintptr
	RtSigaction  uintptr
	EpollCreate1 uintptr
	EpollCtl     uintptr
	EpollPwait   uintptr
	ClockGettime uintptr
	Write        uintptr
	ExitGroup    uintptr
	Gettid       uintptr
	SchedYield   uintptr
	Pipe2        uintptr
}

// PlatformSpec captures the OS/arch substrate contract for one compilation target.
type PlatformSpec struct {
	GOOS          string
	GOARCH        string
	LinkMode      LinkMode
	EHModel       EHModel
	PageSize      int64
	TLS           TLSLayout
	LinuxSyscalls *LinuxSyscalls // Non-nil for LinkModeDirectSyscall
	DirectSymbols []string       // Direct OS symbols (libSystem / Win32 / WASI)
}

var linuxAMD64Syscalls = LinuxSyscalls{
	Write:        1,
	Mmap:         9,
	Munmap:       11,
	RtSigaction:  13,
	SchedYield:   24,
	Madvise:      28,
	Clone:        56,
	Gettid:       186,
	Futex:        202,
	ClockGettime: 228,
	ExitGroup:    231,
	EpollCtl:     233,
	EpollPwait:   281,
	EpollCreate1: 291,
	Pipe2:        293,
}

var linuxARM64Syscalls = LinuxSyscalls{
	Pipe2:        59,
	Write:        64,
	EpollCreate1: 20,
	EpollCtl:     21,
	EpollPwait:   22,
	ExitGroup:    94,
	Futex:        98,
	ClockGettime: 113,
	SchedYield:   124,
	RtSigaction:  134,
	Gettid:       178,
	Munmap:       215,
	Clone:        220,
	Mmap:         222,
	Madvise:      233,
}

var darwinLibSystemSymbols = []string{
	"_mmap",
	"_munmap",
	"_madvise",
	"___ulock_wait",
	"___ulock_wake",
	"_pthread_create",
	"_kevent",
	"_kqueue",
	"_sigaction",
	"_write",
	"_exit",
	"_clock_gettime_nsec_np",
	"_pipe",
	"_sched_yield",
}

var windowsKernelSymbols = []string{
	"VirtualAlloc",
	"VirtualFree",
	"WaitOnAddress",
	"WakeByAddressSingle",
	"WakeByAddressAll",
	"CreateThread",
	"CreateIoCompletionPort",
	"GetQueuedCompletionStatusEx",
	"AddVectoredExceptionHandler",
	"WriteFile",
	"ExitProcess",
}

// PlatformSpecFor returns the zero-libc-preferred system substrate spec for target.
func PlatformSpecFor(spec *target.Spec) (*PlatformSpec, error) {
	if spec == nil {
		return nil, fmt.Errorf("sys: nil target spec")
	}
	ptrSize := spec.PtrSize()
	if ptrSize != 4 && ptrSize != 8 {
		ptrSize = 8
	}
	goWordSize := ptrSize
	if spec.GOARCH == "wasm" {
		// Go WebAssembly uses 64-bit Go words even on Memory32 targets.
		goWordSize = 8
	}
	tls := TLSLayoutForTarget(goWordSize, ptrSize)

	switch spec.GOOS {
	case "linux":
		switch spec.GOARCH {
		case "amd64":
			sc := linuxAMD64Syscalls
			return &PlatformSpec{
				GOOS: "linux", GOARCH: "amd64",
				LinkMode: LinkModeDirectSyscall, EHModel: EHDWARF,
				PageSize: 4096, TLS: tls, LinuxSyscalls: &sc,
			}, nil
		case "arm64":
			sc := linuxARM64Syscalls
			return &PlatformSpec{
				GOOS: "linux", GOARCH: "arm64",
				LinkMode: LinkModeDirectSyscall, EHModel: EHDWARF,
				PageSize: 4096, TLS: tls, LinuxSyscalls: &sc,
			}, nil
		}
	case "darwin":
		switch spec.GOARCH {
		case "arm64":
			return &PlatformSpec{
				GOOS: "darwin", GOARCH: "arm64",
				LinkMode: LinkModeLibSystem, EHModel: EHDWARF,
				PageSize: 16384, TLS: tls, DirectSymbols: darwinLibSystemSymbols,
			}, nil
		case "amd64":
			return &PlatformSpec{
				GOOS: "darwin", GOARCH: "amd64",
				LinkMode: LinkModeLibSystem, EHModel: EHDWARF,
				PageSize: 4096, TLS: tls, DirectSymbols: darwinLibSystemSymbols,
			}, nil
		}
	case "windows":
		switch spec.GOARCH {
		case "amd64", "arm64", "386":
			return &PlatformSpec{
				GOOS: spec.GOOS, GOARCH: spec.GOARCH,
				LinkMode: LinkModeWin32DLL, EHModel: EHSEH,
				PageSize: 4096, TLS: tls, DirectSymbols: windowsKernelSymbols,
			}, nil
		}
	case "wasip1", "js":
		if spec.GOARCH == "wasm" {
			return &PlatformSpec{
				GOOS: spec.GOOS, GOARCH: "wasm",
				LinkMode: LinkModeWasmImport, EHModel: EHSJLJ,
				PageSize: 65536, TLS: tls,
				DirectSymbols: []string{"fd_write", "clock_time_get", "proc_exit"},
			}, nil
		}
	}
	return nil, fmt.Errorf("sys: unsupported runtime target %s/%s", spec.GOOS, spec.GOARCH)
}

// AsmStubs returns the minimal target-native GAS/Clang assembly stub source
// providing zero-libc llgo_setjmp/llgo_longjmp (for per-site CFence fences)
// and, on Linux, the direct kernel llgo_syscall6 entry point.
func AsmStubs(spec *target.Spec) (string, error) {
	if spec == nil {
		return "", fmt.Errorf("sys: nil target spec")
	}
	switch spec.GOOS + "/" + spec.GOARCH {
	case "darwin/arm64":
		return darwinARM64Stubs, nil
	case "linux/arm64":
		return linuxARM64Stubs, nil
	case "darwin/amd64":
		return darwinAMD64Stubs, nil
	case "linux/amd64":
		return linuxAMD64Stubs, nil
	default:
		return "", fmt.Errorf("sys: no native asm stubs for %s/%s", spec.GOOS, spec.GOARCH)
	}
}

// Minimal callee-saved register save/restore (x19..x30, sp, d8..d15 = 168 bytes).
const darwinARM64Stubs = `.text
.p2align 2
.globl _llgo_setjmp
_llgo_setjmp:
	stp x19, x20, [x0, #0]
	stp x21, x22, [x0, #16]
	stp x23, x24, [x0, #32]
	stp x25, x26, [x0, #48]
	stp x27, x28, [x0, #64]
	stp x29, x30, [x0, #80]
	mov x2, sp
	str x2, [x0, #96]
	stp d8,  d9,  [x0, #104]
	stp d10, d11, [x0, #120]
	stp d12, d13, [x0, #136]
	stp d14, d15, [x0, #152]
	mov x0, #0
	ret

.p2align 2
.globl _llgo_longjmp
_llgo_longjmp:
	ldp x19, x20, [x0, #0]
	ldp x21, x22, [x0, #16]
	ldp x23, x24, [x0, #32]
	ldp x25, x26, [x0, #48]
	ldp x27, x28, [x0, #64]
	ldp x29, x30, [x0, #80]
	ldr x2, [x0, #96]
	mov sp, x2
	ldp d8,  d9,  [x0, #104]
	ldp d10, d11, [x0, #120]
	ldp d12, d13, [x0, #136]
	ldp d14, d15, [x0, #152]
	cmp x1, #0
	csinc x0, x1, xzr, ne
	ret
`

const linuxARM64Stubs = `.text
.p2align 2
.globl llgo_setjmp
.type llgo_setjmp, %function
llgo_setjmp:
	stp x19, x20, [x0, #0]
	stp x21, x22, [x0, #16]
	stp x23, x24, [x0, #32]
	stp x25, x26, [x0, #48]
	stp x27, x28, [x0, #64]
	stp x29, x30, [x0, #80]
	mov x2, sp
	str x2, [x0, #96]
	stp d8,  d9,  [x0, #104]
	stp d10, d11, [x0, #120]
	stp d12, d13, [x0, #136]
	stp d14, d15, [x0, #152]
	mov x0, #0
	ret
.size llgo_setjmp, .-llgo_setjmp

.p2align 2
.globl llgo_longjmp
.type llgo_longjmp, %function
llgo_longjmp:
	ldp x19, x20, [x0, #0]
	ldp x21, x22, [x0, #16]
	ldp x23, x24, [x0, #32]
	ldp x25, x26, [x0, #48]
	ldp x27, x28, [x0, #64]
	ldp x29, x30, [x0, #80]
	ldr x2, [x0, #96]
	mov sp, x2
	ldp d8,  d9,  [x0, #104]
	ldp d10, d11, [x0, #120]
	ldp d12, d13, [x0, #136]
	ldp d14, d15, [x0, #152]
	cmp x1, #0
	csinc x0, x1, xzr, ne
	ret
.size llgo_longjmp, .-llgo_longjmp

.p2align 2
.globl llgo_syscall6
.type llgo_syscall6, %function
llgo_syscall6:
	mov x8, x0
	mov x0, x1
	mov x1, x2
	mov x2, x3
	mov x3, x4
	mov x4, x5
	mov x5, x6
	svc #0
	ret
.size llgo_syscall6, .-llgo_syscall6
`

// Minimal SysV AMD64 callee-saved register save/restore (rbx, rbp, r12..r15, rsp, rip = 64 bytes).
const darwinAMD64Stubs = `.text
.p2align 4
.globl _llgo_setjmp
_llgo_setjmp:
	movq %rbx, 0(%rdi)
	movq %rbp, 8(%rdi)
	movq %r12, 16(%rdi)
	movq %r13, 24(%rdi)
	movq %r14, 32(%rdi)
	movq %r15, 40(%rdi)
	leaq 8(%rsp), %rax
	movq %rax, 48(%rdi)
	movq 0(%rsp), %rax
	movq %rax, 56(%rdi)
	xorl %eax, %eax
	ret

.p2align 4
.globl _llgo_longjmp
_llgo_longjmp:
	movq 0(%rdi), %rbx
	movq 8(%rdi), %rbp
	movq 16(%rdi), %r12
	movq 24(%rdi), %r13
	movq 32(%rdi), %r14
	movq 40(%rdi), %r15
	movq 48(%rdi), %rsp
	movq %rsi, %rax
	testq %rax, %rax
	jnz 1f
	movl $1, %eax
1:
	jmp *56(%rdi)
`

const linuxAMD64Stubs = `.text
.p2align 4
.globl llgo_setjmp
.type llgo_setjmp, @function
llgo_setjmp:
	movq %rbx, 0(%rdi)
	movq %rbp, 8(%rdi)
	movq %r12, 16(%rdi)
	movq %r13, 24(%rdi)
	movq %r14, 32(%rdi)
	movq %r15, 40(%rdi)
	leaq 8(%rsp), %rax
	movq %rax, 48(%rdi)
	movq 0(%rsp), %rax
	movq %rax, 56(%rdi)
	xorl %eax, %eax
	ret
.size llgo_setjmp, .-llgo_setjmp

.p2align 4
.globl llgo_longjmp
.type llgo_longjmp, @function
llgo_longjmp:
	movq 0(%rdi), %rbx
	movq 8(%rdi), %rbp
	movq 16(%rdi), %r12
	movq 24(%rdi), %r13
	movq 32(%rdi), %r14
	movq 40(%rdi), %r15
	movq 48(%rdi), %rsp
	movq %rsi, %rax
	testq %rax, %rax
	jnz 1f
	movl $1, %eax
1:
	jmp *56(%rdi)
.size llgo_longjmp, .-llgo_longjmp

.p2align 4
.globl llgo_syscall6
.type llgo_syscall6, @function
llgo_syscall6:
	movq %rdi, %rax
	movq %rsi, %rdi
	movq %rdx, %rsi
	movq %rcx, %rdx
	movq %r8,  %r10
	movq %r9,  %r8
	movq 8(%rsp), %r9
	syscall
	ret
.size llgo_syscall6, .-llgo_syscall6
`
