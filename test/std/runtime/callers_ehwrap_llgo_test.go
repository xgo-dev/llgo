//go:build llgo && ((darwin && (arm64 || amd64)) || (linux && (arm64 || amd64 || 386 || arm)) || (windows && amd64))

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
func invokeSingleBodyMarkProbe(mark bool, outPCs *[]uintptr) int {
	n := singleBodyMarkProbe(mark, outPCs)
	runtime.KeepAlive(outPCs)
	return n + 1
}

//go:noinline
func singleBodyMarkProbe(mark bool, outPCs *[]uintptr) int {
	// Kind 3 == ehWrapKindSingleBody: marks strictly this frame's FP, never its
	// callee or caller. Using a single call site (with non-tail return n+1)
	// guarantees unmarked[1] is the exact return PC of this probe and
	// unmarked[2] is the exact return PC of invokeSingleBodyMarkProbe at both
	// -O0 and -O2 (zero byte-window heuristics).
	var tok uint32
	if mark {
		tok = rtEHEnterWrap(3)
	}
	n := innerCallersAfterMark(outPCs)
	if mark {
		rtEHLeaveWrap(tok)
	}
	runtime.KeepAlive(outPCs)
	return n + 1
}

//go:noinline
func innerCallersAfterMark(outPCs *[]uintptr) int {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	cp := make([]uintptr, n)
	copy(cp, pcs[:n])
	*outPCs = cp
	return n
}

func assertExactProbeFrameDropped(t *testing.T, label string, unmarked, marked []uintptr) {
	t.Helper()
	if len(unmarked) < 3 {
		t.Fatalf("%s: unmarked stack too short: len=%d", label, len(unmarked))
	}
	if len(marked) != len(unmarked)-1 {
		t.Fatalf("%s: dropped %d frames (unmarked=%d marked=%d), want exact 1",
			label, len(unmarked)-len(marked), len(unmarked), len(marked))
	}
	// 1. Callee innerCallersAfterMark MUST survive with identical PC at index 0.
	if marked[0] != unmarked[0] {
		t.Fatalf("%s: callee innerCallersAfterMark PC changed: marked[0]=%#x != unmarked[0]=%#x",
			label, marked[0], unmarked[0])
	}
	// 2. unmarked[1] is the exact return PC inside singleBodyMarkProbe; it MUST
	//    disappear completely from marked (exact PC inequality, no byte window).
	probePC := unmarked[1]
	for i, pc := range marked {
		if pc == probePC {
			t.Fatalf("%s: singleBodyMarkProbe exact PC (%#x) survived at marked[%d]", label, probePC, i)
		}
	}
	// 3. Immediate caller invokeSingleBodyMarkProbe (unmarked[2]) AND every
	//    ancestor frame above it MUST shift cleanly to marked[1:] PC-for-PC.
	for i := 1; i < len(marked); i++ {
		if marked[i] != unmarked[i+1] {
			t.Fatalf("%s: caller/ancestor PC mismatch at marked[%d]=%#x vs unmarked[%d]=%#x",
				label, i, marked[i], i+1, unmarked[i+1])
		}
	}
}

// TestEHBacktraceWithFPStrictlyAscendingAndMarkIsolation verifies directly at
// runtime that ehBacktraceWithFP (Unix _Unwind_GetGR / Win64 RtlVirtualUnwind):
//  1. Captures strictly ascending, distinct non-zero FPs across real Go frames
//     (both full stack and truncated mid-stack with lookahead).
//  2. Only attributes ehWrapKindSingleBody to the exact marked frame, never to
//     its callee or caller (verifying exact surviving/dropped PCs even when
//     symbols and PCLN are stripped).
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

	// 3. Mark isolation with exact call-site PC identity checks:
	//    Calling invokeSingleBodyMarkProbe inside a loop guarantees unmarked
	//    and marked invocations share the exact same call-site PC at every
	//    frame above singleBodyMarkProbe (zero byte-window heuristics).
	//    - In -pclntab=none mode, Callers uses mp.ehWrap directly.
	//    - In ALL modes, active-panic filtering uses ehFilterSingleBodyPCs.
	_, file, _, _ := runtime.Caller(0)
	noPCLN := file == "" || file == "???"
	if noPCLN {
		var captures [2][]uintptr
		for i, mark := range []bool{false, true} {
			_ = invokeSingleBodyMarkProbe(mark, &captures[i])
		}
		assertExactProbeFrameDropped(t, "-pclntab=none", captures[0], captures[1])
	}

	var panicCaptures [2][]uintptr
	func() {
		defer func() {
			for i, mark := range []bool{false, true} {
				_ = invokeSingleBodyMarkProbe(mark, &panicCaptures[i])
			}
			_ = recover()
		}()
		panic("ehwrap-mark-isolation")
	}()
	assertExactProbeFrameDropped(t, "active-panic", panicCaptures[0], panicCaptures[1])
}
