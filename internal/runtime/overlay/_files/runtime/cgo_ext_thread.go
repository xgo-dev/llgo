//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// External C thread attachment, pooled M recycling, callback stacks, STW, and EH.

const cbFrameInlineCap = 16

// cbSavedFrame captures scheduler, shadow-stack, and EH state across one C->Go callback.
type cbSavedFrame struct {
	shadowTop   *shadowFrame
	suspFrame   unsafe.Pointer
	curG        unsafe.Pointer
	closureCtx  unsafe.Pointer
	activePanic unsafe.Pointer
	ehSlot      unsafe.Pointer
	ehWrapFence uint64
	unwindRoot  unsafe.Pointer
	dstackTop   unsafe.Pointer
	cState      int32
	activeLoop  bool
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

// gcExtThreadNode bundles an external thread's unmanaged state recycled via dtor.
type gcExtThreadNode struct {
	m         mState
	extG      g
	cbStack   rtCBStack
	extDStack *dstackChunk
	cbActive  bool
	tlsGate   uint32 // atomic: 0=detached, 1=active, 2=pinned by rtPreemptSetSTW
	freeNext  *gcExtThreadNode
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

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func cbStackEnsureForM(mp *mState) *rtCBStack {
	rtRegisterSyncProcPinSlowHook()
	rtSetOptionalHook(&gcHookScanExtThreadRoots, rtFuncVal0Ptr(gcScanExtThreadRootsImpl))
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
	st.heapNode, mp.cbStack = true, raw
	return st
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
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
	oldBuf, oldBytes := unsafe.Pointer(st.buf), st.osBytes
	st.buf, st.cap, st.osBytes = (*cbSavedFrame)(newBuf), newBytes/entrySz, newBytes
	if oldBuf != nil && oldBytes > 0 {
		osFreePages(oldBuf, oldBytes)
	}
}

//go:nosplit
//go:nowritebarrierrec
func cbStackPushSlot(st *rtCBStack) *cbSavedFrame {
	if st == nil {
		return nil
	}
	if st.cap == 0 {
		st.cap = cbFrameInlineCap
	}
	if st.depth >= st.cap {
		cbStackGrow(st)
	}
	slot := cbStackAt(st, st.depth)
	st.depth++
	return slot
}

//go:nosplit
//go:nowritebarrierrec
func cbStackPop(mp *mState) (*cbSavedFrame, bool) {
	if mp == nil || mp.cbStack == nil {
		return nil, false
	}
	st := (*rtCBStack)(mp.cbStack)
	if st.depth == 0 {
		return nil, false
	}
	st.depth--
	return cbStackAt(st, st.depth), true
}

//go:nosplit
//go:nowritebarrierrec
func cbStackReset(st *rtCBStack) {
	if st == nil {
		return
	}
	if st.buf != nil && st.osBytes > 0 {
		osFreePages(unsafe.Pointer(st.buf), st.osBytes)
		st.buf, st.osBytes = nil, 0
	}
	st.depth, st.cap = 0, cbFrameInlineCap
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
	// Claim gcInProgress transition barrier (0 -> 2) before flipping rtMultiM.
	for {
		if rtAtomicLoadSeq32(&rtMultiM) != 0 {
			return
		}
		if rtAtomicCas32(&gcInProgress, 0, 2) {
			break
		}
		rtProcPause()
	}
	rtRegisterMultiMHooks()
	rtSetOptionalHook(&gcHookScanExtThreadRoots, rtFuncVal0Ptr(gcScanExtThreadRootsImpl))
	rtAtomicStoreSeq32(&rtSingleMainM, 0)
	rtAtomicStoreSeq32(&rtMultiM, 1)
	rtAtomicFence()
	rtAtomicStoreSeq32(&gcInProgress, 0)
	rtSysmonEnsureStarted()
}

// rtAttachForeignM binds an external OS thread to an unmanaged mState + g.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtAttachForeignM() *mState {
	if gTLS.m != nil {
		return gTLS.m
	}
	rtRegisterSyncProcPinSlowHook()
	rtSetOptionalHook(&gcHookScanExtThreadRoots, rtFuncVal0Ptr(gcScanExtThreadRootsImpl))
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
		// Bind gTLS.m before rtExitIdleM so STW parks mp (mp.tls stays nil).
		gTLS.m, gTLS.p, gTLS.mcache, gTLS.preemptFlag = mp, nil, unsafe.Pointer(&mp.tlab[0]), 0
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
		mp.id, mp.cState, mp.extNode, mp.cbStack = -1, mCStateIdle, raw, unsafe.Pointer(&node.cbStack)
		node.cbStack.cap = cbFrameInlineCap
		// Arm the OS thread-exit hook BEFORE registering mp into rtAllM.
		if !rtRegisterExtThreadExitHook(unsafe.Pointer(mp)) {
			osFreePages(raw, sz)
			rtFatalWrite("fatal error: runtime: failed to arm external thread exit hook\n")
			osExit(2)
		}
		node.extG.goid, node.extG.role, node.extG.m, node.extG.status = rtNextGoid(nil), gRoleForeignExt, mp, gIdle
		rtAtomicStoreRelaxed32(&node.extG.execKind, gExecDirectThread)
		gTLS.m, gTLS.p, gTLS.mcache, gTLS.preemptFlag = mp, nil, unsafe.Pointer(&mp.tlab[0]), 0
		rtRegisterM(mp)
		rtExitIdleM(mp)
	}

	rtAtomicXadd64(&gcExtThreadAttaches, 1)
	mp.stackLo, mp.stackHi, mp.tlabCharged = 0, 0, 0
	mp.randState = uint64(osNanotime()) ^ 0x9e3779b97f4a7c15
	if mp.randState == 0 {
		mp.randState = 0x2545f4914f6cdd1d
	}
	node.extG.m, node.extG.gcFrame, node.extG.rootFrame, node.extG.activeFrame = mp, nil, nil, nil
	node.extG.status = gRunning

	gTLS.gcFrame, gTLS.suspFrame, gTLS.closureCtx = nil, nil, nil
	gTLS.curG, gTLS.m, gTLS.p = unsafe.Pointer(&node.extG), mp, nil
	gTLS.mcache, gTLS.preemptFlag = unsafe.Pointer(&mp.tlab[0]), 0
	rtExtPublishTLS(mp)
	rtExtCallbackBegin(mp)
	return mp
}

