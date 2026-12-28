//go:build llgo && embedded

package runtime

import "unsafe"

// Bare-metal / embedded OS substrate with zero libc and zero host-OS
// dependencies.
//
// Heap bounds are discovered automatically from optional linker-script symbols
// __heap_start and __heap_end (declared extern_weak so builds without those
// symbols still link cleanly and fall back to a compact 4 KiB static SRAM pool).
//
// Board support packages may override any of the weak C hooks below by
// providing a strong definition of the same C symbol:
//   - llgo_baremetal_write(fd, ptr, n) -> int32
//   - llgo_baremetal_abort(code)
//   - llgo_baremetal_nanotime() -> int64
//   - llgo_baremetal_sleep_ns(ns)

//go:linkname bmHeapStart C.__heap_start
//llgointernal:weak
var bmHeapStart byte

//go:linkname bmHeapEnd C.__heap_end
//llgointernal:weak
var bmHeapEnd byte

//go:linkname bmStdHeapStart C._heap_start
//llgointernal:weak
var bmStdHeapStart byte

//go:linkname bmStdHeapEnd C._heap_end
//llgointernal:weak
var bmStdHeapEnd byte

var (
	bmFallbackHeap [64]byte
	bmHeapCur      uintptr
	bmHeapLimit    uintptr
	bmHeapInited   bool
	bmRandState    uint64 = 0x9e3779b97f4a7c15
)

//go:linkname bmWriteHook C.llgo_baremetal_write
//llgointernal:weak
//go:noinline
//go:nosplit
func bmWriteHook(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_, _, _ = fd, p, n
	return n
}

//go:linkname bmAbortHook C.llgo_baremetal_abort
//llgointernal:weak
//go:noinline
//go:nosplit
func bmAbortHook(code int32) {
	_ = code
	for {
	}
}

//go:linkname bmNanotimeHook C.llgo_baremetal_nanotime
//llgointernal:weak
//go:noinline
//go:nosplit
func bmNanotimeHook() int64 {
	return 0
}

//go:linkname bmSleepNsHook C.llgo_baremetal_sleep_ns
//llgointernal:weak
//go:noinline
//go:nosplit
func bmSleepNsHook(ns int64) {
	_ = ns
}

//go:nosplit
func bmInitHeap() {
	if bmHeapInited {
		return
	}
	bmHeapInited = true
	start := uintptr(unsafe.Pointer(&bmHeapStart))
	end := uintptr(unsafe.Pointer(&bmHeapEnd))
	if start == 0 || end <= start {
		start = uintptr(unsafe.Pointer(&bmStdHeapStart))
		end = uintptr(unsafe.Pointer(&bmStdHeapEnd))
	}
	if start != 0 && end > start {
		bmHeapCur = (start + 7) &^ 7
		bmHeapLimit = end &^ 7
		return
	}
	base := uintptr(unsafe.Pointer(&bmFallbackHeap[0]))
	bmHeapCur = (base + 7) &^ 7
	bmHeapLimit = base + uintptr(len(bmFallbackHeap))
}

//go:nosplit
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if p == nil || n <= 0 {
		return 0
	}
	return bmWriteHook(fd, p, n)
}

//go:nosplit
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	bmInitHeap()
	aligned := (size + 7) &^ 7
	if aligned < size || bmHeapCur > bmHeapLimit || aligned > bmHeapLimit-bmHeapCur {
		return nil
	}
	p := unsafe.Pointer(bmHeapCur)
	bmHeapCur += aligned
	return p
}

//go:nosplit
func osAllocChunkSize() uintptr { return 4096 }

//go:nosplit
func osFreePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
//go:nowritebarrierrec
func osAsymBarrier(initOnly bool) bool {
	if !initOnly {
		rtAtomicFence()
	}
	return false
}

//go:nosplit
func osScavengePages(p unsafe.Pointer, size uintptr) { _, _ = p, size }

