//go:build llgo && windows

package runtime

import "unsafe"

// Windows OS substrate: direct Win32 DLL stdcall bindings (zero MSVCRT/UCRT).

const (
	winMemCommit                    = 0x00001000
	winMemReserve                   = 0x00002000
	winMemRelease                   = 0x00008000
	winMemReset                     = 0x00080000
	winPageReadWrite                = 0x04
	winStdOutputHandle              = ^uint32(10) // -11
	winStdErrorHandle               = ^uint32(11) // -12
	winBcryptSystemPref             = 0x00000002
	winInfinite                     = uint32(0xFFFFFFFF)
	winWorkerStackSize              = uintptr(2 << 20)
	winStackSizeParamIsAReservation = uint32(0x00010000)
	winFutexBucketCount             = 256
	winFutexBucketMask              = winFutexBucketCount - 1
)

// winFutexBucket serializes futex waits and wakes per address hash bucket using
// kernel32.dll SRWLOCK and CONDITION_VARIABLE (zero-initialized to SRWLOCK_INIT
// and CONDITION_VARIABLE_INIT; zero extra import libraries and zero indirect
// calls). Tracking addr and distinct lets uncollided wakes use single-waiter
// WakeConditionVariable while hash collisions fall back to
// WakeAllConditionVariable so wakeups are never lost.
type winFutexBucket struct {
	srw      uintptr
	cv       uintptr
	addr     uintptr
	waiters  uint32
	distinct uint32
	_pad     [32]byte
}

var (
	winFutexBuckets      [winFutexBucketCount]winFutexBucket
	winLiveThreadHandles [512]uint64
	winLiveThreadCount   uint32
)

//go:nosplit
func winRegisterThreadHandle(h uintptr) bool {
	if h == 0 {
		return false
	}
	idx := uint32(rtAtomicXadd32(&winLiveThreadCount, 1) - 1)
	if idx >= uint32(len(winLiveThreadHandles)) {
		rtAtomicStore32(&winLiveThreadCount, uint32(len(winLiveThreadHandles)))
		return false
	}
	rtAtomicStore64(&winLiveThreadHandles[idx], uint64(h))
	return true
}

type winFiletime struct {
	low  uint32
	high uint32
}

type winSystemInfo struct {
	arch              uint16
	reserved          uint16
	pageSize          uint32
	minAppAddr        uintptr
	maxAppAddr        uintptr
	activeProcMask    uintptr
	numberOfProcs     uint32
	processorType     uint32
	allocGranularity  uint32
	processorLevel    uint16
	processorRevision uint16
}

//llgo:nonblocking
//go:linkname winVirtualAlloc stdcall.VirtualAlloc
func winVirtualAlloc(addr unsafe.Pointer, size uintptr, allocType, protect uint32) unsafe.Pointer

//llgo:nonblocking
//go:linkname winVirtualFree stdcall.VirtualFree
func winVirtualFree(addr unsafe.Pointer, size uintptr, freeType uint32) int32

//llgo:nonblocking
//go:linkname winGetStdHandle stdcall.GetStdHandle
func winGetStdHandle(stdHandle uint32) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winWriteFile stdcall.WriteFile
func winWriteFile(h uintptr, buf unsafe.Pointer, n uint32, written *uint32, overlapped unsafe.Pointer) int32

//go:noescape
//llgo:nonblocking
//go:linkname winQueryPerfCounter stdcall.QueryPerformanceCounter
func winQueryPerfCounter(counter *int64) int32

//go:noescape
//llgo:nonblocking
//go:linkname winQueryPerfFreq stdcall.QueryPerformanceFrequency
func winQueryPerfFreq(freq *int64) int32

//go:noescape
//llgo:nonblocking
//go:linkname winGetSystemTimeAsFileTime stdcall.GetSystemTimeAsFileTime
func winGetSystemTimeAsFileTime(ft *winFiletime)

//llgo:nonblocking
//go:linkname winSleep stdcall.Sleep
func winSleep(ms uint32)

//llgo:nonblocking
//go:linkname winSwitchToThread stdcall.SwitchToThread
func winSwitchToThread() int32

//llgo:nonblocking
//go:linkname winExitProcess stdcall.ExitProcess
func winExitProcess(code uint32)

//go:noescape
//llgo:nonblocking
//go:linkname winGetSystemInfo stdcall.GetSystemInfo
func winGetSystemInfo(info *winSystemInfo)

//go:noescape
//llgo:nonblocking
//go:linkname winBCryptGenRandom stdcall.BCryptGenRandom
func winBCryptGenRandom(alg unsafe.Pointer, buf unsafe.Pointer, cb uint32, flags uint32) int32

//llgo:nonblocking
//go:linkname winGetLastError stdcall.GetLastError
func winGetLastError() uint32

//llgo:nonblocking
//go:linkname winSetLastError stdcall.SetLastError
func winSetLastError(code uint32)

//go:noescape
//llgo:nonblocking
//go:linkname winAcquireSRWLockExclusive stdcall.AcquireSRWLockExclusive
func winAcquireSRWLockExclusive(srw *uintptr)

