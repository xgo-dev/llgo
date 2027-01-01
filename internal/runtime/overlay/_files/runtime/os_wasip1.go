//go:build llgo && wasip1

package runtime

import "unsafe"

// WASI Preview 1 OS substrate via standard //go:wasmimport (zero C runtime).

type wasiIOVec struct {
	buf uint32
	len uint32
}

//go:noescape
//go:wasmimport wasi_snapshot_preview1 args_sizes_get
func wasiArgsSizesGet(argc, argvBufLen *uint32) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 args_get
func wasiArgsGet(argv *uint32, argvBuf *byte) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 environ_sizes_get
func wasiEnvironSizesGet(count, bufLen *uint32) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 environ_get
func wasiEnvironGet(environ *uint32, environBuf *byte) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 fd_write
func wasiFDWrite(fd uint32, iovs unsafe.Pointer, iovsLen uint32, nwritten *uint32) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 clock_time_get
func wasiClockTimeGet(id uint32, precision uint64, outTime *uint64) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 random_get
func wasiRandomGet(buf unsafe.Pointer, bufLen uint32) uint32

//go:noescape
//go:wasmimport wasi_snapshot_preview1 poll_oneoff
func wasiPollOneoff(in, out unsafe.Pointer, nsubscriptions uint32, nevents *uint32) uint32

//go:wasmimport wasi_snapshot_preview1 proc_exit
func wasiProcExit(code uint32)

//go:wasmimport wasi_snapshot_preview1 sched_yield
func wasiSchedYield() uint32

const wasiPageSize = 65536

var (
	wasiArgsEnvInited bool
	wasiArgs          []string
	wasiEnvs          []string
)

func wasiCopyCString(p, bufBase, bufEnd uintptr) string {
	if p < bufBase || p >= bufEnd {
		return ""
	}
	cur := p
	for cur < bufEnd && *(*byte)(unsafe.Pointer(cur)) != 0 {
		cur++
	}
	n := cur - p
	if n == 0 {
		return ""
	}
	dst := gcAllocNoScan(n)
	memmove(dst, unsafe.Pointer(p), n)
	return unsafe.String((*byte)(dst), int(n))
}

func wasiFallbackArgs() []string {
	raw := rtAllocZeroed(unsafe.Sizeof(""))
	s := unsafe.Slice((*string)(raw), 1)
	s[0] = "wasm"
	return s
}

func wasiInitArgsEnv() {
	if wasiArgsEnvInited {
		return
	}
	wasiArgsEnvInited = true

	var argc, argvBufLen uint32
	if wasiArgsSizesGet(&argc, &argvBufLen) == 0 && argc > 0 {
		argvRaw := rtAllocZeroed(uintptr(argc) * 4)
		var bufPtr *byte
		var bufBase, bufEnd uintptr
		if argvBufLen > 0 {
			p := gcAllocNoScan(uintptr(argvBufLen))
			bufPtr = (*byte)(p)
			bufBase = uintptr(p)
			bufEnd = bufBase + uintptr(argvBufLen)
		}
		if wasiArgsGet((*uint32)(argvRaw), bufPtr) == 0 {
			argsRaw := rtAllocZeroed(uintptr(argc) * unsafe.Sizeof(""))
			args := unsafe.Slice((*string)(argsRaw), int(argc))
			ptrs := unsafe.Slice((*uint32)(argvRaw), int(argc))
			for i := 0; i < int(argc); i++ {
				args[i] = wasiCopyCString(uintptr(ptrs[i]), bufBase, bufEnd)
			}
			wasiArgs = args
		}
	}
	if len(wasiArgs) == 0 {
		wasiArgs = wasiFallbackArgs()
	}

	var envCount, envBufLen uint32
	if wasiEnvironSizesGet(&envCount, &envBufLen) == 0 && envCount > 0 {
		envRaw := rtAllocZeroed(uintptr(envCount) * 4)
		var bufPtr *byte
		var bufBase, bufEnd uintptr
		if envBufLen > 0 {
			p := gcAllocNoScan(uintptr(envBufLen))
			bufPtr = (*byte)(p)
			bufBase = uintptr(p)
			bufEnd = bufBase + uintptr(envBufLen)
		}
		if wasiEnvironGet((*uint32)(envRaw), bufPtr) == 0 {
			envsRaw := rtAllocZeroed(uintptr(envCount) * unsafe.Sizeof(""))
			envs := unsafe.Slice((*string)(envsRaw), int(envCount))
			ptrs := unsafe.Slice((*uint32)(envRaw), int(envCount))
			for i := 0; i < int(envCount); i++ {
				envs[i] = wasiCopyCString(uintptr(ptrs[i]), bufBase, bufEnd)
			}
			wasiEnvs = envs
		}
	}
}