//go:nosplit
func osNanotime() int64 { return bmNanotimeHook() }

//go:nosplit
func osWalltimeNs() int64 { return bmNanotimeHook() }

func osGetRandom(dst *byte, n uintptr) {
	s := bmRandState
	if s == 0 {
		s = 0x9e3779b97f4a7c15
	}
	for i := uintptr(0); i < n; i++ {
		s ^= s >> 12
		s ^= s << 25
		s ^= s >> 27
		*(*byte)(unsafe.Add(unsafe.Pointer(dst), i)) = byte(s * 0x2545f4914f6cdd1d)
	}
	bmRandState = s
}

//go:nosplit
func osSleepNs(ns int64) { bmSleepNsHook(ns) }

//go:nosplit
func osYield() {}

//go:nosplit
func osExit(code int32) { bmAbortHook(code) }

// Compiler-generated bulk memory calls (e.g. LLVM lowering llvm.memcpy/memmove/memset
// to C library or ARM EABI __aeabi_mem* calls on freestanding targets without libc).
// Defined as weak so a board or libc providing optimized assembly routines cleanly
// overrides them. The LLVM backend attaches "no-builtins" to every embedded C and
// ARM EABI memory intrinsic definition so -O2 LoopIdiomRecognize/LibCallSimplifier
// never folds these bodies or thunks into self-recursive calls.

