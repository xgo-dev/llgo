//go:build llgo && !freestanding

package runtime

import "unsafe"

// Synctest fake-clock bubble runtime for Go 1.25+ internal/synctest and
// testing/synctest.
//
// Zero-overhead fast guard: when rtSynctestActive == 0 / rtSynctestHooksOn == 0,
// normal goroutine, channel, select, timer, and sync paths take a single
// untaken branch. Unmanaged GC-weak association tables are prefixed with
// `gcSynctest` so the compiler's isGCTrackedGlobal excludes them from strong
// roots while gcSynctestSweep reclaims dead channels, timers, and WaitGroups on
// STW GC.

const (
	rtSynctestEpochNs int64 = 946684800 * 1_000_000_000 // 2000-01-01 00:00:00 UTC

	rtSynctestUnbubbled     = 0
	rtSynctestCurrentBubble = 1
	rtSynctestOtherBubble   = 2

	rtSynctestMaxFireCount = 32
)

type rtSynctestTimer struct {
	timerPtr unsafe.Pointer // *rtTimer (nil for time.Sleep timers)
	bubble   *rtSynctestBubble
	when     int64
	period   int64
	f        func(any, uintptr, int64)
	arg      any
	wakeG    *g
	fired    uint32
	active   bool
	direct   bool
	next     *rtSynctestTimer
}

type rtSynctestBubble struct {
	mu           rtMutex
	now          int64
	rootG        *g
	total        int
	running      int
	active       int
	firing       int
	rootDone     bool
	dead         bool
	deadlock     bool
	waiterDirect bool
	doneDirect   bool
	waiterG      *g
	waiterFlag   uint32
	doneWaiterG  *g
	doneFlag     uint32
	timers       *rtSynctestTimer
}

type rtSynctestGEntry struct {
	gp      *g
	bubble  *rtSynctestBubble
	durable bool
	next    *rtSynctestGEntry
}

// Weak-keyed entries stored in unmanaged `gcSynctest` tables (excluded from
// strong roots; dead entries are swept by gcSynctestSweep during STW GC).
type gcSynctestObjEntry struct {
	addr    uintptr
	objBase uintptr
	bubble  *rtSynctestBubble
	timer   *rtSynctestTimer
}

type rtSynctestSemaWaiter struct {
	addr   *uint32
	bubble *rtSynctestBubble
	g      *g
	woken  uint32
	direct bool
	next   *rtSynctestSemaWaiter
}

type rtSynctestCondWaiter struct {
	list   unsafe.Pointer
	ticket uint32
	bubble *rtSynctestBubble
	g      *g
	woken  uint32
	direct bool
	next   *rtSynctestCondWaiter
}

type leafSynctestFlagFrame struct {
	hdr  coroFrameHeader
	flag *uint32
}

type rtSynctestFiredItem struct {
	wakeG  *g
	wakeTm *rtSynctestTimer
	direct bool
	f      func(any, uintptr, int64)
	arg    any
}

var (
	rtSynctestGLock rtMutex
	rtSynctestGHead *rtSynctestGEntry

	rtSynctestSemaLock rtMutex
	rtSynctestSemaHead *rtSynctestSemaWaiter

	rtSynctestCondLock rtMutex
	rtSynctestCondHead *rtSynctestCondWaiter

	// Unmanaged weak-keyed tables (prefixed with `gcSynctest` to avoid strong-rooting).
	gcSynctestLock      rtMutex
	gcSynctestChanBoot  [64]gcSynctestObjEntry
	gcSynctestChanPtr   *gcSynctestObjEntry
	gcSynctestChanLen   uintptr
	gcSynctestChanCap   uintptr
	gcSynctestChanOSB   uintptr
	gcSynctestTimerBoot [64]gcSynctestObjEntry
	gcSynctestTimerPtr  *gcSynctestObjEntry
	gcSynctestTimerLen  uintptr
	gcSynctestTimerCap  uintptr
	gcSynctestTimerOSB  uintptr
	gcSynctestAssocBoot [64]gcSynctestObjEntry
	gcSynctestAssocPtr  *gcSynctestObjEntry
	gcSynctestAssocLen  uintptr
	gcSynctestAssocCap  uintptr
	gcSynctestAssocOSB  uintptr
)

