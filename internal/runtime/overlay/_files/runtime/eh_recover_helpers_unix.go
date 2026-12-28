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

// ehBacktraceWithFP captures return PCs, region-start entries, and (when fps !=
// nil and mp.ehWrap is non-empty) each frame's canonical Unix FP strictly within
// [curFP, ehWrapMaxFP(mp)] using the "frame-pointer"="all" chain.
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
	st := ehBacktraceState{pcs: pcs, entries: entries, max: maxFrames, entriesMax: maxEntries, skip: skip}
	_ = unwindBacktrace(ehBacktraceCodePtr(), unsafe.Pointer(&st))
	n := st.count
	if fps == nil || n == 0 {
		return n
	}
	ptrSz := unsafe.Sizeof(uintptr(0))
	for i := 0; i < n; i++ {
		*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), uintptr(i)*ptrSz)) = 0
	}
	mp := gTLS.m
	maxFP := ehWrapMaxFP(mp)
	if maxFP == 0 {
		return n
	}
	curFP := uintptr(ehLLVMFrameAddress(0))
	if curFP < ehMinValidAddr || (curFP&(ptrSz-1)) != 0 || maxFP <= curFP || maxFP-curFP > ehMaxFPDelta {
		return n
	}
	sp := curFP
	want0 := *(*uintptr)(unsafe.Pointer(pcs))
	walkFP := curFP
	var fr ehRecoverFrame
	aligned := false
	for probe := 0; probe < 4; probe++ {
		next, ok := ehStepFP(walkFP, sp, maxFP)
		if !ok {
			return n
		}
		walkFP = next.fp
		if next.ip == want0 {
			fr = next
			aligned = true
			break
		}
	}
	if !aligned {
		return n
	}
	for i := 0; i < n; i++ {
		wantPC := *(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), uintptr(i)*ptrSz))
		if fr.ip != wantPC {
			break
		}
		*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), uintptr(i)*ptrSz)) = fr.fp
		if fr.fp >= maxFP {
			break
		}
		next, ok := ehStepFP(fr.fp, sp, maxFP)
		if !ok {
			break
		}
		fr = next
	}
	return n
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
