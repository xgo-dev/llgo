//go:build llgo && embedded && sched_none

package runtime

import "unsafe"

// Minimal single-goroutine bare-metal substrate for -scheduler=none.
// Uses plain static globals (zero TLS relocations / zero __aeabi_read_tp),
// zero runqueues, zero timer heaps, and zero netpoll descriptors.

type shadowFrame struct {
	prev    *shadowFrame
	nslots  uint32
	nranges uint32
}

type mState struct {
	_      rtNotInHeap
	cState int32
}

const _ uintptr = 0 - unsafe.Offsetof(mState{}.cState)

// tlsState matches internal/runtime/gc.TLSLayoutForTarget (64B on 64-bit, 36B on 32-bit).
type tlsState struct {
	gcFrame     *shadowFrame
	suspFrame   unsafe.Pointer
	m           *mState
	curG        unsafe.Pointer
	closureCtx  unsafe.Pointer
	p           unsafe.Pointer
	mcache      unsafe.Pointer
	preemptFlag uint32
	ehPending   uint32
}

type coroFrameHeader struct {
	child  unsafe.Pointer
	resume uintptr
	state  int32
	flags  uint32
}

type rtFuncVal struct {
	fn uintptr
}

var (
	gMainM mState
	gTLS   tlsState
)

func init() {
	gTLS.m = &gMainM
}

//go:nosplit
func rtSysmonQuiesceForGC() {}

//go:nosplit
func tlsPtr() unsafe.Pointer {
	return unsafe.Pointer(&gTLS)
}

//go:nosplit
//go:nowritebarrierrec
func gcWriteBarrier(dst, val unsafe.Pointer) {
	if gcPhase != gcPhaseMark || dst == nil {
		return
	}
	if oldVal := *(*unsafe.Pointer)(dst); oldVal != nil {
		gcShade(oldVal)
	}
	if val != nil {
		gcShade(val)
	}
}

//go:nosplit
//go:nowritebarrierrec
func gcWriteBarrierRange(dst unsafe.Pointer, size uintptr) {
	if gcPhase != gcPhaseMark || dst == nil || size == 0 {
		return
	}
	gcShadeRangeWords(dst, size)
}

//go:nosplit
func rtAllGDetachOS() (unsafe.Pointer, uintptr) { return nil, 0 }

//go:nosplit
func rtAllGFreeDetachedOS(ptr unsafe.Pointer, osb uintptr) { _, _ = ptr, osb }

//go:nosplit
func gcCollectSchedStackObjs() {}

//go:nosplit
//go:nowritebarrierrec
func rtCollectActiveGStackObjs(curG unsafe.Pointer, activeShadow *shadowFrame) {
	_, _ = curG, activeShadow
}

//go:nosplit
func gcScanSchedRoots() {}

//go:nosplit
//go:nowritebarrierrec
func rtScanActiveGExecRoots(curG unsafe.Pointer, activeShadow *shadowFrame) {
	_, _ = curG, activeShadow
}

//go:nosplit
//go:nowritebarrierrec
func gcScanDStackMain() {}

//go:nosplit
//go:nowritebarrierrec
func rtFreeCoroChain(frame unsafe.Pointer) { _ = frame }

var (
	rtCoroRunInitialPC uintptr
	rtCoroRunResumePC  uintptr
)

//go:nosplit
func rtEnsureStepGResumePC() {}

//go:nosplit
func rtStepGResumeEntryPC() uintptr { return 0 }

//go:nosplit
//go:norace
func keepAlive(p unsafe.Pointer) { _ = p }

func makeClosure(fnAddr unsafe.Pointer, envSize uintptr) unsafe.Pointer {
	ptrSize := unsafe.Sizeof(uintptr(0))
	if envSize < ptrSize {
		envSize = ptrSize
	}
	p := gcAlloc(envSize, nil)
	*(*uintptr)(p) = uintptr(fnAddr)
	return p
}