//go:noescape
//llgo:nonblocking
//go:linkname winReleaseSRWLockExclusive stdcall.ReleaseSRWLockExclusive
func winReleaseSRWLockExclusive(srw *uintptr)

//go:noescape
//llgo:nonblocking
//go:linkname winSleepConditionVariableSRW stdcall.SleepConditionVariableSRW
func winSleepConditionVariableSRW(cv, srw *uintptr, timeoutMs, flags uint32) int32

//go:noescape
//llgo:nonblocking
//go:linkname winWakeConditionVariable stdcall.WakeConditionVariable
func winWakeConditionVariable(cv *uintptr)

//go:noescape
//llgo:nonblocking
//go:linkname winWakeAllConditionVariable stdcall.WakeAllConditionVariable
func winWakeAllConditionVariable(cv *uintptr)

//go:noescape
//llgo:nonblocking
//go:linkname winCreateThread stdcall.CreateThread
func winCreateThread(secAttr unsafe.Pointer, stackSize uintptr, startAddr, param unsafe.Pointer, flags uint32, tid *uint32) uintptr

//llgo:nonblocking
//go:linkname winCloseHandle stdcall.CloseHandle
func winCloseHandle(h uintptr) int32

//go:noescape
//llgo:nonblocking
//go:linkname winGetCurrentThreadStackLimits stdcall.GetCurrentThreadStackLimits
func winGetCurrentThreadStackLimits(low, high *uintptr)

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	var h uintptr
	if fd == 1 {
		h = winGetStdHandle(winStdOutputHandle)
	} else {
		h = winGetStdHandle(winStdErrorHandle)
	}
	var written uint32
	if winWriteFile(h, p, uint32(n), &written, nil) == 0 {
		return -1
	}
	return int32(written)
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	return winVirtualAlloc(nil, size, winMemCommit|winMemReserve, winPageReadWrite)
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 20 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) {
	_ = size
	if p != nil {
		winVirtualFree(p, 0, winMemRelease)
	}
}

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) {
	if p != nil && size > 0 {
		winVirtualAlloc(p, size, winMemReset, winPageReadWrite)
	}
}

//go:nosplit
func osNanotime() int64 {
	if rtDSimOn {
		if ns, ok := dsimNanotime(); ok {
			return ns
		}
	}
	var c, f int64
	winQueryPerfCounter(&c)
	winQueryPerfFreq(&f)
	if f <= 0 {
		return c
	}
	sec := c / f
	rem := c % f
	return sec*1_000_000_000 + (rem*1_000_000_000)/f
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 {
	return osNanotime()
}

//go:nosplit
func osWalltime() (sec int64, nsec int32) {
	if rtDSimOn {
		if ns, ok := dsimWalltimeNs(); ok {
			s := ns / 1_000_000_000
			return s, int32(ns - s*1_000_000_000)
		}
	}
	var ft winFiletime
	winGetSystemTimeAsFileTime(&ft)
	// Windows FILETIME epoch is 1601-01-01 in 100ns ticks; Unix epoch is 1970-01-01.
	const unixEpochTicks int64 = 116444736000000000
	ticks := ((int64(ft.high) << 32) | int64(ft.low)) - unixEpochTicks
	sec = ticks / 10_000_000
	nsec = int32((ticks - sec*10_000_000) * 100)
	return sec, nsec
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
	if n > 0 && dst != nil {
		winBCryptGenRandom(nil, unsafe.Pointer(dst), uint32(n), winBcryptSystemPref)
	}
}

// winTimeoutMs converts a nanosecond duration to a Win32 DWORD millisecond
// timeout: negative -> INFINITE, 0 -> 0, positive -> ceil(ns/1ms) clamped to
// [1, INFINITE-1] so finite waits never become INFINITE.
//
//go:nosplit
func winTimeoutMs(ns int64) uint32 {
	if ns < 0 {
		return winInfinite
	}
	if ns == 0 {
		return 0
	}
	ms := ns / 1_000_000
	if ns%1_000_000 != 0 {
		ms++
	}
	if ms <= 0 {
		return 1
	}
	if ms >= int64(winInfinite) {
		return winInfinite - 1
	}
	return uint32(ms)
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
	winSleep(winTimeoutMs(ns))
}

//go:nosplit
func osYield() {
	if rtDSimOn {
		if dsimYield() {
			return
		}
	}
	winSwitchToThread()
}

//go:nosplit
func osExit(code int32) {
	if rtDSimOn {
		if code != 0 && dsimActive() {
			dsimFail("runtime exited with non-zero status", uint64(uint32(code)), 0)
		}
	}
	winExitProcess(uint32(code))
}

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) {
	_, _, _ = fd, cmd, arg
	return -1, 1
}

func osPageSize() int {
	var info winSystemInfo
	winGetSystemInfo(&info)
	if info.pageSize > 0 {
		return int(info.pageSize)
	}
	return 4096
}

//go:nosplit
func osNumCPU() int {
	var info winSystemInfo
	winGetSystemInfo(&info)
	if info.numberOfProcs > 0 {
		return int(info.numberOfProcs)
	}
	return 1
}

