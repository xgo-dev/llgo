//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Coroutine recover-wrapper frame classifiers and direct-host FP matcher for
// Unix DWARF EH (supports test6 defer recover() across suspended inner recovery
// and direct-host verification for ehSupersedePanicDeferChild).

//go:nosplit
func ehIsCoroRecoverWrapName(p *byte, n int) bool {
	return ehCStrEquals(p, n, "runtime.panicDeferResume") ||
		ehCStrEquals(p, n, "runtime.rtRecoverWrapResume") ||
		ehCStrEquals(p, n, "runtime.rtForwardWrapResume") ||
		ehCStrEquals(p, n, "runtime.rtCallResume") ||
		ehCStrEquals(p, n, "runtime.ehDrivePanicDeferChild")
}

// ehEnterWrap records its caller's canonical Unix FP into mp.ehWrap when an
// unwind slot is active (mp.ehSlot != nil) or when kind == ehWrapKindSingleBody
// (cold single-body $sb$resume trampolines, so active physical Callers skips
// them even in stripped -pclntab=none builds across Darwin and Linux).
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrap(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || (mp.ehSlot == nil && kind != ehWrapKindSingleBody) {
		return ehWrapNoTok
	}
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP == 0 {
		return ehWrapNoTok
	}
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	return ehWrapPushFP(mp, callerFP, kind)
}

// ehEnterWrapWithCaller records both the grandparent FP (outermost, pushed
// first) and caller FP into mp.ehWrap while mp.ehSlot != nil. Used by
// rtReflectMakeFuncCall to mark both the raw LLVM IR makeFuncStub /
// methodValueCall trampoline and itself as transparent EH wrappers.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrapWithCaller(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return ehWrapNoTok
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP < ehMinValidAddr || (myFP&(ptrSz-1)) != 0 {
		return ehWrapNoTok
	}
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	tok := ehWrapNoTok
	if callerFP > myFP && callerFP-myFP <= ehMaxFPDelta && (callerFP&(ptrSz-1)) == 0 {
		grandFP := *(*uintptr)(unsafe.Pointer(callerFP))
		if grandFP > callerFP && grandFP-callerFP <= ehMaxFPDelta && (grandFP&(ptrSz-1)) == 0 {
			tok = ehWrapPushFP(mp, grandFP, kind)
		}
	}
	tok2 := ehWrapPushFP(mp, callerFP, kind)
	if tok == ehWrapNoTok {
		return tok2
	}
	return tok
}

// --- Stack backtrace via Itanium _Unwind_Backtrace (Darwin + Linux) ---

type ehBacktraceState struct {
	pcs        *uintptr
	entries    *uintptr
	fps        *uintptr
	max        int
	entriesMax int
	skip       int
	seen       int
	count      int
	fpReg      int32
}

//go:nosplit
//go:nowritebarrierrec
func ehDwarfFPReg() int32 {
	switch GOARCH {
	case "arm64":
		return 29 // x29
	case "amd64":
		return 6 // rbp
	case "386":
		return 5 // ebp
	case "arm":
		return 11 // r11
	default:
		return -1
	}
}

//go:nosplit
func ehBacktraceCallback(ctx, arg unsafe.Pointer) int32 {
	st := (*ehBacktraceState)(arg)
	if st == nil {
		return urcNormalStop
	}
	ip := unwindGetIP(ctx)
	if ip == 0 {
		return urcEndOfStack
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	if st.count >= st.max {
		// One-frame lookahead when capturing FPs so a frameless helper at the
		// exact last captured frame (which inherited its caller's FP) has its
		// FP cleared and is never misattributed an outer wrapper's mark.
		if st.fps != nil && st.fpReg >= 0 && st.count > 0 {
			nextFP := unwindGetGR(ctx, st.fpReg)
			if nextFP != 0 {
				prevOff := uintptr(st.count-1) * ptrSz
				prevFP := *(*uintptr)(unsafe.Add(unsafe.Pointer(st.fps), prevOff))
				if prevFP == nextFP {
					*(*uintptr)(unsafe.Add(unsafe.Pointer(st.fps), prevOff)) = 0
				}
			}
		}
		return urcNormalStop
	}
	if st.seen < st.skip {
		st.seen++
		return urcNoReason
	}
	off := uintptr(st.count) * ptrSz
	*(*uintptr)(unsafe.Add(unsafe.Pointer(st.pcs), off)) = ip
	if st.entries != nil && st.count < st.entriesMax {
		*(*uintptr)(unsafe.Add(unsafe.Pointer(st.entries), off)) = unwindGetRegionStart(ctx)
	}
	if st.fps != nil {
		var fp uintptr
		if st.fpReg >= 0 {
			fp = unwindGetGR(ctx, st.fpReg)
		}
		*(*uintptr)(unsafe.Add(unsafe.Pointer(st.fps), off)) = fp
		// Disambiguate frameless non-leaf helpers: every Go wrapper uses
		// "frame-pointer"="all" (distinct FP from its caller), so a callee
		// frame sharing its caller's exact FP is frameless and must not
		// inherit the caller wrapper's ehWrap mark.
		if st.count > 0 && fp != 0 {
			prevOff := uintptr(st.count-1) * ptrSz
			if *(*uintptr)(unsafe.Add(unsafe.Pointer(st.fps), prevOff)) == fp {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(st.fps), prevOff)) = 0
			}
		}
	}
	st.count++
	if st.count >= st.max && st.fps == nil {
		return urcNormalStop
	}
	return urcNoReason
}

