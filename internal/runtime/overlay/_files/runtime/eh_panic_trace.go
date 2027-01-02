//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Shared native uncaught panic chain tracking, defer-repanic stack splicing,
// and traceback printing for Darwin, Linux, and Win64 (full and freestanding).

const (
	ehMaxTraceFrames = 128
)

type ehPanicTrace struct {
	n       int32
	pcs     [ehMaxTraceFrames]uintptr
	entries [ehMaxTraceFrames]uintptr
}

var ehCrashingM unsafe.Pointer

//go:nosplit
//go:nowritebarrierrec
func ehFuncEntryForPC(rawPC, unwindEntry uintptr) uintptr {
	if rawPC == 0 {
		return unwindEntry
	}
	q := rawPC
	if q > 1 {
		q--
	}
	if e, ok := ehPCLNFindEntryNoAlloc(q); ok {
		return e.fnAddr
	}
	return unwindEntry
}

//go:nosplit
//go:nowritebarrierrec
func ehTrimAfterMainEntry(pcs *[ehMaxTraceFrames]uintptr, n int) int {
	for i := 0; i < n; i++ {
		q := pcs[i]
		if q > 1 {
			q--
		}
		if e, ok := ehPCLNFindEntryNoAlloc(q); ok && e.flags&pclnFlagMainEntry != 0 {
			return i + 1
		}
	}
	return n
}

// ehLoadTraceInto copies an exception's captured trace (either overflowTrace or
// fast inline tracePCs) into dstPCs/dstEntries and returns the frame count.
//
//go:nosplit
//go:nowritebarrierrec
func ehLoadTraceInto(ex *llgoException, dstPCs, dstEntries *[ehMaxTraceFrames]uintptr) int {
	if ex == nil {
		return 0
	}
	if ex.overflowTrace != nil {
		tr := (*ehPanicTrace)(ex.overflowTrace)
		n := int(tr.n)
		if n > ehMaxTraceFrames {
			n = ehMaxTraceFrames
		}
		for i := 0; i < n; i++ {
			dstPCs[i] = tr.pcs[i]
			dstEntries[i] = tr.entries[i]
		}
		return n
	}
	pcs, ents := ehExceptionTracePCs(unsafe.Pointer(ex))
	n := len(pcs)
	if n > ehMaxTraceFrames {
		n = ehMaxTraceFrames
	}
	for i := 0; i < n; i++ {
		dstPCs[i] = pcs[i]
		if i < len(ents) {
			dstEntries[i] = ents[i]
		} else {
			dstEntries[i] = 0
		}
	}
	return n
}

