//go:build llgo

package runtime

import "unsafe"

// Optional runtime subsystem hook slots. Classified as RuntimeGCRootUnmanaged
// in internal/lower/gc_roots_runtime_registry.go because all stored *funcval
// pointers refer strictly to immutable static globals.
var (
	gcHookScanFinRoots         unsafe.Pointer
	gcHookProcessFinalizers    unsafe.Pointer
	gcHookScheduleFinalizers   unsafe.Pointer
	gcHookScanPinnedRoots      unsafe.Pointer
	gcHookScanExtThreadRoots   unsafe.Pointer
	gcHookScanDynIfaceRoots    unsafe.Pointer
	gcHookScanTypelinkRoots    unsafe.Pointer
	gcHookScanReflectRoots     unsafe.Pointer
	gcHookScanProfRoots        unsafe.Pointer
	gcHookScanOSRoots          unsafe.Pointer
	gcHookScanSelectRoots      unsafe.Pointer
	gcHookSelectReleaseExtraOS unsafe.Pointer
	gcHookCollectOSStackObjs   unsafe.Pointer
	gcHookWeakSweepClear       unsafe.Pointer
	gcHookSynctestSweep        unsafe.Pointer
	gcHookTimersCleanZombies   unsafe.Pointer
	gcHookProfDrain            unsafe.Pointer
	gcHookCollectMultiM        unsafe.Pointer
	gcHookMutatorAssist        unsafe.Pointer
	gcHookDriveConcCycle       unsafe.Pointer
	gcHookSyncProcPinSlow      unsafe.Pointer
	gcHookNetpollBreak         unsafe.Pointer
	gcHookNetpollPollNonBlock  unsafe.Pointer
	gcHookNetpollPollDispatch  unsafe.Pointer
	gcHookTimersPoll           unsafe.Pointer
	gcHookNextTimerDeadline    unsafe.Pointer
	gcHookWorkerLoop           unsafe.Pointer
	gcHookEnableMultiM         unsafe.Pointer
	gcHookChainCommitMultiM    unsafe.Pointer
	gcHookLockedMParkWaitFlag  unsafe.Pointer
	gcHookWaitForIdleP         unsafe.Pointer
)

//go:nosplit
//go:nowritebarrierrec
func rtFuncVal0Ptr(fn func()) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtFuncValBoolPtr(fn func(bool)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&fn))
}

//go:nosplit
//go:nowritebarrierrec
func rtSetOptionalHook(slot *unsafe.Pointer, fv unsafe.Pointer) {
	if rtAtomicLoadPtr(slot) == nil {
		rtAtomicStorePtr(slot, fv)
	}
}

//go:nosplit
//go:nowritebarrierrec
func rtInvokeOptionalHook(slot *unsafe.Pointer) {
	fv := rtAtomicLoadPtr(slot)
	if fv == nil {
		return
	}
	fn := *(*func())(unsafe.Pointer(&fv))
	fn()
}

//go:nosplit
func rtInvokeOptionalHookWB(slot *unsafe.Pointer) {
	fv := rtAtomicLoadPtr(slot)
	if fv == nil {
		return
	}
	fn := *(*func())(unsafe.Pointer(&fv))
	fn()
}

//go:nosplit
//go:nowritebarrierrec
func rtInvokeOptionalBoolHook(slot *unsafe.Pointer, arg bool) {
	fv := rtAtomicLoadPtr(slot)
	if fv == nil {
		return
	}
	fn := *(*func(bool))(unsafe.Pointer(&fv))
	fn(arg)
}

//go:nosplit
//go:nowritebarrierrec
func gcScanFinRoots() { rtInvokeOptionalHook(&gcHookScanFinRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcProcessFinalizers() { rtInvokeOptionalHook(&gcHookProcessFinalizers) }

//go:nosplit
func gcScheduleFinalizers() { rtInvokeOptionalHookWB(&gcHookScheduleFinalizers) }

//go:nosplit
//go:nowritebarrierrec
func gcScanPinnedRoots() { rtInvokeOptionalHook(&gcHookScanPinnedRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanExtThreadRoots() { rtInvokeOptionalHook(&gcHookScanExtThreadRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanDynIfaceRoots() { rtInvokeOptionalHook(&gcHookScanDynIfaceRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanTypelinkRoots() { rtInvokeOptionalHook(&gcHookScanTypelinkRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanReflectRoots() { rtInvokeOptionalHook(&gcHookScanReflectRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanProfRoots() { rtInvokeOptionalHook(&gcHookScanProfRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanOSRoots() { rtInvokeOptionalHook(&gcHookScanOSRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcScanSelectRoots() { rtInvokeOptionalHook(&gcHookScanSelectRoots) }

//go:nosplit
//go:nowritebarrierrec
func gcCollectOSStackObjs() { rtInvokeOptionalHook(&gcHookCollectOSStackObjs) }

//go:nosplit
//go:nowritebarrierrec
func weakSweepClear() { rtInvokeOptionalHook(&gcHookWeakSweepClear) }

//go:nosplit
//go:nowritebarrierrec
func gcSynctestSweep() { rtInvokeOptionalHook(&gcHookSynctestSweep) }

//go:nosplit
//go:nowritebarrierrec
func rtTimersCleanZombiesSTW() { rtInvokeOptionalHook(&gcHookTimersCleanZombies) }

//go:nosplit
//go:nowritebarrierrec
func gcProfDrainSTW() { rtInvokeOptionalHook(&gcHookProfDrain) }
