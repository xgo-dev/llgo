//go:build llgo && !freestanding

package runtime

import "unsafe"

// Lock-free panic-origin backtrace ring and defer-landingpad stack splicing.

const (
	rtPanicRingSize     = 32
	rtPanicInlineFrames = 64
	rtPanicOverflowSize = 32
	rtPanicMaxFrames    = 1024
)

type rtPanicTrace struct {
	ex      unsafe.Pointer
	n       int32
	ovIdx   int32 // 1-based index into rtPanicOverflowRing when truncated at inline cap
	pcs     [rtPanicInlineFrames]uintptr
	entries [rtPanicInlineFrames]uintptr
}

type rtPanicOverflowTrace struct {
	ex      unsafe.Pointer
	n       int32
	pcs     [rtPanicMaxFrames]uintptr
	entries [rtPanicMaxFrames]uintptr
}

var (
	rtPanicSlotClaimed  byte
	rtPanicRingSeq      uint32
	rtPanicRing         [rtPanicRingSize]rtPanicTrace
	rtPanicOverflowSeq  uint32
	rtPanicOverflowRing [rtPanicOverflowSize]rtPanicOverflowTrace
	rtPanicOverflowFPs  [rtPanicOverflowSize][rtPanicMaxFrames]uintptr
)

//go:linkname rtCapturePanicStack __llgo_rt_capture_panic_stack
//go:noinline
//go:nosplit
func rtCapturePanicStack(ex unsafe.Pointer) {
	if ex == nil || !ehBacktraceSupported() {
		return
	}
	// Preserve the original panic-origin trace if this exception already has
	// one recorded (e.g., coroutine rethrow across ancestor $resume frames).
	if rtFindPanicTrace(ex) != nil {
		return
	}
	claimed := unsafe.Pointer(&rtPanicSlotClaimed)
	seq := uint32(rtAtomicXadd32(&rtPanicRingSeq, 1) - 1)
	var slot *rtPanicTrace
	for probe := uint32(0); probe < rtPanicRingSize; probe++ {
		idx := uintptr(seq+probe) & (rtPanicRingSize - 1)
		cand := (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), idx*unsafe.Sizeof(rtPanicTrace{})))
		if rtAtomicLoadPtr(&cand.ex) == nil && rtAtomicCasPtr(&cand.ex, nil, claimed) {
			slot = cand
			break
		}
	}
	if slot == nil {
		idx := uintptr(seq) & (rtPanicRingSize - 1)
		slot = (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), idx*unsafe.Sizeof(rtPanicTrace{})))
		rtAtomicStorePtr(&slot.ex, claimed)
	}
	rtAtomicStore32((*uint32)(unsafe.Pointer(&slot.ovIdx)), 0)
	pcsPtr := (*uintptr)(unsafe.Pointer(&slot.pcs))
	entPtr := (*uintptr)(unsafe.Pointer(&slot.entries))
	mp := gTLS.m
	wantFPs := ehWrapMaxFP(mp) != 0
	var inlineFPs [rtPanicInlineFrames]uintptr
	var inlineFPPtr *uintptr
	if wantFPs {
		inlineFPPtr = &inlineFPs[0]
	}
	// Skip ehBacktraceWithFP (0), rtCapturePanicStack (1), and the //go:noinline
	// ehRaisePanicVal / ehRaiseFaultVal wrapper (2). Hardware faults also have
	// the non-tail-called //go:noinline rtPanicFault trampoline at frame (3),
	// and on Unix arm64 the DWARF-CFI rtArm64FaultTrampoline at frame (4),
	// so pcs[0] starts cleanly at the faulting frame identically across PCLN,
	// -pclntab=none, and stripped -s -w builds at both -O0 and -O2.
	skip := 3
	if ehIsFaultException(ex) {
		skip = 4
		if (GOOS == "darwin" || GOOS == "linux") && GOARCH == "arm64" {
			skip = 5
		}
	}
	rawN := ehBacktraceWithFP(skip, pcsPtr, entPtr, inlineFPPtr, rtPanicInlineFrames, rtPanicInlineFrames)
	n := rawN
	if wantFPs && n > 0 {
		n = ehFilterSingleBodyPCs(mp, pcsPtr, entPtr, inlineFPPtr, n)
	}
	if rawN == rtPanicInlineFrames {
		ovSeq := uint32(rtAtomicXadd32(&rtPanicOverflowSeq, 1) - 1)
		var ovIdx uintptr
		var ov *rtPanicOverflowTrace
		for probe := uint32(0); probe < rtPanicOverflowSize; probe++ {
			candIdx := uintptr(ovSeq+probe) & (rtPanicOverflowSize - 1)
			cand := (*rtPanicOverflowTrace)(unsafe.Add(unsafe.Pointer(&rtPanicOverflowRing[0]), candIdx*unsafe.Sizeof(rtPanicOverflowTrace{})))
			if rtAtomicLoadPtr(&cand.ex) == nil && rtAtomicCasPtr(&cand.ex, nil, claimed) {
				ovIdx, ov = candIdx, cand
				break
			}
		}
		if ov == nil {
			ovIdx = uintptr(ovSeq) & (rtPanicOverflowSize - 1)
			ov = (*rtPanicOverflowTrace)(unsafe.Add(unsafe.Pointer(&rtPanicOverflowRing[0]), ovIdx*unsafe.Sizeof(rtPanicOverflowTrace{})))
			rtAtomicStorePtr(&ov.ex, claimed)
		}
		ovPCs := (*uintptr)(unsafe.Pointer(&ov.pcs))
		ovEnt := (*uintptr)(unsafe.Pointer(&ov.entries))
		var ovFPPtr *uintptr
		if wantFPs {
			ovFPPtr = (*uintptr)(unsafe.Pointer(&rtPanicOverflowFPs[ovIdx][0]))
		}
		ovN := ehBacktraceWithFP(skip, ovPCs, ovEnt, ovFPPtr, rtPanicMaxFrames, rtPanicMaxFrames)
		if wantFPs && ovN > 0 {
			ovN = ehFilterSingleBodyPCs(mp, ovPCs, ovEnt, ovFPPtr, ovN)
		}
		if ovN > 0 {
			rtAtomicStore32((*uint32)(unsafe.Pointer(&ov.n)), uint32(ovN))
			rtAtomicStorePtr(&ov.ex, ex)
			rtAtomicStore32((*uint32)(unsafe.Pointer(&slot.ovIdx)), uint32(ovIdx+1))
		} else {
			rtAtomicStorePtr(&ov.ex, nil)
		}
	}
	rtAtomicStore32((*uint32)(unsafe.Pointer(&slot.n)), uint32(n))
	rtAtomicStorePtr(&slot.ex, ex)
}