// --- Unmanaged table helpers ---

//go:nosplit
func gcSynctestEntryAt(base *gcSynctestObjEntry, i uintptr) *gcSynctestObjEntry {
	return (*gcSynctestObjEntry)(unsafe.Add(unsafe.Pointer(base), i*unsafe.Sizeof(gcSynctestObjEntry{})))
}

//go:nosplit
func gcSynctestEnsureCap(ptr **gcSynctestObjEntry, length, capVal, osBytes *uintptr, boot *gcSynctestObjEntry, bootCap uintptr) (oldBuf unsafe.Pointer, oldBytes uintptr) {
	if *ptr == nil {
		*ptr = boot
		*capVal = bootCap
	}
	if *length < *capVal {
		return nil, 0
	}
	entrySz := unsafe.Sizeof(gcSynctestObjEntry{})
	newCap := (*capVal) * 2
	newBytes, ok := gcAlignPage(newCap * entrySz)
	if !ok {
		rtOOM()
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	memmove(newBuf, unsafe.Pointer(*ptr), (*length)*entrySz)
	if *osBytes > 0 {
		oldBuf = unsafe.Pointer(*ptr)
		oldBytes = *osBytes
	}
	*ptr = (*gcSynctestObjEntry)(newBuf)
	*capVal = newBytes / entrySz
	*osBytes = newBytes
	return oldBuf, oldBytes
}

//go:nosplit
//go:nowritebarrierrec
func gcSynctestSweepTable(ptr *gcSynctestObjEntry, length *uintptr) bool {
	n := *length
	if n == 0 || ptr == nil {
		return false
	}
	shaded := false
	var out uintptr
	for i := uintptr(0); i < n; i++ {
		e := gcSynctestEntryAt(ptr, i)
		checkAddr := e.objBase
		if checkAddr == 0 {
			checkAddr = e.addr
		}
		if checkAddr != 0 && !gcWeakObjMarked(unsafe.Pointer(checkAddr)) {
			continue
		}
		if e.bubble != nil {
			gcShade(unsafe.Pointer(e.bubble))
			shaded = true
		}
		if e.timer != nil {
			gcShade(unsafe.Pointer(e.timer))
			shaded = true
		}
		if out != i {
			*gcSynctestEntryAt(ptr, out) = *e
		}
		out++
	}
	*length = out
	return shaded
}

// gcSynctestSweepImpl runs during STW after finalizer processing and before
// span sweep (invoked via gcHookSynctestSweep). Dead entries are removed before
// their heap slots can be reused, and any shaded bubble/timer graphs are
// drained to quiescence before gcSweepAll.
//
//go:nosplit
//go:nowritebarrierrec
func gcSynctestSweepImpl() {
	if rtAtomicLoadRelaxed32(&rtSynctestHooksOn) == 0 {
		return
	}
	shaded := gcSynctestSweepTable(gcSynctestChanPtr, &gcSynctestChanLen)
	if gcSynctestSweepTable(gcSynctestTimerPtr, &gcSynctestTimerLen) {
		shaded = true
	}
	if gcSynctestSweepTable(gcSynctestAssocPtr, &gcSynctestAssocLen) {
		shaded = true
	}
	if shaded {
		gcDrainMarkStack()
	}
}

// --- Goroutine -> Bubble registry ---

//go:nosplit
func rtSynctestFindGEntryLocked(gp *g) *rtSynctestGEntry {
	for cur := rtSynctestGHead; cur != nil; cur = cur.next {
		if cur.gp == gp {
			return cur
		}
	}
	return nil
}

//go:nosplit
func rtSynctestCurBubble() *rtSynctestBubble {
	if rtAtomicLoadRelaxed32(&rtSynctestActive) == 0 {
		return nil
	}
	gp := rtCurrentG()
	if gp == nil {
		return nil
	}
	rtSynctestGLock.lock()
	e := rtSynctestFindGEntryLocked(gp)
	var b *rtSynctestBubble
	if e != nil {
		b = e.bubble
	}
	rtSynctestGLock.unlock()
	return b
}

//go:nosplit
func rtSynctestIsInBubbleImpl() bool {
	return rtSynctestCurBubble() != nil
}

//go:nosplit
func rtSynctestAttachG(gp *g, b *rtSynctestBubble) {
	e := (*rtSynctestGEntry)(rtAllocZeroed(unsafe.Sizeof(rtSynctestGEntry{})))
	e.gp = gp
	e.bubble = b
	rtSynctestGLock.lock()
	e.next = rtSynctestGHead
	rtSynctestGHead = e
	rtSynctestGLock.unlock()
}

//go:nosplit
func rtSynctestDetachG(gp *g) (*rtSynctestBubble, bool) {
	rtSynctestGLock.lock()
	var prev *rtSynctestGEntry
	for cur := rtSynctestGHead; cur != nil; cur = cur.next {
		if cur.gp == gp {
			if prev != nil {
				prev.next = cur.next
			} else {
				rtSynctestGHead = cur.next
			}
			cur.next = nil
			b := cur.bubble
			dur := cur.durable
			rtSynctestGLock.unlock()
			return b, dur
		}
		prev = cur
	}
	rtSynctestGLock.unlock()
	return nil, false
}

//go:nosplit
func rtSynctestSetGDurable(gp *g, durable bool) (changed bool, b *rtSynctestBubble) {
	rtSynctestGLock.lock()
	e := rtSynctestFindGEntryLocked(gp)
	if e != nil {
		b = e.bubble
		if e.durable != durable {
			e.durable = durable
			changed = true
		}
	}
	rtSynctestGLock.unlock()
	return changed, b
}

// --- Core Bubble Idle / Clock-Advance State Machine ---

// Caller holds b.mu. Collects actions to perform strictly OUTSIDE b.mu.
//
//go:nosplit
func rtSynctestStepIdleLocked(b *rtSynctestBubble, fired *[rtSynctestMaxFireCount]rtSynctestFiredItem) (nFire int, wakeWaiter *g, waiterDirect bool, wakeDone *g, doneDirect bool) {
	if b.dead || b.firing > 0 || b.active > 0 {
		return 0, nil, false, nil, false
	}
	if b.waiterG != nil {
		if b.running <= 1 {
			w, wd := b.waiterG, b.waiterDirect
			b.waiterG, b.waiterDirect = nil, false
			if !wd {
				rtAtomicStore32(&b.waiterFlag, 1)
			}
			return 0, w, wd, nil, false
		}
		return 0, nil, false, nil, false
	}
	if b.rootDone {
		if b.total <= 1 || b.running == 0 {
			if b.total > 1 {
				b.deadlock = true
			}
			if b.doneWaiterG != nil {
				w, dd := b.doneWaiterG, b.doneDirect
				b.doneWaiterG, b.doneDirect = nil, false
				if !dd {
					rtAtomicStore32(&b.doneFlag, 1)
				}
				return 0, nil, false, w, dd
			}
		}
		return 0, nil, false, nil, false
	}
	if b.running > 0 {
		return 0, nil, false, nil, false
	}
	// All goroutines in bubble are durably blocked: find earliest active timer.
	var earliest *rtSynctestTimer
	for tm := b.timers; tm != nil; tm = tm.next {
		if !tm.active {
			continue
		}
		if earliest == nil || tm.when < earliest.when {
			earliest = tm
		}
	}
	if earliest == nil {
		b.deadlock = true
		return 0, nil, false, nil, false
	}
	if earliest.when > b.now {
		b.now = earliest.when
	}
	now := b.now
	n := 0
	for tm := b.timers; tm != nil && n < rtSynctestMaxFireCount; tm = tm.next {
		if !tm.active || tm.when > now {
			continue
		}
		if tm.period > 0 {
			tm.when = tm.when + tm.period
			if tm.when <= now {
				tm.when = now + tm.period
			}
		} else {
			tm.active = false
		}
		item := (*rtSynctestFiredItem)(unsafe.Add(unsafe.Pointer(&fired[0]), uintptr(n)*unsafe.Sizeof(rtSynctestFiredItem{})))
		item.wakeG, item.wakeTm, item.direct, item.f, item.arg = tm.wakeG, tm, tm.direct, tm.f, tm.arg
		tm.wakeG, tm.direct = nil, false
		n++
	}
	if n > 0 {
		b.firing++
	}
	return n, nil, false, nil, false
}

//go:nosplit
func rtSynctestWakeDirectFlag(gp *g, flag *uint32) {
	rtAtomicStore32(flag, 1)
	rtSynctestWakeG(gp)
	if gp != nil && rtMultiM != 0 {
		rtWakeDirectParkedG(gp)
	}
	rtAtomicStore32(flag, rtDirectWakeDone)
}

//go:nosplit
func rtSynctestDriveIdle(b *rtSynctestBubble) {
	if b == nil {
		return
	}
	var fired [rtSynctestMaxFireCount]rtSynctestFiredItem
	for {
		b.mu.lock()
		nFire, wakeWaiter, waiterDirect, wakeDone, doneDirect := rtSynctestStepIdleLocked(b, &fired)
		b.mu.unlock()

		if wakeWaiter != nil {
			if waiterDirect {
				rtWakeDirectFlag(wakeWaiter, &b.waiterFlag, 1, rtDirectWakeDone)
			} else {
				rtSynctestReadyG(wakeWaiter)
			}
		}
		if wakeDone != nil {
			if doneDirect {
				rtWakeDirectFlag(wakeDone, &b.doneFlag, 1, rtDirectWakeDone)
			} else {
				rtSynctestReadyG(wakeDone)
			}
		}
		if nFire == 0 {
			return
		}
		for i := 0; i < nFire; i++ {
			item := (*rtSynctestFiredItem)(unsafe.Add(unsafe.Pointer(&fired[0]), uintptr(i)*unsafe.Sizeof(rtSynctestFiredItem{})))
			if item.wakeG != nil {
				if item.direct {
					rtSynctestWakeDirectFlag(item.wakeG, &item.wakeTm.fired)
				} else {
					rtAtomicStore32(&item.wakeTm.fired, 1)
					rtSynctestWakeG(item.wakeG)
					rtSynctestReadyG(item.wakeG)
				}
			}
			if item.f != nil {
				rtCallTimerFunc(item.f, item.arg, 0, 0)
			}
			*item = rtSynctestFiredItem{}
		}
		b.mu.lock()
		b.firing--
		b.mu.unlock()
	}
}

// rtSynctestDurableBlock marks gp as durably blocked in bubble b unless
// *doneFlag is already non-zero (Dekker-safe against concurrent rtSynctestWakeG).
//
//go:nosplit
func rtSynctestDurableBlock(b *rtSynctestBubble, gp *g, doneFlag *uint32) {
	if b == nil || gp == nil {
		return
	}
	b.mu.lock()
	if doneFlag != nil && rtAtomicLoadSeq32(doneFlag) != 0 {
		b.mu.unlock()
		return
	}
	changed, gb := rtSynctestSetGDurable(gp, true)
	if !changed || gb != b {
		b.mu.unlock()
		return
	}
	if b.running > 0 {
		b.running--
	}
	b.mu.unlock()
	rtSynctestDriveIdle(b)
}

// rtSynctestWakeG marks gp as no longer durably blocked (if it was).
// Callers MUST invoke this AFTER setting *doneFlag = 1 and unlocking any
// channel/sema/cond lock.
//
//go:nosplit
func rtSynctestWakeG(gp *g) {
	if gp == nil || rtAtomicLoadRelaxed32(&rtSynctestActive) == 0 {
		return
	}
	rtSynctestGLock.lock()
	e := rtSynctestFindGEntryLocked(gp)
	var b *rtSynctestBubble
	if e != nil {
		b = e.bubble
	}
	rtSynctestGLock.unlock()
	if b == nil {
		return
	}
	b.mu.lock()
	changed, gb := rtSynctestSetGDurable(gp, false)
	if changed && gb == b {
		b.running++
	}
	b.mu.unlock()
}

// rtSynctestReadyG wakes gp safely even when single-M synchronous bubble timer
// callbacks (sendTime/goFunc) wake a goroutine whose gopark has not yet reached
// rtCommitParkedG (avoiding double runqPut under GOMAXPROCS=1).
//
//go:nosplit
func rtSynctestReadyG(gp *g) {
	if gp == nil {
		return
	}
	if rtMultiM == 0 && gp.parkState == gParkParking {
		gp.clearFlag(gFlagParked)
		gp.parkState = gParkNone
		gp.waitReason = waitReasonZero
		return
	}
	goready(gp)
}

// --- Leaf Flag Waiter (shared by Wait, Sleep, Run teardown, Cond, Sema) ---

//go:nosplit
func leafSynctestFlagResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _ = tls, retOut
	f := (*leafSynctestFlagFrame)(frame)
	if f.flag == nil || rtAtomicLoad32(f.flag) == 0 {
		gopark(waitReasonSema)
		return coroSuspended
	}
	f.flag = nil
	return coroDone
}

