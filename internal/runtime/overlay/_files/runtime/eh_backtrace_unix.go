//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// Fast frame-pointer inline panic trace capture and Unix _Unwind_Backtrace
// stack walking for Darwin and Linux.

// ehWalkFPBacktrace walks the Unix arm64/amd64 frame-pointer chain directly
// (works identically across nounwind pure-Go frames with zero .eh_frame FDEs).
//
//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehWalkFPBacktrace(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
	if (GOARCH != "arm64" && GOARCH != "amd64") || maxFrames <= 0 || pcs == nil {
		return 0
	}
	mp := gTLS.m
	if mp == nil {
		mp = &gMainM
	}
	const ptrSz = unsafe.Sizeof(uintptr(0))
	fp := uintptr(ehLLVMFrameAddress(0))
	if fp < ehMinValidAddr || (fp&(ptrSz-1)) != 0 {
		return 0
	}
	stackLo, stackHi := mp.stackLo, mp.stackHi
	if stackHi == 0 || fp < stackLo || fp+2*ptrSz > stackHi {
		lo, hi := osThreadStackBounds(fp)
		if hi <= lo || fp < lo || fp+2*ptrSz > hi {
			return 0
		}
		stackLo, stackHi = lo, hi
		if mp.stackHi == 0 || hi == mp.stackHi {
			mp.stackLo, mp.stackHi = lo, hi
		}
	}
	seen, count := 0, 0
	for steps := 0; steps < skip+maxFrames+16; steps++ {
		if fp == 0 || (fp&(ptrSz-1)) != 0 || fp < stackLo || fp+2*ptrSz > stackHi {
			break
		}
		nextFP := *(*uintptr)(unsafe.Pointer(fp))
		retPC := *(*uintptr)(unsafe.Pointer(fp + ptrSz))
		if GOOS == "darwin" && GOARCH == "arm64" {
			retPC = uintptr(uint64(retPC) & 0x0000FFFFFFFFFFFF)
		}
		if retPC == 0 {
			break
		}
		if seen < skip {
			seen++
		} else {
			off := uintptr(count) * ptrSz
			*(*uintptr)(unsafe.Add(unsafe.Pointer(pcs), off)) = retPC
			if entries != nil && count < maxEntries {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(entries), off)) = 0
			}
			if fps != nil {
				*(*uintptr)(unsafe.Add(unsafe.Pointer(fps), off)) = nextFP
			}
			count++
			if count >= maxFrames {
				break
			}
		}
		if nextFP == 0 || nextFP <= fp || nextFP+2*ptrSz > stackHi || nextFP-fp > ehMaxFPDelta || (nextFP&(ptrSz-1)) != 0 {
			break
		}
		fp = nextFP
	}
	return count
}

// ehCaptureInlineTrace captures the panic-origin stack trace in ~5 ns with zero
// heap allocations and zero _Unwind_Backtrace calls on normal Go panics.
// Nested panics or deep stacks (>32 frames) fall back to ehInitPanicChainAndTrace.
//
//go:noinline
//go:nosplit
func ehCaptureInlineTrace(ex *llgoException) {
	if ex == nil || ex.flags&(ehFlagGoexit|ehFlagHasTrace) != 0 {
		return
	}
	if ex.prevPanic != nil || (GOARCH != "arm64" && GOARCH != "amd64") {
		ex.flags |= ehFlagHasPanicRing
		rtCapturePanicStack(unsafe.Pointer(ex))
		ehInitPanicChainAndTrace(ex)
		return
	}
	mp := gTLS.m
	if mp != nil && ehWrapMaxFP(mp) != 0 {
		ex.flags |= ehFlagHasPanicRing
		rtCapturePanicStack(unsafe.Pointer(ex))
		ehInitPanicChainAndTrace(ex)
		return
	}
	// Skip ehWalkFPBacktrace (0), ehCaptureInlineTrace (1), ehRaisePanicVal (2).
	n := ehWalkFPBacktrace(2, &ex.tail.tracePCs[0], nil, nil, ehInlineTraceCap, 0)
	if n == 0 || n >= ehInlineTraceCap {
		ex.flags |= ehFlagHasPanicRing
		rtCapturePanicStack(unsafe.Pointer(ex))
		ehInitPanicChainAndTrace(ex)
		return
	}
	ex.tail.traceN = int32(n)
	ex.flags |= ehFlagHasTrace
}

// ehExceptionTracePCs returns the captured panic-origin PCs slice for
// rtSplicePanicStack (reading zero-alloc inline trace or overflow ehPanicTrace).
//
//go:nosplit
func ehExceptionTracePCs(raw unsafe.Pointer) (pcs []uintptr, entries []uintptr) {
	if !ehIsGoException(raw) {
		return nil, nil
	}
	ex := (*llgoException)(raw)
	if ex.overflowTrace != nil {
		tr := (*ehPanicTrace)(ex.overflowTrace)
		n := int(tr.n)
		if n > ehMaxTraceFrames {
			n = ehMaxTraceFrames
		}
		if n > 0 {
			return tr.pcs[:n], tr.entries[:n]
		}
	}
	if n := int(ex.tail.traceN); n > 0 {
		if n > ehInlineTraceCap {
			n = ehInlineTraceCap
		}
		return ex.tail.tracePCs[:n], nil
	}
	return nil, nil
}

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
		if st.fps != nil && st.fpReg >= 0 && st.count > 0 {
			nextFP := unwindGetGR(ctx, st.fpReg)
			if nextFP != 0 {
				prevOff := uintptr(st.count-1) * ptrSz
				if *(*uintptr)(unsafe.Add(unsafe.Pointer(st.fps), prevOff)) == nextFP {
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
	return ehBacktraceWithFP(skip+1, pcs, entries, nil, maxFrames, maxEntries)
}

// ehBacktraceUnwindWithFP always walks frames through the native DWARF
// unwinder (_Unwind_Backtrace), preserving frameless C/Go hardware-fault leaf
// PCs and exact unwind region entries.
//
//go:noinline
//go:nosplit
func ehBacktraceUnwindWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int {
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

// ehBacktraceWithFP captures return PCs, function entries, and optional FPs.
// On arm64/amd64 when not unwinding a hardware fault (which may originate in a
// frameless C/asm leaf), walks the frame-pointer chain directly so nounwind
// pure-Go functions without .eh_frame FDEs unwind cleanly and fast.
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
	if (GOARCH == "arm64" || GOARCH == "amd64") && !ehIsFaultException(ehActivePanicPtr()) {
		mp := gTLS.m
		if mp == nil {
			mp = &gMainM
		}
		if mp.id >= 0 && (mp.cbStack == nil || (*rtCBStack)(mp.cbStack).depth == 0) {
			if n := ehWalkFPBacktrace(skip, pcs, entries, fps, maxFrames, maxEntries); n > 0 {
				return n
			}
		}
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