//go:nosplit
//go:nowritebarrierrec
func setClosureCtx(fnVal unsafe.Pointer) {
	gTLS.closureCtx = fnVal
}

//go:nosplit
func getClosureCtx() unsafe.Pointer {
	return gTLS.closureCtx
}

//go:nosplit
func entersyscall() {}

//go:nosplit
func entersyscallblock() {}

//go:nosplit
func exitsyscall() {}

//go:nosplit
func cgocallbackEnter(expectInC int32) int32 {
	_ = expectInC
	if gTLS.m == nil {
		gTLS.m = &gMainM
	}
	prev := gTLS.m.cState
	gTLS.m.cState = 0
	return prev
}

//go:nosplit
func cgocallbackExit(saved int32) {
	if saved != 0 {
		if gTLS.m == nil {
			gTLS.m = &gMainM
		}
		gTLS.m.cState = 1
	}
}

//go:nosplit
func cgocallbackUnwind(saved int32, exData unsafe.Pointer) {
	_ = exData
	gTLS.suspFrame = nil
	if saved != 0 {
		if gTLS.m == nil {
			gTLS.m = &gMainM
		}
		gTLS.m.cState = 1
	}
}

var (
	rtPreemptFlag  uint32
	rtAsymCBarrier uint32
	rtNoGoSpawn    uint32
)

//go:nosplit
func preemptCheck() {}

//go:nosplit
func preemptPoll() {}

//go:nosplit
func coroSuspend(state int32, frame unsafe.Pointer) {
	_, _ = state, frame
	rtFatalWrite("llgo runtime: suspend requires -scheduler=cooperative\n")
	osExit(2)
}

//go:nosplit
func rtWrapRecoveredSuspend(frame unsafe.Pointer, retSz uintptr, retOut unsafe.Pointer) unsafe.Pointer {
	_, _, _ = frame, retSz, retOut
	return nil
}

//go:nosplit
func rtWrapAddNamedResult(wrap unsafe.Pointer, dstOff uintptr, srcPtr unsafe.Pointer, sz uintptr, copyNow int32) {
	_, _, _, _, _ = wrap, dstOff, srcPtr, sz, copyNow
}

func newproc(fn, args unsafe.Pointer) {
	_, _ = fn, args
	rtFatalWrite("llgo runtime: goroutines require -scheduler=cooperative\n")
	osExit(2)
}

func newprocFunc(f func()) {
	_ = f
	rtFatalWrite("llgo runtime: goroutines require -scheduler=cooperative\n")
	osExit(2)
}

func Goexit()               { osExit(0) }
func Gosched()              {}
func GC()                   { rtRunGC() }
func Breakpoint()           {}
func LockOSThread()         {}
func UnlockOSThread()       {}
func NumCPU() int           { return 1 }
func NumCgoCall() int64     { return 0 }
func GOMAXPROCS(n int) int  { _ = n; return 1 }
func SetDefaultGOMAXPROCS() {}
func NumGoroutine() int     { return 1 }
func KeepAlive(x any)       { _ = x }
func rtScheduleLoop()       {}

// Minimal buffered single-goroutine channel support.

type bmChan struct {
	elemSize   uintptr
	cap        int
	count      int
	sendx      int
	recvx      int
	closed     bool
	elemHasPtr bool
	buf        unsafe.Pointer
}

