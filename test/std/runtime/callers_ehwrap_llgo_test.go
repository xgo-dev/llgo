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
func unmarkedSingleBodyProbe(outPCs *[]uintptr, selfPC *uintptr) int {
	pc, _, _, _ := runtime.Caller(0)
	*selfPC = pc
	n := innerCallersAfterMark(outPCs)
	runtime.KeepAlive(outPCs)
	return n
}

//go:noinline
func markedSingleBodyProbe(outPCs *[]uintptr, selfPC *uintptr) int {
	// Kind 3 == ehWrapKindSingleBody: only this frame's FP is marked, never its
	// callee's FP.
	pc, _, _, _ := runtime.Caller(0)
	*selfPC = pc
	tok := rtEHEnterWrap(3)
	n := innerCallersAfterMark(outPCs)
	rtEHLeaveWrap(tok)
	return n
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

func pcDistance(a, b uintptr) uintptr {
	if a >= b {
		return a - b
	}
	return b - a
}

func assertExactProbeFrameDropped(t *testing.T, label string, unmarked, marked []uintptr, unmarkedSelf, markedSelf uintptr) {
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
	// 2. unmarked[1] belongs to unmarkedSingleBodyProbe; marked[1] must NOT be
	//    markedSingleBodyProbe (it must be the caller frame adjacent to unmarked[2]).
	if unmarkedSelf != 0 && pcDistance(unmarked[1], unmarkedSelf) >= 512 {
		t.Fatalf("%s: unmarked[1]=%#x not inside unmarkedSingleBodyProbe (self=%#x)",
			label, unmarked[1], unmarkedSelf)
	}
	if markedSelf != 0 {
		for i, pc := range marked {
			if pcDistance(pc, markedSelf) < 256 {
				t.Fatalf("%s: markedSingleBodyProbe PC (%#x) survived at marked[%d]=%#x",
					label, markedSelf, i, pc)
			}
		}
	}
	// 3. Every ancestor caller frame above the probe must match PC-for-PC.
	for i := 2; i < len(marked); i++ {
		if marked[i] != unmarked[i+1] {
			t.Fatalf("%s: ancestor PC mismatch at marked[%d]=%#x vs unmarked[%d]=%#x",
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

	// 3. Mark isolation with exact PC identity checks:
	//    - In -pclntab=none mode, Callers uses mp.ehWrap directly.
	//    - In ALL modes, active-panic filtering uses ehFilterSingleBodyPCs.
	_, file, _, _ := runtime.Caller(0)
	noPCLN := file == "" || file == "???"
	if noPCLN {
		var unmarkedPCs, markedPCs []uintptr
		var unmarkedSelf, markedSelf uintptr
		_ = unmarkedSingleBodyProbe(&unmarkedPCs, &unmarkedSelf)
		_ = markedSingleBodyProbe(&markedPCs, &markedSelf)
		assertExactProbeFrameDropped(t, "-pclntab=none", unmarkedPCs, markedPCs, unmarkedSelf, markedSelf)
	}

	var panicUnmarkedPCs, panicMarkedPCs []uintptr
	var panicUnmarkedSelf, panicMarkedSelf uintptr
	func() {
		defer func() {
			_ = unmarkedSingleBodyProbe(&panicUnmarkedPCs, &panicUnmarkedSelf)
			_ = markedSingleBodyProbe(&panicMarkedPCs, &panicMarkedSelf)
			_ = recover()
		}()
		panic("ehwrap-mark-isolation")
	}()
	assertExactProbeFrameDropped(t, "active-panic", panicUnmarkedPCs, panicMarkedPCs, panicUnmarkedSelf, panicMarkedSelf)
}
