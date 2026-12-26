//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go per-thread TLS, GC shadow stack, closure context, goroutine pool,
// and M:N stackless coroutine scheduler matching the exact runtime.tlsState
// hot prefix and 2-symbol coroutine frame ABI lowered by Stage 5 and Stage 6.

type shadowFrame struct {
	prev    *shadowFrame
	nslots  uint32
	nranges uint32
}

const (
	mCStateGo          int32 = 0 // Running Go code (must park on STW request)
	mCStateInC         int32 = 1 // Inside blocking C/syscall (STW detaches via CAS 1->2)
	mCStateDetachedSTW int32 = 2 // Detached by STW while in C or idle
	mCStateIdle        int32 = 3 // Parked in scheduler idle wait (STW-safe)
	mCStateSTWParked   int32 = 4 // Parked at cooperative STW barrier
)

// mState holds per-OS-thread runtime state. cState MUST remain at offset 0 to
// match Stage 6 cabi.go atomic inCSince transitions. Keep field types limited
// to built-ins, unsafe.Pointer, and self-contained types so standalone
// layout checks on sched.go type-check cleanly.
type mState struct {
	cState           int32
	id               int32
	isMain           bool
	spinning         bool
	activeLoop       bool
	lockedThread     int32
	locks            int32
	inlineSpawnDepth int32
	preemptStepDepth int32
	tls              *tlsState
	p                unsafe.Pointer // *pState
	allNext          *mState
	parkFutex        uint32
	schedPollTicks   uint32
	randState        uint64
	goidCache        uint64
	goidCacheEnd     uint64

	// Per-M lock-free GC TLAB bins, mcache spans, and batched local counters.
	tlab            [48][2]unsafe.Pointer
	mcache          [48]unsafe.Pointer
	localLiveBytes  uint64
	localTotalAlloc uint64
	localAllocs     uint64
	poolPinP        int32
	poolPinDepth    uint32

	// Per-M lock-free object caches (capped at 64 entries per cframe bucket).
	cframeCache    [8]unsafe.Pointer
	cframeCacheCnt [8]uint16
	cframeAllocs   uint64
	cframeFrees    uint64
	cframeReuses   uint64
	sudogCache     unsafe.Pointer // *sudog
	sudogCacheCnt  uint16
	gFreeCache     unsafe.Pointer // *g
	gFreeCacheCnt  uint16

	// Per-M scratch slots (zero heap allocation, zero cross-thread races).
	scratchFV               uintptr
	scratchPtr              unsafe.Pointer
	scratchFn0              func()
	scratchResumeFn         func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32
	scratchResumeStatus     int32
	scratchResumeIsRoot     bool
	scratchDirectNoRetFrame unsafe.Pointer
	scratchPollFn1          func(unsafe.Pointer)
	scratchWorkerFn         func(unsafe.Pointer) unsafe.Pointer
	scratchTS               [2]int64
	scratchEv               [2][4]uint64
	scratchOut              [2][4]uint64

	// O(1) activeFrame completion-latch return buffer (64B, 8B-aligned) and
	// paused non-root exception anchor (both scanned by STW GC in gcScanOneM).
	completedRetSize uintptr
	coroRetBuf       [8]uint64
	pendingUnwindEx  unsafe.Pointer

	// Published EH active-panic, C-callback unwind, and main-wait roots scanned by STW GC.
	activePanic  unsafe.Pointer
	cbUnwindRoot unsafe.Pointer
	mainWaitRoot unsafe.Pointer

	// External C thread node and nested C-to-Go callback reentry stack (unmanaged).
	extNode unsafe.Pointer
	cbStack unsafe.Pointer

	// Prevent cross-M false sharing in rtWorkerMs across 64B and 128B cache lines.
	_padEnd [128]byte
}

// tlsState matches runtime.tlsState hot prefix:
//
//	gcFrame @0, suspFrame @wordSize, m @2*wordSize, curG @3*wordSize, closureCtx @4*wordSize.
type tlsState struct {
	gcFrame    *shadowFrame
	suspFrame  unsafe.Pointer
	m          *mState
	curG       unsafe.Pointer
	closureCtx unsafe.Pointer
}

