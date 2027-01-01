//go:build llgo && (darwin || linux || (windows && amd64))

package runtime

import "unsafe"

// Shared native uncaught panic chain tracking, defer-repanic stack splicing,
// and traceback printing for Darwin, Linux, and Win64 (full and freestanding).

const (
	ehMaxTraceFrames = 128
	ehMaxPanicChain  = 64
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

// ehInitPanicChainAndTrace links nested/repanicked exceptions on the active
// defer landingpad stack and captures (or splices onto the prior panic's
// origin trace) the panic-origin stack trace before unwinding destroys frames.
//
//go:noinline
//go:nosplit
func ehInitPanicChainAndTrace(ex *llgoUnwindException) {
	if ex == nil || ex.isGoexit != 0 || ex.trace != nil {
		return
	}
	var prevEx *llgoUnwindException
	if mp := gTLS.m; mp != nil && mp.ehSlot != nil {
		slot := (*llgoEHSlot)(mp.ehSlot)
		if slot.ex != nil && slot.ex != ex && slot.ex.isGoexit == 0 {
			prevEx = slot.ex
			ex.prevPanic = prevEx
			if prevEx.recovered != 0 &&
				prevEx.panicVal.typ == ex.panicVal.typ &&
				prevEx.panicVal.data == ex.panicVal.data {
				prevEx.repanicked = 1
			}
		}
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
	// Skip ehBacktraceWithFP (0) and ehInitPanicChainAndTrace (1).
	curN := ehBacktraceWithFP(2, &curPCs[0], &curEntries[0], fpPtr, ehMaxTraceFrames, ehMaxTraceFrames)
	if curN > ehMaxTraceFrames {
		curN = ehMaxTraceFrames
	}
	if fpPtr != nil && curN > 0 {
		curN = ehFilterSingleBodyPCs(mp, &curPCs[0], &curEntries[0], fpPtr, curN)
	}
	if prevEx == nil || prevEx.trace == nil || prevEx.trace.n <= 0 {
		for i := 0; i < curN; i++ {
			tr.pcs[i] = curPCs[i]
			tr.entries[i] = curEntries[i]
		}
		tr.n = int32(curN)
		ex.trace = tr
		return
	}

	prevTr := prevEx.trace
	panN := int(prevTr.n)
	if panN > ehMaxTraceFrames {
		panN = ehMaxTraceFrames
	}
	panN = ehTrimAfterMainEntry(&prevTr.pcs, panN)
	curN = ehTrimAfterMainEntry(&curPCs, curN)
	if panN == 0 {
		for i := 0; i < curN; i++ {
			tr.pcs[i] = curPCs[i]
			tr.entries[i] = curEntries[i]
		}
		tr.n = int32(curN)
		ex.trace = tr
		return
	}

	ci := curN - 1
	pi := panN - 1
	for ci >= 0 && pi >= 0 && curPCs[ci] == prevTr.pcs[pi] {
		ci--
		pi--
	}
	prefixEnd := -1
	if ci >= 0 && pi >= 0 {
		ce := ehFuncEntryForPC(curPCs[ci], curEntries[ci])
		pe := ehFuncEntryForPC(prevTr.pcs[pi], prevTr.entries[pi])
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
				if ehFuncEntryForPC(prevTr.pcs[j], prevTr.entries[j]) == ce {
					prefixEnd = i
					break
				}
			}
		}
	}
	if prefixEnd < 0 {
		// Coroutine-resumed ancestor defer repanic: keep the defer frames above
		// the shared scheduler bottom and splice the original panic trace below.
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
		tr.pcs[outN] = prevTr.pcs[i]
		tr.entries[outN] = prevTr.entries[i]
		outN++
	}
	tr.n = int32(outN)
	ex.trace = tr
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
		"runtime.ehBacktraceCallback\x00" +
		"runtime.ehLinkInFlight\x00" +
		"runtime.ehInitPanicChainAndTrace\x00" +
		"runtime.ehPrintUncaughtAndExit\x00" +
		"runtime.ehPrintTrace\x00" +
		"runtime.ehRaisePanicVal\x00" +
		"runtime.ehRaiseFaultVal\x00" +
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
		"runtime.checkBounds\x00" +
		"runtime.checkSliceBounds\x00" +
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
func ehPrintTrace(tr *ehPanicTrace) {
	var fallback ehPanicTrace
	if tr == nil || tr.n <= 0 {
		if ehBacktraceSupported() {
			n := ehBacktrace(2, &fallback.pcs[0], &fallback.entries[0], ehMaxTraceFrames, ehMaxTraceFrames)
			if n > ehMaxTraceFrames {
				n = ehMaxTraceFrames
			}
			fallback.n = int32(n)
			tr = &fallback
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
func ehPrintUncaughtAndExit(ex *llgoUnwindException) {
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

	var chain [ehMaxPanicChain]*llgoUnwindException
	n := 0
	for cur := ex; cur != nil && n < ehMaxPanicChain; cur = cur.prevPanic {
		chain[n] = cur
		n++
	}
	for i := n - 1; i >= 0; i-- {
		cur := chain[i]
		if cur.isGoexit != 0 {
			continue
		}
		if i < n-1 {
			prev := chain[i+1]
			if prev.repanicked != 0 {
				continue
			}
			if prev.isGoexit == 0 {
				ehWriteStr("\t")
			}
		}
		ehWriteStr("panic: ")
		ehPrintPanicVal(cur.panicVal)
		if cur.recovered != 0 && cur.repanicked != 0 {
			ehWriteStr(" [recovered, repanicked]")
		} else if cur.recovered != 0 {
			ehWriteStr(" [recovered]")
		}
		ehWriteStr("\n")
	}

	ehPrintTrace(ex.trace)
	osExit(2)
}
