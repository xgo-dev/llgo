//go:build llgo && linux

package runtime

import "unsafe"

// Linux OS substrate: 100% direct Linux kernel syscalls via llgointernal.syscall
// (zero glibc/musl dependency, zero C.* calls).

const (
	linuxProtRead     = 1
	linuxProtWrite    = 2
	linuxMapPriv      = 0x02
	linuxMapAnon      = 0x20
	linuxMadvDontNeed = 4

	linuxClockRealtime  = 0
	linuxClockMonotonic = 1

	linuxFutexWaitPrivate = 128
	linuxFutexWakePrivate = 129

	linuxWorkerStackSize uintptr = 2 << 20

	osSigSARestorer int32   = 0x04000000
	osSigSASiginfo  int32   = 0x00000004
	linuxSigUnblock uintptr = 1
	linuxSigsetSize uintptr = 8

	linuxMembarrierCmdPrivateExpedited         uintptr = 1 << 3 // 8
	linuxMembarrierCmdRegisterPrivateExpedited uintptr = 1 << 4 // 16
)

type linuxKernelSigactionT struct {
	handler  uintptr
	flags    uintptr
	restorer uintptr
	mask     uint64
}

//go:nosplit
//go:norace
func linuxSigNrRtSigaction() uintptr {
	switch GOARCH {
	case "amd64":
		return 13
	case "arm64":
		return 134
	default:
		return 174 // 386, arm
	}
}

//go:nosplit
//go:norace
func linuxSigNrRtSigprocmask() uintptr {
	switch GOARCH {
	case "amd64":
		return 14
	case "arm64":
		return 135
	default:
		return 175 // 386, arm
	}
}

//go:nosplit
//go:norace
func linuxSigNrGetpid() uintptr {
	switch GOARCH {
	case "amd64":
		return 39
	case "arm64":
		return 172
	default:
		return 20 // 386, arm
	}
}

//go:nosplit
//go:norace
func linuxSigNrGettid() uintptr {
	switch GOARCH {
	case "amd64":
		return 186
	case "arm64":
		return 178
	default:
		return 224 // 386, arm
	}
}

//go:nosplit
//go:norace
func linuxSigNrTgkill() uintptr {
	switch GOARCH {
	case "amd64":
		return 234
	case "arm64":
		return 131
	case "386":
		return 270
	default:
		return 268 // arm
	}
}

//go:nosplit
//go:norace
func linuxUnblockAndRaise(sig int32) {
	if sig >= 1 && sig <= 64 {
		mask := uint64(1) << uint(sig-1)
		_ = rawSyscall5(linuxSigNrRtSigprocmask(), linuxSigUnblock, uintptr(unsafe.Pointer(&mask)), 0, linuxSigsetSize, 0)
	}
	pid := rawSyscall5(linuxSigNrGetpid(), 0, 0, 0, 0, 0)
	tid := rawSyscall5(linuxSigNrGettid(), 0, 0, 0, 0, 0)
	_ = rawSyscall5(linuxSigNrTgkill(), pid, tid, uintptr(sig), 0, 0)
}

type linuxTimespec struct {
	sec  int
	nsec int
}

//go:linkname linuxNoEscape internal/abi.NoEscape
func linuxNoEscape(p unsafe.Pointer) unsafe.Pointer

//go:noescape
//go:linkname rawSyscall5 llgointernal.syscall
func rawSyscall5(num, a1, a2, a3, a4, a5 uintptr) uintptr

//go:nosplit
//go:norace
func linuxSyscallErr(ret uintptr) bool {
	return ret >= ^uintptr(4095)
}

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	r := rawSyscall5(sysNrWrite, fd, uintptr(p), uintptr(n), 0, 0)
	if linuxSyscallErr(r) {
		return -1
	}
	return int32(r)
}

//go:nosplit
func osAllocChunkSize() uintptr { return 1 << 20 }

