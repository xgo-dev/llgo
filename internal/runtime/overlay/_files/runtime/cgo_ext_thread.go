//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// External C thread attachment, pooled external-M recycling, nested callback
// reentry state stacks, STW safepoint coordination, and outermost C-boundary
// uncaught-panic containment.
//
// All package globals are prefixed with `gcExt` so Stage 6's isGCTrackedGlobal
// excludes unmanaged osAllocPages metadata from automatic scanning; instead,
// gcScanExtThreadRoots explicitly scans all live callback frames and active
// external goroutine roots during STW mark.

const cbFrameInlineCap = 16

// cbSavedFrame captures the caller's scheduler, GC shadow-stack, and EH state
// across one C-to-Go callback frame so nested Go->C->Go->C->Go reentry on both
// Go worker threads and external C threads restores exact state on normal
// return and exceptional unwind.
type cbSavedFrame struct {
	cState      int32
	activeLoop  bool
	shadowTop   *shadowFrame
	suspFrame   unsafe.Pointer
	curG        unsafe.Pointer
	closureCtx  unsafe.Pointer
	activePanic unsafe.Pointer
	ehSlot      unsafe.Pointer
	ehWrapFence uint64
	unwindRoot  unsafe.Pointer
}

// rtCBStack is a thread-private unmanaged stack of active cbSavedFrame records.
type rtCBStack struct {
	inline   [cbFrameInlineCap]cbSavedFrame
	buf      *cbSavedFrame
	depth    uintptr
	cap      uintptr
	osBytes  uintptr
	heapNode bool
}

// gcExtThreadNode bundles an external OS thread's unmanaged mState, dedicated
// non-suspendable g, and inline callback reentry stack into a single page-aligned
// unmanaged allocation that is recycled across short-lived C threads via
// pthread_key_create (Darwin/Linux) or FlsAlloc (Windows amd64).
type gcExtThreadNode struct {
	m        mState
	extG     g
	cbStack  rtCBStack
	cbActive bool
	freeNext *gcExtThreadNode
}

var (
	gcExtMLock          rtMutex
	gcExtMFreeHead      *gcExtThreadNode
	gcExtMainCBStack    rtCBStack
	gcExtThreadAttaches uint64
	gcExtThreadReuses   uint64
	gcExtThreadDetaches uint64
)

//go:nosplit
func gcExtAlignPage(n uintptr) (uintptr, bool) {
	const page = 4096
	if n == 0 {
		return page, true
	}
	if n > ^uintptr(0)-(page-1) {
		return 0, false
	}
	return (n + (page - 1)) &^ (page - 1), true
}

//go:nosplit
func cbStackAt(st *rtCBStack, idx uintptr) *cbSavedFrame {
	base := st.buf
	if base == nil {
		base = &st.inline[0]
	}
	return (*cbSavedFrame)(unsafe.Add(unsafe.Pointer(base), idx*unsafe.Sizeof(cbSavedFrame{})))
}

//go:nosplit
func cbStackEnsureForM(mp *mState) *rtCBStack {
	if mp == nil {
		return nil
	}
	if mp.cbStack != nil {
		return (*rtCBStack)(mp.cbStack)
	}
	if mp.isMain {
		mp.cbStack = unsafe.Pointer(&gcExtMainCBStack)
		return &gcExtMainCBStack
	}
	if mp.extNode != nil {
		node := (*gcExtThreadNode)(mp.extNode)
		mp.cbStack = unsafe.Pointer(&node.cbStack)
		return &node.cbStack
	}
	sz, ok := gcExtAlignPage(unsafe.Sizeof(rtCBStack{}))
	if !ok {
		rtOOM()
	}
	raw := osAllocPages(sz)
	if raw == nil {
		rtOOM()
	}
	st := (*rtCBStack)(raw)
	st.heapNode = true
	mp.cbStack = raw
	return st
}

