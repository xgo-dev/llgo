//go:build llgo && darwin

package runtime

import "unsafe"

// macOS (darwin) OS substrate: calls Apple's stable libSystem.B.dylib ABI
// directly via //go:linkname C.<sym> with //llgo:nonblocking (zero custom C glue).

const (
	darwinProtRead  = 1
	darwinProtWrite = 2
	darwinMapPriv   = 0x0002
	darwinMapAnon   = 0x1000

	darwinClockRealtime  = 0
	darwinClockMonotonic = 6

	darwinSCPagesize      = 29
	darwinSCNProcessorsOn = 58
)

type darwinTimespec struct {
	sec  int64
	nsec int64
}

var (
	darwinScratchTS  darwinTimespec
	darwinScratchFV  rtFuncVal
	darwinScratchPtr unsafe.Pointer
)

//llgo:nonblocking
//go:linkname darwinWrite C.write
func darwinWrite(fd int32, p unsafe.Pointer, n uintptr) int

//llgo:nonblocking
//go:linkname darwinMmap C.mmap
func darwinMmap(addr unsafe.Pointer, length uintptr, prot, flags, fd int32, offset int64) unsafe.Pointer

//llgo:nonblocking
//go:linkname darwinMunmap C.munmap
func darwinMunmap(addr unsafe.Pointer, length uintptr) int32

//llgo:nonblocking
//go:linkname darwinClockGettime C.clock_gettime
func darwinClockGettime(clkID int32, tp *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinGetentropy C.getentropy
func darwinGetentropy(buf unsafe.Pointer, buflen uintptr) int32

//llgo:nonblocking
//go:linkname darwinExit C._exit
func darwinExit(code int32)

//llgo:nonblocking
//go:linkname darwinNanosleep C.nanosleep
func darwinNanosleep(req, rem *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinSchedYield C.sched_yield
func darwinSchedYield() int32

//llgo:nonblocking
//go:linkname darwinFcntl C.fcntl
func darwinFcntl(fd, cmd int32, __llgo_va_list ...any) int32

//llgo:nonblocking
//go:linkname darwinSysconf C.sysconf
func darwinSysconf(name int32) int64

//llgo:nonblocking
//go:linkname darwinKqueue C.kqueue
func darwinKqueue() int32

//llgo:nonblocking
//go:linkname darwinKevent C.kevent
func darwinKevent(kq int32, changelist unsafe.Pointer, nchanges int32, eventlist unsafe.Pointer, nevents int32, timeout *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinErrnoPtr C.__error
func darwinErrnoPtr() *int32

//go:nosplit
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	return int32(darwinWrite(int32(fd), p, uintptr(n)))
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	p := darwinMmap(nil, size, darwinProtRead|darwinProtWrite, darwinMapPriv|darwinMapAnon, -1, 0)
	if uintptr(p) == ^uintptr(0) {
		return nil
	}
	return p
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 20 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		darwinMunmap(p, size)
	}
}

//go:nosplit
func osNanotime() int64 {
	darwinClockGettime(darwinClockMonotonic, &darwinScratchTS)
	return darwinScratchTS.sec*1_000_000_000 + darwinScratchTS.nsec
}

//go:nosplit
func osWalltimeNs() int64 {
	darwinClockGettime(darwinClockRealtime, &darwinScratchTS)
	return darwinScratchTS.sec*1_000_000_000 + darwinScratchTS.nsec
}

func osGetRandom(dst *byte, n uintptr) {
	var off uintptr
	for off < n {
		chunk := n - off
		if chunk > 256 {
			chunk = 256
		}
		darwinGetentropy(unsafe.Add(unsafe.Pointer(dst), off), chunk)
		off += chunk
	}
}

func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	darwinScratchTS.sec = ns / 1_000_000_000
	darwinScratchTS.nsec = ns % 1_000_000_000
	darwinNanosleep(&darwinScratchTS, nil)
}

func osYield() { darwinSchedYield() }

//go:nosplit
func osExit(code int32) { darwinExit(code) }

func osFcntl(fd, cmd, arg int32) (int32, int32) {
	r := darwinFcntl(fd, cmd, arg)
	if r < 0 {
		return -1, 1
	}
	return r, 0
}

func osPageSize() int {
	if v := darwinSysconf(darwinSCPagesize); v > 0 {
		return int(v)
	}
	return 16384
}

func osNumCPU() int {
	if v := darwinSysconf(darwinSCNProcessorsOn); v > 0 {
		return int(v)
	}
	return 1
}

// --- Unmodified GOROOT syscall Darwin libSystem dispatchers ---

//go:nosplit
func darwinRawCall9(fn, a0, a1, a2, a3, a4, a5, a6, a7, stack0 uintptr) uintptr {
	darwinScratchFV.fn = fn
	darwinScratchPtr = unsafe.Pointer(&darwinScratchFV)
	f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr)(unsafe.Pointer(&darwinScratchPtr))
	darwinScratchPtr = nil
	return f(a0, a1, a2, a3, a4, a5, a6, a7, stack0)
}

//go:linkname darwinSyscallRawN syscall.rawsyscalln
//go:nosplit
func darwinSyscallRawN(fn uintptr, args ...uintptr) (r1, r2, err uintptr) {
	if fn == 0 {
		return ^uintptr(0), 0, 22 // EINVAL
	}
	var a [8]uintptr
	n := len(args)
	if n > len(a) {
		n = len(a)
	}
	for i := 0; i < n; i++ {
		a[i] = args[i]
	}
	// Apple arm64 passes variadic args (open/fcntl/ioctl 3rd arg, openat 4th arg)
	// at 0(SP), which is the 9th parameter slot of darwinRawCall9 (matching
	// Go's runtime/sys_darwin_arm64.s:syscallN_trampoline).
	var stack0 uintptr
	switch len(args) {
	case 3:
		stack0 = a[2]
	case 4, 6:
		stack0 = a[3]
	}
	r1 = darwinRawCall9(fn, a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], stack0)
	if r1 == ^uintptr(0) {
		if ep := darwinErrnoPtr(); ep != nil && *ep != 0 {
			err = uintptr(*ep)
		}
	}
	return r1, 0, err
}

//go:linkname darwinSyscallN syscall.syscalln
//go:nosplit
func darwinSyscallN(fn uintptr, args ...uintptr) (r1, r2, err uintptr) {
	entersyscall()
	r1, r2, err = darwinSyscallRawN(fn, args...)
	exitsyscall(tlsPtr(), unsafe.Pointer(gTLS.m))
	return r1, r2, err
}

//go:linkname darwinX509Syscall crypto/x509/internal/macos.syscall
//go:nosplit
func darwinX509Syscall(fn, a1, a2, a3, a4, a5 uintptr, f1 float64) uintptr {
	if fn == 0 {
		return 0
	}
	entersyscall()
	darwinScratchFV.fn = fn
	darwinScratchPtr = unsafe.Pointer(&darwinScratchFV)
	f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, float64) uintptr)(unsafe.Pointer(&darwinScratchPtr))
	darwinScratchPtr = nil
	r := f(a1, a2, a3, a4, a5, f1)
	exitsyscall(tlsPtr(), unsafe.Pointer(gTLS.m))
	return r
}