//go:nosplit
func rtSynctestParkOnFlag(flag *uint32, reason uint8) {
	if rtCanSuspend() {
		frame := (*leafSynctestFlagFrame)(coroPoolAlloc(unsafe.Sizeof(leafSynctestFlagFrame{})))
		frame.flag = flag
		rtPublishLeafFrame(unsafe.Pointer(frame), rtResumeCodePtr(leafSynctestFlagResume))
		return
	}
	rtMainWaitFlag(flag)
}

// --- Goroutine Spawn / Exit Hooks (called from sched.go) ---

//go:nosplit
func rtSynctestOnNewGImpl(gp *g) {
	b := rtSynctestCurBubble()
	if b == nil || gp == nil {
		return
	}
	b.mu.lock()
	b.total++
	b.running++
	b.mu.unlock()
	rtSynctestAttachG(gp, b)
}

//go:nosplit
func rtSynctestOnExitGImpl(gp *g) {
	if gp == nil {
		return
	}
	rtSynctestGLock.lock()
	e := rtSynctestFindGEntryLocked(gp)
	var b *rtSynctestBubble
	var dur bool
	if e != nil {
		b = e.bubble
		dur = e.durable
	}
	rtSynctestGLock.unlock()
	if b == nil {
		return
	}
	b.mu.lock()
	if b.total > 0 {
		b.total--
	}
	if !dur && b.running > 0 {
		b.running--
	}
	b.mu.unlock()
	// Drive idle BEFORE detaching gp so any timer callback (e.g. goFunc) fired
	// on exit inherits bubble b while gp is still curG.
	rtSynctestDriveIdle(b)
	_, _ = rtSynctestDetachG(gp)
}