//go:noinline
//go:nosplit
func cbStackGrow(st *rtCBStack) {
	entrySz := unsafe.Sizeof(cbSavedFrame{})
	curCap := st.cap
	if curCap == 0 {
		curCap = cbFrameInlineCap
	}
	newCap := curCap * 2
	if newCap < curCap || newCap > (^uintptr(0))/entrySz {
		rtOOM()
	}
	newBytes, ok := gcExtAlignPage(newCap * entrySz)
	if !ok {
		rtOOM()
	}
	newBuf := osAllocPages(newBytes)
	if newBuf == nil {
		rtOOM()
	}
	src := unsafe.Pointer(&st.inline[0])
	if st.buf != nil {
		src = unsafe.Pointer(st.buf)
	}
	if st.depth > 0 {
		memmove(newBuf, src, st.depth*entrySz)
	}
	oldBuf := unsafe.Pointer(st.buf)
	oldBytes := st.osBytes
	st.buf = (*cbSavedFrame)(newBuf)
	st.cap = newBytes / entrySz
	st.osBytes = newBytes
	if oldBuf != nil && oldBytes > 0 {
		osFreePages(oldBuf, oldBytes)
	}
}

//go:nosplit
func cbStackPush(mp *mState, frame cbSavedFrame) {
	st := cbStackEnsureForM(mp)
	if st == nil {
		return
	}
	if st.cap == 0 {
		st.cap = cbFrameInlineCap
	}
	if st.depth >= st.cap {
		cbStackGrow(st)
	}
	*cbStackAt(st, st.depth) = frame
	st.depth++
}

//go:nosplit
func cbStackPop(mp *mState) (cbSavedFrame, bool) {
	if mp == nil || mp.cbStack == nil {
		return cbSavedFrame{}, false
	}
	st := (*rtCBStack)(mp.cbStack)
	if st.depth == 0 {
		return cbSavedFrame{}, false
	}
	st.depth--
	slot := cbStackAt(st, st.depth)
	f := *slot
	memclrNoHeapPointers(unsafe.Pointer(slot), unsafe.Sizeof(cbSavedFrame{}))
	return f, true
}

//go:nosplit
func cbStackReset(st *rtCBStack) {
	if st == nil {
		return
	}
	if st.buf != nil && st.osBytes > 0 {
		osFreePages(unsafe.Pointer(st.buf), st.osBytes)
		st.buf = nil
		st.osBytes = 0
	}
	st.depth = 0
	st.cap = cbFrameInlineCap
	memclrNoHeapPointers(unsafe.Pointer(&st.inline[0]), unsafe.Sizeof(st.inline))
}

//go:nosplit
func gcExtEnableMultiM() {
	if !osSupportsThreads() {
		rtAtomicStoreSeq32(&rtSingleMainM, 0)
		return
	}
	if rtAtomicLoadSeq32(&rtMultiM) != 0 {
		return
	}
	// Atomically claim the gcInProgress transition barrier (0 -> 2) so no
	// single-M (non-STW) GC cycle in gcCollectImpl can run concurrently with
	// this transition or start after rtMultiM flips to 1.
	for {
		if rtAtomicLoadSeq32(&rtMultiM) != 0 {
			return
		}
		if rtAtomicCas32(&gcInProgress, 0, 2) {
			break
		}
		rtProcPause()
	}
	rtAtomicStoreSeq32(&rtSingleMainM, 0)
	rtAtomicStoreSeq32(&rtMultiM, 1)
	rtAtomicFence()
	rtAtomicStoreSeq32(&gcInProgress, 0)
	rtSysmonEnsureStarted()
}

