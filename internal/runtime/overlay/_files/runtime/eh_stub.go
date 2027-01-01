//go:build llgo && !darwin && !linux && !(windows && amd64)

package runtime

import "unsafe"

// Return-flag panic / defer / recover runtime for targets where
// target.Spec.UsesReturnFlagEH() is true: WebAssembly (wasip1/wasm, js/wasm),
// bare-metal embedded targets (Cortex-M, RISC-V, AArch64-none, AVR), and
// non-amd64 Windows (windows/386, windows/arm64). Works without libunwind,
// DWARF unwind tables, C++ ABI personalities, or Wasm EH proposals; targets
// where ehReturnFlagEnabled is false fall back to direct panic-and-exit.

const (
	ehFlagRecovered    uint8 = 1 << 0
	ehFlagGoexit       uint8 = 1 << 1
	ehFlagGoexitCaught uint8 = 1 << 2
	ehFlagGoexitCarry  uint8 = 1 << 3
	ehFlagCoroPause    uint8 = 1 << 4
	ehFlagFallback     uint8 = 1 << 5

	ehSlotFlagGoexitActive uint8 = 1 << 0
)

type llgoFSException struct {
	panicVal     efaceWord
	prevInFlight *llgoFSException
	prevPanic    *llgoFSException
	flags        uint8
}

// llgoFSEHSlot fits strictly inside the lowered stack-allocated eh_slot
// (16B on 16-bit AVR, 32B on 32-bit freestanding, 64B on 64-bit).
type llgoFSEHSlot struct {
	ex          *llgoFSException
	prevPanic   *llgoFSException
	prevSlot    *llgoFSEHSlot
	savedGoexit *llgoFSException
	ownerDepth  uint32
	flags       uint8
}

var (
	ehUnwindPtr    unsafe.Pointer
	ehCallDepth    uint32
	ehInFlight     *llgoFSException
	ehFreeEx       *llgoFSException
	ehFallbackEx   llgoFSException
	ehFallbackUsed uint8
)

//go:nosplit
func ehAllocException() *llgoFSException {
	if ehFreeEx != nil {
		ex := ehFreeEx
		ehFreeEx = ex.prevInFlight
		*ex = llgoFSException{}
		return ex
	}
	if raw := rtAllocZeroed(unsafe.Sizeof(llgoFSException{})); raw != nil {
		return (*llgoFSException)(raw)
	}
	if ehFallbackUsed == 0 {
		ehFallbackUsed = 1
		ehFallbackEx = llgoFSException{flags: ehFlagFallback}
		return &ehFallbackEx
	}
	return nil
}

//go:nosplit
//go:nowritebarrierrec
func ehFreeException(ex *llgoFSException) {
	if ex == nil {
		return
	}
	isFB := ex.flags&ehFlagFallback != 0
	*ex = llgoFSException{}
	if isFB {
		ehFallbackUsed = 0
		return
	}
	ex.prevInFlight = ehFreeEx
	ehFreeEx = ex
}

//go:nosplit
func ehLinkInFlight(ex *llgoFSException) {
	if ex == nil {
		return
	}
	ex.prevInFlight, ehInFlight = ehInFlight, ex
}