//go:nosplit
func rtExtPublishTLS(mp *mState) {
	rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)), unsafe.Pointer(&gTLS))
	if mp.extNode != nil {
		rtAtomicStoreSeq32(&(*gcExtThreadNode)(mp.extNode).tlsGate, 1)
	} else {
		rtAtomicFence()
	}
	if rtAtomicLoadSeq32(&gcSTWRequested) != 0 {
		rtAtomicOrBit32(&gTLS.preemptFlag, rtPreemptBitSTW)
	}
}

//go:nosplit
func rtExtClearTLS(mp *mState) {
	if mp.extNode != nil {
		node := (*gcExtThreadNode)(mp.extNode)
		for {
			st := rtAtomicLoad32(&node.tlsGate)
			if st == 0 {
				break
			}
			if st == 2 {
				rtProcPause()
				continue
			}
			if rtAtomicCas32(&node.tlsGate, 1, 0) {
				break
			}
		}
	}
	rtAtomicStorePtr((*unsafe.Pointer)(unsafe.Pointer(&mp.tls)), nil)
}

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

//go:nosplit
//go:nowritebarrier
func cgocallbackEnter(expectInC int32) int32 {
	mp := gTLS.m
	if mp == nil {
		mp = rtAttachForeignM()
		mp.cbUnwindRoot = nil
		prevPanic, prevSlot := ehSaveAndClear()
		st := (*rtCBStack)(mp.cbStack)
		if st == nil {
			st = cbStackEnsureForM(mp)
		}
		if slot := cbStackPushSlot(st); slot != nil {
			if mp.id < 0 {
				*slot = cbSavedFrame{cState: mCStateIdle, curG: gTLS.curG, activePanic: prevPanic, ehSlot: prevSlot}
				return mCStateIdle
			}
			*slot = cbSavedFrame{cState: mCStateGo, shadowTop: gTLS.gcFrame, curG: gTLS.curG, activePanic: prevPanic, ehSlot: prevSlot}
		}
		if mp.id < 0 {
			return mCStateIdle
		}
		return mCStateGo
	}
	st := (*rtCBStack)(mp.cbStack)
	if st == nil {
		st = cbStackEnsureForM(mp)
	}
	savedUnwindRoot := mp.cbUnwindRoot
	prev := int32(rtAtomicLoadRelaxed32((*uint32)(unsafe.Pointer(&mp.cState))))
	if expectInC != 0 && mp.id >= 0 && prev == mCStateGo {
		rtFatalWrite("fatal error: llgo: C callback entered Go while m.cState==Go (outer C call was wrongly marked //llgo:nonblocking)\n")
		osExit(2)
	}
	savedActiveLoop, activeFlag := mp.activeLoop, int32(0)
	if savedActiveLoop {
		activeFlag, mp.activeLoop = cbSavedActiveBit, false
	}
	restoreState, republishTLS := mCStateGo, false
	if prev != mCStateGo {
		if prev != mCStateInC && mp.id < 0 && st.depth == 0 {
			rtExitIdleM(mp)
			restoreState, republishTLS = mCStateIdle, true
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
	if republishTLS {
		rtAtomicStoreRelaxed32(&gTLS.preemptFlag, 0)
		rtExtPublishTLS(mp)
	}
	var prevPanic, prevSlot unsafe.Pointer
	if ehInUnwind() {
		prevPanic, prevSlot = ehSaveAndClear()
	}
	if slot := cbStackPushSlot(st); slot != nil {
		*slot = cbSavedFrame{
			shadowTop: gTLS.gcFrame, suspFrame: gTLS.suspFrame, curG: gTLS.curG, closureCtx: gTLS.closureCtx,
			activePanic: prevPanic, ehSlot: prevSlot, ehWrapFence: ehWrapSaveFence(mp),
			unwindRoot: savedUnwindRoot, dstackTop: dstackTop(),
			cState: restoreState, activeLoop: savedActiveLoop,
		}
	}
	gTLS.suspFrame, gTLS.closureCtx, mp.cbUnwindRoot = nil, nil, nil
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
		rtDStackReleaseAll(extG)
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
	if mp.id < 0 {
		rtPreemptClearM(mp)
		rtExtClearTLS(mp)
	}
}

//go:nosplit
//go:nowritebarrier
func cgocallbackExit(saved int32) {
	mp := gTLS.m
	if mp == nil {
		return
	}
	restore, activeLoop := saved&0xFF, (saved&cbSavedActiveBit) != 0
	if frame, ok := cbStackPop(mp); ok {
		restore, activeLoop = frame.cState, frame.activeLoop
		gTLS.gcFrame, gTLS.suspFrame, gTLS.curG, gTLS.closureCtx = frame.shadowTop, frame.suspFrame, frame.curG, frame.closureCtx
		mp.cbUnwindRoot = frame.unwindRoot
		ehWrapRestoreFence(mp, frame.ehWrapFence)
		if frame.activePanic != nil || frame.ehSlot != nil || ehInUnwind() {
			ehRestore(frame.activePanic, frame.ehSlot)
		}
	} else if mp.tls == nil {
		// Called during external thread teardown after mp.tls was detached.
		gTLS.curG = nil
	}
	mp.activeLoop = activeLoop
	isOutermost := mp.cbStack == nil || (*rtCBStack)(mp.cbStack).depth == 0
	if restore == mCStateInC || (restore == mCStateIdle && !isOutermost) {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicStoreRelaxed32(&mp.syscallTick, rtAtomicLoadRelaxed32(&mp.syscallTick)+1)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 && rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
			rtSysmonWake()
		}
	} else if restore == mCStateIdle {
		rtExtCallbackCleanupBeforeIdle(mp)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateIdle))
	}
}