//llgointernal:tls
var gTLS tlsState

var gMainM mState

func init() {
	rtInitMainThread()
}

// Uniform 2-symbol coroutine frame header matching internal/runtime/gc.CoroFrameHeader:
//
//	64-bit / Wasm32: 24 bytes (Child @0, Resume @8, State @16, Flags @20)
//	32-bit native:   16 bytes (Child @0, Resume @4, State @8, Flags @12)
type coroFrameHeader struct {
	child  unsafe.Pointer
	resume uintptr
	state  int32
	flags  uint32
}

type rtFuncVal struct {
	fn uintptr
}

const (
	coroDone      int32 = 0
	coroSuspended int32 = 1
	coroUnwind    int32 = 2

	// CoroFrameHeader.Flags bits matching internal/coro/coro.go.
	cframeFlagHasDefer uint32  = 1 << 1
	cframeFlagCursorOK uint32  = 1 << 2
	cframeFlagLeaf     uint32  = 1 << 3
	cframeRetSizeShift         = 16
	cframeRetSizeMask  uint32  = 0xFFFF << cframeRetSizeShift
	cframeRetBufBytes  uintptr = 64

	gIdle     uint32 = 0
	gRunnable uint32 = 1
	gRunning  uint32 = 2
	gWaiting  uint32 = 3
	gDead     uint32 = 4

	gParkNone    uint32 = 0
	gParkParking uint32 = 1
	gParkWaiting uint32 = 2
	gParkWoken   uint32 = 3

	waitReasonZero       uint8 = 0
	waitReasonChanSend   uint8 = 1
	waitReasonChanRecv   uint8 = 2
	waitReasonSelect     uint8 = 3
	waitReasonSleep      uint8 = 4
	waitReasonSema       uint8 = 5
	waitReasonNotifyList uint8 = 6
	waitReasonNetpoll    uint8 = 7
	waitReasonCoroutine  uint8 = 8
	waitReasonGosched    uint8 = 9

	runnextStreakCap      = 4
	rtMaxInlineSpawnDepth = 8
	gFreeCacheCap         = 64
	gFreeBatchSize        = 32
	goidBatchSize         = 16
	cbSavedActiveBit      = int32(1 << 8)
	inlineLeafBufSize     = 32
)

// gInlineLeaf embeds a 16-byte cframeHeader prefix (matching cframeHdrSize on
// both 32-bit and 64-bit targets), a leafChanRecvGoFrame-compatible header, and
// a 32-byte aligned payload buffer directly inside g to eliminate pool alloc/free
// on channel suspension.
type gInlineLeaf struct {
	cframeRaw [2]uint64
	frame     leafChanRecvGoFrame
	buf       [4]uint64
}

// g represents a stackless goroutine scheduled by the pure-Go M:N runtime.
type g struct {
	gcFrame          *shadowFrame
	rootFrame        unsafe.Pointer
	activeFrame      unsafe.Pointer
	m                *mState
	goid             uint64
	status           uint32
	parkState        uint32
	waitReason       uint8
	parked           bool
	goexitPending    bool
	goexitForceKill  bool
	isMain           bool
	isCoro           bool
	started          bool
	hasArg           bool
	isFuncVal        bool
	inlineSudogInUse bool
	inlineLeafInUse  bool
	panicOnFault     bool
	fn               unsafe.Pointer
	arg              unsafe.Pointer
	schedNext        *g
	allNext          *g
	param            unsafe.Pointer
	pollErr          int32
	coroArg          *coro
	profLabels       unsafe.Pointer
	inlineSudog      sudog
	inlineLeaf       gInlineLeaf
}

type schedState struct {
	mainG      g
	mainInited bool
	globHead   *g
	globTail   *g
	globLen    uint32
	freeG      *g
	allG       *g
	nextGoid   uint64
}

var (
	rtSched             schedState
	rtSchedLock         rtMutex
	rtGPoolLock         rtMutex
	rtNumG              uint64 = 1
	rtGoroutinesCreated uint64 = 1
)