// rtAttachForeignM binds an OS thread not created by the Go runtime (e.g. a
// C pthread invoking an exported Go callback) to a pooled or freshly allocated
// unmanaged external mState + g, enables multi-M synchronization atomically
// with single-M GC, arms the OS thread-exit destructor BEFORE publishing mp.tls
// or registering a new M into rtAllM (failing closed if arming fails), and
// enters STW participation cleanly so exiting threads recycle their M.
//
//go:noinline
//go:nosplit
func rtAttachForeignM() *mState {
	if gTLS.m != nil {
		return gTLS.m
	}
	if rtAtomicLoad32(&rtMainInited) == 0 {
		rtInitMainThread()
		return gTLS.m
	}
	gcExtEnableMultiM()

	// Try to reuse a detached external thread node from the recycle pool first.
	gcExtMLock.lock()
	node := gcExtMFreeHead
	if node != nil {
		gcExtMFreeHead = node.freeNext
		node.freeNext = nil
	}
	gcExtMLock.unlock()

	var mp *mState
	if node != nil {
		mp = &node.m
		// Arm the OS thread-exit destructor BEFORE binding gTLS.m / publishing
		// mp.tls so an unhooked thread can never leave a dangling mp.tls in rtAllM.
		if !rtRegisterExtThreadExitHook(unsafe.Pointer(mp)) {
			gcExtMLock.lock()
			node.freeNext = gcExtMFreeHead
			gcExtMFreeHead = node
			gcExtMLock.unlock()
			rtFatalWrite("fatal error: runtime: failed to arm external thread exit hook\n")
			osExit(2)
		}
		rtAtomicXadd64(&gcExtThreadReuses, 1)
		// Bind gTLS.m BEFORE rtExitIdleM so if a concurrent STW triggers
		// gcSTWPark inside rtExitIdleM, gcSTWPark parks mp (not gMainM!).
		// mp.tls stays nil until rtExitIdleM returns safely outside STW.
		gTLS.m = mp
		gTLS.p = nil
		gTLS.mcache = unsafe.Pointer(&mp.tlab[0])
		gTLS.preemptFlag = 0
		rtExitIdleM(mp)
	} else {
		sz, ok := gcExtAlignPage(unsafe.Sizeof(gcExtThreadNode{}))
		if !ok {
			rtOOM()
		}
		raw := osAllocPages(sz)
		if raw == nil {
			rtOOM()
		}
		node = (*gcExtThreadNode)(raw)
		mp = &node.m
		mp.id = -1
		mp.cState = mCStateIdle
		mp.extNode = raw
		mp.cbStack = unsafe.Pointer(&node.cbStack)
		node.cbStack.cap = cbFrameInlineCap
		// Arm the OS thread-exit hook BEFORE registering mp into rtAllM.
		if !rtRegisterExtThreadExitHook(unsafe.Pointer(mp)) {
			osFreePages(raw, sz)
			rtFatalWrite("fatal error: runtime: failed to arm external thread exit hook\n")
			osExit(2)
		}
		node.extG.goid = rtNextGoid(nil)
		node.extG.isMain = true
		node.extG.m = mp
		node.extG.status = gIdle
		gTLS.m = mp
		gTLS.p = nil
		gTLS.mcache = unsafe.Pointer(&mp.tlab[0])
		gTLS.preemptFlag = 0
		rtRegisterM(mp)
		rtExitIdleM(mp)
	}

	rtAtomicXadd64(&gcExtThreadAttaches, 1)
	mp.stackLo = 0
	mp.stackHi = 0
	mp.tlabCharged = 0
	mp.randState = uint64(osNanotime()) ^ 0x9e3779b97f4a7c15
	if mp.randState == 0 {
		mp.randState = 0x2545f4914f6cdd1d
	}
	node.extG.m = mp
	node.extG.gcFrame = nil
	node.extG.rootFrame = nil
	node.extG.activeFrame = nil
	node.extG.status = gRunning

	gTLS.gcFrame = nil
	gTLS.suspFrame = nil
	gTLS.closureCtx = nil
	gTLS.curG = unsafe.Pointer(&node.extG)
	gTLS.m = mp
	gTLS.p = nil
	gTLS.mcache = unsafe.Pointer(&mp.tlab[0])
	gTLS.preemptFlag = 0
	mp.tls = &gTLS
	rtExtCallbackBegin(mp)
	return mp
}