//go:nosplit
func winFutexBucketFor(addr *uint32) *winFutexBucket {
	h := uintptr(unsafe.Pointer(addr)) >> 2
	h ^= h >> 16
	h *= 0x45d9f3b
	h ^= h >> 16
	return &winFutexBuckets[h&winFutexBucketMask]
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
	if rtAtomicLoadSeq32(addr) != val {
		return
	}
	ms := winTimeoutMs(timeoutNs)
	b := winFutexBucketFor(addr)
	a := uintptr(unsafe.Pointer(addr))
	winAcquireSRWLockExclusive(&b.srw)
	if rtAtomicLoadSeq32(addr) == val {
		if b.waiters == 0 {
			b.addr = a
			b.distinct = 0
		} else if b.addr != a {
			b.distinct = 1
		}
		b.waiters++
		savedErr := winGetLastError()
		winSleepConditionVariableSRW(&b.cv, &b.srw, ms, 0)
		winSetLastError(savedErr)
		b.waiters--
		if b.waiters == 0 {
			b.addr = 0
			b.distinct = 0
		}
	}
	winReleaseSRWLockExclusive(&b.srw)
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
	b := winFutexBucketFor(addr)
	a := uintptr(unsafe.Pointer(addr))
	winAcquireSRWLockExclusive(&b.srw)
	n := b.waiters
	multi := b.distinct != 0
	same := b.addr == a
	if n > 0 && (multi || same) {
		if count == 1 && !multi {
			winWakeConditionVariable(&b.cv)
		} else {
			winWakeAllConditionVariable(&b.cv)
		}
	}
	winReleaseSRWLockExclusive(&b.srw)
}

//go:nosplit
func osSupportsThreads() bool { return unsafe.Sizeof(uintptr(0)) >= 8 }

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool {
	if fn == nil || unsafe.Sizeof(uintptr(0)) < 8 {
		return false
	}
	savedErr := winGetLastError()
	h := winCreateThread(nil, rtEffectiveWorkerStackSize(winWorkerStackSize), fn, arg, winStackSizeParamIsAReservation, nil)
	if h == 0 {
		winSetLastError(savedErr)
		return false
	}
	// Keep worker M thread handles (arg != nil) for CPU profiling; close
	// sysmon (arg == nil) or overflow handles immediately.
	if arg == nil || !winRegisterThreadHandle(h) {
		_ = winCloseHandle(h)
	}
	winSetLastError(savedErr)
	return true
}

//go:nosplit
//go:norace
func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) {
	if curFP == 0 {
		return 0, 0
	}
	var lo, hi uintptr
	winGetCurrentThreadStackLimits(&lo, &hi)
	if lo == 0 || hi <= lo || curFP < lo || curFP >= hi {
		return 0, 0
	}
	return lo, hi
}

var (
	winBootFV                struct{ fn uintptr }
	winBootPtr               unsafe.Pointer
	winKernel32DLLName       = [13]byte{'k', 'e', 'r', 'n', 'e', 'l', '3', '2', '.', 'd', 'l', 'l', 0}
	winFlushProcWriteBufName = [25]byte{
		'F', 'l', 'u', 's', 'h', 'P', 'r', 'o', 'c', 'e', 's', 's',
		'W', 'r', 'i', 't', 'e', 'B', 'u', 'f', 'f', 'e', 'r', 's', 0,
	}
	winFlushProcWriteBufPC uint64
)

//go:noescape
//llgo:nonblocking
//go:linkname winGetModuleHandleA stdcall.GetModuleHandleA
func winGetModuleHandleA(name unsafe.Pointer) uintptr

//go:noescape
//llgo:nonblocking
//go:linkname winGetProcAddress stdcall.GetProcAddress
func winGetProcAddress(mod uintptr, name unsafe.Pointer) unsafe.Pointer

// Lowered directly by internal/lower/cgo_funcval.go into a direct non-blocking
// Win32 stdcall indirect call (zero Go closure suspend edge, zero write barrier).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func rtCallWinVoid0(fn unsafe.Pointer) {
	_ = fn
}

// osAsymBarrier resolves (initOnly=true) or invokes (initOnly=false)
// kernel32.dll FlushProcessWriteBuffers for asymmetric C-call barriers.
//
//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	if !osSupportsThreads() {
		return false
	}
	if initOnly {
		k32 := winGetModuleHandleA(unsafe.Pointer(&winKernel32DLLName[0]))
		if k32 == 0 {
			return false
		}
		p := winGetProcAddress(k32, unsafe.Pointer(&winFlushProcWriteBufName[0]))
		if p == nil {
			return false
		}
		rtAtomicStoreRelaxed64(&winFlushProcWriteBufPC, uint64(uintptr(p)))
		return true
	}
	if pc := rtAtomicLoad64(&winFlushProcWriteBufPC); pc != 0 {
		rtCallWinVoid0(unsafe.Pointer(uintptr(pc)))
		return true
	}
	rtAtomicFence()
	return false
}

//go:nosplit
func osThreadExit() {}