//go:nosplit
//go:nowritebarrier
func cgocallbackUnwind(saved int32, exData unsafe.Pointer) {
	gTLS.suspFrame = nil
	mp := gTLS.m
	if mp == nil {
		return
	}
	restore, activeLoop := saved&0xFF, (saved&cbSavedActiveBit) != 0
	var savedUnwindRoot unsafe.Pointer
	if frame, ok := cbStackPop(mp); ok {
		restore, activeLoop = frame.cState, frame.activeLoop
		gTLS.gcFrame, gTLS.suspFrame, gTLS.curG, gTLS.closureCtx = frame.shadowTop, frame.suspFrame, frame.curG, frame.closureCtx
		savedUnwindRoot = frame.unwindRoot
		ehWrapRestoreFence(mp, frame.ehWrapFence)
		if frame.activePanic != nil || frame.ehSlot != nil || ehInUnwind() {
			ehRestore(frame.activePanic, frame.ehSlot)
		}
		dstackUnwindTo(frame.dstackTop)
	}
	mp.activeLoop = activeLoop
	isOutermost := mp.cbStack == nil || (*rtCBStack)(mp.cbStack).depth == 0
	isGoEx := ehIsGoException(exData)
	if restore == mCStateIdle && isOutermost && mp.id < 0 && isGoEx {
		ehUnlinkAndCrashUncaught(exData)
	}
	mp.cbUnwindRoot = savedUnwindRoot
	if isGoEx {
		mp.cbUnwindRoot = exData
	}
	if restore == mCStateInC || (restore == mCStateIdle && !isOutermost) {
		mp.activePanic = ehActivePanicPtr()
		rtAtomicStoreRelaxed32(&mp.syscallTick, rtAtomicLoadRelaxed32(&mp.syscallTick)+1)
		rtAtomicStoreSeq32((*uint32)(unsafe.Pointer(&mp.cState)), uint32(mCStateInC))
		if rtAtomicLoadRelaxed32(&rtSysmonParked) != 0 && rtAtomicLoadRelaxed32(&rtMultiM) != 0 {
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
		mp.sudogCache, mp.sudogCacheCnt = nil, 0
		rtSudogLock.lock()
		tail.next = rtSudogPool
		rtSudogPool = head
		rtSudogLock.unlock()
	}
}

// rtExtThreadDestructor is the OS thread-exit destructor for attached external
// C threads: synchronizes with STW GC, drains caches, and recycles the node.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func rtExtThreadDestructor(raw unsafe.Pointer) {
	if raw == nil {
		return
	}
	mp := (*mState)(raw)
	if mp.id >= 0 || mp.extNode == nil {
		return
	}
	node := (*gcExtThreadNode)(mp.extNode)

	gTLS.m = mp
	gTLS.mcache = unsafe.Pointer(&mp.tlab[0])
	rtExitIdleM(mp)

	if pp := rtClearMP(mp); pp != nil {
		rtReleasePCommon(mp, pp, true, true)
	}
	rtPWaitFinish(mp, true)
	rtPWaitEndWorkerHandoff(mp)
	rtLockedWorkerLeave(&node.extG)
	gcExtDrainMCaches(mp)
	cbStackReset(&node.cbStack)
	ehWrapRelease(mp)
	ehSaveRelease(mp)
	node.extG.status, node.extG.gcFrame = gIdle, nil
	rtResetGInlineFields(&node.extG)
	mp.ehPanic, mp.ehSlot, mp.activePanic = nil, nil, nil
	mp.cbUnwindRoot, mp.mainWaitRoot, mp.pendingUnwindEx = nil, nil, nil
	mp.completedRetSize = 0
	mp.stackLo, mp.stackHi, mp.tlabCharged = 0, 0, 0
	rtExtClearTLS(mp)

	cgocallbackExit(mCStateIdle)
	rtExtCallbackEnd(mp)
	gTLS.m, gTLS.gcFrame, gTLS.suspFrame, gTLS.closureCtx = nil, nil, nil, nil
	gTLS.p, gTLS.mcache, gTLS.preemptFlag, gTLS.ehPending = nil, nil, 0, 0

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

//go:nosplit
func gcScanExtGAuxRoots(gp *g) {
	if ch := rtGDStackGet(gp); ch != nil && ch.top != nil {
		gcScanDStackFrames(ch.top)
	}
	gcScanGAuxRoots(gp)
}

// gcScanExtThreadRoots scans nested callback stacks and active external
// goroutine roots during STW mark without re-walking chains scanned by gcScanOneM.
//
//go:nosplit
func gcScanExtThreadRootsImpl() {
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		t := mp.tls
		var activeGC *shadowFrame
		var activeSusp, activeCurG unsafe.Pointer
		if t != nil {
			activeGC, activeSusp, activeCurG = t.gcFrame, t.suspFrame, t.curG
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