func makechan(chanRTTI unsafe.Pointer, size int) unsafe.Pointer {
	if size < 0 {
		rtPanicMakeChanSize()
	}
	elemSize := unsafe.Sizeof(uintptr(0))
	elemHasPtr := true
	if chanRTTI != nil {
		ct := (*rtABIChanType)(chanRTTI)
		if (ct.kind&abiKindMask) == abiKindChan && ct.elem != nil {
			elemSize = ct.elem.size
			elemHasPtr = ct.elem.ptrBytes > 0
		} else if ct.size > 0 {
			elemSize = ct.size
			elemHasPtr = ct.ptrBytes > 0
		}
	}
	ch := (*bmChan)(rtAllocZeroed(unsafe.Sizeof(bmChan{})))
	ch.elemSize = elemSize
	ch.elemHasPtr = elemHasPtr
	ch.cap = size
	if size > 0 && elemSize > 0 {
		const maxAlloc = ^uintptr(0) >> 1
		if bmMulExceeds(uintptr(size), elemSize, maxAlloc) {
			rtPanicMakeChanSize()
		}
		ch.buf = rtAllocZeroed(elemSize * uintptr(size))
	}
	return unsafe.Pointer(ch)
}

func chansend(chRaw, val unsafe.Pointer, block bool) bool {
	if chRaw == nil {
		if !block {
			return false
		}
		rtFatalWrite("fatal error: send on nil channel\n")
		osExit(2)
	}
	ch := (*bmChan)(chRaw)
	if ch.closed {
		rtPanicSendClosed()
	}
	if ch.count < ch.cap {
		if ch.elemSize > 0 && val != nil && ch.buf != nil {
			dst := unsafe.Add(ch.buf, uintptr(ch.sendx)*ch.elemSize)
			if ch.elemHasPtr {
				gcWriteBarrierRange(dst, ch.elemSize)
				gcWriteBarrierRange(val, ch.elemSize)
			}
			memmove(dst, val, ch.elemSize)
		}
		ch.sendx++
		if ch.sendx >= ch.cap {
			ch.sendx = 0
		}
		ch.count++
		return true
	}
	if !block {
		return false
	}
	rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
	osExit(2)
	return false
}

func chanrecv(chRaw, val unsafe.Pointer, block bool) (selected, received bool) {
	if chRaw == nil {
		if !block {
			return false, false
		}
		rtFatalWrite("fatal error: receive on nil channel\n")
		osExit(2)
	}
	ch := (*bmChan)(chRaw)
	if ch.count > 0 {
		if ch.elemSize > 0 && val != nil && ch.buf != nil {
			src := unsafe.Add(ch.buf, uintptr(ch.recvx)*ch.elemSize)
			if ch.elemHasPtr {
				gcWriteBarrierRange(val, ch.elemSize)
				gcWriteBarrierRange(src, ch.elemSize)
			}
			memmove(val, src, ch.elemSize)
		}
		ch.recvx++
		if ch.recvx >= ch.cap {
			ch.recvx = 0
		}
		ch.count--
		return true, true
	}
	if ch.closed {
		if ch.elemSize > 0 && val != nil {
			if ch.elemHasPtr {
				gcWriteBarrierRange(val, ch.elemSize)
			}
			memclrNoHeapPointers(val, ch.elemSize)
		}
		return true, false
	}
	if !block {
		return false, false
	}
	rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
	osExit(2)
	return false, false
}

func chanrecvGo(chRaw, dst unsafe.Pointer, hasOk bool) bool {
	_ = hasOk
	_, ok := chanrecv(chRaw, dst, true)
	return ok
}

func closechan(chRaw unsafe.Pointer) {
	if chRaw == nil {
		rtPanicCloseNil()
		return
	}
	ch := (*bmChan)(chRaw)
	if ch.closed {
		rtPanicCloseClosed()
		return
	}
	ch.closed = true
}

func chanlen(chRaw unsafe.Pointer) int {
	if chRaw == nil {
		return 0
	}
	return (*bmChan)(chRaw).count
}

func chancap(chRaw unsafe.Pointer) int {
	if chRaw == nil {
		return 0
	}
	return (*bmChan)(chRaw).cap
}

// bmSelectCase mirrors the compiler's 4-word rtSelectCase layout
// (dir, typ, ch, val) emitted by Stage 2 build_async.go.
type bmSelectCase struct {
	dir int
	typ unsafe.Pointer
	ch  unsafe.Pointer
	val unsafe.Pointer
}