// rtExtCallbackBegin and rtExtCallbackEnd track attached live external C
// threads (mp.id < 0) in rtRunnableExtCallbacks from rtAttachForeignM until
// rtExtThreadDestructor (minus threads parked on a Go wait via
// rtLockedWorkerTryCommit) so persistent pthreads never trigger false deadlock
// during C intervals between callbacks, while thread exit notifies main.
//
//go:nosplit
func rtExtCallbackBegin(mp *mState) {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return
	}
	node := (*gcExtThreadNode)(mp.extNode)
	if !node.cbActive {
		node.cbActive = true
		rtAtomicXadd32(&rtRunnableExtCallbacks, 1)
	}
}

//go:nosplit
func rtExtCallbackEnd(mp *mState) {
	if mp == nil || mp.id >= 0 || mp.extNode == nil {
		return
	}
	node := (*gcExtThreadNode)(mp.extNode)
	if node.cbActive {
		node.cbActive = false
		rtAtomicXadd32(&rtRunnableExtCallbacks, -1)
		rtNotifyMainIfAllIdle()
	}
}

// cgocallbackEnter is the pure-Go entry guard for C-to-Go //export functions
// (expectInC == 0) and $ctram C callback trampolines (expectInC != 0).
// Marked //go:nosplit so AttachRuntimeInlineHooks never strips lazy external
// thread attachment. On Go threads (mp.id >= 0), entering a $ctram trampoline
// while m.cState == mCStateGo fails fast (outer C call wrongly //llgo:nonblocking).
//
//go:nosplit
func cgocallbackEnter(expectInC int32) int32 {
	mp := gTLS.m
	if mp == nil {
		mp = rtAttachForeignM()
		mp.cbUnwindRoot = nil
		if mp.id < 0 {
			cbStackPush(mp, cbSavedFrame{cState: mCStateIdle, curG: gTLS.curG})
			return mCStateIdle
		}
		cbStackPush(mp, cbSavedFrame{cState: mCStateGo, shadowTop: gTLS.gcFrame, curG: gTLS.curG})
		return mCStateGo
	}

	savedUnwindRoot := mp.cbUnwindRoot
	prev := int32(rtAtomicLoadSeq32((*uint32)(unsafe.Pointer(&mp.cState))))
	if expectInC != 0 && mp.id >= 0 && prev == mCStateGo {
		rtFatalWrite("fatal error: llgo: C callback entered Go while m.cState==Go (outer C call was wrongly marked //llgo:nonblocking)\n")
		osExit(2)
	}

	savedActiveLoop := mp.activeLoop
	var activeFlag int32
	if savedActiveLoop {
		activeFlag = cbSavedActiveBit
		mp.activeLoop = false
	}

	hasOuterCB := mp.cbStack != nil && (*rtCBStack)(mp.cbStack).depth > 0
	restoreState := mCStateGo
	if prev != mCStateGo {
		if prev != mCStateInC && mp.id < 0 && !hasOuterCB {
			rtExitIdleM(mp)
			restoreState = mCStateIdle
		} else {
			exitsyscall()
			restoreState = mCStateInC
		}
		mp.activePanic = nil
	}

	if mp.extNode != nil {
		node := (*gcExtThreadNode)(mp.extNode)
		node.extG.status = gRunning
		if gTLS.curG == nil {
			gTLS.curG = unsafe.Pointer(&node.extG)
		}
	}

	prevPanic, prevSlot := ehSaveAndClear()
	cbStackPush(mp, cbSavedFrame{
		cState:      restoreState,
		activeLoop:  savedActiveLoop,
		shadowTop:   gTLS.gcFrame,
		suspFrame:   gTLS.suspFrame,
		curG:        gTLS.curG,
		closureCtx:  gTLS.closureCtx,
		activePanic: prevPanic,
		ehSlot:      prevSlot,
		ehWrapFence: ehWrapSaveFence(mp),
		unwindRoot:  savedUnwindRoot,
	})
	gTLS.suspFrame = nil
	gTLS.closureCtx = nil
	mp.cbUnwindRoot = nil
	return restoreState | activeFlag
}

