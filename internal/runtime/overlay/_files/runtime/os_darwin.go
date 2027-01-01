//go:build llgo && darwin

package runtime

import "unsafe"

// macOS (darwin) OS substrate: calls Apple's stable libSystem.B.dylib ABI
// directly via //go:linkname C.<sym> with //llgo:nonblocking (zero custom C glue).

const (
	darwinProtRead         = 1
	darwinProtWrite        = 2
	darwinMapPriv          = 0x0002
	darwinMapAnon          = 0x1000
	darwinMadvFree         = 5
	darwinMadvFreeReusable = 7

	darwinClockRealtime  = 0
	darwinClockMonotonic = 6
	darwinClockUptimeRaw = 8

	darwinSCPagesize      = 29
	darwinSCNProcessorsOn = 58

	darwinULCompareAndWait uint32 = 1
	darwinULFWakeAll       uint32 = 0x00000100
	darwinULFNoErrno       uint32 = 0x01000000

	darwinPthreadCreateDetached int32   = 2
	darwinWorkerStackSize       uintptr = 2 << 20
)

type darwinTimespec struct {
	sec  int64
	nsec int64
}

type darwinPthreadAttr struct {
	sig    int64
	opaque [56]byte
}

var (
	darwinBootFV    rtFuncVal
	darwinSpawnLock rtMutex
	darwinSpawnAttr darwinPthreadAttr
	darwinSpawnTID  uintptr
)

//go:noescape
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
//go:linkname darwinMadvise C.madvise
func darwinMadvise(addr unsafe.Pointer, length uintptr, advice int32) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinClockGettime C.clock_gettime
func darwinClockGettime(clkID int32, tp *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinClockGettimeNsec C.clock_gettime_nsec_np
func darwinClockGettimeNsec(clkID int32) uint64

//go:noescape
//llgo:nonblocking
//go:linkname darwinGetentropy C.getentropy
func darwinGetentropy(buf unsafe.Pointer, buflen uintptr) int32

//llgo:nonblocking
//go:linkname darwinExit C._exit
func darwinExit(code int32)

//go:noescape
//llgo:nonblocking
//go:linkname darwinNanosleep C.nanosleep
func darwinNanosleep(req, rem *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinFcntl C.fcntl
func darwinFcntl(fd, cmd int32, __llgo_va_list ...any) int32

//llgo:nonblocking
//go:linkname darwinSysconf C.sysconf
func darwinSysconf(name int32) int64

//llgo:nonblocking
//go:linkname darwinKqueue C.kqueue
func darwinKqueue() int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinKevent C.kevent
func darwinKevent(kq int32, changelist unsafe.Pointer, nchanges int32, eventlist unsafe.Pointer, nevents int32, timeout *darwinTimespec) int32

//llgo:nonblocking
//go:linkname darwinErrnoPtr C.__error
func darwinErrnoPtr() *int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinUlockWait C.__ulock_wait
func darwinUlockWait(op uint32, addr unsafe.Pointer, value uint64, timeoutUS uint32) int32

//go:noescape
//llgo:nonblocking
//go:linkname darwinUlockWake C.__ulock_wake
func darwinUlockWake(op uint32, addr unsafe.Pointer, wakeValue uint64) int32

//llgo:nonblocking
//go:linkname darwinPthreadCreate C.pthread_create
func darwinPthreadCreate(thread *uintptr, attr unsafe.Pointer, startRoutine, arg unsafe.Pointer) int32

//llgo:nonblocking
//go:linkname darwinPthreadDetach C.pthread_detach
func darwinPthreadDetach(thread uintptr) int32

//llgo:nonblocking
//go:linkname darwinPthreadAttrInit C.pthread_attr_init
func darwinPthreadAttrInit(attr *darwinPthreadAttr) int32

//llgo:nonblocking
//go:linkname darwinPthreadAttrSetStackSize C.pthread_attr_setstacksize
func darwinPthreadAttrSetStackSize(attr *darwinPthreadAttr, stacksize uintptr) int32

//llgo:nonblocking
//go:linkname darwinPthreadAttrSetDetachState C.pthread_attr_setdetachstate
func darwinPthreadAttrSetDetachState(attr *darwinPthreadAttr, detachstate int32) int32

//llgo:nonblocking
//go:linkname darwinPthreadAttrDestroy C.pthread_attr_destroy
func darwinPthreadAttrDestroy(attr *darwinPthreadAttr) int32

//llgo:nonblocking
//go:linkname darwinPthreadSelf C.pthread_self
func darwinPthreadSelf() uintptr

//llgo:nonblocking
//go:linkname darwinPthreadGetStackAddr C.pthread_get_stackaddr_np
func darwinPthreadGetStackAddr(thread uintptr) uintptr

//llgo:nonblocking
//go:linkname darwinPthreadGetStackSize C.pthread_get_stacksize_np
func darwinPthreadGetStackSize(thread uintptr) uintptr

//go:nosplit
//go:norace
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
func osScavengePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		if darwinMadvise(p, size, darwinMadvFreeReusable) < 0 {
			darwinMadvise(p, size, darwinMadvFree)
		}
	}
}

