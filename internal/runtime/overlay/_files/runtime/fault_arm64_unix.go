//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// ARM64 normal-context leaf vs framed hardware fault classification.
// Executed at the entry of rtPanicFault (never inside the async signal
// handler) using _Unwind_Backtrace so the real platform unwinder (Apple
// libunwind / Linux libgcc_s) determines authoritatively whether faultPC+4
// has a saved stack frame: zero instruction reads, zero lr-4/callerFP+8
// dereferences, zero function-size limits, and zero extra C symbols.

type rtArm64FaultProbeState struct {
	faultIP    uintptr
	faultX30   uintptr
	faultStart uintptr
	nextIP     uintptr
	depth      int32
	sawFault   bool
	framed     bool
}

//go:nosplit
func rtArm64FaultProbeCB(ctx, arg unsafe.Pointer) int32 {
	st := (*rtArm64FaultProbeState)(arg)
	if st == nil {
		return urcEndOfStack
	}
	ip := unwindGetIP(ctx)
	if !st.sawFault {
		if st.depth > 0 && ip == st.faultIP {
			st.sawFault = true
			st.faultX30 = unwindGetGR(ctx, 30)
			if GOOS == "darwin" {
				st.faultStart = unwindGetRegionStart(ctx)
			}
		}
		st.depth++
		if st.depth > 12 {
			return urcEndOfStack
		}
		return urcNoReason
	}
	st.nextIP = ip
	if ip != 0 && ip != st.faultIP && ip != st.faultX30 {
		st.framed = true
	}
	return urcEndOfStack
}

//go:nosplit
func rtArm64FaultProbeCodePtr() unsafe.Pointer {
	fn := rtArm64FaultProbeCB
	if fv := *(*unsafe.Pointer)(unsafe.Pointer(&fn)); fv != nil {
		return *(*unsafe.Pointer)(fv)
	}
	return nil
}

//go:noinline
//go:nosplit
func rtArm64ProbeAndPatchLR(lrAddr, origLR, faultPC uintptr) {
	faultIP := faultPC + 4
	*(*uintptr)(unsafe.Pointer(lrAddr)) = faultIP
	st := rtArm64FaultProbeState{faultIP: faultIP}
	_ = unwindBacktrace(rtArm64FaultProbeCodePtr(), unsafe.Pointer(&st))
	if st.framed && GOOS == "darwin" && st.nextIP != origLR {
		// On Darwin, compact unwind carries a single encoding per function.
		// A framed function after a prior bl/blr has origLR in the same unwind
		// region as faultIP; an external shrink-wrapped leaf with MODE_FRAME
		// has origLR in its caller's region.
		*(*uintptr)(unsafe.Pointer(lrAddr)) = origLR
		st2 := rtArm64FaultProbeState{faultIP: origLR}
		_ = unwindBacktrace(rtArm64FaultProbeCodePtr(), unsafe.Pointer(&st2))
		if !st2.sawFault || st2.faultStart != st.faultStart {
			st.framed = false
		} else {
			*(*uintptr)(unsafe.Pointer(lrAddr)) = faultIP
		}
	}
	if !st.framed {
		*(*uintptr)(unsafe.Pointer(lrAddr)) = origLR
	}
}

//go:noinline
//go:nosplit
func rtArm64PatchFaultLR(faultPC, myFP uintptr) {
	if faultPC < ehMinValidAddr || (faultPC&3) != 0 || myFP < ehMinValidAddr || (myFP&7) != 0 {
		return
	}
	lrAddr := myFP + 8
	origLR := *(*uintptr)(unsafe.Pointer(lrAddr))
	rtArm64ProbeAndPatchLR(lrAddr, origLR, faultPC)
}