//go:nosplit
func tlsPtr() unsafe.Pointer {
	t := &gTLS
	if t.m == nil {
		rtInitMainThread()
	}
	return unsafe.Pointer(t)
}

//go:nosplit
func rtCurTLS() *tlsState {
	if rtSingleMainM != 0 {
		return gMainM.tls
	}
	return (*tlsState)(tlsPtr())
}

//go:nosplit
func rtCurrentM() *mState {
	if rtSingleMainM != 0 {
		return &gMainM
	}
	return (*tlsState)(tlsPtr()).m
}

//go:nosplit
func rtCurrentG() *g {
	t := rtCurTLS()
	if t.curG == nil && t.m != nil && t.m.isMain {
		t.curG = unsafe.Pointer(&rtSched.mainG)
	}
	return (*g)(t.curG)
}

//go:nosplit
func rtCanSuspend() bool {
	t := rtCurTLS()
	mp := t.m
	if mp == nil || !mp.activeLoop {
		return false
	}
	gp := (*g)(t.curG)
	if gp == nil && mp.isMain {
		gp = &rtSched.mainG
	}
	return gp != nil && (!gp.isMain || gp.isCoro)
}

//go:nosplit
func rtFastrand() uint32 {
	mp := rtCurrentM()
	x := mp.randState
	if x == 0 {
		x = uint64(osNanotime()) ^ (uint64(mp.id+1) * 0x9e3779b97f4a7c15)
		if x == 0 {
			x = 0x2545f4914f6cdd1d
		}
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	mp.randState = x
	return uint32((x * 0x2545f4914f6cdd1d) >> 32)
}

//go:nosplit
func rtFastrandn(n uint32) uint32 {
	if n <= 1 {
		return 0
	}
	return uint32((uint64(rtFastrand()) * uint64(n)) >> 32)
}

//go:nosplit
func gcPush(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush1(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 1
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush2(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 2
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush3(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 3
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPush4(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.nslots = 4
	f.nranges = 0
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPushN(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	f.prev = t.gcFrame
	t.gcFrame = f
}

//go:nosplit
func gcPop(tls, frame unsafe.Pointer) {
	t := (*tlsState)(tls)
	f := (*shadowFrame)(frame)
	t.gcFrame = f.prev
}

//go:nosplit
func gcWriteBarrier(dst, val unsafe.Pointer) {
	if rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseMark || dst == nil {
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
func gcWriteBarrierRange(dst unsafe.Pointer, size uintptr) {
	if rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseMark || dst == nil || size == 0 {
		return
	}
	gcShadeRangeWords(dst, size)
}

//go:noinline
//go:nosplit
func keepAlive(p unsafe.Pointer) { _ = p }

func makeClosure(fnAddr unsafe.Pointer, envSize uintptr) unsafe.Pointer {
	ptrSize := unsafe.Sizeof(uintptr(0))
	if envSize < ptrSize {
		envSize = ptrSize
	}
	p := gcAlloc(envSize, nil)
	*(*unsafe.Pointer)(p) = fnAddr
	return p
}

//go:nosplit
func setClosureCtx(fnVal unsafe.Pointer) {
	if rtSingleMainM != 0 {
		gMainM.tls.closureCtx = fnVal
		return
	}
	gTLS.closureCtx = fnVal
}

//go:nosplit
func getClosureCtx() unsafe.Pointer {
	if rtSingleMainM != 0 {
		return gMainM.tls.closureCtx
	}
	return gTLS.closureCtx
}

//go:nosplit
func entersyscall() {
	mp := rtCurrentM()
	if mp != nil {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
	}
}

//go:nosplit
func exitsyscall() {
	mp := rtCurrentM()
	if mp == nil {
		return
	}
	for {
		if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
			rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateGo))
			if rtAtomicLoadSeq32(&gcSTWRequested) == 0 {
				mp.activePanic = nil
				mp.cbUnwindRoot = nil
				return
			}
			gcSTWPark()
			mp.activePanic = nil
			mp.cbUnwindRoot = nil
			return
		}
		seq := rtAtomicLoad32(&gcSTWSeq)
		if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
			osFutexWait(&gcSTWSeq, seq, 1_000_000)
		}
	}
}

// --- Low-level //go:nosplit raw-function-pointer & resume trampolines ---

//go:nosplit
func rtResumeCodePtr(fn func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32) uintptr {
	mp := rtCurrentM()
	mp.scratchResumeFn = fn
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchResumeFn))
	mp.scratchResumeFn = nil
	if fv == nil {
		return 0
	}
	return *(*uintptr)(fv)
}

//go:nosplit
func rtCallRawFn0(fnAddr unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	mp := rtCurrentM()
	mp.scratchFV = uintptr(fnAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	f := *(*func())(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f()
}

//go:nosplit
func rtCallRawFn1(fnAddr, arg unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	mp := rtCurrentM()
	mp.scratchFV = uintptr(fnAddr)
	mp.scratchPtr = unsafe.Pointer(&mp.scratchFV)
	f := *(*func(unsafe.Pointer))(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f(arg)
}

//go:nosplit
func rtCallFuncVal0(fvPtr unsafe.Pointer) {
	if fvPtr == nil {
		return
	}
	mp := rtCurrentM()
	mp.scratchPtr = fvPtr
	f := *(*func())(unsafe.Pointer(&mp.scratchPtr))
	mp.scratchPtr = nil
	f()
}

//go:noinline
//go:nosplit
func rtResolveResumeFV(resumePC uintptr, tls unsafe.Pointer) unsafe.Pointer {
	var mp *mState
	if tls != nil {
		mp = (*tlsState)(tls).m
	}
	if mp == nil {
		mp = rtCurrentM()
	}
	mp.scratchFV = resumePC
	return unsafe.Pointer(&mp.scratchFV)
}

//go:nosplit
func rtCallResume(resumePC uintptr, tls, frame, retOut unsafe.Pointer) int32 {
	if resumePC == 0 {
		return coroDone
	}
	var fvp unsafe.Pointer
	if frame != nil && (*coroFrameHeader)(frame).resume == resumePC {
		fvp = unsafe.Pointer(&(*coroFrameHeader)(frame).resume)
	} else {
		fvp = rtResolveResumeFV(resumePC, tls)
	}
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&fvp))
	return f(tls, frame, retOut)
}

//go:nosplit
func rtCallCoroFn(fn func(*coro), c *coro) {
	if fn != nil {
		fn(c)
	}
}

// --- Coroutine Suspend / Park / Ready / Spawn ---

//go:nosplit
func coroSuspend(state int32, frame unsafe.Pointer) {
	t := (*tlsState)(tlsPtr())
	if frame != nil {
		(*coroFrameHeader)(frame).state = state
		t.suspFrame = frame
	}
}

//go:nosplit
func rtPublishLeafFrame(frame unsafe.Pointer, resumePC uintptr) {
	hdr := (*coroFrameHeader)(frame)
	hdr.child, hdr.resume, hdr.state, hdr.flags = nil, resumePC, 1, cframeFlagCFrame|cframeFlagLeaf
	rtCurTLS().suspFrame = frame
}

//go:nosplit
func rtFreeCoroChain(frame unsafe.Pointer) {
	for frame != nil {
		hdr := (*coroFrameHeader)(frame)
		child := hdr.child
		hdr.child = nil
		coroFreeFrame(frame)
		frame = child
	}
}

//go:nosplit
func gopark(reason uint8) { goparkOnG(rtCurrentG(), reason) }

//go:nosplit
func goparkOnG(gp *g, reason uint8) {
	if gp == nil {
		return
	}
	gp.waitReason, gp.parked = reason, true
	if rtMultiM == 0 {
		gp.status, gp.parkState = gWaiting, gParkParking
		return
	}
	rtAtomicStoreSeq32(&gp.parkState, gParkParking)
}

//go:nosplit
func goready(gp *g) { goreadyMode(gp, true) }

//go:nosplit
func goreadyTail(gp *g) { goreadyMode(gp, false) }

//go:nosplit
func goreadyMode(gp *g, next bool) {
	if gp == nil {
		return
	}
	if gp.isMain {
		if rtMultiM != 0 {
			rtWakeMainM()
		}
		return
	}
	if rtMultiM == 0 {
		if gp.status == gDead || gp.status == gRunnable || gp.status == gRunning {
			return
		}
		gp.parked, gp.parkState, gp.waitReason, gp.status = false, gParkNone, waitReasonZero, gRunnable
		pRunqPut((*pState)(gMainM.p), gp, next)
		rtPreemptWakeSysmon()
		return
	}
	for {
		st := rtAtomicLoad32(&gp.parkState)
		if st == gParkParking {
			if rtAtomicCas32(&gp.parkState, gParkParking, gParkWoken) {
				return
			}
			continue
		}
		if st == gParkWaiting {
			if rtAtomicCas32(&gp.parkState, gParkWaiting, gParkNone) {
				gp.parked, gp.waitReason, gp.status = false, waitReasonZero, gRunnable
				pp := (*pState)(rtCurrentM().p)
				if pp == nil {
					globRunqPush(gp)
					rtPreemptWakeSysmon()
					rtWakeP()
					return
				}
				directHandoff := pRunqPut(pp, gp, next)
				rtPreemptWakeSysmon()
				if directHandoff && pp.directHandoffs >= 1 &&
					rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 &&
					(rtAtomicLoadSeq32(&rtWatchdogArmed) != 0 || rtAtomicLoadSeq32(&rtSpinningMs) > 0) {
					return
				}
				rtWakeP()
				return
			}
			continue
		}
		return
	}
}

//go:nosplit
func rtMaybeStepNewG(gp *g) {
	rtPreemptEnsureStarted()
	mp := rtCurrentM()
	if rtMultiM != 0 {
		if mp != nil {
			if pp := (*pState)(mp.p); pp != nil && pp.directHandoffs != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
		}
		runqPut(gp, true)
		rtPreemptWakeSysmon()
		rtWakeP()
		return
	}
	if gcInProgress != 0 || mp == nil || mp.inlineSpawnDepth >= rtMaxInlineSpawnDepth {
		runqPut(gp, true)
		rtPreemptWakeSysmon()
		return
	}
	mp.inlineSpawnDepth++
	rtStepG(gp)
	mp.inlineSpawnDepth--
}

//go:nosplit
func rtIncNumG() {
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtNumG+1)
		rtGoroutinesCreated++
	} else {
		rtAtomicXadd64(&rtNumG, 1)
		rtAtomicXadd64(&rtGoroutinesCreated, 1)
	}
}

// newproc spawns a raw function pointer goroutine.
//
//go:nosplit
func newproc(fn, args unsafe.Pointer) {
	if fn == nil {
		return
	}
	_ = rtCurrentG()
	rtEnableMultiM()
	gp := rtAllocG()
	gp.fn, gp.arg, gp.hasArg, gp.isFuncVal, gp.status = fn, args, args != nil, false, gRunnable
	rtIncNumG()
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnNewG(gp)
	}
	rtMaybeStepNewG(gp)
}

//go:nosplit
func newprocFunc(f func()) {
	if f == nil {
		return
	}
	_ = rtCurrentG()
	rtEnableMultiM()
	mp := rtCurrentM()
	mp.scratchFn0 = f
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchFn0))
	mp.scratchFn0 = nil
	gp := rtAllocG()
	gp.fn, gp.isFuncVal, gp.status = fnPtr, true, gRunnable
	rtIncNumG()
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnNewG(gp)
	}
	rtMaybeStepNewG(gp)
}

//go:nosplit
func rtFinishG(gp *g) {
	if gp == nil || gp.isMain {
		return
	}
	if rtMultiM == 0 {
		rtAtomicStore64(&rtNumG, rtNumG-1)
	} else {
		rtAtomicXadd64(&rtNumG, -1)
	}
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnExitG(gp)
	}
	rtFreeG(gp)
}