//go:linkname bmMemcpy C.memcpy
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemcpy(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer {
	if n == 0 || dst == src || dst == nil || src == nil {
		return dst
	}
	wordSz := unsafe.Sizeof(uintptr(0))
	mask := wordSz - 1
	i := uintptr(0)
	// Use word-at-a-time loads/stores only when dst and src share alignment mod wordSz,
	// preserving strict alignment safety on targets such as thumbv6m (Cortex-M0).
	if n >= wordSz && (uintptr(dst)&mask) == (uintptr(src)&mask) {
		for i < n && ((uintptr(dst)+i)&mask) != 0 {
			*(*byte)(unsafe.Add(dst, i)) = *(*byte)(unsafe.Add(src, i))
			i++
		}
		for i+wordSz <= n {
			*(*uintptr)(unsafe.Add(dst, i)) = *(*uintptr)(unsafe.Add(src, i))
			i += wordSz
		}
	}
	for i < n {
		*(*byte)(unsafe.Add(dst, i)) = *(*byte)(unsafe.Add(src, i))
		i++
	}
	return dst
}

//go:linkname bmMemmove C.memmove
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemmove(dst, src unsafe.Pointer, n uintptr) unsafe.Pointer {
	if n == 0 || dst == src || dst == nil || src == nil {
		return dst
	}
	d := uintptr(dst)
	s := uintptr(src)
	if d < s || d >= s+n {
		return bmMemcpy(dst, src, n)
	}
	wordSz := unsafe.Sizeof(uintptr(0))
	mask := wordSz - 1
	rem := n
	if rem >= wordSz && ((d+rem)&mask) == ((s+rem)&mask) {
		for rem > 0 && ((d+rem)&mask) != 0 {
			rem--
			*(*byte)(unsafe.Add(dst, rem)) = *(*byte)(unsafe.Add(src, rem))
		}
		for rem >= wordSz {
			rem -= wordSz
			*(*uintptr)(unsafe.Add(dst, rem)) = *(*uintptr)(unsafe.Add(src, rem))
		}
	}
	for rem > 0 {
		rem--
		*(*byte)(unsafe.Add(dst, rem)) = *(*byte)(unsafe.Add(src, rem))
	}
	return dst
}

//go:linkname bmMemset C.memset
//llgointernal:weak
//go:noinline
//go:nosplit
func bmMemset(dst unsafe.Pointer, c int32, n uintptr) unsafe.Pointer {
	if n == 0 || dst == nil {
		return dst
	}
	b := byte(c)
	wordSz := unsafe.Sizeof(uintptr(0))
	mask := wordSz - 1
	i := uintptr(0)
	if n >= wordSz {
		for i < n && ((uintptr(dst)+i)&mask) != 0 {
			*(*byte)(unsafe.Add(dst, i)) = b
			i++
		}
		w := uintptr(b)
		w |= w << 8
		w |= w << 16
		w |= w << (wordSz * 4)
		for i+wordSz <= n {
			*(*uintptr)(unsafe.Add(dst, i)) = w
			i += wordSz
		}
	}
	for i < n {
		*(*byte)(unsafe.Add(dst, i)) = b
		i++
	}
	return dst
}

// ARM EABI compiler-generated memory helpers emitted by LLVM on thumb*-none-eabi.

//go:linkname bmAEABIMemcpy C.__aeabi_memcpy
//llgointernal:weak
//go:nosplit
func bmAEABIMemcpy(dst, src unsafe.Pointer, n uintptr) {
	bmMemcpy(dst, src, n)
}

//go:linkname bmAEABIMemcpy4 C.__aeabi_memcpy4
//llgointernal:weak
//go:nosplit
func bmAEABIMemcpy4(dst, src unsafe.Pointer, n uintptr) {
	bmMemcpy(dst, src, n)
}

//go:linkname bmAEABIMemcpy8 C.__aeabi_memcpy8
//llgointernal:weak
//go:nosplit
func bmAEABIMemcpy8(dst, src unsafe.Pointer, n uintptr) {
	bmMemcpy(dst, src, n)
}

//go:linkname bmAEABIMemmove C.__aeabi_memmove
//llgointernal:weak
//go:nosplit
func bmAEABIMemmove(dst, src unsafe.Pointer, n uintptr) {
	bmMemmove(dst, src, n)
}

//go:linkname bmAEABIMemmove4 C.__aeabi_memmove4
//llgointernal:weak
//go:nosplit
func bmAEABIMemmove4(dst, src unsafe.Pointer, n uintptr) {
	bmMemmove(dst, src, n)
}

//go:linkname bmAEABIMemmove8 C.__aeabi_memmove8
//llgointernal:weak
//go:nosplit
func bmAEABIMemmove8(dst, src unsafe.Pointer, n uintptr) {
	bmMemmove(dst, src, n)
}

//go:linkname bmAEABIMemset C.__aeabi_memset
//llgointernal:weak
//go:nosplit
func bmAEABIMemset(dst unsafe.Pointer, n uintptr, c int32) {
	bmMemset(dst, c, n)
}

//go:linkname bmAEABIMemset4 C.__aeabi_memset4
//llgointernal:weak
//go:nosplit
func bmAEABIMemset4(dst unsafe.Pointer, n uintptr, c int32) {
	bmMemset(dst, c, n)
}

//go:linkname bmAEABIMemset8 C.__aeabi_memset8
//llgointernal:weak
//go:nosplit
func bmAEABIMemset8(dst unsafe.Pointer, n uintptr, c int32) {
	bmMemset(dst, c, n)
}

//go:linkname bmAEABIMemclr C.__aeabi_memclr
//llgointernal:weak
//go:nosplit
func bmAEABIMemclr(dst unsafe.Pointer, n uintptr) {
	bmMemset(dst, 0, n)
}

//go:linkname bmAEABIMemclr4 C.__aeabi_memclr4
//llgointernal:weak
//go:nosplit
func bmAEABIMemclr4(dst unsafe.Pointer, n uintptr) {
	bmMemset(dst, 0, n)
}

//go:linkname bmAEABIMemclr8 C.__aeabi_memclr8
//llgointernal:weak
//go:nosplit
func bmAEABIMemclr8(dst unsafe.Pointer, n uintptr) {
	bmMemset(dst, 0, n)
}

// Soft-float IEEE-754 equality helpers for freestanding 32-bit bare-metal
// targets without hardware FPU (e.g. RV32IMAC/RV32IMC and Cortex-M0/M3).
// Intentionally scoped to equality only (== / !=); ordering (<, <=, >, >=) and
// soft-float arithmetic helpers are not yet defined here and require linking
// compiler-rt or libgcc. The uint32/uint64 bit-pattern signatures match the
// soft-float PCS (operands passed in integer registers); this is harmless on
// hard-float targets (e.g. thumbv7em-none-eabihf) because LLVM lowers FP
// comparisons to hardware instructions and never emits these libcalls there.
// Defined weak so compiler-rt or libgcc cleanly overrides them when linked.

//go:nosplit
func bmFloat32EqBits(a, b uint32) bool {
	if (a&0x7fffffff) > 0x7f800000 || (b&0x7fffffff) > 0x7f800000 {
		return false
	}
	if ((a | b) & 0x7fffffff) == 0 {
		return true
	}
	return a == b
}

//go:nosplit
func bmFloat64EqBits(a, b uint64) bool {
	if (a&0x7fffffffffffffff) > 0x7ff0000000000000 || (b&0x7fffffffffffffff) > 0x7ff0000000000000 {
		return false
	}
	if ((a | b) & 0x7fffffffffffffff) == 0 {
		return true
	}
	return a == b
}

//go:linkname bmEqSF2 C.__eqsf2
//llgointernal:weak
//go:nosplit
func bmEqSF2(a, b uint32) int32 {
	if bmFloat32EqBits(a, b) {
		return 0
	}
	return 1
}

//go:linkname bmNeSF2 C.__nesf2
//llgointernal:weak
//go:nosplit
func bmNeSF2(a, b uint32) int32 {
	if bmFloat32EqBits(a, b) {
		return 0
	}
	return 1
}

//go:linkname bmEqDF2 C.__eqdf2
//llgointernal:weak
//go:nosplit
func bmEqDF2(a, b uint64) int32 {
	if bmFloat64EqBits(a, b) {
		return 0
	}
	return 1
}

//go:linkname bmNeDF2 C.__nedf2
//llgointernal:weak
//go:nosplit
func bmNeDF2(a, b uint64) int32 {
	if bmFloat64EqBits(a, b) {
		return 0
	}
	return 1
}

//go:linkname bmAEABIFcmpEq C.__aeabi_fcmpeq
//llgointernal:weak
//go:nosplit
func bmAEABIFcmpEq(a, b uint32) int32 {
	if bmFloat32EqBits(a, b) {
		return 1
	}
	return 0
}

//go:linkname bmAEABIDcmpEq C.__aeabi_dcmpeq
//llgointernal:weak
//go:nosplit
func bmAEABIDcmpEq(a, b uint64) int32 {
	if bmFloat64EqBits(a, b) {
		return 1
	}
	return 0
}

// Soft 32-bit integer multiply for bare-metal targets without hardware 32-bit
// multiply (e.g. AVR). Defined weak so compiler-rt or libgcc overrides when linked.
//
//go:linkname bmMulSI3 C.__mulsi3
//llgointernal:weak
//go:nosplit
func bmMulSI3(a, b uint32) uint32 {
	var r uint32
	for b != 0 {
		if b&1 != 0 {
			r += a
		}
		a <<= 1
		b >>= 1
	}
	return r
}

//go:nosplit
func osFcntl(fd, cmd, arg int32) (int32, int32) { _, _, _ = fd, cmd, arg; return -1, 1 }

func osPageSize() int { return 4096 }

//go:nosplit
func osNumCPU() int { return 1 }

//go:nosplit
func osFutexWait(addr *uint32, val uint32, timeoutNs int64) { _, _, _ = addr, val, timeoutNs }

//go:nosplit
func osFutexWake(addr *uint32, count int32) { _, _ = addr, count }

//go:nosplit
func osSupportsThreads() bool { return false }

//go:nosplit
func osThreadStart(fn, arg unsafe.Pointer) bool { _, _ = fn, arg; return false }