//go:nosplit
func rtClearPanicTrace(ex unsafe.Pointer) {
	if ex == nil {
		return
	}
	for i := 0; i < rtPanicRingSize; i++ {
		slot := (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), uintptr(i)*unsafe.Sizeof(rtPanicTrace{})))
		if rtAtomicLoadPtr(&slot.ex) == ex {
			rtAtomicStorePtr(&slot.ex, nil)
		}
	}
	for i := 0; i < rtPanicOverflowSize; i++ {
		ov := (*rtPanicOverflowTrace)(unsafe.Add(unsafe.Pointer(&rtPanicOverflowRing[0]), uintptr(i)*unsafe.Sizeof(rtPanicOverflowTrace{})))
		if rtAtomicLoadPtr(&ov.ex) == ex {
			rtAtomicStorePtr(&ov.ex, nil)
		}
	}
}

//go:nosplit
func rtFindPanicTrace(ex unsafe.Pointer) *rtPanicTrace {
	if ex == nil {
		return nil
	}
	seq := rtAtomicLoad32(&rtPanicRingSeq)
	for off := uint32(1); off <= rtPanicRingSize; off++ {
		idx := uintptr(seq-off) & (rtPanicRingSize - 1)
		slot := (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), idx*unsafe.Sizeof(rtPanicTrace{})))
		if rtAtomicLoadPtr(&slot.ex) == ex {
			if rtAtomicLoad32((*uint32)(unsafe.Pointer(&slot.n))) > 0 {
				return slot
			}
			return nil
		}
	}
	return nil
}

func rtFuncEntryForPC(rawPC, unwindEntry uintptr) uintptr {
	if rawPC == 0 {
		return unwindEntry
	}
	queryPC := rawPC
	if queryPC > 1 {
		queryPC--
	}
	if e := rtPCLNFindEntry(queryPC); e != nil {
		return e.fnAddr
	}
	return unwindEntry
}

func rtTrimAfterMainEntry(pcs []uintptr) int {
	for i := 0; i < len(pcs); i++ {
		q := pcs[i]
		if q > 1 {
			q--
		}
		if e := rtPCLNFindEntry(q); e != nil && e.flags&pclnFlagMainEntry != 0 {
			return i + 1
		}
	}
	return len(pcs)
}

