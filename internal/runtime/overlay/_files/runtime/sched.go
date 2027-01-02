//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Pure-Go per-thread TLS, GC shadow stack, closure context, goroutine pool,
// and M:N stackless coroutine scheduler matching runtime.tlsState and coro/lower ABI.

type shadowFrame struct {
	prev    *shadowFrame
	nslots  uint32
	nranges uint32
}

const (
	mCStateGo             int32 = 0 // Running Go code with an attached P (must park on STW)
	mCStateInC            int32 = 1 // Inside blocking C/syscall; P owned unless retaken
	mCStateDetachedSTW    int32 = 2 // Detached by STW while in C or idle
	mCStateIdle           int32 = 3 // Parked in scheduler idle wait or waiting for P (STW-safe)
	mCStateSTWParked      int32 = 4 // Parked at cooperative STW barrier
	mCStateDetachedSysmon int32 = 5 // P retaken by sysmon or detached by entersyscallblock
	mCStateDetachedBoth   int32 = 6 // P detached by sysmon/entersyscallblock and confirmed by STW
)

// mState holds per-OS-thread runtime state (cState MUST remain at offset 0).
type mState struct {
	_                                                           rtNotInHeap
	cState                                                      int32
	id                                                          int32
	isMain                                                      bool
	spinning                                                    bool
	activeLoop                                                  bool
	inWorkerLoop                                                bool
	cSlow                                                       uint32
	ehCallDepth                                                 uint32
	lockedThread, locks                                         int32
	forkDepth, forkHeapLocked, exitAfterG                       uint32
	preemptStepDepth                                            int32
	ehFreeExCnt                                                 uint32
	tls                                                         *tlsState
	p, oldP                                                     unsafe.Pointer // *pState (atomic / affinity hint)
	allNext                                                     *mState
	parkFutex, schedPollTicks, syscallTick, sysmonSyscallTick   uint32
	retakePending, inSyscallDetached                            uint32
	sysmonInCSince                                              int64
	preemptRunSeq, preemptState, preemptInStepG, preemptLastSeq uint32
	preemptSinceNs                                              int64
	randState, goidCache, goidCacheEnd                          uint64

	// Per-M lock-free GC TLAB bins (SoA: [0]=cur, [1]=end), mcache spans, batched counters, and MemProfile cursor.
	tlab            [2][48]unsafe.Pointer
	mcache          [48]unsafe.Pointer
	tlabCharged     uint64
	localLiveBytes  uint64
	localTotalAlloc uint64
	localAllocs     uint64
	mprofNextSample int64
	mprofRate       int
	stackLo         uintptr
	stackHi         uintptr
	tlabSeq         uint32
	poolPinP        int32
	poolPinDepth    uint32
	workHandAck     uint32 // per-round worker handoff ack latch (fills 4B padding before cframeCache)

	// Per-M lock-free object caches (capped at 64 entries per cframe bucket).
	cframeCache    [8]unsafe.Pointer
	cframeCacheCnt [8]uint32
	cframeAllocs   uint64
	cframeFrees    uint64
	cframeReuses   uint64
	sudogCache     unsafe.Pointer // *sudog
	sudogCacheCnt  uint16
	registered     bool
	tlsGate        uint32

	// Per-M scratch slots (zero heap allocation, zero cross-thread races).
	scratchFV               uintptr
	scratchPtr              unsafe.Pointer
	scratchFn0              func()
	scratchResumeFn         func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32
	scratchResumeStatus     int32
	scratchResumeIsRoot     bool
	scratchDirectNoRetFrame unsafe.Pointer
	schedResumeFP           uintptr
	scratchEv               [2][4]uint64
	scratchOut              [2][4]uint64

	// O(1) activeFrame completion-latch return buffer (64B, 8B-aligned) and
	// paused non-root exception anchor (both scanned by STW GC in gcScanOneM).
	completedRetSize uintptr
	coroRetBuf       [8]uint64
	pendingUnwindEx  unsafe.Pointer

	// Published EH active-panic, Return-Flag unwind, auxiliary save/freelist, C-callback, and timer roots scanned by STW GC.
	ehPanic, ehSlot, activePanic, ehUnwind, ehAux unsafe.Pointer
	cbUnwindRoot, mainWaitRoot, firingTimer       unsafe.Pointer

	// External thread, GC WB/mark, STW FP, EH wrap, P-waiter links, and Linux vDSO state.
	extNode      unsafe.Pointer
	cbStack      unsafe.Pointer
	wbBuf        unsafe.Pointer
	gcWorkBuf    unsafe.Pointer
	gcAssistDebt int64
	stwFP        uintptr
	ehWrap       struct {
		inline             [1]uintptr
		overflow           uintptr
		n, cap, base, _pad uint32
	}
	pWaitPrev       uintptr
	pWaitNext       uintptr
	vgetrandomState uintptr
}

