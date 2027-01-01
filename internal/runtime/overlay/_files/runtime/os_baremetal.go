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

type bmFreeBlock struct {
	next *bmFreeBlock
	size uintptr
}

var (
	bmHeapBase   uintptr
	bmHeapCur    uintptr
	bmHeapLimit  uintptr
	bmHeapInited bool
	bmFreeHead   uintptr
	// Optional PSRAM extension of the bare-metal heap (S31). The SRAM bump
	// window stays the primary segment; when it fills, osAllocPages falls
	// back to this range and adds it to gcHeapCapacity.
	bmPsramBase  uintptr
	bmPsramCur   uintptr
	bmPsramLimit uintptr
	bmPsramTried bool
	bmRandState  uint64 = 0x9e3779b97f4a7c15
	// Bare-metal wall clock anchor. When bmWallSet is true,
	// osWalltimeNs returns bmWallBase + the current monotonic reading;
	// otherwise it keeps the historical epoch-less monotonic fallback.
	// Scalar globals only, so the precise GC root audit needs no entries.
	bmWallBase int64
	bmWallSet  bool
	// Monotonic-clock offset accumulated across light sleep (ns). Added to
	// the board clock reading so timers/time.Since advance while the CPU was
	// stalled; scalar so precise GC needs no root registry entry.
	bmClockOffsetNs int64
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

//go:linkname bmSysrandFatal crypto/internal/sysrand.baremetalFatal
func bmSysrandFatal() {
	rtFatalWrite("crypto/rand: no trusted entropy source on bare metal\n")
	osExit(2)
	for {
		// An abort hook must not let the entropy request return.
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

//go:linkname bmTicksPerUsHook C.llgoTimeTicksPerUs
//llgointernal:weak
//go:noinline
//go:nosplit
func bmTicksPerUsHook() uint32 { return 0 }

// Optional external RAM range supplied by boards that bring up PSRAM. The
// weak defaults return 0, so other bare-metal targets keep the SRAM-only
// bump heap. S31's esp32s31-psram.c provides the strong C hooks.
//
//go:linkname bmPsramHeapStart C.llgo_psram_heap_start
//llgointernal:weak
//go:noinline
//go:nosplit
func bmPsramHeapStart() uintptr { return 0 }

//go:linkname bmPsramHeapEnd C.llgo_psram_heap_end
//llgointernal:weak
//go:noinline
//go:nosplit
func bmPsramHeapEnd() uintptr { return 0 }

// llgo_baremetal_idle_wait_ns is the optional board idle wait. Boards that
// can light-sleep (S3/S31) provide a strong C implementation that calls the
// weak llgo_baremetal_idle_light_sleep hook exported by pkg/esp/pm and falls
// back to busy-waiting otherwise. Keeping the call in C lets the scheduler's
// nosplit idle path stay opaque to the Go suspendability checker. The weak
// default remains the plain busy-wait sleep.
//
//go:linkname bmIdleWaitNsHook C.llgo_baremetal_idle_wait_ns
//llgointernal:weak
//go:noinline
//go:nosplit
func bmIdleWaitNsHook(ns int64) {
	bmSleepNsHook(ns)
}

//go:nosplit
func bmInitHeap() {
	if bmHeapInited {
		return
	}
	bmHeapInited = true
	start := uintptr(unsafe.Pointer(&bmHeapStart))
	end := uintptr(unsafe.Pointer(&bmHeapEnd))
	if start != 0 && end > start {
		bmHeapBase = (start + 7) &^ 7
		bmHeapCur = bmHeapBase
		bmHeapLimit = end &^ 7
		bmSetHeapCapacity(bmHeapLimit - bmHeapBase)
		return
	}
	base := uintptr(unsafe.Pointer(&bmFallbackHeap[0]))
	bmHeapBase = (base + 7) &^ 7
	bmHeapCur = bmHeapBase
	bmHeapLimit = base + uintptr(len(bmFallbackHeap))
	bmSetHeapCapacity(bmHeapLimit - bmHeapBase)
}

//go:nosplit
func bmInitPsram() {
	if bmPsramTried {
		return
	}
	bmPsramTried = true
	start := bmPsramHeapStart()
	end := bmPsramHeapEnd()
	if start == 0 || end <= start {
		return
	}
	base := (start + 7) &^ 7
	limit := end &^ 7
	if limit <= base {
		return
	}
	// Fixed PSRAM layout shared with the wake-word glue: [0, 1 MiB) holds
	// the srmodels container read through llgo_psram_heap_start, [1 MiB,
	// 5 MiB) is espsr's newlib sbrk arena, and the collector heap starts at
	// 5 MiB. Keep the three ranges disjoint.
	const psramReserve = uintptr(5 << 20)
	if limit-base <= psramReserve {
		return
	}
	base += psramReserve
	bmPsramBase = base
	bmPsramCur = base
	bmPsramLimit = limit
	bmSetHeapCapacity((bmHeapLimit - bmHeapBase) + (limit - base))
}

//go:nosplit
//go:norace
func osWriteFD(fd uintptr, p unsafe.Pointer, n int32) int32 {
	if p == nil || n <= 0 {
		return 0
	}
	return bmWriteHook(fd, p, n)
}

// osAllocPages allocates 8-byte-aligned memory from the bare-metal bump heap.
// Freed ranges are kept in an address-sorted free list and coalesced, so a
// trimmed GC span can be reused by any later allocation (including 16/64 KiB
// spans or metadata slabs) instead of stranding the fixed bump heap. Reused
// memory is zeroed to preserve the fresh-bump memory contract.
//
//go:nosplit
//go:nowritebarrier
func osAllocPages(size uintptr) unsafe.Pointer {
	if size == 0 {
		return nil
	}
	bmInitHeap()
	aligned := (size + 7) &^ 7
	if aligned < size {
		return nil
	}
	minBlock := unsafe.Sizeof(bmFreeBlock{})
	var prev *bmFreeBlock
	for b := (*bmFreeBlock)(unsafe.Pointer(bmFreeHead)); b != nil; prev, b = b, b.next {
		if b.size < aligned {
			continue
		}
		base := unsafe.Pointer(b)
		if b.size >= aligned+minBlock {
			rem := (*bmFreeBlock)(unsafe.Add(base, aligned))
			rem.next = b.next
			rem.size = b.size - aligned
			if prev != nil {
				prev.next = rem
			} else {
				bmFreeHead = uintptr(unsafe.Pointer(rem))
			}
			memclrNoHeapPointers(base, aligned)
			return base
		}
		if prev != nil {
			prev.next = b.next
		} else {
			bmFreeHead = uintptr(unsafe.Pointer(b.next))
		}
		memclrNoHeapPointers(base, b.size)
		return base
	}
	if bmHeapCur <= bmHeapLimit && aligned <= bmHeapLimit-bmHeapCur {
		p := unsafe.Pointer(bmHeapCur)
		bmHeapCur += aligned
		return p
	}
	bmInitPsram()
	if bmPsramBase != 0 && bmPsramCur <= bmPsramLimit && aligned <= bmPsramLimit-bmPsramCur {
		p := unsafe.Pointer(bmPsramCur)
		bmPsramCur += aligned
		memclrNoHeapPointers(p, aligned)
		return p
	}
	println("osAllocPages fail size/used/cap", int(aligned), int((bmHeapCur-bmHeapBase)+(bmPsramCur-bmPsramBase)), int((bmHeapLimit-bmHeapBase)+(bmPsramLimit-bmPsramBase)))
	return nil
}

//go:nosplit
func osAllocChunkSize() uintptr { return 4096 }

// osFreePages returns a bump-heap range to the address-sorted free list and
// coalesces adjacent free ranges. It is a no-op for invalid/foreign pointers.
//
//go:nosplit
//go:nowritebarrier
func osFreePages(p unsafe.Pointer, size uintptr) {
	if p == nil || size == 0 {
		return
	}
	bmInitHeap()
	addr := uintptr(p)
	aligned := (size + 7) &^ 7
	inSRAM := addr >= bmHeapBase && addr < bmHeapCur && aligned <= bmHeapCur-addr
	inPSRAM := bmPsramBase != 0 && addr >= bmPsramBase && addr < bmPsramCur && aligned <= bmPsramCur-addr
	if aligned < size || (!inSRAM && !inPSRAM) {
		return
	}
	if aligned < unsafe.Sizeof(bmFreeBlock{}) {
		return
	}
	var prev *bmFreeBlock
	cur := (*bmFreeBlock)(unsafe.Pointer(bmFreeHead))
	for cur != nil && uintptr(unsafe.Pointer(cur)) < addr {
		prev = cur
		cur = cur.next
	}
	blk := (*bmFreeBlock)(p)
	blk.next, blk.size = cur, aligned
	if prev != nil {
		prev.next = blk
	} else {
		bmFreeHead = uintptr(unsafe.Pointer(blk))
	}
	if cur != nil && addr+aligned == uintptr(unsafe.Pointer(cur)) {
		blk.size += cur.size
		blk.next = cur.next
	}
	if prev != nil && uintptr(unsafe.Pointer(prev))+prev.size == addr {
		prev.size += blk.size
		prev.next = blk.next
	}
}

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

// SetWallTime re-anchors the bare-metal wall clock so subsequent time.Now
// calls report unixNs plus the monotonic time elapsed since this call.
// Monotonic consumers (time.Since, timers, time.Sleep) keep using
// osNanotime and are unaffected by wall-clock jumps. It may be called any
// number of times. The scalar anchor is updated without yielding on the
// single-hart cooperative scheduler.
func SetWallTime(unixNs int64) {
	bmWallBase = unixNs - osNanotime()
	bmWallSet = true
}

// AddBaremetalClockTicks advances the software monotonic-clock offset by
// ticks in the board clock's tick domain (llgoTimeTicksPerUs()). It is used
// after a light sleep, where the hardware counter was frozen. The offset is
// added to every osNanotime reading, so wall time, timers and time.Since all
// advance together.
//
//go:nosplit
func AddBaremetalClockTicks(ticks uint32) {
	if ticks == 0 {
		return
	}
	rate := bmTicksPerUsHook()
	if rate == 0 {
		return
	}
	bmClockOffsetNs += int64(uint64(ticks) * 1000 / uint64(rate))
}

//go:nosplit
func osNanotime() int64 { return bmNanotimeHook() + bmClockOffsetNs }

//go:nosplit
//go:nowritebarrierrec
//go:norace
func osSignalNanotime() int64 { return osNanotime() }

//go:nosplit
func osWalltimeNs() int64 {
	mono := osNanotime()
	if bmWallSet {
		return bmWallBase + mono
	}
	return mono
}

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

// osIdleWaitNs waits for the scheduler's idle park. On bare metal it first
// lets a light-sleep hook park the CPU (and compensate the clock) when the
// wait is long enough; otherwise it keeps the existing busy-wait path.
//
//go:nosplit
func osIdleWaitNs(ns int64) {
	if ns <= 0 {
		return
	}
	bmIdleWaitNsHook(ns)
}

//go:nosplit
func osYield() {}

//go:nosplit
func osExit(code int32) { bmAbortHook(code) }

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

// osWasmArgs and osWasmEnvs are the freestanding hooks' args/env providers
// (freestanding_stdlib_hooks.go links them into os.runtime_args and
// syscall.runtime_envs). A bare-metal image has neither.
func osWasmArgs() []string { return nil }
func osWasmEnvs() []string { return nil }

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

//go:nosplit
func osThreadExit() {}

//go:nosplit
func osThreadStackBounds(curFP uintptr) (uintptr, uintptr) { _ = curFP; return 0, 0 }
