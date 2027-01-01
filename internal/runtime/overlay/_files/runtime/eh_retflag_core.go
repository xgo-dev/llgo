//go:build llgo

package runtime

import "unsafe"

// Unified Tier-2 Return-Flag exception handling core shared across all targets
// (Darwin, Linux, Windows, WebAssembly, and bare-metal embedded). Native OS
// targets pair this core with thin Tier-3 C++/hardware-fault bridges in
// eh_bridge_unix.go and eh_bridge_windows.go.

const (
	llgoExceptionClass uint64 = 0x4C4C474F474F4548 // "LLGOGOEH"

	ehFlagRecovered    uint32 = 1 << 0
	ehFlagRepanicked   uint32 = 1 << 1
	ehFlagGoexit       uint32 = 1 << 2
	ehFlagGoexitCaught uint32 = 1 << 3
	ehFlagGoexitCarry  uint32 = 1 << 4
	ehFlagCoroPause    uint32 = 1 << 5
	ehFlagFault        uint32 = 1 << 6
	ehFlagForeignCxx   uint32 = 1 << 7
	ehFlagFallback     uint32 = 1 << 8
	ehFlagHasTrace     uint32 = 1 << 9
	ehFlagFaultTrace   uint32 = 1 << 10
	ehFlagHasPanicRing uint32 = 1 << 11
	ehFlagShared       uint32 = 1 << 12
	ehFlagFreed        uint32 = 1 << 13

	ehSlotFlagGoexitActive   uint16 = 1 << 0
	ehSlotFlagSuperseded     uint16 = 1 << 1
	ehSlotFlagFromDeferChain uint16 = 1 << 2

	ehFreeExCap     uint32 = 4
	ehMaxPanicChain        = 64
)

// llgoException is the single canonical Go panic / Goexit / foreign-C++
// exception carrier across all targets. On Unix and Win64, hdr matches the
// 32-byte Itanium _Unwind_Exception prefix for Tier-3 C++/fault bridges; on
// Wasm and bare-metal embedded, hdr and tail are zero-sized.
type llgoException struct {
	hdr           ehPlatformHeader
	panicVal      efaceWord
	prevPanic     *llgoException
	nextFree      *llgoException
	foreignObj    unsafe.Pointer
	overflowTrace unsafe.Pointer
	flags         uint32
	tail          ehPlatformTail
}

// llgoEHSlot fits strictly inside the lowered stack-allocated eh_slot
// (16B on 16-bit AVR, 32B on 32-bit targets, 64B on 64-bit targets).
type llgoEHSlot struct {
	ex          *llgoException
	prevPanic   *llgoException
	prevSlot    *llgoEHSlot
	savedGoexit *llgoException
	panicWrap   unsafe.Pointer
	ownerDepth  uint32
	flags       uint16
}

// Static OOM fallback exception (used only when rtAllocZeroed returns nil).
var (
	ehFallbackEx   llgoException
	ehFallbackUsed uint8
)

//go:nosplit
//go:nowritebarrierrec
func ehAllocException() *llgoException {
	if ex := ehPopFreeEx(); ex != nil {
		*ex = llgoException{}
		ehInitHeader(ex)
		return ex
	}
	if raw := rtAllocZeroed(unsafe.Sizeof(llgoException{})); raw != nil {
		ex := (*llgoException)(raw)
		ehInitHeader(ex)
		return ex
	}
	if ehFallbackUsed == 0 {
		ehFallbackUsed = 1
		ehFallbackEx = llgoException{flags: ehFlagFallback}
		ehInitHeader(&ehFallbackEx)
		return &ehFallbackEx
	}
	return nil
}