//go:nosplit
//go:nowritebarrierrec
func ehUnlinkInFlight(ex *llgoFSException) {
	if ex == nil {
		return
	}
	if ehInFlight == ex {
		ehInFlight, ex.prevInFlight = ex.prevInFlight, nil
		return
	}
	for cur := ehInFlight; cur != nil; cur = cur.prevInFlight {
		if cur.prevInFlight == ex {
			cur.prevInFlight, ex.prevInFlight = ex.prevInFlight, nil
			return
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehReleaseEx(ex *llgoFSException) {
	if ex == nil {
		return
	}
	ehUnlinkInFlight(ex)
	ehFreeException(ex)
}

//go:linkname ehPersonality __llgo_eh_personality
//go:nosplit
func ehPersonality(version int32) int32 {
	_ = version
	return 0
}

//go:linkname ehEnterLpad __llgo_eh_enter_lpad
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehEnterLpad(slot, ex unsafe.Pointer) {
	if !ehReturnFlagEnabled || slot == nil || ex == nil {
		return
	}
	s := (*llgoFSEHSlot)(slot)
	e := (*llgoFSException)(ex)
	curSlot := (*llgoFSEHSlot)(ehGetSlot())
	curPanic := (*llgoFSException)(ehGetPanic())
	if curSlot != s {
		s.prevSlot = curSlot
		s.prevPanic = curPanic
		s.ex = e
		s.savedGoexit = nil
		s.ownerDepth = ehCallDepth
		s.flags = 0
		if e.flags&(ehFlagGoexit|ehFlagGoexitCarry) != 0 {
			s.flags |= ehSlotFlagGoexitActive
			s.savedGoexit = e
		}
		ehSetSlot(slot)
		ehSetPanic(ex)
		return
	}
	oldEx := s.ex
	if e.flags&(ehFlagGoexit|ehFlagGoexitCarry) != 0 {
		if oldEx != nil && oldEx != e && oldEx != s.savedGoexit {
			ehReleaseEx(oldEx)
		}
		if e.flags&ehFlagGoexit != 0 {
			if s.savedGoexit != nil && s.savedGoexit != e {
				ehReleaseEx(s.savedGoexit)
			}
			s.flags |= ehSlotFlagGoexitActive
			s.savedGoexit = e
			s.ex = e
			ehSetPanic(ex)
			return
		}
		s.flags |= ehSlotFlagGoexitActive
	} else if oldEx != nil && oldEx != e && oldEx != s.savedGoexit {
		ehReleaseEx(oldEx)
	}
	s.ex = e
	ehSetPanic(ex)
}

//go:linkname ehEndCatch __llgo_eh_end_catch
//go:nosplit
//go:nowritebarrierrec
func ehEndCatch(slot unsafe.Pointer) bool {
	if !ehReturnFlagEnabled || slot == nil {
		return false
	}
	s := (*llgoFSEHSlot)(slot)
	e := s.ex
	prevPanic := s.prevPanic
	prevSlot := s.prevSlot
	goexitActive := s.flags&ehSlotFlagGoexitActive != 0
	savedGoexit := s.savedGoexit
	if ehGetSlot() == slot {
		ehSetSlot(unsafe.Pointer(prevSlot))
	}
	ehSetPanic(unsafe.Pointer(prevPanic))
	*s = llgoFSEHSlot{}

	if e != nil && e.flags&ehFlagCoroPause != 0 {
		e.flags &^= ehFlagCoroPause
		if savedGoexit != nil && savedGoexit != e {
			ehReleaseEx(savedGoexit)
		}
		return true
	}

	if e != nil && e.flags&ehFlagGoexit != 0 {
		if savedGoexit != nil && savedGoexit != e {
			ehReleaseEx(savedGoexit)
		}
		if e.flags&ehFlagGoexitCaught != 0 {
			ehReleaseEx(e)
			return true
		}
		return false
	}

	if e != nil && e.flags&ehFlagRecovered != 0 {
		if goexitActive || e.flags&ehFlagGoexitCarry != 0 {
			if savedGoexit != nil && savedGoexit != e {
				ehReleaseEx(savedGoexit)
			}
			e.flags = (e.flags & ehFlagFallback) | ehFlagGoexit
			e.panicVal = efaceWord{}
			return false
		}
		ehReleaseEx(e)
		return true
	}

	if goexitActive && e != nil && e.flags&ehFlagGoexit == 0 {
		e.flags |= ehFlagGoexitCarry
	}
	if savedGoexit != nil && savedGoexit != e {
		ehReleaseEx(savedGoexit)
	}
	return false
}

//go:linkname ehUnwindResume _Unwind_Resume
//go:nosplit
func ehUnwindResume(ex unsafe.Pointer) {
	if ehReturnFlagEnabled && ex != nil {
		ehUnwindPtr = ex
		return
	}
	rtFatalWrite("fatal error: unexpected _Unwind_Resume on non-DWARF target\n")
	osExit(2)
}

//go:noinline
//go:nosplit
func ehRaisePanicVal(ef efaceWord) {
	if ehReturnFlagEnabled {
		if ex := ehAllocException(); ex != nil {
			ex.panicVal = ef
			ehLinkInFlight(ex)
			ehUnwindPtr = unsafe.Pointer(ex)
			return
		}
	}
	ehWriteStr("panic: ")
	ehPrintPanicVal(ef)
	ehWriteStr("\n")
	osExit(2)
}

//go:nosplit
func ehCheckUncaught() {
	raw := ehUnwindPtr
	if raw == nil {
		return
	}
	ehUnwindPtr = nil
	ex := (*llgoFSException)(raw)
	isGoexit := ex.flags&ehFlagGoexit != 0
	ef := ex.panicVal
	ehReleaseEx(ex)
	if isGoexit {
		ehHasWorkAndSchedule()
		osExit(0)
		return
	}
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

//go:noinline
func ehRecoverDirect(fromDeferThunk bool) any {
	if !ehReturnFlagEnabled {
		return nil
	}
	slot := (*llgoFSEHSlot)(ehGetSlot())
	if slot == nil {
		return nil
	}
	curDepth := ehCallDepth
	if fromDeferThunk {
		for slot != nil && slot.ownerDepth == curDepth &&
			slot.ex != nil && slot.ex.flags&ehFlagGoexit == 0 &&
			slot.ex.flags&ehFlagRecovered != 0 {
			slot = slot.prevSlot
		}
		if slot == nil {
			return nil
		}
	}
	if curDepth != slot.ownerDepth+1 {
		return nil
	}
	e := slot.ex
	if e == nil || e.flags&(ehFlagGoexit|ehFlagRecovered) != 0 {
		return nil
	}
	e.flags |= ehFlagRecovered
	ef := e.panicVal
	return *(*any)(unsafe.Pointer(&ef))
}

//go:noinline
func gorecover() any {
	return ehRecoverDirect(false)
}

//go:noinline
func gorecoverDefer() any {
	return ehRecoverDirect(true)
}

//go:nosplit
func ehIsGoException(raw unsafe.Pointer) bool {
	return ehReturnFlagEnabled && raw != nil
}

//go:nosplit
func ehIsFaultException(raw unsafe.Pointer) bool { _ = raw; return false }

//go:nosplit
func ehUnlinkAndCrashUncaught(raw unsafe.Pointer) {
	if ehReturnFlagEnabled && raw != nil {
		ex := (*llgoFSException)(raw)
		ef := ex.panicVal
		ehReleaseEx(ex)
		ehWriteStr("panic: ")
		ehPrintPanicVal(ef)
		ehWriteStr("\n")
	}
	osExit(2)
}

//go:nosplit
func ehActivePanicPtr() unsafe.Pointer {
	return ehGetPanic()
}

//go:nosplit
func ehInUnwind() bool {
	return ehUnwindPtr != nil || ehGetSlot() != nil || ehGetPanic() != nil
}

//go:nosplit
func ehScanPanicPtr(raw unsafe.Pointer) {
	if raw == nil {
		return
	}
	for e := (*llgoFSException)(raw); e != nil; e = e.prevPanic {
		gcShade(unsafe.Pointer(e))
		if e.panicVal.data != nil {
			gcShade(e.panicVal.data)
		}
	}
}

//go:nosplit
func ehScanRoots() {
	if p := ehUnwindPtr; p != nil {
		ehScanPanicPtr(p)
	}
	if p := ehGetPanic(); p != nil {
		ehScanPanicPtr(p)
	}
	for e := ehInFlight; e != nil; e = e.prevInFlight {
		ehScanPanicPtr(unsafe.Pointer(e))
	}
	for e := ehFreeEx; e != nil; e = e.prevInFlight {
		gcShade(unsafe.Pointer(e))
	}
}

//go:noinline
//go:nosplit
func ehRaiseGoexit() bool {
	if !ehReturnFlagEnabled {
		return false
	}
	ex := ehAllocException()
	if ex == nil {
		osExit(0)
		return true
	}
	ex.flags |= ehFlagGoexit
	ehLinkInFlight(ex)
	ehUnwindPtr = unsafe.Pointer(ex)
	return true
}

//go:nosplit
func ehCatchGoexit() {
	ex := (*llgoFSException)(ehActivePanicPtr())
	if ex == nil {
		return
	}
	if ex.flags&ehFlagGoexit != 0 {
		ex.flags |= ehFlagGoexitCaught
		return
	}
	if ex.flags&ehFlagRecovered == 0 {
		ef := ex.panicVal
		ehReleaseEx(ex)
		ehWriteStr("panic: ")
		ehPrintPanicVal(ef)
		ehWriteStr("\n")
		osExit(2)
	}
}

//go:nosplit
func ehCatchStepResume() {
	ex := (*llgoFSException)(ehActivePanicPtr())
	if ex == nil {
		return
	}
	if ehTryPauseStepResume(ex) {
		return
	}
	ehCatchGoexit()
}

//go:nosplit
func ehRethrow(exRaw unsafe.Pointer) {
	if !ehReturnFlagEnabled || exRaw == nil {
		return
	}
	ex := (*llgoFSException)(exRaw)
	ex.flags &^= ehFlagCoroPause
	ehUnwindPtr = exRaw
}

//go:nosplit
func ehFinishOrCrashUnwind(exRaw unsafe.Pointer) {
	if exRaw == nil {
		return
	}
	ex := (*llgoFSException)(exRaw)
	isGoexit := ex.flags&ehFlagGoexit != 0
	ef := ex.panicVal
	ehReleaseEx(ex)
	if !isGoexit {
		ehWriteStr("panic: ")
		ehPrintPanicVal(ef)
		ehWriteStr("\n")
		osExit(2)
	}
}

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
//go:nowritebarrierrec
func ehSaveAndClear() (unsafe.Pointer, unsafe.Pointer) {
	prevPanic, prevSlot := ehGetPanic(), ehGetSlot()
	ehSetPanic(nil)
	ehSetSlot(nil)
	return prevPanic, prevSlot
}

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
//go:nowritebarrierrec
func ehRestore(prevPanic, prevSlot unsafe.Pointer) {
	ehSetPanic(prevPanic)
	ehSetSlot(prevSlot)
}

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
