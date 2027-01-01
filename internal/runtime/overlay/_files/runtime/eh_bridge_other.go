//go:build llgo && !darwin && !linux && !(windows && amd64)

package runtime

import "unsafe"

// Freestanding and non-DWARF/non-Win64 platform hooks for the unified
// Return-Flag EH core (WebAssembly, bare-metal embedded, and secondary OSes).

type ehPlatformHeader struct{}
type ehPlatformTail struct{}

var ehFaultAnchorFlag uint32

//go:nosplit
//go:nowritebarrierrec
func ehInitHeader(ex *llgoException) { _ = ex }

//go:nosplit
//go:nowritebarrierrec
func ehClearUnwindPrivate(ex *llgoException) { _ = ex }

//go:nosplit
//go:nowritebarrierrec
func ehHasValidClass(ex *llgoException) bool { return ex != nil }

//go:nosplit
//go:nowritebarrierrec
func ehFaultLeafPC(raw unsafe.Pointer) uintptr { _ = raw; return 0 }

//go:nosplit
//go:nowritebarrierrec
func ehCaptureInlineTrace(ex *llgoException) { _ = ex }

//go:nosplit
func ehExceptionTracePCs(raw unsafe.Pointer) ([]uintptr, []uintptr) {
	_ = raw
	return nil, nil
}

//go:linkname ehPersonality __llgo_eh_personality
//go:nosplit
func ehPersonality(version int32) int32 {
	_ = version
	return 0
}

//go:linkname ehUnwindResume _Unwind_Resume
//go:nosplit
func ehUnwindResume(ex unsafe.Pointer) {
	if ex != nil {
		ehSetUnwind(ex)
		return
	}
	rtFatalWrite("fatal error: unexpected _Unwind_Resume on non-DWARF target\n")
	osExit(2)
}

//go:nosplit
//go:nowritebarrierrec
func ehPruneWrapOnEnterLpad() {}

//go:nosplit
//go:nowritebarrierrec
func ehBridgeCatchNative(rawEx unsafe.Pointer) unsafe.Pointer { return rawEx }

//go:nosplit
func ehBridgeRaiseNative(exRaw unsafe.Pointer) {
	if exRaw != nil {
		ehPrintUncaughtAndExit((*llgoException)(exRaw))
	}
}

//go:nosplit
func ehBridgeResumeFault(ex *llgoException) {
	if ex != nil {
		ehSetUnwind(unsafe.Pointer(ex))
	}
}

//go:noinline
//go:nosplit
func ehFaultAnchor() {}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehPrintUncaughtAndExit(ex *llgoException) {
	ehWriteStr("panic: ")
	if ex != nil {
		ehPrintPanicVal(ex.panicVal)
		ehReleaseEx(ex)
	} else {
		ehWriteStr("nil")
	}
	ehWriteStr("\n")
	osExit(2)
}

const (
	ehWrapNoTok               uint32 = ^uint32(0)
	ehWrapKindDeferUnwind     uint32 = 1
	ehWrapKindCoroRecoverWrap uint32 = 2
	ehWrapKindSingleBody      uint32 = 3
	ehWrapKindTransparent     uint32 = 4
	ehWrapKindCoroStop        uint32 = 5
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
func ehBacktraceUnwindWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	_, _, _, _, _, _ = skip, pcs, entries, fps, maxFrames, maxEntries
	return 0
}

//go:nosplit
func winInitEH() {}
