//go:build llgo && embedded && sched_none

package runtime

import "unsafe"

// Minimal single-goroutine Return-Flag EH state accessors for bare-metal
// -scheduler=none targets (Cortex-M, RISC-V 32, AArch64-none, AVR).

var (
	ehCallDepth  uint32
	ehBareUnwind unsafe.Pointer
	ehBareSlot   unsafe.Pointer
	ehBarePanic  unsafe.Pointer
	ehBareFreeEx unsafe.Pointer
	ehBareFreeN  uint32
)

//go:nosplit
//go:nowritebarrierrec
func ehGetUnwind() unsafe.Pointer { return ehBareUnwind }

//go:nosplit
//go:nowritebarrierrec
func ehSetUnwindRaw(p unsafe.Pointer) { ehBareUnwind = p }

//go:nosplit
//go:nowritebarrierrec
func ehGetSlot() unsafe.Pointer { return ehBareSlot }

//go:nosplit
//go:nowritebarrierrec
func ehSetSlot(p unsafe.Pointer) { ehBareSlot = p }

//go:nosplit
//go:nowritebarrierrec
func ehGetPanic() unsafe.Pointer { return ehBarePanic }

//go:nosplit
//go:nowritebarrierrec
func ehSetPanic(p unsafe.Pointer) { ehBarePanic = p }

//go:nosplit
//go:nowritebarrierrec
func ehGetDepth() uint32 { return ehCallDepth }

//go:nosplit
//go:nowritebarrierrec
func ehSetDepth(d uint32) { ehCallDepth = d }

//go:nosplit
//go:nowritebarrierrec
func ehPopFreeEx() *llgoException {
	if ex := (*llgoException)(ehBareFreeEx); ex != nil {
		ehBareFreeEx = unsafe.Pointer(ex.nextFree)
		if ehBareFreeN > 0 {
			ehBareFreeN--
		}
		return ex
	}
	return nil
}

//go:nosplit
//go:nowritebarrierrec
func ehPushFreeEx(ex *llgoException) {
	if ehBareFreeN >= ehFreeExCap {
		return
	}
	ex.nextFree = (*llgoException)(ehBareFreeEx)
	ehBareFreeEx = unsafe.Pointer(ex)
	ehBareFreeN++
}

//go:nosplit
//go:nowritebarrierrec
func ehSaveAndClear() (unsafe.Pointer, unsafe.Pointer) {
	prevPanic, prevSlot := ehBarePanic, ehBareSlot
	ehBarePanic, ehBareSlot, ehBareUnwind = nil, nil, nil
	ehCallDepth, gTLS.ehPending = 0, 0
	return prevPanic, prevSlot
}

//go:nosplit
//go:nowritebarrierrec
func ehRestore(prevPanic, prevSlot unsafe.Pointer) {
	ehBarePanic, ehBareSlot = prevPanic, prevSlot
}

//go:nosplit
//go:nowritebarrierrec
func ehResetRoot(mp *mState) {
	_ = mp
	ehBarePanic, ehBareSlot, ehBareUnwind = nil, nil, nil
	ehCallDepth, gTLS.ehPending = 0, 0
}

//go:nosplit
func ehScanFallbackRoots() {
	if ehBareUnwind != nil {
		ehScanPanicPtr(ehBareUnwind)
	}
	if ehBarePanic != nil {
		ehScanPanicPtr(ehBarePanic)
	}
	if ehBareSlot != nil {
		ehScanSlotChain(ehBareSlot)
	}
	for e := (*llgoException)(ehBareFreeEx); e != nil; e = e.nextFree {
		gcShade(unsafe.Pointer(e))
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehTryPauseStepResume(ex *llgoException) bool {
	_ = ex
	return false
}

//go:nosplit
func ehHasWorkAndSchedule() {}

// Coroutine-defer suspension no-op hooks for single-goroutine bare-metal.

//go:nosplit
func goexitDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return 0
}

//go:nosplit
func panicDeferResume(tls, frame, retOut unsafe.Pointer) int32 {
	_, _, _ = tls, frame, retOut
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedPanicDefer(e *llgoException, fromDeferChain uint16) { _, _ = e, fromDeferChain }

//go:nosplit
//go:nowritebarrierrec
func ehWrapSuspendedGoexitDefer(e *llgoException) { _ = e }

//go:nosplit
//go:nowritebarrierrec
func ehClearDeferChainWrapHost(frame unsafe.Pointer) { _ = frame }

//go:nosplit
//go:nowritebarrierrec
func ehSupersedePanicDeferChild(frame unsafe.Pointer, isChain bool) { _, _ = frame, isChain }

//go:noinline
func ehSupersedePanicDeferNative(isChain bool) { _ = isChain }

//go:nosplit
func ehFreePanicDeferWrapIf(frame unsafe.Pointer, resumePC uintptr) { _, _ = frame, resumePC }

//go:nosplit
//go:nowritebarrierrec
func ehAttachDStackPopIf(susp, frame unsafe.Pointer) bool { _, _ = susp, frame; return false }
