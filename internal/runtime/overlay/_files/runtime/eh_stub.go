//go:build llgo && !darwin && !linux && !(windows && amd64)

package runtime

import "unsafe"

// Fallback panic/EH hooks for freestanding, Wasm, and Windows targets without
// Itanium libunwind DWARF personality support.

//go:linkname ehPersonality __llgo_eh_personality
//go:nosplit
func ehPersonality(version int32) int32 {
	_ = version
	return 0
}

//go:linkname ehEnterLpad __llgo_eh_enter_lpad
//go:nosplit
//go:nowritebarrierrec
func ehEnterLpad(slot, ex unsafe.Pointer) {
	_, _ = slot, ex
}

//go:linkname ehEndCatch __llgo_eh_end_catch
//go:nosplit
//go:nowritebarrierrec
func ehEndCatch(slot unsafe.Pointer) bool {
	_ = slot
	return false
}

//go:linkname ehUnwindResume _Unwind_Resume
//go:nosplit
func ehUnwindResume(ex unsafe.Pointer) {
	_ = ex
	rtFatalWrite("fatal error: unexpected _Unwind_Resume on non-DWARF target\n")
	osExit(2)
}

//go:noinline
//go:nosplit
func ehRaisePanicVal(ef efaceWord) {
	ehWriteStr("panic: ")
	ehPrintPanicVal(ef)
	ehWriteStr("\n")
	osExit(2)
}

func gopanic(e any) {
	if e == nil {
		e = new(PanicNilError)
	}
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

func gorecover() any { return nil }

func gorecoverDefer() any { return nil }

//go:nosplit
func ehIsGoException(raw unsafe.Pointer) bool { _ = raw; return false }

//go:nosplit
func ehIsFaultException(raw unsafe.Pointer) bool { _ = raw; return false }

//go:nosplit
func ehUnlinkAndCrashUncaught(raw unsafe.Pointer) { _ = raw; osExit(2) }

//go:nosplit
func ehActivePanicPtr() unsafe.Pointer { return nil }

//go:nosplit
func ehInUnwind() bool { return false }

//go:nosplit
func ehScanPanicPtr(raw unsafe.Pointer) { _ = raw }

//go:nosplit
func ehScanRoots() {}

//go:nosplit
func ehRaiseGoexit() bool { return false }

//go:nosplit
func ehCatchGoexit() {}

//go:nosplit
func ehCatchStepResume() {}

//go:nosplit
func ehRethrow(exRaw unsafe.Pointer) { _ = exRaw }

//go:nosplit
func ehFinishOrCrashUnwind(exRaw unsafe.Pointer) { _ = exRaw }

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
func ehSupersedePanicDeferChild(frame unsafe.Pointer, isChain bool) { _, _ = frame, isChain }

//go:noinline
func ehSupersedePanicDeferNative(isChain bool) { _ = isChain }

//go:noinline
func ehDirectHostMatchesOwnerFP(wantFP uintptr) bool { _ = wantFP; return false }

//go:nosplit
func ehFreePanicDeferWrapIf(frame unsafe.Pointer, resumePC uintptr) { _, _ = frame, resumePC }

//go:nosplit
//go:nowritebarrierrec
func ehAttachDStackPopIf(susp, frame unsafe.Pointer) bool { _, _ = susp, frame; return false }

//go:nosplit
func ehSaveAndClear() (unsafe.Pointer, unsafe.Pointer) { return nil, nil }

const (
	ehWrapNoTok               uint32 = ^uint32(0)
	ehWrapKindDeferUnwind     uint32 = 1
	ehWrapKindCoroRecoverWrap uint32 = 2
	ehWrapKindSingleBody      uint32 = 3
	ehWrapKindTransparent     uint32 = 4
)

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrap(kind uint32) uint32 { _ = kind; return ehWrapNoTok }

//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrapWithCaller(kind uint32) uint32 { _ = kind; return ehWrapNoTok }

//go:nosplit
//go:nowritebarrierrec
func ehLeaveWrap(tok uint32) { _ = tok }

//go:nosplit
//go:nowritebarrierrec
func ehWrapCursorKind(mp *mState, cursor *uint32, fp uintptr) uint32 {
	_, _, _ = mp, cursor, fp
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapCursorKindDesc(mp *mState, cursor *uint32, fp uintptr) uint32 {
	_, _, _ = mp, cursor, fp
	return 0
}

//go:nosplit
//go:nowritebarrierrec
func ehFilterSingleBodyPCs(mp *mState, pcs, entries, fps *uintptr, n int) int {
	_, _, _, _ = mp, pcs, entries, fps
	return n
}

//go:nosplit
//go:nowritebarrierrec
func ehWrapMaxFP(mp *mState) uintptr { _ = mp; return 0 }

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedDeferUnwind(mp *mState, fp uintptr) bool { _, _ = mp, fp; return false }

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedCoroRecoverWrap(mp *mState, fp uintptr) bool { _, _ = mp, fp; return false }

//go:nosplit
//go:nowritebarrierrec
func ehIsMarkedSingleBody(mp *mState, fp uintptr) bool { _, _ = mp, fp; return false }

//go:nosplit
//go:nowritebarrierrec
func ehWrapSaveFence(mp *mState) uint64 { _ = mp; return 0 }

//go:nosplit
//go:nowritebarrierrec
func ehWrapRestoreFence(mp *mState, fence uint64) { _, _ = mp, fence }

//go:nosplit
//go:nowritebarrierrec
func ehWrapReset(mp *mState) { _ = mp }

//go:nosplit
func ehWrapRelease(mp *mState) { _ = mp }

//go:nosplit
func ehRestore(prevPanic, prevSlot unsafe.Pointer) { _, _ = prevPanic, prevSlot }

//go:nosplit
func ehBacktraceSupported() bool { return false }

//go:nosplit
func ehBacktrace(skip int, pcs, entries *uintptr, maxFrames, maxEntries int) int {
	_, _, _, _, _ = skip, pcs, entries, maxFrames, maxEntries
	return 0
}

//go:nosplit
func ehBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	_, _, _, _, _, _ = skip, pcs, entries, fps, maxFrames, maxEntries
	return 0
}

//go:nosplit
func winInitEH() {}