// ehInitPanicChainAndTrace captures (or splices onto the prior panic's origin
// trace) the full panic-origin stack trace into ex.overflowTrace. Only invoked
// on nested panics, deep stacks (>32 frames), active ehWrap marks, or faults.
//
//go:noinline
//go:nosplit
func ehInitPanicChainAndTrace(ex *llgoException) {
	if ex == nil || ex.flags&(ehFlagGoexit|ehFlagHasTrace) != 0 {
		return
	}
	if !ehBacktraceSupported() {
		return
	}
	tr := (*ehPanicTrace)(rtAllocZeroed(unsafe.Sizeof(ehPanicTrace{})))
	if tr == nil {
		return
	}
	var curPCs [ehMaxTraceFrames]uintptr
	var curEntries [ehMaxTraceFrames]uintptr
	var curFPs [ehMaxTraceFrames]uintptr
	mp := gTLS.m
	var fpPtr *uintptr
	if ehWrapMaxFP(mp) != 0 {
		fpPtr = &curFPs[0]
	}
	leafPC := ehFaultLeafPC(unsafe.Pointer(ex))
	offset := 0
	if leafPC != 0 {
		curPCs[0] = leafPC
		curEntries[0] = 0
		offset = 1
	}
	var capFPPtr *uintptr
	if fpPtr != nil {
		capFPPtr = &curFPs[offset]
	}
	capMax := ehMaxTraceFrames - offset
	var curN int
	if ex.flags&(ehFlagFault|ehFlagFaultTrace) != 0 {
		curN = ehBacktraceUnwindWithFP(2, &curPCs[offset], &curEntries[offset], capFPPtr, capMax, capMax)
	} else {
		curN = ehBacktraceWithFP(2, &curPCs[offset], &curEntries[offset], capFPPtr, capMax, capMax)
	}
	if curN > capMax {
		curN = capMax
	}
	if fpPtr != nil && curN > 0 {
		curN = ehFilterSingleBodyPCs(mp, &curPCs[offset], &curEntries[offset], capFPPtr, curN)
	}
	curN += offset
	prevEx := ex.prevPanic
	var prevPCs [ehMaxTraceFrames]uintptr
	var prevEntries [ehMaxTraceFrames]uintptr
	panN := 0
	if prevEx != nil {
		panN = ehLoadTraceInto(prevEx, &prevPCs, &prevEntries)
	}
	if panN <= 0 {
		for i := 0; i < curN; i++ {
			tr.pcs[i] = curPCs[i]
			tr.entries[i] = curEntries[i]
		}
		tr.n = int32(curN)
		ex.overflowTrace = unsafe.Pointer(tr)
		ex.flags |= ehFlagHasTrace
		return
	}

	panN = ehTrimAfterMainEntry(&prevPCs, panN)
	curN = ehTrimAfterMainEntry(&curPCs, curN)
	if panN == 0 {
		for i := 0; i < curN; i++ {
			tr.pcs[i] = curPCs[i]
			tr.entries[i] = curEntries[i]
		}
		tr.n = int32(curN)
		ex.overflowTrace = unsafe.Pointer(tr)
		ex.flags |= ehFlagHasTrace
		return
	}

	ci := curN - 1
	pi := panN - 1
	for ci >= 0 && pi >= 0 && curPCs[ci] == prevPCs[pi] {
		ci--
		pi--
	}
	prefixEnd := -1
	if ci >= 0 && pi >= 0 {
		ce := ehFuncEntryForPC(curPCs[ci], curEntries[ci])
		pe := ehFuncEntryForPC(prevPCs[pi], prevEntries[pi])
		if ce != 0 && ce == pe {
			prefixEnd = ci
		}
	}
	if prefixEnd < 0 {
		for i := curN - 1; i >= 0 && prefixEnd < 0; i-- {
			ce := ehFuncEntryForPC(curPCs[i], curEntries[i])
			if ce == 0 {
				continue
			}
			for j := panN - 1; j >= 0; j-- {
				if ehFuncEntryForPC(prevPCs[j], prevEntries[j]) == ce {
					prefixEnd = i
					break
				}
			}
		}
	}
	if prefixEnd < 0 {
		if ci >= 0 && ci < curN-1 {
			prefixEnd = ci
		} else {
			prefixEnd = 0
		}
	}
	for prefixEnd > 0 {
		q := curPCs[prefixEnd-1]
		if q > 1 {
			q--
		}
		if e, ok := ehPCLNFindEntryNoAlloc(q); ok && e.flags&pclnFlagSkip != 0 {
			prefixEnd--
			continue
		}
		break
	}

	outN := 0
	for i := 0; i < prefixEnd && outN < ehMaxTraceFrames; i++ {
		tr.pcs[outN] = curPCs[i]
		tr.entries[outN] = curEntries[i]
		outN++
	}
	for i := 0; i < panN && outN < ehMaxTraceFrames; i++ {
		tr.pcs[outN] = prevPCs[i]
		tr.entries[outN] = prevEntries[i]
		outN++
	}
	tr.n = int32(outN)
	ex.overflowTrace = unsafe.Pointer(tr)
	ex.flags |= ehFlagHasTrace
}

//go:nosplit
//go:nowritebarrierrec
func ehFormatEntryName(buf *[ehStrBufCap]byte, pe pclnRawEntry) int {
	if pe.payload == nil {
		return 0
	}
	return pclnFormatFuncName(buf, uintptr(pe.payload))
}

