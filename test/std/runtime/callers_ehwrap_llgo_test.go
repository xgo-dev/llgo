//go:build llgo

package runtime_test

import (
	"runtime"
	"testing"
	_ "unsafe"
)

//go:linkname rtEHBacktraceWithFP runtime.ehBacktraceWithFP
func rtEHBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int

//go:linkname rtEHEnterWrap runtime.ehEnterWrap
func rtEHEnterWrap(kind uint32) uint32

//go:linkname rtEHLeaveWrap runtime.ehLeaveWrap
func rtEHLeaveWrap(tok uint32)

//go:noinline
func captureWithFPRecurse(depth int, pcs, entries, fps []uintptr) int {
	if depth > 0 {
		n := captureWithFPRecurse(depth-1, pcs, entries, fps)
		runtime.KeepAlive(depth)
		return n
	}
	return rtEHBacktraceWithFP(1, &pcs[0], &entries[0], &fps[0], len(pcs), len(entries))
}

//go:noinline
func unmarkedSingleBodyProbe(innerSkip *int) int {
	n := innerCallersAfterMark(innerSkip)
	runtime.KeepAlive(innerSkip)
	return n
}

//go:noinline
func markedSingleBodyProbe(innerSkip *int) int {
	// Kind 3 == ehWrapKindSingleBody: only this frame's FP is marked, never its
	// callee's FP.
	tok := rtEHEnterWrap(3)
	n := innerCallersAfterMark(innerSkip)
	rtEHLeaveWrap(tok)
	return n
}

//go:noinline
func innerCallersAfterMark(innerSkip *int) int {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	// Verify Callers keeps innerCallersAfterMark and drops ONLY markedSingleBodyProbe
	// (confirming innerCallersAfterMark's FP is distinct from markedSingleBodyProbe).
	*innerSkip = n
	return n
}

// TestEHBacktraceWithFPStrictlyAscendingAndMarkIsolation verifies directly at
// runtime that ehBacktraceWithFP (Unix _Unwind_GetGR / Win64 RtlVirtualUnwind):
//  1. Captures strictly ascending, distinct non-zero FPs across real Go frames
//     (both full stack and truncated mid-stack with lookahead).
//  2. Only attributes ehWrapKindSingleBody to the exact marked frame, never to
//     its callee or caller.
func TestEHBacktraceWithFPStrictlyAscendingAndMarkIsolation(t *testing.T) {
	// 1. Full 20-frame capture: every Go frame in the recursion has distinct
	//    strictly increasing FP.
	var pcs, entries, fps [32]uintptr
	n := captureWithFPRecurse(20, pcs[:], entries[:], fps[:])
	if n < 22 {
		t.Fatalf("captureWithFPRecurse(20) = %d, want >= 22", n)
	}
	for i := 0; i < 20; i++ {
		if fps[i] == 0 {
			t.Fatalf("frame %d has zero FP in framed Go recursion (fps=%x)", i, fps[:21])
		}
		if i > 0 && fps[i] <= fps[i-1] {
			t.Fatalf("frame %d FP not strictly ascending: fps[%d]=%x <= fps[%d]=%x", i, i, fps[i], i-1, fps[i-1])
		}
	}

	// 2. Truncated mid-stack capture (maxFrames=5): the 1-frame lookahead at
	//    count == max must NOT clear a real framed Go function's FP.
	var tPCs, tEntries, tFPs [5]uintptr
	tn := captureWithFPRecurse(20, tPCs[:], tEntries[:], tFPs[:])
	if tn != 5 {
		t.Fatalf("truncated capture = %d, want 5", tn)
	}
	for i := 0; i < tn; i++ {
		if tFPs[i] == 0 {
			t.Fatalf("truncated capture wrongly cleared framed Go FP at index %d (fps=%x)", i, tFPs)
		}
		if i > 0 && tFPs[i] <= tFPs[i-1] {
			t.Fatalf("truncated capture FP not ascending at %d: %x <= %x", i, tFPs[i], tFPs[i-1])
		}
	}

	// 3. Mark isolation: in -pclntab=none mode (no PCLN entries), Callers uses
	//    mp.ehWrap FP filtering directly and must drop ONLY markedSingleBodyProbe
	//    (1 frame), keeping innerCallersAfterMark intact. In ALL modes (including
	//    default PCLN), active-panic filtering via ehFilterSingleBodyPCs also
	//    drops ONLY markedSingleBodyProbe.
	_, file, _, _ := runtime.Caller(0)
	noPCLN := file == "" || file == "???"
	if noPCLN {
		var unmarkedN, markedN int
		_ = unmarkedSingleBodyProbe(&unmarkedN)
		_ = markedSingleBodyProbe(&markedN)
		if markedN != unmarkedN-1 {
			t.Fatalf("-pclntab=none ehWrapKindSingleBody dropped %d frames (unmarked=%d marked=%d), want exact 1",
				unmarkedN-markedN, unmarkedN, markedN)
		}
	}

	var panicUnmarkedN, panicMarkedN int
	func() {
		defer func() {
			_ = unmarkedSingleBodyProbe(&panicUnmarkedN)
			_ = markedSingleBodyProbe(&panicMarkedN)
			_ = recover()
		}()
		panic("ehwrap-mark-isolation")
	}()
	if panicMarkedN != panicUnmarkedN-1 {
		t.Fatalf("active-panic ehFilterSingleBodyPCs dropped %d frames (unmarked=%d marked=%d), want exact 1",
			panicUnmarkedN-panicMarkedN, panicUnmarkedN, panicMarkedN)
	}
}