const _ uintptr = 0 - unsafe.Offsetof(mState{}.cState)

// tlsState matches internal/runtime/gc.TLSLayoutForTarget (single 64-byte cache
// line on 64-bit targets, 36 bytes on 32-bit), pinned in LLVM swiftself
// (ARM64 x20, AMD64 r13) across Go and runtime functions:
//
//	gcFrame @0, suspFrame @ws, m @2*ws, curG @3*ws, closureCtx @4*ws,
//	p @5*ws, mcache @6*ws, preemptFlag @7*ws, ehPending @7*ws+4.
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

//llgointernal:tls
var gTLS tlsState

var gMainM mState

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
	cframeFlagHasDefer    uint32  = 1 << 1
	cframeFlagCursorOK    uint32  = 1 << 2
	cframeFlagLeaf        uint32  = 1 << 3
	cframeFlagLeafAux     uint32  = 1 << 4 // chanrecvGo: hasOk; netpoll: mode == 'w'
	cframeLeafSizeShift           = 5
	cframeLeafSizeMask    uint32  = 0x7F << cframeLeafSizeShift // 0..127 B inline elemSize (when cframeFlagLeaf!=0)
	cframeFlagDeferUnwind uint32  = 1 << 12                     // $deferUnwind / .$deferChain frame
	cframeFlagHasDStack   uint32  = 1 << 13                     // user frame owns dstack frame at word offset bits 5..11
	cframeRetSizeShift            = 16
	cframeRetSizeMask     uint32  = 0xFFFF << cframeRetSizeShift
	cframeRetBufBytes     uintptr = 64

	gIdle     uint8 = 0
	gRunnable uint8 = 1
	gRunning  uint8 = 2
	gWaiting  uint8 = 3
	gDead     uint8 = 4

	// Explicit goroutine execution mode (atomic g.execKind @64 on 64-bit / @36 on 32-bit).
	// Matches debugabi layout v4 exec_kind (0=direct, 1=stackless, 2=stackful).
	gExecDirectThread uint32 = 0
	gExecStackless    uint32 = 1
	gExecStackful     uint32 = 2

	// Immutable goroutine role (g.role @92 on 64-bit / @64 on 32-bit).
	// Matches debugabi layout v4 role (normal=0, main=1, foreign_ext=2).
	gRoleNormal     uint8 = 0
	gRoleMain       uint8 = 1
	gRoleForeignExt uint8 = 2

	gParkNone    uint32 = 0
	gParkParking uint32 = 1
	gParkWaiting uint32 = 2
	gParkWoken   uint32 = 3

	// Non-atomic owner-only g.flags bits (atomic state stays in uint32 slots).
	gFlagParked          uint32 = 1 << 0
	gFlagGoexitPending   uint32 = 1 << 1
	gFlagGoexitForceKill uint32 = 1 << 2
	gFlagStarted         uint32 = 1 << 3
	gFlagHasArg          uint32 = 1 << 4
	gFlagInlineSudog     uint32 = 1 << 5
	gFlagInlineLeaf      uint32 = 1 << 6
	gFlagInlineSema      uint32 = 1 << 7
	gFlagHasCachedSelect uint32 = 1 << 8
	gFlagCachedSelectUse uint32 = 1 << 9
	gFlagNeedWorkerM     uint32 = 1 << 10
	gFlagInlineNotify    uint32 = 1 << 11
	// gFlagVendorProxy marks a goroutine that owns a stackful vendor task
	// (vendortask.Run). Nested synchronous C->Go callback steps may only run
	// marked proxy goroutines: their C work switches to the vendor stack, so
	// the outer machine stack does not grow with each lwIP/OSAL wait.
	gFlagVendorProxy   uint32 = 1 << 12
	gFlagResetSlowMask uint32 = gFlagHasArg | gFlagInlineSudog | gFlagInlineLeaf | gFlagInlineSema | gFlagInlineNotify | gFlagHasCachedSelect | gFlagCachedSelectUse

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
	rtRunnextQuantumNs    = int64(5_000_000) // 5ms runnext time-slice inheritance when FIFO runq is non-empty
	rtMaxInlineSpawnDepth = 8
	pGFreeCap             = 64
	pGFreeChunk           = 32
	rtSchedFreeGCap       = 256
	rtSchedFreeGGCKeep    = 64
	rtPFreeGGCKeep        = 32
	goidBatchSize         = 64
	cbSavedActiveBit      = int32(1 << 8)
	inlineLeafBufSize     = 24
)