//go:nosplit
func osNanotime() int64 {
	if rtDSimOn {
		if ns, ok := dsimNanotime(); ok {
			return ns
		}
	}
	var ts linuxTimespec
	if !vdsoClockGettime(linuxClockMonotonic, (*linuxTimespec)(linuxNoEscape(unsafe.Pointer(&ts)))) {
		rawSyscall5(sysNrClockGettime, linuxClockMonotonic, uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
	}
	return int64(ts.sec)*1_000_000_000 + int64(ts.nsec)
}

// osSignalNanotime reads the monotonic clock via a raw Linux kernel syscall
// with a stack-local timespec, avoiding vDSO closure dispatch and its
// gTLS.closureCtx write inside async signal handlers such as SIGPROF.
//
//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 {
	var ts linuxTimespec
	rawSyscall5(sysNrClockGettime, linuxClockMonotonic, uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
	return int64(ts.sec)*1_000_000_000 + int64(ts.nsec)
}

//go:nosplit
func osWalltime() (sec int64, nsec int32) {
	if rtDSimOn {
		if ns, ok := dsimWalltimeNs(); ok {
			s := ns / 1_000_000_000
			return s, int32(ns - s*1_000_000_000)
		}
	}
	var ts linuxTimespec
	if !vdsoClockGettime(linuxClockRealtime, (*linuxTimespec)(linuxNoEscape(unsafe.Pointer(&ts)))) {
		rawSyscall5(sysNrClockGettime, linuxClockRealtime, uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
	}
	return int64(ts.sec), int32(ts.nsec)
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
		r := rawSyscall5(sysNrGetrandom, uintptr(unsafe.Add(unsafe.Pointer(dst), off)), n-off, 0, 0, 0)
		if linuxSyscallErr(r) || r == 0 {
			break
		}
		off += r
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
	var req, rem linuxTimespec
	req.sec = int(ns / 1_000_000_000)
	req.nsec = int(ns % 1_000_000_000)
	for {
		r := rawSyscall5(sysNrNanosleep, uintptr(unsafe.Pointer(&req)), uintptr(unsafe.Pointer(&rem)), 0, 0, 0)
		if !linuxSyscallErr(r) || (^r+1) != linuxEINTR {
			return
		}
		req = rem
	}
}

//go:nosplit
func osYield() {
	if rtDSimOn {
		if dsimYield() {
			return
		}
	}
	rawSyscall5(sysNrSchedYield, 0, 0, 0, 0, 0)
}

//go:nosplit
//go:norace
func osExit(code int32) {
	if rtDSimOn {
		if code != 0 && dsimActive() {
			dsimFail("runtime exited with non-zero status", uint64(uint32(code)), 0)
		}
	}
	rawSyscall5(sysNrExitGroup, uintptr(code), 0, 0, 0, 0)
}

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) {
	r := rawSyscall5(sysNrFcntl, uintptr(fd), uintptr(cmd), uintptr(arg), 0, 0)
	if linuxSyscallErr(r) {
		return -1, int32(-int(r))
	}
	return int32(r), 0
}

func osPageSize() int { return 4096 }

//go:nosplit
func osNumCPU() int {
	var mask [16]uint64
	r := rawSyscall5(sysNrSchedGetaffinity, 0, unsafe.Sizeof(mask), uintptr(unsafe.Pointer(&mask[0])), 0, 0)
	if linuxSyscallErr(r) || r == 0 {
		return 1
	}
	n := 0
	for i := 0; i < len(mask); i++ {
		v := mask[i]
		for v != 0 {
			v &= v - 1
			n++
		}
	}
	if n < 1 {
		return 1
	}
	return n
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
	if timeoutNs > 0 {
		var ts linuxTimespec
		ts.sec = int(timeoutNs / 1_000_000_000)
		ts.nsec = int(timeoutNs % 1_000_000_000)
		rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWaitPrivate, uintptr(val), uintptr(unsafe.Pointer(&ts)), 0)
		return
	}
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWaitPrivate, uintptr(val), 0, 0)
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
	rawSyscall5(sysNrFutex, uintptr(unsafe.Pointer(addr)), linuxFutexWakePrivate, uintptr(count), 0, 0)
}

//go:nosplit
func osSupportsThreads() bool { return unsafe.Sizeof(uintptr(0)) >= 8 }