func osWasmArgs() []string {
	wasiInitArgsEnv()
	return wasiArgs
}

func osWasmEnvs() []string {
	wasiInitArgsEnv()
	return wasiEnvs
}

//go:nosplit
func osOnWasmMemoryGrow() {}

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if n <= 0 || p == nil {
		return 0
	}
	iov := wasiIOVec{buf: uint32(uintptr(p)), len: uint32(n)}
	var written uint32
	if wasiFDWrite(uint32(fd), unsafe.Pointer(&iov), 1, &written) != 0 {
		return -1
	}
	return int32(written)
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	return wasmAllocPages(size)
}

//go:nosplit
func osAllocChunkSize() uintptr { return wasiPageSize }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osNanotime() int64 {
	var t uint64
	wasiClockTimeGet(1, 1, &t)
	return int64(t)
}

//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 {
	return osNanotime()
}

//go:nosplit
func osWalltime() (int64, int32) {
	w := osWalltimeNs()
	sec := w / 1_000_000_000
	return sec, int32(w - sec*1_000_000_000)
}

//go:nosplit
func osWalltimeNs() int64 {
	var t uint64
	wasiClockTimeGet(0, 1, &t)
	return int64(t)
}

func osGetRandom(dst *byte, n uintptr) {
	if n > 0 && dst != nil {
		wasiRandomGet(unsafe.Pointer(dst), uint32(n))
	}
}

//go:nosplit
func osSleepNs(ns int64) {
	if ns <= 0 {
		return
	}
	var sub [6]uint64
	sub[2] = 1          // clock_id = CLOCKID_MONOTONIC
	sub[3] = uint64(ns) // relative timeout in ns
	sub[4] = 1000       // precision = 1us
	var out [4]uint64
	var nevents uint32
	wasiPollOneoff(unsafe.Pointer(&sub[0]), unsafe.Pointer(&out[0]), 1, &nevents)
}

//go:nosplit
func osYield() { wasiSchedYield() }

//go:nosplit
func osExit(code int32) { wasiProcExit(uint32(code)) }

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) { _, _, _ = fd, cmd, arg; return -1, 1 }

func osPageSize() int { return 65536 }

//go:nosplit
func osNumCPU() int { return 1 }

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) { _, _, _ = addr, val, timeoutNs }

//go:nosplit
func osFutexWake(addr *uint32, count int32) { _, _ = addr, count }

//go:nosplit
func osSupportsThreads() bool { return false }

//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	if !initOnly {
		rtAtomicFence()
	}
	return false
}

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool { _, _ = fn, arg; return false }

//go:nosplit
func osThreadExit() {}

//go:nosplit
func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) { _ = curFP; return 0, 0 }

//go:linkname wasiMulti3 C.__multi3
//llgointernal:weak
//go:nosplit
func wasiMulti3(out *[2]uint64, aLo, aHi, bLo, bHi uint64) {
	a0 := aLo & 0xffffffff
	a1 := aLo >> 32
	b0 := bLo & 0xffffffff
	b1 := bLo >> 32
	p00 := a0 * b0
	p01 := a0 * b1
	p10 := a1 * b0
	p11 := a1 * b1
	mid := (p00 >> 32) + (p01 & 0xffffffff) + (p10 & 0xffffffff)
	out[0] = (p00 & 0xffffffff) | (mid << 32)
	out[1] = p11 + (p01 >> 32) + (p10 >> 32) + (mid >> 32) + aLo*bHi + aHi*bLo
}