// gCoroState holds the hot stackless coroutine frame-chain cursor on runtime.g.
// Embedded immediately after gcFrame (+8 on 64-bit, +4 on 32-bit) so rootFrame,
// activeFrame, and every subsequent g field preserve debugabi layout v4 and
// cache-line 0 locality bit-for-bit.
type gCoroState struct {
	rootFrame   unsafe.Pointer
	activeFrame unsafe.Pointer
}

// gInlineLeaf embeds a 16B cframeHeader, 32B leaf frame header, and 24B
// payload buffer (scalars, pointers, strings, interfaces, slices, time.Time)
// for zero-alloc stackless blocking leaves. Kept in the cold parking region of
// g (+152 on 64-bit, +100 on 32-bit) to preserve sizeof(g)=232B, 0B padding,
// debugabi layout v4 offsets, and cache-line 0-1 locality of hot fields.
type gInlineLeaf struct {
	cframeRaw [2]uint64
	frame     leafChanSendFrame
	buf       [3]uint64
}

// g represents a goroutine (232B 64-bit, 164B 32-bit, 0B padding, 256B GC class).
// Stackless-specific state is isolated into g.coro (frame-chain cursor) and
// g.inlineLeaf (cold inline leaf frame); atomic fields sit in isolated uint32
// slots; role is immutable; inlineWait overlaps sudog, semaWaiter, and pre-start
// arg; fn doubles as cachedSelect; timer caches the lazily allocated per-g
// rtTimer for zero-alloc time.Sleep.
type g struct {
	gcFrame      *shadowFrame
	coro         gCoroState
	m            *mState
	goid         uint64
	fn           unsafe.Pointer
	schedNext    *g
	profLabels   unsafe.Pointer
	execKind     uint32 // atomic gExecStackless / gExecDirectThread / gExecStackful
	parkState    uint32
	lockedParked uint32
	mParkFutex   uint32
	flags        uint32
	allGIdx      uint32 // 1-based slot index in rtAllG (0 = untracked)
	lockedCount  uint16
	status       uint8
	waitReason   uint8
	role         uint8 // immutable gRoleNormal / gRoleMain / gRoleForeignExt
	isFuncVal    bool
	isCoro       bool
	panicOnFault bool
	inlineWait   sudog
	inlineLeaf   gInlineLeaf
	timer        *rtTimer
}

// Compile-time ABI checks: g.gcFrame @0, g.coro.rootFrame @ws, g.coro.activeFrame @2*ws.
const (
	_ uintptr = 0 - unsafe.Offsetof(g{}.gcFrame)
	_ uintptr = unsafe.Sizeof(unsafe.Pointer(nil)) - unsafe.Offsetof(g{}.coro)
	_ uintptr = 0 - unsafe.Offsetof(gCoroState{}.rootFrame)
	_ uintptr = unsafe.Sizeof(unsafe.Pointer(nil)) - unsafe.Offsetof(gCoroState{}.activeFrame)
)