// --- Bubble Lifecycle: Run, Wait, Acquire, Release, inBubble ---

func rtSynctestStartBubble() *rtSynctestBubble {
	rtRegisterSynctestHooks()
	gp := rtCurrentG()
	b := (*rtSynctestBubble)(rtAllocZeroed(unsafe.Sizeof(rtSynctestBubble{})))
	b.now = rtSynctestEpochNs
	b.rootG = gp
	b.total = 1
	b.running = 1
	rtAtomicStore32(&rtSynctestHooksOn, 1)
	rtAtomicXadd32(&rtSynctestActive, 1)
	rtSynctestAttachG(gp, b)
	return b
}

//go:nosplit
func rtSynctestWaitExit(b *rtSynctestBubble) {
	if b == nil {
		return
	}
	gp := rtCurrentG()
	b.mu.lock()
	b.rootDone = true
	if b.total <= 1 {
		b.mu.unlock()
		return
	}
	// Root goroutine waits durably for child goroutines to finish.
	changed, _ := rtSynctestSetGDurable(gp, true)
	if changed && b.running > 0 {
		b.running--
	}
	rtAtomicStore32(&b.doneFlag, 0)
	b.doneWaiterG = gp
	if b.running == 0 && b.active == 0 {
		b.deadlock = true
		b.doneWaiterG = nil
		rtAtomicStore32(&b.doneFlag, 1)
		b.mu.unlock()
		return
	}
	if rtCanSuspend() {
		gopark(waitReasonSema)
		b.mu.unlock()
		rtSynctestParkOnFlag(&b.doneFlag, waitReasonSema)
		return
	}
	b.doneDirect = true
	b.mu.unlock()
	rtMainWaitFlag(&b.doneFlag)
	rtWaitDirectWakeDone(&b.doneFlag, rtDirectWakeDone)
}