//go:nosplit
func rtExtCallbackCleanupBeforeIdle(mp *mState) {
	if mp.id < 0 {
		if pp := rtClearMP(mp); pp != nil {
			rtReleasePCommon(mp, pp, true, true)
		}
	}
	if mp.extNode != nil {
		extG := &(*gcExtThreadNode)(mp.extNode).extG
		extG.status = gIdle
		if extG.hasFlag(gFlagHasCachedSelect) && !extG.hasFlag(gFlagCachedSelectUse) {
			extG.fn = nil
			extG.clearFlag(gFlagHasCachedSelect)
		}
	}
	if mp.id < 0 && mp.locks == 0 {
		gcFlushAndReleaseMCache(mp)
		rtFlushMCFrameCache(mp)
	}
	mp.activePanic = nil
}

// cgocallbackExit restores per-M scheduler, shadow-stack, EH, and CState
// invariants on normal return from a C-to-Go callback.
//
//go:nosplit
func cgocallbackExit(saved int32) {
	mp := gTLS.m
	if mp == nil {
		return
	}
	restore := saved & 0xFF
	activeLoop := (saved & cbSavedActiveBit) != 0
	if frame, ok := cbStackPop(mp); ok {
		restore = frame.cState
		activeLoop = frame.activeLoop
		gTLS.gcFrame = frame.shadowTop
		gTLS.suspFrame = frame.suspFrame
		gTLS.curG = frame.curG
		gTLS.closureCtx = frame.closureCtx
		mp.cbUnwindRoot = frame.unwindRoot
		ehWrapRestoreFence(mp, frame.ehWrapFence)
		ehRestore(frame.activePanic, frame.ehSlot)
	} else if mp.tls == nil {
		// Called during external thread teardown after mp.tls was detached.
		gTLS.curG = nil
	}
	mp.activeLoop = activeLoop
	isOutermost := mp.cbStack == nil || (*rtCBStack)(mp.cbStack).depth == 0
	if restore == mCStateInC || (restore == mCStateIdle && !isOutermost) {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicXadd32(&mp.syscallTick, 1)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
		if rtMultiM != 0 && rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
	} else if restore == mCStateIdle {
		rtExtCallbackCleanupBeforeIdle(mp)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

// cgocallbackUnwind clears any pending suspend frame, restores the outer
// callback frame, anchors unwinding Go exception payloads for STW GC, and
// aborts cleanly if an uncaught Go panic attempts to escape past the outermost
// external C-to-Go callback boundary (while letting foreign C++ exceptions
// continue unwinding cleanly to their C++ catch handler).
//
//go:nosplit
func cgocallbackUnwind(saved int32, exData unsafe.Pointer) {
	gTLS.suspFrame = nil
	mp := gTLS.m
	if mp == nil {
		return
	}
	restore := saved & 0xFF
	activeLoop := (saved & cbSavedActiveBit) != 0
	var savedUnwindRoot unsafe.Pointer
	if frame, ok := cbStackPop(mp); ok {
		restore = frame.cState
		activeLoop = frame.activeLoop
		gTLS.gcFrame = frame.shadowTop
		gTLS.suspFrame = frame.suspFrame
		gTLS.curG = frame.curG
		gTLS.closureCtx = frame.closureCtx
		savedUnwindRoot = frame.unwindRoot
		ehWrapRestoreFence(mp, frame.ehWrapFence)
		ehRestore(frame.activePanic, frame.ehSlot)
	}
	mp.activeLoop = activeLoop

	isOutermost := mp.cbStack == nil || (*rtCBStack)(mp.cbStack).depth == 0
	isGoEx := ehIsGoException(exData)
	if restore == mCStateIdle && isOutermost && mp.id < 0 && isGoEx {
		// Uncaught Go panic at the outermost C-to-Go boundary on an external
		// OS thread: never unwind raw across C frames; print and exit cleanly.
		ehUnlinkAndCrashUncaught(exData)
	}

	if isGoEx {
		mp.cbUnwindRoot = exData
	} else {
		// Preserve any outer anchored Go unwind root symmetrically with
		// cgocallbackExit when a foreign C++ exception unwinds through Go.
		mp.cbUnwindRoot = savedUnwindRoot
	}
	if restore == mCStateInC || (restore == mCStateIdle && !isOutermost) {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicXadd32(&mp.syscallTick, 1)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
		if rtMultiM != 0 && rtAtomicLoadSeq32(&rtSysmonParked) != 0 {
			rtSysmonWake()
		}
	} else if restore == mCStateIdle {
		rtExtCallbackCleanupBeforeIdle(mp)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

//go:nosplit
func gcExtDrainMCaches(mp *mState) {
	gcFlushAndReleaseMCache(mp)
	rtFlushMCFrameCache(mp)
	vgetrandomDestroy(mp)
	if mp.sudogCache != nil {
		head := (*sudog)(mp.sudogCache)
		tail := head
		for tail.next != nil {
			tail = tail.next
		}
		mp.sudogCache = nil
		mp.sudogCacheCnt = 0
		rtSudogLock.lock()
		tail.next = rtSudogPool
		rtSudogPool = head
		rtSudogLock.unlock()
	}
}

// rtExtThreadDestructor is the OS thread-exit destructor invoked by
// pthread_key_create (Darwin/Linux) or FlsAlloc (Windows amd64) when an
// attached external C thread exits. Synchronizes cleanly with STW GC, detaches
// the dying thread's TLS pointer before returning to mCStateIdle, flushes all
// per-M caches, and recycles the external thread node into gcExtMFreeHead.
//
//go:noinline
//go:nosplit
func rtExtThreadDestructor(raw unsafe.Pointer) {
	if raw == nil {
		return
	}
	mp := (*mState)(raw)
	if mp.id >= 0 || mp.extNode == nil {
		return
	}
	node := (*gcExtThreadNode)(mp.extNode)

	// Bind gTLS.m before rtExitIdleM so any gcSTWPark parks mp, not gMainM,
	// and synchronize with any active STW before detaching mp.tls.
	gTLS.m = mp
	gTLS.mcache = unsafe.Pointer(&mp.tlab[0])
	rtExitIdleM(mp)

	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	rtLockedWorkerLeave(&node.extG)
	gcExtDrainMCaches(mp)
	cbStackReset(&node.cbStack)
	ehWrapRelease(mp)
	node.extG.status = gIdle
	node.extG.gcFrame = nil
	rtResetGInlineFields(&node.extG)
	mp.ehPanic, mp.ehSlot, mp.activePanic = nil, nil, nil
	mp.cbUnwindRoot, mp.mainWaitRoot, mp.pendingUnwindEx = nil, nil, nil
	mp.completedRetSize = 0
	mp.stackLo = 0
	mp.stackHi = 0
	mp.tlabCharged = 0
	mp.tls = nil

	// Transition mp.cState back to mCStateIdle (and clear gTLS.curG), drop
	// this thread's live external-callback count, and release node to pool.
	cgocallbackExit(mCStateIdle)
	rtExtCallbackEnd(mp)
	gTLS.m = nil
	gTLS.gcFrame = nil
	gTLS.suspFrame = nil
	gTLS.closureCtx = nil
	gTLS.p = nil
	gTLS.mcache = nil
	gTLS.preemptFlag = 0

	rtAtomicXadd64(&gcExtThreadDetaches, 1)
	gcExtMLock.lock()
	node.freeNext = gcExtMFreeHead
	gcExtMFreeHead = node
	gcExtMLock.unlock()
}

//go:nosplit
func rtExtThreadDtorCodePtr() unsafe.Pointer {
	fn := rtExtThreadDestructor
	fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn))
	if fv == nil {
		return nil
	}
	return *(*unsafe.Pointer)(fv)
}

// gcScanExtGAuxRoots scans auxiliary roots on an active external thread's g.
//
//go:nosplit
func gcScanExtGAuxRoots(gp *g) {
	gcScanGAuxRoots(gp)
}

// gcScanExtThreadRoots scans nested callback stacks and active external
// goroutine roots during STW mark without re-walking chains scanned by gcScanOneM.
//
//go:nosplit
func gcScanExtThreadRoots() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		t := mp.tls
		var activeGC *shadowFrame
		var activeSusp, activeCurG unsafe.Pointer
		if t != nil {
			activeGC = t.gcFrame
			activeSusp = t.suspFrame
			activeCurG = t.curG
		}
		var extGPtr unsafe.Pointer
		if mp.extNode != nil {
			node := (*gcExtThreadNode)(mp.extNode)
			extGPtr = unsafe.Pointer(&node.extG)
			if node.extG.status != gIdle {
				if activeCurG == extGPtr {
					gcScanExtGAuxRoots(&node.extG)
				} else {
					gcScanOneG(&node.extG)
				}
			} else if node.extG.hasFlag(gFlagHasCachedSelect) && node.extG.fn != nil {
				gcShade(node.extG.fn)
			}
		}
		if mp.cbStack == nil {
			continue
		}
		st := (*rtCBStack)(mp.cbStack)
		if st.depth == 0 {
			continue
		}
		// Nested callbacks push onto t.gcFrame without breaking its prev link,
		// so gcScanOneM already walked every outer shadowTop when activeGC != nil
		// (and gcScanSchedRoots / gcScanOneG(&node.extG) already walk switched-out
		// curGs). Only detached Ms (or nil activeGC) need a single walk from the
		// topmost saved shadowTop.
		walkedShadow := activeGC != nil
		lastCurG := activeCurG
		for i := st.depth; i > 0; i-- {
			f := cbStackAt(st, i-1)
			if !walkedShadow && f.shadowTop != nil {
				gcScanShadowStack(f.shadowTop)
				walkedShadow = true
			}
			if f.suspFrame != nil && f.suspFrame != activeSusp {
				gcScanCoroFrameChain(f.suspFrame)
			}
			if f.closureCtx != nil {
				gcShade(f.closureCtx)
			}
			if f.activePanic != nil {
				ehScanPanicPtr(f.activePanic)
			}
			if f.unwindRoot != nil {
				gcShade(f.unwindRoot)
			}
			if f.curG != nil && f.curG != activeCurG && f.curG != lastCurG && f.curG != extGPtr {
				gp := (*g)(f.curG)
				if gp.gcFrame != nil && gp.gcFrame != activeGC {
					gcScanShadowStack(gp.gcFrame)
				}
				if gp.rootFrame != nil {
					gcScanCoroFrameChain(gp.rootFrame)
				}
				lastCurG = f.curG
			}
		}
	}
}

// rtReadExtThreadStats reports external-thread attach/reuse/detach counts.
//
//go:nosplit
func rtReadExtThreadStats(attaches, reuses, detaches *uint64) {
	if attaches != nil {
		*attaches = rtAtomicLoad64(&gcExtThreadAttaches)
	}
	if reuses != nil {
		*reuses = rtAtomicLoad64(&gcExtThreadReuses)
	}
	if detaches != nil {
		*detaches = rtAtomicLoad64(&gcExtThreadDetaches)
	}
}