// rtGAlloc appends creator and pull-coro metadata strictly inside the unused
// tail of g's GC size class (256B on 64-bit; 180B <= 192B on 32-bit),
// preserving sizeof(g) and debugabi layout v4 with zero extra allocation cost.
type rtGAlloc struct {
	base        g
	creatorPC   uintptr
	creatorGoid uint64
	coroOwner   *coro
}

//go:nosplit
func (gp *g) hasFlag(bit uint32) bool { return (gp.flags & bit) != 0 }

//go:nosplit
func (gp *g) setFlag(bit uint32) { gp.flags |= bit }

//go:nosplit
func (gp *g) clearFlag(bit uint32) { gp.flags &^= bit }

//go:nosplit
func (gp *g) usesDirectPark() bool {
	return gp.lockedCount > 0 || (gp.role != gRoleNormal && rtAtomicLoadRelaxed32(&gp.execKind) != gExecStackless)
}

type schedState struct {
	mainG      g
	mainInited bool
	globHead   *g
	globTail   *g
	globLen    uint32
	freeG      *g
	freeGCnt   uint32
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
func tlsPtr() unsafe.Pointer { return unsafe.Pointer(&gTLS) }

//go:nosplit
func rtCurTLS() *tlsState { return &gTLS }

//go:noinline
//go:nosplit
func rtCurrentMSlow() *mState {
	if rtAtomicLoad32(&rtMainInited) == 0 {
		rtInitMainThread()
		return gTLS.m
	}
	return nil
}

//go:nosplit
//go:norace
func rtCurrentM() *mState {
	if mp := gTLS.m; mp != nil {
		return mp
	}
	return rtCurrentMSlow()
}

//go:nosplit
func rtCurrentG() *g {
	t := rtCurTLS()
	gp := rtResolveCurrentG(t, t.m)
	if t.curG == nil && gp != nil {
		t.curG = unsafe.Pointer(gp)
	}
	return gp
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

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWriteBarrier(dst, val unsafe.Pointer) {
	if rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseMark || uintptr(dst) < rtFaultMinNonNilAddr {
		return
	}
	oldVal := *(*unsafe.Pointer)(dst)
	if rtAtomicLoadRelaxed32(&gcConcMarkingFlag) != 0 {
		gcWBBufferPair(oldVal, val)
		return
	}
	if oldVal != nil {
		gcShade(oldVal)
	}
	if val != nil {
		gcShade(val)
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func gcWriteBarrierRange(dst unsafe.Pointer, size uintptr) {
	if rtAtomicLoadRelaxed32(&gcPhase) != gcPhaseMark || uintptr(dst) < rtFaultMinNonNilAddr || size == 0 {
		return
	}
	gcShadeRangeWords(dst, size)
}

//go:noinline
//go:nosplit
//go:norace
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
//go:nowritebarrierrec
func setClosureCtx(fnVal unsafe.Pointer) { gTLS.closureCtx = fnVal }

//go:nosplit
func getClosureCtx() unsafe.Pointer { return gTLS.closureCtx }

//go:nosplit
//go:nowritebarrier
func entersyscall() {
	mp := gTLS.m
	if mp == nil {
		return
	}
	if rtAtomicLoadRelaxed32(&rtMultiM) == 0 {
		rtEnterSyscallEnableMultiMSlow()
	}
	if mp.ehPanic != nil {
		mp.activePanic = mp.ehPanic
	}
	rtAtomicStoreRelaxed32(&mp.syscallTick, rtAtomicLoadRelaxed32(&mp.syscallTick)+1)
	rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
	if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 && rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
		rtSysmonWake()
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrier
func exitsyscall() {
	mp := gTLS.m
	if mp == nil {
		return
	}
	if rtAtomicCas32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC), uint32(mCStateGo)) {
		if rtAtomicLoadSeq32(&mp.cSlow) != 0 ||
			(rtAtomicLoadSeq32(&gcSTWRequested) != 0 && unsafe.Pointer(mp) != rtAtomicLoadPtr(&gcCollectorM)) {
			exitsyscallSlow(mp)
			return
		}
		if mp.activePanic != nil {
			mp.activePanic = nil
		}
		if mp.cbUnwindRoot != nil {
			mp.cbUnwindRoot = nil
		}
		return
	}
	exitsyscallSlow(mp)
}

// --- Coroutine Suspend / Park / Ready / Spawn ---

//go:nosplit
func coroSuspend(state int32, frame unsafe.Pointer) {
	if frame != nil {
		(*coroFrameHeader)(frame).state = state
		gTLS.suspFrame = frame
	}
}

//go:nosplit
func rtPublishLeafFrame(frame unsafe.Pointer, resumePC uintptr) {
	hdr := (*coroFrameHeader)(frame)
	hdr.child, hdr.resume, hdr.state, hdr.flags = nil, resumePC, 1, cframeFlagCFrame|cframeFlagLeaf
	gTLS.suspFrame = frame
}

//go:nosplit
//go:nowritebarrierrec
func rtFreeCoroChain(frame unsafe.Pointer) {
	for frame != nil {
		hdr := (*coroFrameHeader)(frame)
		child := hdr.child
		hdr.child = nil
		ehFreePanicDeferWrapIf(frame, hdr.resume)
		rtFreeRecoverWrapIf(frame, hdr.resume)
		rtUnwindCoroFrameDStackIf(frame, hdr.flags)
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
	gp.waitReason = reason
	gp.setFlag(gFlagParked)
	if rtMultiM == 0 {
		gp.status, gp.parkState = gWaiting, gParkParking
		return
	}
	rtAtomicStoreSeq32(&gp.parkState, gParkParking)
}

// rtWakeDirectParkedG wakes a goroutine parked synchronously on its owning
// OS thread's gp.mParkFutex (LockOSThread, external C thread, stack-pinned
// mainG, or Go->C->Go callback on a Go thread). Publishes mParkFutex BEFORE
// rtLockedWorkerWake + rtLockedMs check to preserve full Dekker ordering even
// on done==nil netpoll/signal/trace waits.
//
//go:noinline
//go:nosplit
func rtWakeDirectParkedG(gp *g) {
	wakeSeq := uint32(rtAtomicXadd32(&gp.mParkFutex, 1))
	rtAtomicFence()
	wokeLocked := rtLockedWorkerWake(gp, wakeSeq)
	// Publishing the wake lets gp resume and unlock its OS thread. Consult
	// only atomic park state here. Go Ms register in rtLockedMs before
	// sleeping. Direct foreign threads can also sleep without a poll ticket.
	if wokeLocked || rtAtomicLoadSeq32(&rtLockedMs) > 0 || rtAtomicLoadSeq64(&rtExtWaiters) != 0 ||
		rtAtomicLoadRelaxed32(&gp.execKind) != gExecStackless {
		if rtSchedStatsOn {
			rtSchedStatIncFutexWake()
		}
		osFutexWake(&gp.mParkFutex, 1)
	}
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
	if gp.usesDirectPark() {
		if rtMultiM != 0 {
			rtWakeDirectParkedG(gp)
		}
		return
	}
	if rtMultiM == 0 {
		if gp.isCoro {
			rtGoreadyCoroSingleM(gp, next)
			return
		}
		if gp.parkState == gParkNone {
			return
		}
		if gp.hasFlag(gFlagNeedWorkerM) {
			gp.clearFlag(gFlagNeedWorkerM)
			rtAtomicXadd32(&rtNeedWorkerMs, -1)
		}
		gp.clearFlag(gFlagParked)
		gp.parkState, gp.waitReason, gp.status = gParkNone, waitReasonZero, gRunnable
		pRunqPut((*pState)(gMainM.p), gp, next)
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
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
				if gp.isCoro {
					rtGoreadyCoro(gp, next)
					return
				}
				if gp.hasFlag(gFlagNeedWorkerM) {
					gp.clearFlag(gFlagNeedWorkerM)
					rtAtomicXadd32(&rtNeedWorkerMs, -1)
				}
				gp.clearFlag(gFlagParked)
				gp.waitReason, gp.status = waitReasonZero, gRunnable
				t := &gTLS
				pp := (*pState)(t.p)
				if pp == nil {
					globRunqPush(gp)
					rtWakeP()
					return
				}
				directHandoff := pRunqPut(pp, gp, next)
				if directHandoff && rtAtomicLoadRelaxed32(&pp.directHandoffs) >= 1 &&
					rtAtomicLoadRelaxed32(&rtSched.globLen) == 0 &&
					(rtAtomicLoadSeq32(&rtWatchdogArmed) != 0 || rtAtomicLoadSeq32(&rtSpinningMs) > 0) {
					return
				}
				rtWakeP()
				return
			}
			continue
		}
		// Cold path (st == gParkNone): gp (including a coro producer inside a
		// Go->C->Go callback) may be direct-parked on its OS thread.
		rtWakeDirectParkedG(gp)
		return
	}
}

// rtMaybeStepNewGOnMP enqueues a newly spawned goroutine onto the current P's
// runnext slot without executing it synchronously on the caller's stack.
// Stepping a child inline inside newproc traps the spawning goroutine underneath
// any blocking syscall, mutex wait, or non-suspending loop executed by the child
// (e.g. StartCPUProfile -> go profileWriter -> rtPprofReadProfile on GOMAXPROCS=1).
//
//go:nosplit
func rtMaybeStepNewGOnMP(mp *mState, pp *pState, gp *g) {
	_ = mp
	rtSysmonEnsureStarted()
	if rtMultiM != 0 {
		if pp != nil {
			if rtAtomicLoadRelaxed32(&pp.directHandoffs) != 0 {
				rtAtomicStore32(&pp.directHandoffs, 0)
			}
			pRunqPut(pp, gp, true)
		} else {
			globRunqPush(gp)
		}
		rtWakeP()
		return
	}
	if pp != nil {
		pRunqPut(pp, gp, true)
	} else {
		runqPut(gp, true)
	}
	rtAtomicFence()
	if rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
		rtSysmonWake()
	}
}

// newproc spawns a raw function pointer goroutine.
//
//go:noinline
//go:nosplit
func newproc(fn, args unsafe.Pointer) {
	if fn == nil {
		return
	}
	creatorPC := rtCaptureCreatorPC()
	t := &gTLS
	if t.curG == nil {
		_ = rtCurrentG()
	}
	var parentGoid uint64
	if cur := (*g)(t.curG); cur != nil {
		parentGoid = cur.goid
	}
	mp := t.m
	rtEnableMultiMDirect()
	pp := (*pState)(t.p)
	gp := rtAllocGOnMP(mp, pp)
	rtSetGCreator(gp, creatorPC, parentGoid)
	gp.fn, gp.status = fn, gRunnable
	if args != nil {
		gp.inlineWait.elem = args
		gp.setFlag(gFlagHasArg)
	}
	rtIncNumGOnP(pp)
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnNewG(gp)
	}
	rtMaybeStepNewGOnMP(mp, pp, gp)
}

//go:noinline
//go:nosplit
func newprocFunc(f func()) {
	if f == nil {
		return
	}
	creatorPC := rtCaptureCreatorPC()
	t := &gTLS
	if t.curG == nil {
		_ = rtCurrentG()
	}
	var parentGoid uint64
	if cur := (*g)(t.curG); cur != nil {
		parentGoid = cur.goid
	}
	mp := t.m
	rtEnableMultiMDirect()
	mp.scratchFn0 = f
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&mp.scratchFn0))
	mp.scratchFn0 = nil
	pp := (*pState)(t.p)
	gp := rtAllocGOnMP(mp, pp)
	rtSetGCreator(gp, creatorPC, parentGoid)
	gp.fn, gp.isFuncVal, gp.status = fnPtr, true, gRunnable
	rtIncNumGOnP(pp)
	if rtAtomicLoadRelaxed32(&rtSynctestActive) != 0 {
		rtSynctestOnNewG(gp)
	}
	rtMaybeStepNewGOnMP(mp, pp, gp)
}
