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
	if pe.flags&pclnFlagCompact != 0 {
		return ehPCLNFormatV2FuncName(buf, uintptr(pe.payload))
	}
	ptr, n, _ := ehPCLNReadStrSpan(uintptr(pe.payload))
	return ehBufAppendBytes(buf, 0, ptr, n)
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

//go:nosplit
//go:nowritebarrierrec
func ehBufHasSuffix(buf *[ehStrBufCap]byte, n int, suffix string) bool {
	if n < len(suffix) {
		return false
	}
	off := n - len(suffix)
	for i := 0; i < len(suffix); i++ {
		if buf[off+i] != suffix[i] {
			return false
		}
	}
	return true
}

//go:nosplit
//go:nowritebarrierrec
func ehIsSkipFrameName(buf *[ehStrBufCap]byte, n int, printed int) bool {
	if printed == 0 && ehBufEquals(buf, n, "runtime.gopanic") {
		return true
	}
	if ehBufEquals(buf, n, "runtime.ehBacktrace") ||
		ehBufEquals(buf, n, "runtime.ehBacktraceCallback") ||
		ehBufEquals(buf, n, "runtime.ehLinkInFlight") ||
		ehBufEquals(buf, n, "runtime.ehInitPanicChainAndTrace") ||
		ehBufEquals(buf, n, "runtime.ehPrintUncaughtAndExit") ||
		ehBufEquals(buf, n, "runtime.ehPrintTrace") ||
		ehBufEquals(buf, n, "runtime.ehRaisePanicVal") ||
		ehBufEquals(buf, n, "runtime.ehRaiseFaultVal") ||
		ehBufEquals(buf, n, "runtime.panicDeferResume") ||
		ehBufEquals(buf, n, "runtime.ehDrivePanicDeferChild") ||
		ehBufEquals(buf, n, "runtime.goexitDeferResume") ||
		ehBufEquals(buf, n, "runtime.rtPanicFault") ||
		ehBufEquals(buf, n, "runtime.rtArm64FaultTrampoline") ||
		ehBufEquals(buf, n, "runtime.rtCapturePanicStack") ||
		ehBufEquals(buf, n, "__llgo_rt_capture_panic_stack") ||
		ehBufEquals(buf, n, "runtime.rtRuntimeErrorPanic") ||
		ehBufEquals(buf, n, "runtime.rtRangeFuncPanic") ||
		ehBufEquals(buf, n, "runtime.checkNil") ||
		ehBufEquals(buf, n, "runtime.checkBounds") ||
		ehBufEquals(buf, n, "runtime.checkSliceBounds") ||
		ehBufEquals(buf, n, "runtime.panicdivide") ||
		ehBufEquals(buf, n, "runtime.panicoverflow") ||
		ehBufEquals(buf, n, "runtime.panicshift") ||
		ehBufEquals(buf, n, "runtime.panicSliceConvert") ||
		ehBufEquals(buf, n, "runtime.panicunsafeslicelen") ||
		ehBufEquals(buf, n, "runtime.panicunsafeslicenilptr") ||
		ehBufEquals(buf, n, "runtime.panicunsafestringlen") ||
		ehBufEquals(buf, n, "runtime.panicunsafestringnilptr") ||
		ehBufEquals(buf, n, "runtime.panicAssert") ||
		ehBufEquals(buf, n, "runtime.rtPanicAssertIface") ||
		ehBufEquals(buf, n, "runtime.rtPanicTypeAssertion") ||
		ehBufEquals(buf, n, "runtime.rtPanicWrap") ||
		ehBufEquals(buf, n, "runtime.rtPanicSendClosed") ||
		ehBufEquals(buf, n, "runtime.rtPanicCloseNil") ||
		ehBufEquals(buf, n, "runtime.rtPanicCloseClosed") ||
		ehBufEquals(buf, n, "runtime.rtPanicMakeChanSize") {
		return true
	}
	return false
}

//go:nosplit
//go:nowritebarrierrec
func ehIsStopFrameName(buf *[ehStrBufCap]byte, n int) bool {
	return ehBufEquals(buf, n, "runtime.rtStepGRunInitial") ||
		ehBufEquals(buf, n, "runtime.rtStepGResume") ||
		ehBufEquals(buf, n, "runtime.rtStepG") ||
		ehBufEquals(buf, n, "runtime.rtRunCoroChain") ||
		ehBufEquals(buf, n, "runtime.rtCoroRunInitial") ||
		ehBufEquals(buf, n, "runtime.rtCoroRunResume") ||
		ehBufEquals(buf, n, "runtime.rtRunMain") ||
		ehBufEquals(buf, n, "runtime.rtWorkerLoop") ||
		ehBufEquals(buf, n, "runtime.rtWorkerEntry") ||
		ehBufEquals(buf, n, "runtime.rtCallResume") ||
		ehBufEquals(buf, n, "runtime.rtCallFuncVal0") ||
		ehBufEquals(buf, n, "runtime.rtCallRawFn0") ||
		ehBufEquals(buf, n, "runtime.rtCallRawFn1")
}

//go:nosplit
//go:nowritebarrierrec
func ehFormatFrameName(buf *[ehStrBufCap]byte, ref *ehPCLNFrameRef) int {
	if ref.isV2 {
		if ref.isInl {
			return ehPCLNFormatV2Slot(buf, ref.inlBase, ref.numInl, ref.inlNameIdx)
		}
		return ehPCLNFormatV2FuncName(buf, ref.payload)
	}
	return ehBufAppendBytes(buf, 0, ref.v1NamePtr, ref.v1NameLen)
}

//go:nosplit
//go:nowritebarrierrec
func ehFormatFrameFile(buf *[ehStrBufCap]byte, ref *ehPCLNFrameRef) int {
	if ref.isV2 {
		if ref.fileIdx == ^uint32(0) {
			return 0
		}
		return ehPCLNFormatV2Slot(buf, ref.filesBase, ref.numFiles, ref.fileIdx)
	}
	return ehBufAppendBytes(buf, 0, ref.v1FilePtr, ref.v1FileLen)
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
			if pe.flags&pclnFlagCompact != 0 {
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
			nLen := ehFormatFrameName(&nameBuf, ref)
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
			fLen := ehFormatFrameFile(&fileBuf, ref)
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