func rtSynctestFinishBubble(b *rtSynctestBubble) {
	if b == nil {
		return
	}
	gp := rtCurrentG()
	_, _ = rtSynctestDetachG(gp)
	b.mu.lock()
	deadlock := b.deadlock
	b.dead = true
	b.mu.unlock()
	rtAtomicXadd32(&rtSynctestActive, -1)
	if deadlock {
		gopanic(plainError("deadlock: all goroutines in bubble are blocked"))
	}
}

//go:nosplit
func rtSynctestWait() {
	b := rtSynctestCurBubble()
	if b == nil {
		rtFatalWrite("fatal error: synctest.Wait called outside bubble\n")
		osExit(2)
	}
	gp := rtCurrentG()
	b.mu.lock()
	if b.waiterG != nil {
		b.mu.unlock()
		rtFatalWrite("fatal error: synctest.Wait called concurrently from multiple goroutines\n")
		osExit(2)
	}
	if b.running <= 1 && b.active == 0 {
		b.mu.unlock()
		return
	}
	rtAtomicStore32(&b.waiterFlag, 0)
	b.waiterG = gp
	if rtCanSuspend() {
		gopark(waitReasonSema)
		b.mu.unlock()
		rtSynctestParkOnFlag(&b.waiterFlag, waitReasonSema)
		return
	}
	b.waiterDirect = true
	b.mu.unlock()
	rtMainWaitFlag(&b.waiterFlag)
	rtWaitDirectWakeDone(&b.waiterFlag, rtDirectWakeDone)
}

func rtSynctestAcquire() any {
	b := rtSynctestCurBubble()
	if b == nil {
		return nil
	}
	b.mu.lock()
	b.active++
	b.mu.unlock()
	return b
}

func rtSynctestRelease(v any) {
	b, ok := v.(*rtSynctestBubble)
	if !ok || b == nil {
		return
	}
	b.mu.lock()
	if b.active > 0 {
		b.active--
	}
	b.mu.unlock()
	rtSynctestDriveIdle(b)
}

func rtSynctestEnterExisting(v any) *rtSynctestBubble {
	b, ok := v.(*rtSynctestBubble)
	if !ok || b == nil {
		return nil
	}
	if rtSynctestCurBubble() != nil {
		gopanic(plainError("synctest: goroutine is already in a bubble"))
	}
	gp := rtCurrentG()
	b.mu.lock()
	b.total++
	b.running++
	b.mu.unlock()
	rtSynctestAttachG(gp, b)
	return b
}

func rtSynctestLeaveExisting(b *rtSynctestBubble) {
	if b == nil {
		return
	}
	rtSynctestOnExitGImpl(rtCurrentG())
}