//go:nosplit
//go:nowritebarrierrec
func ehFreeException(ex *llgoException) {
	if ex == nil || ex.flags&ehFlagFreed != 0 {
		return
	}
	if ex.flags&(ehFlagFault|ehFlagFaultTrace|ehFlagHasPanicRing) != 0 {
		rtClearPanicTrace(unsafe.Pointer(ex))
		ex.flags &^= ehFlagFault | ehFlagFaultTrace | ehFlagHasPanicRing
	}
	// Exceptions shared across nested panic chains or suspended coroutine wrap
	// frames are reclaimed by GC rather than recycled into the per-M freelist,
	// preventing cross-M UAF, premature zeroing, or double-free cycles.
	if ex.flags&ehFlagShared != 0 {
		return
	}
	isFB := ex.flags&ehFlagFallback != 0
	*ex = llgoException{flags: ehFlagFreed}
	if isFB {
		ehFallbackUsed = 0
		return
	}
	ehPushFreeEx(ex)
}

// ehConvertToGoexit converts a recovered panic carrier carrying an active
// Goexit into a pure Goexit carrier, clearing any recorded panic-origin trace
// before overwriting ex.flags.
//
//go:nosplit
//go:nowritebarrierrec
func ehConvertToGoexit(ex *llgoException) {
	if ex == nil {
		return
	}
	if ex.flags&(ehFlagFault|ehFlagFaultTrace|ehFlagHasPanicRing) != 0 {
		rtClearPanicTrace(unsafe.Pointer(ex))
	}
	ex.prevPanic = nil
	ex.flags = (ex.flags & (ehFlagFallback | ehFlagShared)) | ehFlagGoexit
	ex.panicVal = efaceWord{}
	ex.overflowTrace = nil
}