//go:nosplit
func osNanotime() int64 {
	if rtDSimOn {
		if ns, ok := dsimNanotime(); ok {
			return ns
		}
	}
	return int64(darwinClockGettimeNsec(darwinClockUptimeRaw))
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 {
	ep := darwinErrnoPtr()
	var saved int32
	if ep != nil {
		saved = *ep
	}
	ns := int64(darwinClockGettimeNsec(darwinClockUptimeRaw))
	if ep != nil {
		*ep = saved
	}
	return ns
}

//go:nosplit
func osWalltime() (sec int64, nsec int32) {
	if rtDSimOn {
		if ns, ok := dsimWalltimeNs(); ok {
			s := ns / 1_000_000_000
			return s, int32(ns - s*1_000_000_000)
		}
	}
	var ts darwinTimespec
	darwinClockGettime(darwinClockRealtime, &ts)
	return ts.sec, int32(ts.nsec)
}

//go:nosplit
func osWalltimeNs() int64 {
	sec, nsec := osWalltime()
	return sec*1_000_000_000 + int64(nsec)
}

func osGetRandom(dst *byte, n uintptr) {
	if rtDSimOn {
		if dsimGetRandom(dst, n) {
			return
		}
	}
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

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	if rtDSimOn {
		if dsimSleepNs(ns) {
			return
		}
	}
	var ts darwinTimespec
	ts.sec = ns / 1_000_000_000
	ts.nsec = ns % 1_000_000_000
	darwinNanosleep(&ts, nil)
}

//go:nosplit
func osYield() {
	if rtDSimOn {
		if dsimYield() {
			return
		}
	}
	// Match upstream Go's darwin osyield: XNU sched_yield (swtch_pri)
	// depresses the calling thread's priority for 10ms, starving yielding
	// threads under contention. A 1us nanosleep yields cleanly without
	// priority depression.
	var ts darwinTimespec
	ts.nsec = 1_000
	darwinNanosleep(&ts, nil)
}

//go:nosplit
//go:norace
func osExit(code int32) {
	if rtDSimOn {
		if code != 0 && dsimActive() {
			dsimFail("runtime exited with non-zero status", uint64(uint32(code)), 0)
		}
	}
	darwinExit(code)
}

//go:nosplit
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

//go:nosplit
func osNumCPU() int {
	if v := darwinSysconf(darwinSCNProcessorsOn); v > 0 {
		return int(v)
	}
	return 1
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) {
	if addr == nil || timeoutNs == 0 {
		return
	}
	if rtDSimOn {
		if dsimFutexWait(addr, val, timeoutNs) {
			return
		}
	}
	var timeoutUS uint32
	if timeoutNs > 0 {
		us := uint64(timeoutNs+999) / 1000
		if us == 0 {
			us = 1
		}
		if us > 0xFFFFFFFF {
			us = 0xFFFFFFFF
		}
		timeoutUS = uint32(us)
	}
	darwinUlockWait(darwinULCompareAndWait|darwinULFNoErrno, unsafe.Pointer(addr), uint64(val), timeoutUS)
}

//go:nosplit
func osFutexWake(addr *uint32, count int32) {
	if addr == nil || count <= 0 {
		return
	}
	if rtDSimOn {
		if dsimFutexWake(addr, count) {
			return
		}
	}
	op := darwinULCompareAndWait | darwinULFNoErrno
	if count > 64 {
		darwinUlockWake(op|darwinULFWakeAll, unsafe.Pointer(addr), 0)
		return
	}
	for i := int32(0); i < count; i++ {
		darwinUlockWake(op, unsafe.Pointer(addr), 0)
	}
}

//go:nosplit
func osSupportsThreads() bool { return true }

//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	if !initOnly {
		rtAtomicFence()
	}
	return false
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	if fn == nil {
		return false
	}
	darwinSpawnLock.lock()
	var attrPtr unsafe.Pointer
	if darwinPthreadAttrInit(&darwinSpawnAttr) == 0 {
		_ = darwinPthreadAttrSetStackSize(&darwinSpawnAttr, rtEffectiveWorkerStackSize(darwinWorkerStackSize))
		_ = darwinPthreadAttrSetDetachState(&darwinSpawnAttr, darwinPthreadCreateDetached)
		attrPtr = unsafe.Pointer(&darwinSpawnAttr)
	}
	darwinSpawnTID = 0
	rc := darwinPthreadCreate(&darwinSpawnTID, attrPtr, fn, arg)
	if attrPtr != nil {
		_ = darwinPthreadAttrDestroy(&darwinSpawnAttr)
	} else if rc == 0 && darwinSpawnTID != 0 {
		_ = darwinPthreadDetach(darwinSpawnTID)
	}
	darwinSpawnLock.unlock()
	return rc == 0
}

