//go:build llgo && !freestanding

package runtime

import "unsafe"

// Lock-free panic-origin backtrace ring and defer-landingpad stack splicing.

const (
	rtPanicRingSize  = 32
	rtPanicMaxFrames = 64
)

type rtPanicTrace struct {
	ex      unsafe.Pointer
	n       int32
	pcs     [rtPanicMaxFrames]uintptr
	entries [rtPanicMaxFrames]uintptr
}

var (
	rtPanicRingSeq uint32
	rtPanicRing    [rtPanicRingSize]rtPanicTrace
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
	seq := rtAtomicXadd32(&rtPanicRingSeq, 1) - 1
	idx := uintptr(seq) & (rtPanicRingSize - 1)
	slot := (*rtPanicTrace)(unsafe.Add(unsafe.Pointer(&rtPanicRing[0]), idx*unsafe.Sizeof(rtPanicTrace{})))
	rtAtomicStorePtr(&slot.ex, nil)
	pcsPtr := (*uintptr)(unsafe.Pointer(&slot.pcs))
	entPtr := (*uintptr)(unsafe.Pointer(&slot.entries))
	// Skip ehBacktrace (0) and rtCapturePanicStack (1) so pcs[0] begins at
	// runtime.gopanic (or the function into which gopanic was inlined).
	n := ehBacktrace(2, pcsPtr, entPtr, rtPanicMaxFrames, rtPanicMaxFrames)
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

func rtSplicePanicStack(curPCs, curEntries []uintptr) ([]uintptr, []uintptr) {
	ex := ehActivePanicPtr()
	if ex == nil {
		return curPCs, curEntries
	}
	pt := rtFindPanicTrace(ex)
	if pt == nil {
		return curPCs, curEntries
	}
	panN := int(rtAtomicLoad32((*uint32)(unsafe.Pointer(&pt.n))))
	if panN > rtPanicMaxFrames {
		panN = rtPanicMaxFrames
	}
	panN = rtTrimAfterMainEntry(pt.pcs[:panN])
	if panN == 0 {
		return curPCs, curEntries
	}
	curN := rtTrimAfterMainEntry(curPCs)

	// Walk from the common stack bottom upwards to locate the catching frame
	// where the defer-unwind landingpad diverged from the panic origin stack.
	ci := curN - 1
	pi := panN - 1
	for ci >= 0 && pi >= 0 && curPCs[ci] == pt.pcs[pi] {
		ci--
		pi--
	}
	prefixEnd := -1
	if ci >= 0 && pi >= 0 {
		ce := rtFuncEntryForPC(curPCs[ci], curEntries[ci])
		pe := rtFuncEntryForPC(pt.pcs[pi], pt.entries[pi])
		if ce != 0 && ce == pe {
			prefixEnd = ci
		}
	}
	if prefixEnd < 0 {
		// Fallback: scan upward from ci for the first frame whose function entry
		// appears in the panic stack (handles rare bottom-frame mismatches).
		for i := curN - 1; i >= 0 && prefixEnd < 0; i-- {
			ce := rtFuncEntryForPC(curPCs[i], curEntries[i])
			if ce == 0 {
				continue
			}
			for j := panN - 1; j >= 0; j-- {
				if rtFuncEntryForPC(pt.pcs[j], pt.entries[j]) == ce {
					prefixEnd = i
					break
				}
			}
		}
	}
	if prefixEnd < 0 {
		return curPCs[:curN], curEntries[:curN]
	}

	// Strip immediately preceding $deferUnwind / $resumeUnwind helper frames.
	for prefixEnd > 0 {
		q := curPCs[prefixEnd-1]
		if q > 1 {
			q--
		}
		if e := rtPCLNFindEntry(q); e != nil && e.flags&pclnFlagSkip != 0 {
			prefixEnd--
			continue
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
		outPCs[prefixEnd+i] = pt.pcs[i]
		outEntries[prefixEnd+i] = pt.entries[i]
	}
	return outPCs, outEntries
}