//go:nosplit
//go:nowritebarrierrec
func ehInPanicChain(head, target *llgoException) bool {
	for cur, steps := head, 0; cur != nil && steps < ehMaxPanicChain; cur, steps = cur.prevPanic, steps+1 {
		if cur == target {
			return true
		}
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehSlotChainRefs(target *llgoException) bool {
	for s, steps := (*llgoEHSlot)(ehGetSlot()), 0; s != nil && steps < ehMaxPanicChain; s, steps = s.prevSlot, steps+1 {
		if s.ex == target || s.prevPanic == target || s.savedGoexit == target {
			return true
		}
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehReleaseEx(ex *llgoException) {
	for steps := 0; ex != nil && steps < ehMaxPanicChain; steps++ {
		if ehSlotChainRefs(ex) {
			return
		}
		prev := ex.prevPanic
		ehFreeException(ex)
		ex = prev
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehActivePanicPtr() unsafe.Pointer {
	return ehGetPanic()
}

//go:nosplit
//go:nowritebarrierrec
func ehInUnwind() bool {
	return gTLS.ehPending != 0 || ehGetUnwind() != nil || ehGetSlot() != nil || ehGetPanic() != nil
}

//go:nosplit
//go:nowritebarrierrec
func ehIsGoException(raw unsafe.Pointer) bool {
	return raw != nil && ehHasValidClass((*llgoException)(raw))
}

//go:nosplit
//go:nowritebarrierrec
func ehIsFaultException(raw unsafe.Pointer) bool {
	return ehIsGoException(raw) && ((*llgoException)(raw).flags&ehFlagFault) != 0
}

//go:nosplit
//go:nowritebarrierrec
func ehTakeUnwind() unsafe.Pointer {
	gTLS.ehPending = 0
	p := ehGetUnwind()
	ehSetUnwindRaw(nil)
	return p
}

//go:nosplit
//go:nowritebarrierrec
func ehSetUnwind(ex unsafe.Pointer) {
	ehSetUnwindRaw(ex)
	if ex != nil {
		gTLS.ehPending = 1
	} else {
		gTLS.ehPending = 0
	}
}

// ehBridgePrepareNative runs in mCStateGo on a C++->Go callback unwind edge
// before cgocallbackUnwind transitions m.cState back to InC/Idle: unwraps a
// foreign C++ exception (freeing the Go wrapper safely in mCStateGo) or resets
// private unwinder fields on a Go *llgoException.
//
//go:nosplit
//go:nowritebarrierrec
func ehBridgePrepareNative(exRaw unsafe.Pointer) unsafe.Pointer {
	if exRaw == nil {
		return nil
	}
	ex := (*llgoException)(exRaw)
	if ex.flags&ehFlagForeignCxx != 0 {
		foreign := ex.foreignObj
		ehFreeException(ex)
		return foreign
	}
	ehClearUnwindPrivate(ex)
	return exRaw
}

// ehResumeFaultOrSetUnwind continues unwinding from a defer frame when
// SetPanicOnFault is reachable: hardware faults re-enter Tier-3 forced unwind
// so they propagate past non-panicking callers, while normal Go panics use
// fast Tier-2 Return-Flag propagation.
//
//go:noinline
//go:nosplit
func ehResumeFaultOrSetUnwind(exRaw unsafe.Pointer) {
	if exRaw != nil {
		ex := (*llgoException)(exRaw)
		if ex.flags&ehFlagFault != 0 {
			ehBridgeResumeFault(ex)
			return
		}
	}
	ehSetUnwind(exRaw)
}

//go:linkname ehEnterLpad __llgo_eh_enter_lpad
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehEnterLpad(slot, ex unsafe.Pointer) {
	if slot == nil || ex == nil {
		return
	}
	ehPruneWrapOnEnterLpad()
	s := (*llgoEHSlot)(slot)
	e := (*llgoException)(ex)
	curSlot := (*llgoEHSlot)(ehGetSlot())
	curPanic := (*llgoException)(ehGetPanic())
	// Foreign C++ exception wrapper: run Go defers without exposing it to recover().
	if e.flags&ehFlagForeignCxx != 0 {
		if curSlot != s {
			s.prevSlot = curSlot
			s.prevPanic = curPanic
			s.ex = e
			s.savedGoexit = nil
			s.panicWrap = nil
			s.ownerDepth = ehGetDepth()
			s.flags = 0
			ehSetSlot(slot)
			ehSetPanic(nil)
		}
		return
	}
	if curSlot != s {
		s.prevSlot = curSlot
		s.prevPanic = curPanic
		s.ex = e
		s.savedGoexit = nil
		s.panicWrap = nil
		s.ownerDepth = ehGetDepth()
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
	s.flags &^= ehSlotFlagSuperseded | ehSlotFlagFromDeferChain
	if e.flags&(ehFlagGoexit|ehFlagGoexitCarry) != 0 {
		if oldEx != nil && oldEx != e && oldEx != s.savedGoexit && !ehInPanicChain(e, oldEx) {
			ehReleaseEx(oldEx)
		}
		if e.flags&ehFlagGoexit != 0 {
			if s.savedGoexit != nil && s.savedGoexit != e && !ehInPanicChain(e, s.savedGoexit) {
				ehReleaseEx(s.savedGoexit)
			}
			s.flags |= ehSlotFlagGoexitActive
			s.savedGoexit = e
			s.ex = e
			ehSetPanic(ex)
			return
		}
		s.flags |= ehSlotFlagGoexitActive
	} else if oldEx != nil && oldEx != e && oldEx != s.savedGoexit && !ehInPanicChain(e, oldEx) {
		ehReleaseEx(oldEx)
	}
	s.ex = e
	ehSetPanic(ex)
}

//go:linkname ehEndCatch __llgo_eh_end_catch
//go:nosplit
//go:nowritebarrierrec
func ehEndCatch(slot unsafe.Pointer) bool {
	if slot == nil {
		return false
	}
	s := (*llgoEHSlot)(slot)
	e := s.ex
	prevPanic := s.prevPanic
	prevSlot := s.prevSlot
	savedGoexit := s.savedGoexit
	goexitActive := s.flags&ehSlotFlagGoexitActive != 0
	superseded := s.flags&ehSlotFlagSuperseded != 0
	var fromDeferChain uint16
	if s.flags&ehSlotFlagFromDeferChain != 0 {
		fromDeferChain = 1
	}

	if ehGetSlot() == slot {
		ehSetSlot(unsafe.Pointer(prevSlot))
	}
	ehSetPanic(unsafe.Pointer(prevPanic))
	*s = llgoEHSlot{}

	if superseded && !goexitActive {
		if fromDeferChain == 0 {
			ehClearDeferChainWrapHost(gTLS.suspFrame)
		}
		if savedGoexit != nil && savedGoexit != e {
			ehReleaseEx(savedGoexit)
		}
		if e != nil {
			ehReleaseEx(e)
		}
		return true
	}

	if e != nil && e.flags&ehFlagForeignCxx != 0 {
		return false
	}

	if gTLS.suspFrame != nil && e != nil && e.flags&ehFlagGoexit == 0 && (e.flags&ehFlagRecovered == 0 || !goexitActive) {
		if goexitActive {
			e.flags |= ehFlagGoexitCarry
		}
		if savedGoexit != nil && savedGoexit != e {
			ehReleaseEx(savedGoexit)
		}
		ehWrapSuspendedPanicDefer(e, fromDeferChain)
		return true
	}

	if gTLS.suspFrame != nil && (goexitActive || (e != nil && e.flags&ehFlagGoexit != 0)) {
		gx := savedGoexit
		if gx == nil {
			gx = e
		}
		if e != nil && e != gx {
			ehReleaseEx(e)
		}
		if gx != nil {
			ehConvertToGoexit(gx)
		}
		ehWrapSuspendedGoexitDefer(gx)
		return true
	}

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
			ehConvertToGoexit(e)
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

//go:noinline
//go:nosplit
func ehRaisePanicVal(ef efaceWord) {
	ex := ehAllocException()
	if ex == nil {
		ehWriteStr("panic: ")
		ehPrintPanicVal(ef)
		ehWriteStr("\n")
		osExit(2)
	}
	ex.panicVal = ef
	// Link nested/repanicked exception onto active defer slot if present.
	if slotRaw := ehGetSlot(); slotRaw != nil {
		slot := (*llgoEHSlot)(slotRaw)
		if prevEx := slot.ex; prevEx != nil && prevEx != ex && prevEx.flags&(ehFlagGoexit|ehFlagForeignCxx) == 0 {
			prevEx.flags |= ehFlagShared
			ex.prevPanic = prevEx
			if prevEx.flags&ehFlagRecovered != 0 &&
				prevEx.panicVal.typ == ef.typ &&
				prevEx.panicVal.data == ef.data {
				prevEx.flags |= ehFlagRepanicked
			}
		}
	}
	ehCaptureInlineTrace(ex)
	ehSetUnwind(unsafe.Pointer(ex))
}

//go:noinline
//go:nosplit
func ehRaiseGoexit() bool {
	ex := ehAllocException()
	if ex == nil {
		osExit(0)
		return true
	}
	ex.flags |= ehFlagGoexit
	ehSetUnwind(unsafe.Pointer(ex))
	return true
}

//go:nosplit
//go:nowritebarrierrec
func ehRethrow(exRaw unsafe.Pointer) {
	if exRaw == nil {
		return
	}
	ex := (*llgoException)(exRaw)
	ehClearUnwindPrivate(ex)
	ex.flags &^= ehFlagCoroPause
	ehSetUnwind(exRaw)
}

//go:nosplit
func ehCheckUncaught() {
	if gTLS.ehPending == 0 && ehGetUnwind() == nil {
		return
	}
	raw := ehTakeUnwind()
	if raw == nil {
		return
	}
	ex := (*llgoException)(raw)
	if ex.flags&ehFlagGoexit != 0 {
		ehReleaseEx(ex)
		ehHasWorkAndSchedule()
		osExit(0)
		return
	}
	ehPrintUncaughtAndExit(ex)
}

func gopanic(e any) {
	if e == nil {
		e = new(PanicNilError)
	}
	ehRaisePanicVal(*(*efaceWord)(unsafe.Pointer(&e)))
}

// ehRecoverDirect implements Go's direct-defer recover() semantics in O(1)
// using the per-M / global direct-defer call depth counter without stack walks,
// symbol tables, or PCLN lookups.
//
//go:noinline
//go:nosplit
func ehRecoverDirect(fromDeferThunk bool) any {
	slot := (*llgoEHSlot)(ehGetSlot())
	if slot == nil {
		return nil
	}
	curDepth := ehGetDepth()
	if fromDeferThunk {
		for slot != nil && slot.ownerDepth == curDepth {
			if slot.flags&ehSlotFlagGoexitActive != 0 ||
				slot.ex == nil ||
				slot.ex.flags&(ehFlagGoexit|ehFlagForeignCxx) != 0 ||
				slot.ex.flags&ehFlagRecovered == 0 {
				return nil
			}
			slot = slot.prevSlot
			for slot != nil && slot.flags&ehSlotFlagSuperseded != 0 && slot.flags&ehSlotFlagGoexitActive == 0 {
				slot = slot.prevSlot
			}
		}
		if slot == nil {
			return nil
		}
	}
	if curDepth != slot.ownerDepth+1 {
		return nil
	}
	e := slot.ex
	if e == nil || e.flags&(ehFlagGoexit|ehFlagRecovered|ehFlagForeignCxx) != 0 {
		return nil
	}
	e.flags |= ehFlagRecovered
	ef := e.panicVal
	return *(*any)(unsafe.Pointer(&ef))
}

//go:noinline
//go:nosplit
func rtFrameAddress() uintptr { return 0 }

//go:noinline
func gorecover() any {
	return ehRecoverDirect(false)
}

//go:noinline
func gorecoverDefer() any {
	return ehRecoverDirect(true)
}

//go:nosplit
func ehCatchGoexit() {
	ex := (*llgoException)(ehActivePanicPtr())
	if ex == nil {
		return
	}
	if ex.flags&ehFlagGoexit != 0 {
		ex.flags |= ehFlagGoexitCaught
		return
	}
	if ex.flags&ehFlagRecovered == 0 {
		ehPrintUncaughtAndExit(ex)
	}
}

//go:nosplit
func ehCatchStepResume() {
	ex := (*llgoException)(ehActivePanicPtr())
	if ex == nil {
		return
	}
	if ehTryPauseStepResume(ex) {
		return
	}
	ehCatchGoexit()
}

//go:nosplit
func ehFinishOrCrashUnwind(exRaw unsafe.Pointer) {
	if exRaw == nil {
		return
	}
	ex := (*llgoException)(exRaw)
	if ex.flags&ehFlagGoexit != 0 {
		ehReleaseEx(ex)
		return
	}
	ehPrintUncaughtAndExit(ex)
}

//go:nosplit
func ehUnlinkAndCrashUncaught(raw unsafe.Pointer) {
	if !ehIsGoException(raw) {
		return
	}
	ex := (*llgoException)(raw)
	if ex.flags&ehFlagForeignCxx != 0 {
		return
	}
	ehPrintUncaughtAndExit(ex)
}

//go:nosplit
//go:nowritebarrierrec
func ehScanPanicPtr(raw unsafe.Pointer) {
	if !ehIsGoException(raw) {
		return
	}
	for e := (*llgoException)(raw); e != nil; e = e.prevPanic {
		gcShade(unsafe.Pointer(e))
		if e.panicVal.data != nil {
			gcShade(e.panicVal.data)
		}
		if e.overflowTrace != nil {
			gcShade(e.overflowTrace)
		}
	}
}

//go:nosplit
//go:nowritebarrierrec
func ehScanSlotChain(slotRaw unsafe.Pointer) {
	for s := (*llgoEHSlot)(slotRaw); s != nil; s = s.prevSlot {
		if s.ex != nil {
			ehScanPanicPtr(unsafe.Pointer(s.ex))
		}
		if s.prevPanic != nil {
			ehScanPanicPtr(unsafe.Pointer(s.prevPanic))
		}
		if s.savedGoexit != nil {
			ehScanPanicPtr(unsafe.Pointer(s.savedGoexit))
		}
	}
}

//go:nosplit
func ehScanRoots() {
	if ehFallbackUsed != 0 {
		ehScanPanicPtr(unsafe.Pointer(&ehFallbackEx))
	}
	ehScanFallbackRoots()
}