//go:nosplit
//go:nowritebarrierrec
func ehBufEqual(a *[ehStrBufCap]byte, aLen int, b *[ehStrBufCap]byte, bLen int) bool {
	if aLen != bLen || aLen <= 0 {
		return false
	}
	for i := 0; i < aLen; i++ {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

//go:nosplit
//go:nowritebarrierrec
func ehPCLNEntryNamesEqual(a, b pclnRawEntry) bool {
	var bufA, bufB [ehStrBufCap]byte
	nA := ehFormatEntryName(&bufA, a)
	nB := ehFormatEntryName(&bufB, b)
	return ehBufEqual(&bufA, nA, &bufB, nB)
}

//go:nosplit
//go:nowritebarrierrec
func ehBufEquals(buf *[ehStrBufCap]byte, n int, lit string) bool {
	if n != len(lit) {
		return false
	}
	for i := 0; i < n; i++ {
		if buf[i] != lit[i] {
			return false
		}
	}
	return true
}

const (
	ehSkipFrameNames = "runtime.ehBacktrace\x00" +
		"runtime.ehBacktraceWithFP\x00" +
		"runtime.ehBacktraceUnwindWithFP\x00" +
		"runtime.ehWalkFPBacktrace\x00" +
		"runtime.ehBacktraceCallback\x00" +
		"runtime.ehCaptureInlineTrace\x00" +
		"runtime.ehInitPanicChainAndTrace\x00" +
		"runtime.ehPrintUncaughtAndExit\x00" +
		"runtime.ehPrintTrace\x00" +
		"runtime.ehRaisePanicVal\x00" +
		"runtime.ehRaiseFaultVal\x00" +
		"runtime.ehCheckUncaught\x00" +
		"runtime.ehBridgeRaiseNative\x00" +
		"runtime.ehBridgeResumeFault\x00" +
		"runtime.ehResumeFaultOrSetUnwind\x00" +
		"runtime.panicDeferResume\x00" +
		"runtime.ehDrivePanicDeferChild\x00" +
		"runtime.goexitDeferResume\x00" +
		"runtime.rtPanicFault\x00" +
		"runtime.rtArm64FaultTrampoline\x00" +
		"runtime.rtCapturePanicStack\x00" +
		"__llgo_rt_capture_panic_stack\x00" +
		"runtime.rtRuntimeErrorPanic\x00" +
		"runtime.rtRangeFuncPanic\x00" +
		"runtime.checkNil\x00" +
		"runtime.panicNil\x00" +
		"runtime.checkBounds\x00" +
		"runtime.checkSliceBounds\x00" +
		"runtime.panicBoundsCode\x00" +
		"runtime.panicdivide\x00" +
		"runtime.panicoverflow\x00" +
		"runtime.panicshift\x00" +
		"runtime.panicSliceConvert\x00" +
		"runtime.panicunsafeslicelen\x00" +
		"runtime.panicunsafeslicenilptr\x00" +
		"runtime.panicunsafestringlen\x00" +
		"runtime.panicunsafestringnilptr\x00" +
		"runtime.panicAssert\x00" +
		"runtime.rtPanicAssertIface\x00" +
		"runtime.rtPanicTypeAssertion\x00" +
		"runtime.rtPanicWrap\x00" +
		"runtime.rtPanicSendClosed\x00" +
		"runtime.rtPanicCloseNil\x00" +
		"runtime.rtPanicCloseClosed\x00" +
		"runtime.rtPanicMakeChanSize\x00"

	ehStopFrameNames = "runtime.rtStepGRunInitial\x00" +
		"runtime.rtStepGResume\x00" +
		"runtime.rtStepG\x00" +
		"runtime.rtRunCoroChain\x00" +
		"runtime.rtCoroRunInitial\x00" +
		"runtime.rtCoroRunResume\x00" +
		"runtime.rtRunMain\x00" +
		"runtime.rtWorkerLoop\x00" +
		"runtime.rtWorkerEntry\x00" +
		"runtime.rtCallResume\x00" +
		"runtime.rtCallFuncVal0\x00" +
		"runtime.rtCallRawFn0\x00" +
		"runtime.rtCallRawFn1\x00"
)

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehBufInNulList(buf *[ehStrBufCap]byte, n int, list string) bool {
	if n <= 0 {
		return false
	}
	i := 0
	for i < len(list) {
		start := i
		for i < len(list) && list[i] != 0 {
			i++
		}
		if i-start == n {
			match := true
			for k := 0; k < n; k++ {
				if buf[k] != list[start+k] {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		i++
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehIsSkipFrameName(buf *[ehStrBufCap]byte, n int, printed int) bool {
	if printed == 0 && ehBufEquals(buf, n, "runtime.gopanic") {
		return true
	}
	return ehBufInNulList(buf, n, ehSkipFrameNames)
}

//go:nosplit
//go:nowritebarrierrec
func ehIsStopFrameName(buf *[ehStrBufCap]byte, n int) bool {
	return ehBufInNulList(buf, n, ehStopFrameNames)
}

//go:nosplit
//go:nowritebarrierrec
func ehPrintOneFrame(nameBuf *[ehStrBufCap]byte, nameLen int, fileBuf *[ehStrBufCap]byte, fileLen int, line int, rawPC, entry uintptr) {
	if nameLen > 0 {
		ehWriteBytes(unsafe.Pointer(&nameBuf[0]), nameLen)
	} else {
		ehWriteStr("unknown")
	}
	ehWriteStr("()\n\t")
	if fileLen > 0 {
		ehWriteBytes(unsafe.Pointer(&fileBuf[0]), fileLen)
	} else {
		ehWriteStr("???")
	}
	ehWriteStr(":")
	if line > 0 {
		ehWriteUint(uint64(line))
	} else {
		ehWriteStr("0")
	}
	ehWriteStr(" +")
	if entry != 0 && rawPC >= entry {
		ehWriteHex(uint64(rawPC - entry))
	} else {
		ehWriteHex(uint64(rawPC))
	}
	ehWriteStr("\n")
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehPrintTrace(ex *llgoException) {
	var local ehPanicTrace
	var tr *ehPanicTrace
	if ex != nil && ex.overflowTrace != nil {
		tr = (*ehPanicTrace)(ex.overflowTrace)
	} else if ex != nil {
		if n := ehLoadTraceInto(ex, &local.pcs, &local.entries); n > 0 {
			local.n = int32(n)
			tr = &local
		}
	}
	if tr == nil || tr.n <= 0 {
		if ehBacktraceSupported() {
			n := ehBacktrace(2, &local.pcs[0], &local.entries[0], ehMaxTraceFrames, ehMaxTraceFrames)
			if n > ehMaxTraceFrames {
				n = ehMaxTraceFrames
			}
			local.n = int32(n)
			tr = &local
		} else {
			return
		}
	}
	goid := uint64(1)
	if gp := (*g)(gTLS.curG); gp != nil && gp.goid != 0 {
		goid = gp.goid
	}
	ehWriteStr("\ngoroutine ")
	ehWriteUint(goid)
	ehWriteStr(" [running]:\n")

	n := int(tr.n)
	if n > ehMaxTraceFrames {
		n = ehMaxTraceFrames
	}
	printed := 0
	var nameBuf, fileBuf [ehStrBufCap]byte
	var refs [ehMaxInlineDepth]ehPCLNFrameRef
	var prevOutline pclnRawEntry
	hasPrevOutline := false
	for i := 0; i < n; i++ {
		rawPC := tr.pcs[i]
		entry := tr.entries[i]
		if rawPC == 0 {
			continue
		}
		q := rawPC
		if q > 1 {
			q--
		}
		pe, ok := ehPCLNFindEntryNoAlloc(q)
		if !ok {
			if rtIsFaultTrampolinePC(rawPC, entry) {
				continue
			}
			hasPrevOutline = false
			if printed > 0 {
				continue
			}
			ehPrintOneFrame(&nameBuf, 0, &fileBuf, 0, 0, rawPC, entry)
			printed++
			continue
		}
		if pe.flags&pclnFlagMainEntry != 0 {
			if printed > 0 {
				break
			}
		}
		nLog := ehPCLNExpandNoAlloc(pe, q, &refs)
		if nLog == 0 {
			nLen := ehFormatEntryName(&nameBuf, pe)
			if printed > 0 && ehIsStopFrameName(&nameBuf, nLen) {
				break
			}
			if pe.flags&pclnFlagSkip != 0 || ehIsSkipFrameName(&nameBuf, nLen, printed) {
				continue
			}
			if hasPrevOutline {
				hasPrevOutline = false
				if ehPCLNEntryNamesEqual(pe, prevOutline) {
					if pe.flags&pclnFlagMainEntry != 0 {
						break
					}
					continue
				}
			}
			if pe.payload != nil {
				ehPrintOneFrame(&nameBuf, nLen, &fileBuf, 0, 0, rawPC, pe.fnAddr)
				printed++
				if pe.flags&pclnFlagOutline != 0 {
					prevOutline = pe
					hasPrevOutline = true
				}
			}
			if pe.flags&pclnFlagMainEntry != 0 {
				break
			}
			continue
		}
		stop := false
		emittedAny := false
		for k := 0; k < nLog; k++ {
			ref := &refs[k]
			nLen := pclnFormatFrameName(&nameBuf, ref)
			if printed > 0 && ehIsStopFrameName(&nameBuf, nLen) {
				stop = true
				break
			}
			if ehIsSkipFrameName(&nameBuf, nLen, printed) {
				continue
			}
			if nLog == 1 && pe.flags&pclnFlagSkip != 0 {
				continue
			}
			if hasPrevOutline {
				hasPrevOutline = false
				var prevBuf [ehStrBufCap]byte
				prevLen := ehFormatEntryName(&prevBuf, prevOutline)
				if ehBufEqual(&nameBuf, nLen, &prevBuf, prevLen) {
					continue
				}
			}
			fLen := pclnFormatFrameFile(&fileBuf, ref)
			ehPrintOneFrame(&nameBuf, nLen, &fileBuf, fLen, ref.line, rawPC, ref.entry)
			printed++
			emittedAny = true
		}
		if emittedAny && !stop && pe.flags&pclnFlagOutline != 0 && pe.flags&pclnFlagSkip == 0 {
			prevOutline = pe
			hasPrevOutline = true
		}
		if stop || pe.flags&pclnFlagMainEntry != 0 {
			break
		}
	}
}

//go:noinline
//go:nosplit
//go:nowritebarrierrec
func ehPrintUncaughtAndExit(ex *llgoException) {
	curM := unsafe.Pointer(gTLS.m)
	if curM == nil {
		curM = unsafe.Pointer(&gMainM)
	}
	if rtAtomicLoadPtr(&ehCrashingM) == curM {
		ehWriteStr("\npanic: panic while printing panic value: ")
		if ex != nil {
			ehPrintPanicVal(ex.panicVal)
		} else {
			ehWriteStr("nil")
		}
		ehWriteStr("\n")
		osExit(2)
	}
	if !rtAtomicCasPtr(&ehCrashingM, nil, curM) {
		for {
			osSleepNs(1_000_000_000)
		}
	}

	if ex == nil {
		ehWriteStr("panic: nil\n")
		ehPrintTrace(nil)
		osExit(2)
	}

	var chain [ehMaxPanicChain]*llgoException
	n := 0
	for cur := ex; cur != nil && n < ehMaxPanicChain; cur = cur.prevPanic {
		chain[n] = cur
		n++
	}
	for i := n - 1; i >= 0; i-- {
		cur := chain[i]
		if cur.flags&ehFlagGoexit != 0 {
			continue
		}
		if i < n-1 {
			prev := chain[i+1]
			if prev.flags&ehFlagRepanicked != 0 {
				continue
			}
			if prev.flags&ehFlagGoexit == 0 {
				ehWriteStr("\t")
			}
		}
		ehWriteStr("panic: ")
		ehPrintPanicVal(cur.panicVal)
		if cur.flags&(ehFlagRecovered|ehFlagRepanicked) == (ehFlagRecovered | ehFlagRepanicked) {
			ehWriteStr(" [recovered, repanicked]")
		} else if cur.flags&ehFlagRecovered != 0 {
			ehWriteStr(" [recovered]")
		}
		ehWriteStr("\n")
	}

	ehPrintTrace(ex)
	osExit(2)
}
