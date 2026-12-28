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
// unwind slot is active (mp.ehSlot != nil). Fast path when mp.ehSlot == nil
// takes zero allocations and zero unwind lookups.
//
//go:noinline
//go:nosplit
//go:nowritebarrier
func ehEnterWrap(kind uint32) uint32 {
	mp := gTLS.m
	if mp == nil || mp.ehSlot == nil {
		return ehWrapNoTok
	}
	myFP := uintptr(ehLLVMFrameAddress(0))
	if myFP == 0 {
		return ehWrapNoTok
	}
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	return ehWrapPushFP(mp, callerFP, kind)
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
