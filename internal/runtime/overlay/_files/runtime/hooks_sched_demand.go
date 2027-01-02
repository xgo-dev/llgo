//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Immutable static *funcval address for multi-M worker netpoll spin helper,
// registered lazily by rtRegisterMultiMHooks so single-M CLIs dead-strip
// netpollSpinNonBlock and work-stealing helpers.
var rtNetpollSpinNonBlockFV uintptr

//go:nosplit
//go:nowritebarrierrec
func rtFuncValNetpollSpinPtr(fn func(*mState, *pState, int32) *g) uintptr {
	return *(*uintptr)(unsafe.Pointer(&fn))
}

//go:nosplit
func rtInvokeNetpollSpinNonBlockHook(mp *mState, pp *pState, np int32) *g {
	fv := rtLoadPC(&rtNetpollSpinNonBlockFV)
	if fv == 0 {
		return nil
	}
	fn := *(*func(*mState, *pState, int32) *g)(unsafe.Pointer(&fv))
	return fn(mp, pp, np)
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValPinSlowPtr(fn func(*mState) int) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValPollNonBlockPtr(fn func(*mState) *g) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValTimersPollPtr(fn func(int64) int) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValNextTimerDeadlinePtr(fn func() int64) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValPollDispatchPtr(fn func(int64, *mState, bool) (*g, int, int)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValWorkerLoopPtr(fn func(*mState, *uint32) bool) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtRegisterSyncProcPinSlowHook() {
	rtSetOptionalHook(&gcHookSyncProcPinSlow, rtFuncValPinSlowPtr(rtSyncProcPinSlowMultiM))
}

//go:nosplit
//go:nowritebarrierrec
func rtRegisterWorkerLoopHook() {
	rtSetOptionalHook(&gcHookWorkerLoop, rtFuncValWorkerLoopPtr(rtWorkerLoop))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValChainCommitPtr(fn func(*mState, *tlsState, *g, *uint32, uint32) *g) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValLockedMParkPtr(fn func(*mState, *g, *uint32)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValWaitIdlePPtr(fn func(*pState) *pState) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValSelectReleasePtr(fn func(*selectWaitState, *mState)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtRegisterSelectHooks() {
	rtSetOptionalHook(&gcHookScanSelectRoots, rtFuncVal0Ptr(gcScanSelectRootsImpl))
	rtSetOptionalHook(&gcHookSelectReleaseExtraOS, rtFuncValSelectReleasePtr(selectReleaseExtraOS))
}

//go:nosplit
func rtInvokeSelectReleaseExtraOSHook(st *selectWaitState, mp *mState) {
	fv := rtAtomicLoadPtr(&gcHookSelectReleaseExtraOS)
	if fv == nil {
		return
	}
	fn := *(*func(*selectWaitState, *mState))(unsafe.Pointer(&fv))
	fn(st, mp)
}

//go:nosplit
func rtRegisterMultiMHooks() {
	if rtAtomicLoadPtr(&rtWorkerEntryPC) == nil {
		fn := rtWorkerEntry
		if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
			rtAtomicStorePtr(&rtWorkerEntryPC, *(*unsafe.Pointer)(fv))
		}
	}
	if rtAtomicLoadPtr(&rtSysmonEntryPC) == nil {
		fn := rtSysmonEntry
		if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
			rtAtomicStorePtr(&rtSysmonEntryPC, *(*unsafe.Pointer)(fv))
		}
	}
	gcRegisterMultiMCollectHook()
	rtRegisterSyncProcPinSlowHook()
	rtRegisterWorkerLoopHook()
	rtSetOptionalHook(&gcHookEnableMultiM, rtFuncVal0Ptr(rtEnableMultiMForce))
	rtSetOptionalHook(&gcHookChainCommitMultiM, rtFuncValChainCommitPtr(rtChainCommitAndPopMultiM))
	rtSetOptionalHook(&gcHookLockedMParkWaitFlag, rtFuncValLockedMParkPtr(rtLockedMParkWaitFlag))
	rtSetOptionalHook(&gcHookWaitForIdleP, rtFuncValWaitIdlePPtr(rtWaitForIdlePLoop))
	if rtLoadPC(&rtNetpollSpinNonBlockFV) == 0 {
		rtStorePC(&rtNetpollSpinNonBlockFV, rtFuncValNetpollSpinPtr(netpollSpinNonBlock))
	}
}

//go:nosplit
func rtInvokeChainCommitMultiMHook(mp *mState, t *tlsState, gp *g, done *uint32, startMultiM uint32) *g {
	fv := rtAtomicLoadPtr(&gcHookChainCommitMultiM)
	if fv == nil {
		return nil
	}
	fn := *(*func(*mState, *tlsState, *g, *uint32, uint32) *g)(unsafe.Pointer(&fv))
	return fn(mp, t, gp, done, startMultiM)
}

//go:nosplit
func rtInvokeLockedMParkWaitFlagHook(mp *mState, gp *g, done *uint32) {
	fv := rtAtomicLoadPtr(&gcHookLockedMParkWaitFlag)
	if fv == nil {
		return
	}
	fn := *(*func(*mState, *g, *uint32))(unsafe.Pointer(&fv))
	fn(mp, gp, done)
}

//go:nosplit
func rtInvokeWaitForIdlePHook(prefer *pState) *pState {
	fv := rtAtomicLoadPtr(&gcHookWaitForIdleP)
	if fv == nil {
		return nil
	}
	fn := *(*func(*pState) *pState)(unsafe.Pointer(&fv))
	return fn(prefer)
}

//go:nosplit
func rtEnableMultiM() {
	if rtAtomicLoadRelaxed32(&rtMaxProcsVal) <= 1 && rtAtomicLoadRelaxed32(&rtHasLockedThread) == 0 {
		return
	}
	rtEnableMultiMForceIfHooked()
}

//go:nosplit
func rtEnableMultiMForceIfHooked() {
	rtInvokeOptionalHook(&gcHookEnableMultiM)
}

//go:nosplit
func rtEnableMultiMDirect() {
	rtRegisterMultiMHooks()
	if rtAtomicLoadRelaxed32(&rtMaxProcsVal) <= 1 && rtAtomicLoadRelaxed32(&rtHasLockedThread) == 0 {
		return
	}
	rtEnableMultiMForce()
}

//go:noinline
//go:nosplit
func rtSyncProcPinSlow(mp *mState) int {
	fv := rtAtomicLoadPtr(&gcHookSyncProcPinSlow)
	if fv != nil {
		fn := *(*func(*mState) int)(unsafe.Pointer(&fv))
		return fn(mp)
	}
	if mp != nil {
		mp.locks++
	}
	return 0
}

//go:nosplit
func rtInvokeNetpollPollNonBlockHook(mp *mState) *g {
	fv := rtAtomicLoadPtr(&gcHookNetpollPollNonBlock)
	if fv == nil {
		return nil
	}
	fn := *(*func(*mState) *g)(unsafe.Pointer(&fv))
	return fn(mp)
}

//go:nosplit
func rtInvokeNetpollPollDispatchHook(delayNs int64, mp *mState, hasP bool) (*g, int, int) {
	fv := rtAtomicLoadPtr(&gcHookNetpollPollDispatch)
	if fv == nil {
		return nil, 0, 0
	}
	fn := *(*func(int64, *mState, bool) (*g, int, int))(unsafe.Pointer(&fv))
	return fn(delayNs, mp, hasP)
}

//go:nosplit
func rtInvokeTimersPollHook(now int64) int {
	fv := rtAtomicLoadPtr(&gcHookTimersPoll)
	if fv == nil {
		return 0
	}
	fn := *(*func(int64) int)(unsafe.Pointer(&fv))
	return fn(now)
}

//go:nosplit
func rtInvokeNextTimerDeadlineHook() int64 {
	fv := rtAtomicLoadPtr(&gcHookNextTimerDeadline)
	if fv == nil {
		return 0
	}
	fn := *(*func() int64)(unsafe.Pointer(&fv))
	return fn()
}

// rtRunSchedLoop dispatches to the multi-M worker loop when registered by
// rtInitMultiM, or runs the lean single-M cooperative loop when no background
// goroutines or worker Ms were ever initialized.
//
//go:nosplit
func rtRunSchedLoop(mp *mState, done *uint32) bool {
	if fv := rtAtomicLoadPtr(&gcHookWorkerLoop); fv != nil {
		fn := *(*func(*mState, *uint32) bool)(unsafe.Pointer(&fv))
		return fn(mp, done)
	}
	for done == nil || rtAtomicLoad32(done) == 0 {
		if fv := rtAtomicLoadPtr(&gcHookWorkerLoop); fv != nil {
			fn := *(*func(*mState, *uint32) bool)(unsafe.Pointer(&fv))
			return fn(mp, done)
		}
		if !rtStepSingleM(mp, true, done) {
			return false
		}
	}
	return true
}