// osThreadStackBounds returns the current OS thread's stack bounds [lo, hi)
// containing curFP using Apple libSystem's lock-free pthread accessors.
//
//go:nosplit
func osThreadStackBounds(curFP uintptr) (lo, hi uintptr) {
	if curFP == 0 {
		return 0, 0
	}
	self := darwinPthreadSelf()
	if self == 0 {
		return 0, 0
	}
	hi = darwinPthreadGetStackAddr(self)
	sz := darwinPthreadGetStackSize(self)
	if hi == 0 || sz == 0 || sz > hi {
		return 0, 0
	}
	lo = hi - sz
	if curFP < lo || curFP >= hi {
		return 0, 0
	}
	return lo, hi
}

// --- Unmodified GOROOT syscall Darwin libSystem dispatchers ---

//go:nosplit
//go:nowritebarrierrec
func darwinRawCall9(mp *mState, fn, a0, a1, a2, a3, a4, a5, a6, a7, stack0 uintptr) uintptr {
	fv := &darwinBootFV.fn
	if mp != nil {
		fv = &mp.scratchFV
	}
	*fv = fn
	fvp := unsafe.Pointer(fv)
	f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr)(unsafe.Pointer(&fvp))
	return f(a0, a1, a2, a3, a4, a5, a6, a7, stack0)
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func darwinSyscallRawNSlow(mp *mState, fn uintptr, args []uintptr) (r1, r2, err uintptr) {
	var a [8]uintptr
	n := len(args)
	if n > len(a) {
		n = len(a)
	}
	for i := 0; i < n; i++ {
		a[i] = args[i]
	}
	var stack0 uintptr
	switch len(args) {
	case 4, 6:
		stack0 = a[3]
	}
	r1 = darwinRawCall9(mp, fn, a[0], a[1], a[2], a[3], a[4], a[5], a[6], a[7], stack0)
	if r1 == ^uintptr(0) {
		if ep := darwinErrnoPtr(); ep != nil && *ep != 0 {
			err = uintptr(*ep)
		}
	}
	return r1, 0, err
}

//go:nosplit
//go:nowritebarrierrec
func darwinSyscallRawNWithM(mp *mState, fn uintptr, args ...uintptr) (r1, r2, err uintptr) {
	if fn == 0 {
		return ^uintptr(0), 0, 22 // EINVAL
	}
	if len(args) != 3 {
		return darwinSyscallRawNSlow(mp, fn, args)
	}
	// Fast path for 3-arg calls (read/write/fcntl/ioctl/connect/accept/close):
	// zero stack array setup and compact register footprint. Apple arm64
	// variadic 3-arg libc calls (open/fcntl/ioctl) read arg 3 at 0(SP).
	a2 := args[2]
	r1 = darwinRawCall9(mp, fn, args[0], args[1], a2, 0, 0, 0, 0, 0, a2)
	if r1 == ^uintptr(0) {
		if ep := darwinErrnoPtr(); ep != nil && *ep != 0 {
			err = uintptr(*ep)
		}
	}
	return r1, 0, err
}

//go:linkname darwinSyscallRawN syscall.rawsyscalln
//go:nosplit
//go:nowritebarrierrec
func darwinSyscallRawN(fn uintptr, args ...uintptr) (r1, r2, err uintptr) {
	return darwinSyscallRawNWithM(gTLS.m, fn, args...)
}

//go:linkname darwinSyscallN syscall.syscalln
//go:nosplit
func darwinSyscallN(fn uintptr, args ...uintptr) (r1, r2, err uintptr) {
	entersyscall()
	r1, r2, err = darwinSyscallRawNWithM(gTLS.m, fn, args...)
	exitsyscall()
	return r1, r2, err
}

//go:linkname darwinX509Syscall crypto/x509/internal/macos.syscall
//go:nosplit
func darwinX509Syscall(fn, a1, a2, a3, a4, a5 uintptr, f1 float64) uintptr {
	if fn == 0 {
		return 0
	}
	entersyscall()
	fv := &darwinBootFV.fn
	if mp := gTLS.m; mp != nil {
		fv = &mp.scratchFV
	}
	*fv = fn
	fvp := unsafe.Pointer(fv)
	f := *(*func(uintptr, uintptr, uintptr, uintptr, uintptr, float64) uintptr)(unsafe.Pointer(&fvp))
	r := f(a1, a2, a3, a4, a5, f1)
	exitsyscall()
	return r
}

//go:nosplit
func osThreadExit() {}