//go:nosplit
func ehBacktraceCodePtr() unsafe.Pointer {
	fn := ehBacktraceCallback
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		return *(*unsafe.Pointer)(fv)
	}
	return nil
}

//go:nosplit
func ehBacktraceSupported() bool { return true }

//go:noinline
//go:nosplit
func ehBacktrace(skip int, pcs, entries *uintptr, maxFrames, maxEntries int) int {
	if maxFrames <= 0 || pcs == nil {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	st := ehBacktraceState{pcs: pcs, entries: entries, max: maxFrames, entriesMax: maxEntries, skip: skip, fpReg: -1}
	_ = unwindBacktrace(ehBacktraceCodePtr(), unsafe.Pointer(&st))
	return st.count
}

// ehBacktraceWithFP captures return PCs, region-start entries, and (when fps !=
// nil) each frame's canonical Unix FP directly from _Unwind_Backtrace's unwind
// cursor (_Unwind_GetGR), disambiguating frameless helpers whose inherited FP
// equals their caller's FP.
//
//go:noinline
//go:nosplit
func ehBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	if maxFrames <= 0 || pcs == nil {
		return 0
	}
	if skip < 0 {
		skip = 0
	}
	fpReg := int32(-1)
	if fps != nil {
		fpReg = ehDwarfFPReg()
	}
	st := ehBacktraceState{
		pcs:        pcs,
		entries:    entries,
		fps:        fps,
		max:        maxFrames,
		entriesMax: maxEntries,
		skip:       skip,
		fpReg:      fpReg,
	}
	_ = unwindBacktrace(ehBacktraceCodePtr(), unsafe.Pointer(&st))
	return st.count
}

// ehDirectHostMatchesOwnerFP reports whether the native caller of
// ehSupersedePanicDeferChild(nil, ...) is directly hosted by wantFP (skipping
// only transparent $deferUnwind/.$deferChain frames).
//
//go:noinline
func ehDirectHostMatchesOwnerFP(wantFP uintptr) bool {
	mp := gTLS.m
	ptrSz := unsafe.Sizeof(uintptr(0))
	curFP := uintptr(ehLLVMFrameAddress(0))
	if wantFP == 0 || curFP < ehMinValidAddr || (curFP&(ptrSz-1)) != 0 ||
		wantFP <= curFP || wantFP-curFP > ehMaxFPDelta || (wantFP&(ptrSz-1)) != 0 {
		return false
	}
	// Step 1: ehSupersedePanicDeferChild -> Step 2: $deferUnwind or .$deferChain.
	f1, ok := ehStepFP(curFP, curFP, wantFP)
	if !ok {
		return false
	}
	fr, ok := ehStepFP(f1.fp, curFP, wantFP)
	if !ok {
		return false
	}
	for steps := 0; steps < 8; steps++ {
		if fr.fp == wantFP {
			return true
		}
		if !ehIsMarkedDeferUnwind(mp, fr.fp) {
			fn, fl := ehFrameSymCStr(fr)
			if !ehIsCoroDeferUnwindName(fn, fl) {
				return false
			}
		}
		next, okN := ehStepFP(fr.fp, curFP, wantFP)
		if !okN {
			return false
		}
		fr = next
	}
	return fr.fp == wantFP
}
