//go:build llgo

package runtime

import "unsafe"

// Pure-Go TLS, GC shadow stack, closure context, and cooperative stackless
// coroutine scheduler matching the exact runtime.tlsState hot prefix and
// 2-symbol coroutine frame ABI lowered by Stage 5 (internal/coro) and
// Stage 6 (internal/lower).

type shadowFrame struct {
	prev    *shadowFrame
	nslots  uint32
	nranges uint32
}

type mState struct {
	cState int32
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
var gTLSM mState

var gMainM mState
var gTLS tlsState

func init() {
	gTLS.m = &gMainM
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

	gIdle     uint32 = 0
	gRunnable uint32 = 1
	gRunning  uint32 = 2
	gWaiting  uint32 = 3
	gDead     uint32 = 4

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
)

// g represents a stackless goroutine scheduled by the pure-Go runtime.
type g struct {
	gcFrame         *shadowFrame
	rootFrame       unsafe.Pointer
	m               *mState
	goid            uint64
	status          uint32
	waitReason      uint8
	parked          bool
	goexitPending   bool
	goexitForceKill bool
	isMain          bool
	isCoro          bool
	started         bool
	hasArg          bool
	isFuncVal       bool
	fn              unsafe.Pointer
	arg             unsafe.Pointer
	schedNext       *g
	allNext         *g
	param           unsafe.Pointer
	pollErr         int32
	coroArg         *coro
	profLabels      unsafe.Pointer
}

type schedState struct {
	mainG         g
	mainInited    bool
	activeLoop    bool
	runnext       *g
	runnextStreak int
	runqHead      *g
	runqTail      *g
	runqLen       int
	freeG         *g
	allG          *g
	nextGoid      uint64
}

var (
	rtSched            schedState
	rtMaxProcs         int = 1
	rtNumG             int = 1
	rtLockedThread     int
	rtInlineSpawnDepth int
)

//go:nosplit
func tlsPtr() unsafe.Pointer {
	if gTLS.m == nil {
		gTLS.m = &gMainM
	}
	return unsafe.Pointer(&gTLS)
}

//go:nosplit
func rtCurrentG() *g {
	t := (*tlsState)(tlsPtr())
	if t.curG == nil {
		if !rtSched.mainInited {
			rtSched.mainInited = true
			rtSched.nextGoid = 2
			rtSched.mainG.goid = 1
			rtSched.mainG.status = gRunning
			rtSched.mainG.isMain = true
			rtSched.mainG.m = t.m
		}
		t.curG = unsafe.Pointer(&rtSched.mainG)
	}
	return (*g)(t.curG)
}

//go:nosplit
func rtCanSuspend() bool {
	if !rtSched.activeLoop {
		return false
	}
	gp := rtCurrentG()
	return gp != nil && (!gp.isMain || gp.isCoro)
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
func gcWriteBarrier(tls, dst, val unsafe.Pointer) {
	_ = tls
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
func gcWriteBarrierRange(tls, dst unsafe.Pointer, size uintptr) {
	_ = tls
	if gcPhase != gcPhaseMark || dst == nil || size == 0 {
		return
	}
	gcShadeRangeWords(dst, size)
}

//go:noinline
//go:nosplit
func keepAlive(p unsafe.Pointer) { _ = p }

//go:nosplit
func makeClosure(fnAddr unsafe.Pointer, envSize uintptr) unsafe.Pointer {
	ptrSize := unsafe.Sizeof(uintptr(0))
	if envSize < ptrSize {
		envSize = ptrSize
	}
	p := rtAllocZeroed(envSize)
	*(*unsafe.Pointer)(p) = fnAddr
	return p
}

//go:nosplit
func setClosureCtx(fnVal unsafe.Pointer) {
	gTLS.closureCtx = fnVal
}

//go:nosplit
func getClosureCtx() unsafe.Pointer {
	return gTLS.closureCtx
}

//go:nosplit
func entersyscall() {
	if gTLS.m == nil {
		gTLS.m = &gMainM
	}
	gTLS.m.cState = 1
}

//go:nosplit
func exitsyscall(tls, m unsafe.Pointer) {
	_ = tls
	if m != nil {
		(*mState)(m).cState = 0
	}
}

// cgocallbackEnter is the pure-Go entry guard for C-to-Go //export functions
// and //llgo:cdecl / //llgo:stdcall callback trampolines. Marked //go:nosplit
// so AttachRuntimeInlineHooks never strips the lazy TLS initialization for
// foreign C threads (gTLS.m == nil). Returns the previous m.cState token so
// nested C->Go->C->Go callbacks restore the exact caller state.
//
//go:nosplit
func cgocallbackEnter() int32 {
	if gTLS.m == nil {
		gTLS.m = &gMainM
	}
	m := gTLS.m
	prev := m.cState
	if prev != 0 {
		if prev == 1 {
			m.cState = 0
		} else {
			exitsyscall(unsafe.Pointer(&gTLS), unsafe.Pointer(m))
		}
	}
	return prev
}

// cgocallbackExit restores CStateInC on normal return from a C-to-Go callback
// when the saved token indicates the thread entered from C.
//
//go:nosplit
func cgocallbackExit(saved int32) {
	if saved != 0 {
		if gTLS.m == nil {
			gTLS.m = &gMainM
		}
		gTLS.m.cState = 1
	}
}

// cgocallbackUnwind clears any pending suspend frame and restores CStateInC on
// exceptional panic/Goexit unwind out of a C-to-Go callback before OpResume.
//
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

//go:nosplit
func preemptCheck() {}

// --- Low-level //go:nosplit raw-function-pointer & resume trampolines ---

// Static zero-allocation scratch slots used exclusively across 2-3 inline
// instructions (never live across any call or safepoint) to reinterpret raw
// function addresses without heap-allocating inside //go:nosplit runtime paths.
var (
	rtScratchFV       rtFuncVal
	rtScratchPtr      unsafe.Pointer
	rtScratchFn0      func()
	rtScratchResumeFn func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32
)

//go:nosplit
func rtResumeCodePtr(fn func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32) uintptr {
	rtScratchResumeFn = fn
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&rtScratchResumeFn))
	rtScratchResumeFn = nil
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
	rtScratchFV.fn = uintptr(fnAddr)
	rtScratchPtr = unsafe.Pointer(&rtScratchFV)
	f := *(*func())(unsafe.Pointer(&rtScratchPtr))
	rtScratchPtr = nil
	f()
}

//go:nosplit
func rtCallRawFn1(fnAddr, arg unsafe.Pointer) {
	if fnAddr == nil {
		return
	}
	rtScratchFV.fn = uintptr(fnAddr)
	rtScratchPtr = unsafe.Pointer(&rtScratchFV)
	f := *(*func(unsafe.Pointer))(unsafe.Pointer(&rtScratchPtr))
	rtScratchPtr = nil
	f(arg)
}

//go:nosplit
func rtCallFuncVal0(fvPtr unsafe.Pointer) {
	if fvPtr == nil {
		return
	}
	rtScratchPtr = fvPtr
	f := *(*func())(unsafe.Pointer(&rtScratchPtr))
	rtScratchPtr = nil
	f()
}

//go:nosplit
func rtCallResume(resumePC uintptr, tls, frame, retOut unsafe.Pointer) int32 {
	if resumePC == 0 {
		return coroDone
	}
	rtScratchFV.fn = resumePC
	rtScratchPtr = unsafe.Pointer(&rtScratchFV)
	f := *(*func(unsafe.Pointer, unsafe.Pointer, unsafe.Pointer) int32)(unsafe.Pointer(&rtScratchPtr))
	rtScratchPtr = nil
	return f(tls, frame, retOut)
}

//go:nosplit
func rtCallCoroFn(fn func(*coro), c *coro) {
	if fn != nil {
		fn(c)
	}
}

// --- Runqueue & Goroutine Pool ---

//go:nosplit
func rtAllocG() *g {
	if rtSched.nextGoid == 0 {
		rtSched.nextGoid = 2
	}
	var gp *g
	if rtSched.freeG != nil {
		gp = rtSched.freeG
		rtSched.freeG = gp.schedNext
		allNext := gp.allNext
		memclrNoHeapPointers(unsafe.Pointer(gp), unsafe.Sizeof(g{}))
		gp.allNext = allNext
	} else {
		gp = (*g)(rtAllocZeroed(unsafe.Sizeof(g{})))
		gp.allNext = rtSched.allG
		rtSched.allG = gp
	}
	gp.goid = rtSched.nextGoid
	rtSched.nextGoid++
	return gp
}

//go:nosplit
func gcScanOneG(gp *g) {
	if gp == nil {
		return
	}
	if !gp.isMain {
		gcShade(unsafe.Pointer(gp))
	}
	if gp.status == gDead || gp.status == gIdle {
		return
	}
	if gp.gcFrame != nil && gp.gcFrame != gTLS.gcFrame {
		gcScanShadowStack(gp.gcFrame)
	}
	if gp.rootFrame != nil {
		gcScanCoroFrameChain(gp.rootFrame)
	}
	if gp.fn != nil {
		gcShade(gp.fn)
	}
	if gp.arg != nil {
		gcShade(gp.arg)
	}
	if gp.param != nil {
		gcShade(gp.param)
	}
	if gp.coroArg != nil {
		gcShade(unsafe.Pointer(gp.coroArg))
	}
	if gp.profLabels != nil {
		gcShade(gp.profLabels)
	}
}

// gcScanSchedRoots scans all scheduler-owned goroutines (runnable, parked,
// mainG, and pooled) and their exact shadow stacks / coroutine frame chains.
//
//go:nosplit
func gcScanSchedRoots() {
	if rtSched.mainInited {
		gcScanOneG(&rtSched.mainG)
	}
	for gp := rtSched.allG; gp != nil; gp = gp.allNext {
		gcScanOneG(gp)
	}
}

//go:nosplit
func rtFreeG(gp *g) {
	if gp == nil || gp.isMain {
		return
	}
	gp.status = gDead
	gp.rootFrame = nil
	gp.fn = nil
	gp.arg = nil
	gp.param = nil
	gp.coroArg = nil
	gp.profLabels = nil
	gp.schedNext = rtSched.freeG
	rtSched.freeG = gp
}

//go:nosplit
func runqPushTail(gp *g) {
	gp.schedNext = nil
	if rtSched.runqTail != nil {
		rtSched.runqTail.schedNext = gp
		rtSched.runqTail = gp
	} else {
		rtSched.runqHead = gp
		rtSched.runqTail = gp
	}
	rtSched.runqLen++
}

//go:nosplit
func runqPopHead() *g {
	gp := rtSched.runqHead
	if gp == nil {
		return nil
	}
	rtSched.runqHead = gp.schedNext
	if rtSched.runqHead == nil {
		rtSched.runqTail = nil
	}
	gp.schedNext = nil
	rtSched.runqLen--
	return gp
}

//go:nosplit
func runqPut(gp *g, next bool) {
	if gp == nil {
		return
	}
	if next {
		old := rtSched.runnext
		rtSched.runnext = gp
		if old != nil {
			runqPushTail(old)
		}
		return
	}
	runqPushTail(gp)
}

//go:nosplit
func runqGet() *g {
	if rtSched.runnext != nil && (rtSched.runqHead == nil || rtSched.runnextStreak < runnextStreakCap) {
		gp := rtSched.runnext
		rtSched.runnext = nil
		if rtSched.runqHead != nil {
			rtSched.runnextStreak++
		} else {
			rtSched.runnextStreak = 0
		}
		return gp
	}
	if gp := runqPopHead(); gp != nil {
		rtSched.runnextStreak = 0
		return gp
	}
	if rtSched.runnext != nil {
		gp := rtSched.runnext
		rtSched.runnext = nil
		rtSched.runnextStreak = 0
		return gp
	}
	return nil
}

//go:nosplit
func runqEmpty() bool {
	return rtSched.runnext == nil && rtSched.runqHead == nil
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
	hdr.child = nil
	hdr.resume = resumePC
	hdr.state = 1
	hdr.flags = cframeFlagCFrame
	t := (*tlsState)(tlsPtr())
	t.suspFrame = frame
	coroSuspend(1, frame)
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
func gopark(reason uint8) {
	gp := rtCurrentG()
	if gp == nil {
		return
	}
	gp.status = gWaiting
	gp.parked = true
	gp.waitReason = reason
}

//go:nosplit
func goready(gp *g) {
	goreadyMode(gp, true)
}

//go:nosplit
func goreadyTail(gp *g) {
	goreadyMode(gp, false)
}

//go:nosplit
func goreadyMode(gp *g, next bool) {
	if gp == nil || gp.status == gDead || gp.status == gRunnable || gp.status == gRunning {
		return
	}
	gp.parked = false
	gp.waitReason = waitReasonZero
	gp.status = gRunnable
	runqPut(gp, next)
}

// rtMaybeStepNewG gives a newly spawned goroutine an immediate cooperative step
// (bounded by rtMaxInlineSpawnDepth so recursive goroutine chains cannot blow
// the C stack). On a single-M cooperative scheduler this lets short workers
// such as `go cancel()` run before a caller enters an unyielding atomic poll
// loop (e.g. context.TestContextErrDoneRace), while blocking workers park on
// their first channel/mutex/timer operation and immediately return control.
//
//go:nosplit
func rtMaybeStepNewG(gp *g) {
	if gcInProgress != 0 || rtInlineSpawnDepth >= rtMaxInlineSpawnDepth {
		runqPut(gp, true)
		return
	}
	rtInlineSpawnDepth++
	rtStepG(gp)
	rtInlineSpawnDepth--
}

// newproc spawns a raw function pointer goroutine. Like newprocFunc, it uses
// bounded inline spawn stepping (rtMaybeStepNewG) consistently regardless of
// whether the caller is mainG or inside rtScheduleLoop so short workers (e.g.
// `go cancel()`) can make progress before an unyielding atomic poll loop.
//
//go:nosplit
func newproc(fn, args unsafe.Pointer) {
	if fn == nil {
		return
	}
	_ = rtCurrentG()
	gp := rtAllocG()
	gp.fn = fn
	gp.arg = args
	gp.hasArg = args != nil
	gp.isFuncVal = false
	gp.status = gRunnable
	rtNumG++
	rtMaybeStepNewG(gp)
}

//go:nosplit
func newprocFunc(f func()) {
	if f == nil {
		return
	}
	_ = rtCurrentG()
	rtScratchFn0 = f
	fnPtr := *(*unsafe.Pointer)(unsafe.Pointer(&rtScratchFn0))
	rtScratchFn0 = nil
	gp := rtAllocG()
	gp.fn = fnPtr
	gp.isFuncVal = true
	gp.status = gRunnable
	rtNumG++
	rtMaybeStepNewG(gp)
}

//go:nosplit
func rtFinishG(gp *g) {
	if gp == nil || gp.isMain {
		return
	}
	if rtNumG > 1 {
		rtNumG--
	}
	rtFreeG(gp)
}