// bmMulExceeds reports whether a*b > limit without using hardware division or
// 64-bit multiply libcalls (safe on thumbv6m / riscv32 without libgcc).
//
//go:nosplit
func bmMulExceeds(a, b, limit uintptr) bool {
	if a == 0 || b == 0 {
		return false
	}
	if a > limit || b > limit {
		return true
	}
	var prod uintptr
	for b > 0 {
		if b&1 != 0 {
			if a > limit-prod {
				return true
			}
			prod += a
		}
		b >>= 1
		if b > 0 {
			if a > limit-a {
				return true
			}
			a += a
		}
	}
	return false
}

//go:nosplit
func bmSelectRandNext() uint32 {
	s := bmRandState
	if s == 0 {
		s = 0x9e3779b97f4a7c15
	}
	s ^= s << 13
	s ^= s >> 7
	s ^= s << 17
	bmRandState = s
	return uint32(s >> 32)
}

//go:nosplit
func rtFastrand() uint32 {
	return bmSelectRandNext()
}

//go:nosplit
func rtFastrandn(n uint32) uint32 {
	if n <= 1 {
		return 0
	}
	mask := n - 1
	mask |= mask >> 1
	mask |= mask >> 2
	mask |= mask >> 4
	mask |= mask >> 8
	mask |= mask >> 16
	for {
		v := bmSelectRandNext() & mask
		if v < n {
			return v
		}
	}
}

// bmSelectRandIntn returns a uniform unbiased integer in [0, n) using pure
// bitmask rejection sampling (zero division/modulo libcalls on thumbv6m/rv32).
func bmSelectRandIntn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(rtFastrandn(uint32(n)))
}

//go:nosplit
func bmSelectCaseReady(c *bmSelectCase) bool {
	if c == nil || c.ch == nil {
		return false
	}
	ch := (*bmChan)(c.ch)
	switch c.dir {
	case 1:
		return ch.closed || ch.count < ch.cap
	case 2:
		return ch.count > 0 || ch.closed
	default:
		return false
	}
}

func selectgo(cas0 unsafe.Pointer, ncases int) (int, bool) {
	if ncases <= 0 || cas0 == nil {
		rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
		osExit(2)
	}
	caseSz := unsafe.Sizeof(bmSelectCase{})
	defIdx := -1
	readyCount := 0
	chosen := -1
	for i := 0; i < ncases; i++ {
		c := (*bmSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
		switch c.dir {
		case 0, 3:
			defIdx = i
		case 1, 2:
			if bmSelectCaseReady(c) {
				if readyCount == 0 {
					chosen = i
				}
				readyCount++
			}
		}
	}
	if readyCount == 0 {
		if defIdx >= 0 {
			return defIdx, false
		}
		rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
		osExit(2)
		return -1, false
	}
	if readyCount > 1 {
		pick := bmSelectRandIntn(readyCount)
		seen := 0
		for i := 0; i < ncases; i++ {
			c := (*bmSelectCase)(unsafe.Add(cas0, uintptr(i)*caseSz))
			if (c.dir == 1 || c.dir == 2) && bmSelectCaseReady(c) {
				if seen == pick {
					chosen = i
					break
				}
				seen++
			}
		}
	}
	c := (*bmSelectCase)(unsafe.Add(cas0, uintptr(chosen)*caseSz))
	if c.dir == 1 {
		if chansend(c.ch, c.val, false) {
			return chosen, true
		}
	} else if c.dir == 2 {
		if sel, ok := chanrecv(c.ch, c.val, false); sel {
			return chosen, ok
		}
	}
	rtFatalWrite("fatal error: all goroutines are asleep - deadlock!\n")
	osExit(2)
	return -1, false
}

//go:nosplit
func rtCurrentGoid() uint64 { return 1 }