func rtSplicePanicStack(curPCs, curEntries, curFPs []uintptr) ([]uintptr, []uintptr) {
	ex := ehActivePanicPtr()
	if ex == nil {
		return curPCs, curEntries
	}
	pt := rtFindPanicTrace(ex)
	if pt == nil {
		return curPCs, curEntries
	}
	panPCs := pt.pcs[:]
	panEntries := pt.entries[:]
	panN := int(rtAtomicLoad32((*uint32)(unsafe.Pointer(&pt.n))))
	if panN > rtPanicInlineFrames {
		panN = rtPanicInlineFrames
	}
	if ovIdx := int(rtAtomicLoad32((*uint32)(unsafe.Pointer(&pt.ovIdx)))); ovIdx > 0 && ovIdx <= rtPanicOverflowSize {
		ov := (*rtPanicOverflowTrace)(unsafe.Add(unsafe.Pointer(&rtPanicOverflowRing[0]), uintptr(ovIdx-1)*unsafe.Sizeof(rtPanicOverflowTrace{})))
		if rtAtomicLoadPtr(&ov.ex) == ex {
			ovN := int(rtAtomicLoad32((*uint32)(unsafe.Pointer(&ov.n))))
			if ovN > rtPanicMaxFrames {
				ovN = rtPanicMaxFrames
			}
			if ovN > 0 {
				panPCs = ov.pcs[:]
				panEntries = ov.entries[:]
				panN = ovN
			}
		}
	}
	panN = rtTrimAfterMainEntry(panPCs[:panN])
	if panN == 0 {
		return curPCs, curEntries
	}
	curN := rtTrimAfterMainEntry(curPCs)

	// Walk from the common stack bottom upwards to locate the catching frame
	// where the defer-unwind landingpad diverged from the panic origin stack.
	ci := curN - 1
	pi := panN - 1
	for ci >= 0 && pi >= 0 && curPCs[ci] == panPCs[pi] {
		ci--
		pi--
	}
	prefixEnd := -1
	if ci >= 0 && pi >= 0 {
		ce := rtFuncEntryForPC(curPCs[ci], curEntries[ci])
		pe := rtFuncEntryForPC(panPCs[pi], panEntries[pi])
		if ce != 0 && ce == pe {
			prefixEnd = ci
		}
	}
	if prefixEnd < 0 && ci < curN-1 && pi < panN-1 {
		// Common suffix matched (e.g. coroutine rethrow resuming both frames
		// through the same runtime.rtCallResume indirect callsite): splice
		// immediately before the first shared caller.
		prefixEnd = ci + 1
	}
	if prefixEnd < 0 {
		// Fallback: scan from the innermost frame for the first frame whose
		// function entry appears in the panic stack (handles rare bottom-frame
		// mismatches without retaining scheduler frames before panPCs).
		for i := 0; i < curN && prefixEnd < 0; i++ {
			ce := rtFuncEntryForPC(curPCs[i], curEntries[i])
			if ce == 0 {
				continue
			}
			for j := 0; j < panN; j++ {
				if rtFuncEntryForPC(panPCs[j], panEntries[j]) == ce {
					prefixEnd = i
					break
				}
			}
		}
	}
	if prefixEnd < 0 {
		return curPCs[:curN], curEntries[:curN]
	}

	// Strip immediately preceding $deferUnwind / $resumeUnwind helper frames
	// and scheduler trampoline frames in O(N + M) total time so runtime.Stack
	// does not truncate at a scheduler boundary before reaching the spliced
	// panic origin.
	mp := gTLS.m
	var trimCur uint32
	if mp != nil {
		trimCur = mp.ehWrap.base
	}
	for prefixEnd > 0 {
		q := curPCs[prefixEnd-1]
		if q > 1 {
			q--
		}
		if e := rtPCLNFindEntry(q); e != nil && (e.flags&pclnFlagSkip != 0 || rtIsSchedBoundaryFunc(rtPCLNEntryName(e))) {
			prefixEnd--
			continue
		}
		if rtIsCoroBoundaryEntry(curEntries[prefixEnd-1], 0) || rtIsSchedResumeEntry(curEntries[prefixEnd-1]) {
			prefixEnd--
			continue
		}
		if prefixEnd-1 < len(curFPs) {
			k := ehWrapCursorKindDesc(mp, &trimCur, curFPs[prefixEnd-1])
			if k == ehWrapKindDeferUnwind || k == ehWrapKindCoroRecoverWrap {
				prefixEnd--
				continue
			}
		}
		break
	}

	outPCs := make([]uintptr, prefixEnd+panN)
	outEntries := make([]uintptr, prefixEnd+panN)
	for i := 0; i < prefixEnd; i++ {
		outPCs[i] = curPCs[i]
		outEntries[i] = curEntries[i]
	}
	for i := 0; i < panN; i++ {
		outPCs[prefixEnd+i] = panPCs[i]
		outEntries[prefixEnd+i] = panEntries[i]
	}
	return outPCs, outEntries
}