// osAsymBarrier registers (initOnly=true) or executes (initOnly=false) a
// process-wide expedited memory barrier via Linux membarrier(2) (Linux >= 4.14).
// Returns false on ENOSYS/EPERM so callers cleanly keep SeqCst CAS fallback.
//
//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	cmd := linuxMembarrierCmdPrivateExpedited
	if initOnly {
		cmd = linuxMembarrierCmdRegisterPrivateExpedited
	}
	r := rawSyscall5(sysNrMembarrier, cmd, 0, 0, 0, 0)
	return !linuxSyscallErr(r)
}

//go:nosplit
func linuxHexDigit(b byte) (uintptr, bool) {
	if b >= '0' && b <= '9' {
		return uintptr(b - '0'), true
	}
	if b >= 'a' && b <= 'f' {
		return uintptr(b-'a') + 10, true
	}
	if b >= 'A' && b <= 'F' {
		return uintptr(b-'A') + 10, true
	}
	return 0, false
}

//go:nosplit
func linuxNrOpenat() uintptr {
	switch GOARCH {
	case "amd64":
		return 257
	case "arm64":
		return 56
	case "386":
		return 295
	default:
		return 322 // arm
	}
}

//go:nosplit
func linuxNrRead() uintptr {
	switch GOARCH {
	case "amd64":
		return 0
	case "arm64":
		return 63
	default:
		return 3 // 386, arm
	}
}

// osThreadStackBounds resolves the current OS thread's mapped readable stack
// VMA [lo, hi) containing curFP by scanning /proc/self/maps once via raw
// syscalls (zero libc, zero heap allocations). Returns (0, 0) if unavailable.
//
//go:noinline
//go:nosplit
func osThreadStackBounds(curFP uintptr) (lo, hi uintptr) {
	if curFP == 0 {
		return 0, 0
	}
	const (
		atFDCWD  = ^uintptr(99) // -100
		oRdOnly  = 0
		oCloexec = 0x80000
		bufSize  = 512
	)
	const mapsPath = "/proc/self/maps\x00"
	fd := rawSyscall5(linuxNrOpenat(), atFDCWD, uintptr(unsafe.Pointer(unsafe.StringData(mapsPath))), oRdOnly|oCloexec, 0, 0)
	if linuxSyscallErr(fd) {
		return 0, 0
	}
	var buf [bufSize]byte
	bufBase := unsafe.Pointer(&buf[0])
	// Streaming parser for "<hexLo>-<hexHi> <perms>...\n":
	// state 0: hexLo, state 1: hexHi, state 2: first perm char ('r'), state 3: skip to '\n'.
	state := 0
	var curLo, curHi uintptr
	hasLo, hasHi, readable := false, false, false
	for {
		n := rawSyscall5(linuxNrRead(), fd, uintptr(bufBase), bufSize, 0, 0)
		if linuxSyscallErr(n) || n == 0 {
			break
		}
		for i := uintptr(0); i < n; i++ {
			c := *(*byte)(unsafe.Add(bufBase, i))
			if c == '\n' {
				if hasLo && hasHi && readable && curLo <= curFP && curFP < curHi {
					rawSyscall5(sysNrClose, fd, 0, 0, 0, 0)
					return curLo, curHi
				}
				state = 0
				curLo = 0
				curHi = 0
				hasLo = false
				hasHi = false
				readable = false
				continue
			}
			switch state {
			case 0:
				if c == '-' {
					if hasLo {
						state = 1
					} else {
						state = 3
					}
				} else if d, ok := linuxHexDigit(c); ok {
					curLo = (curLo << 4) | d
					hasLo = true
				} else {
					hasLo = false
					state = 3
				}
			case 1:
				if c == ' ' {
					if hasHi {
						state = 2
					} else {
						state = 3
					}
				} else if d, ok := linuxHexDigit(c); ok {
					curHi = (curHi << 4) | d
					hasHi = true
				} else {
					hasHi = false
					state = 3
				}
			case 2:
				readable = c == 'r'
				state = 3
			}
		}
	}
	if hasLo && hasHi && readable && curLo <= curFP && curFP < curHi {
		rawSyscall5(sysNrClose, fd, 0, 0, 0, 0)
		return curLo, curHi
	}
	rawSyscall5(sysNrClose, fd, 0, 0, 0, 0)
	return 0, 0
}
