//go:build llgo && ((darwin && (arm64 || amd64)) || (linux && (arm64 || amd64 || 386 || arm)) || (windows && amd64))

package runtime_test

import (
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"
)

//go:linkname rtEHBacktraceWithFP runtime.ehBacktraceWithFP
func rtEHBacktraceWithFP(skip int, pcs, entries, fps *uintptr, maxFrames, maxEntries int) int

//go:linkname rtEHEnterWrap runtime.ehEnterWrap
func rtEHEnterWrap(kind uint32) uint32

//go:linkname rtEHLeaveWrap runtime.ehLeaveWrap
func rtEHLeaveWrap(tok uint32)

//go:linkname rtCurrentM runtime.rtCurrentM
func rtCurrentM() unsafe.Pointer

//go:linkname rtSaveSTWFrame runtime.rtSaveSTWFrame
func rtSaveSTWFrame(mp unsafe.Pointer)

//go:linkname rtClearSTWFrame runtime.rtClearSTWFrame
func rtClearSTWFrame(mp unsafe.Pointer)

//go:linkname rtWalkSTWMStack runtime.rtWalkSTWMStack
func rtWalkSTWMStack(mp unsafe.Pointer, dst *uintptr, flags *byte, maxN int, dropMarked bool) int

var (
	markProbeModes = []bool{false, true}
	markProbeCount atomic.Int32
)

//go:noinline
func runMarkProbeLoop(modes []bool, out [][]uintptr) int {
	n := 0
	for i := 0; i < len(modes) && i < len(out); i++ {
		n += invokeSingleBodyMarkProbe(modes[i], &out[i])
	}
	return n
}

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
	//    Driving a noinline slice-bounded loop with a runtime-sized destination
	//    slice prevents LLVM -O2 from peeling/unrolling the 2-iteration loop
	//    into distinct call sites, guaranteeing unmarked and marked invocations
	//    share the exact same PC at every frame above singleBodyMarkProbe.
	//    - In -pclntab=none mode, Callers uses mp.ehWrap directly.
	//    - In ALL modes, active-panic filtering uses ehFilterSingleBodyPCs.
	markProbeCount.Store(int32(len(markProbeModes)))
	_, file, _, _ := runtime.Caller(0)
	noPCLN := file == "" || file == "???"
	if noPCLN {
		nModes := int(markProbeCount.Load())
		captures := make([][]uintptr, nModes)
		_ = runMarkProbeLoop(markProbeModes[:nModes], captures)
		assertExactProbeFrameDropped(t, "-pclntab=none", captures[0], captures[1])
	}

	nModes := int(markProbeCount.Load())
	panicCaptures := make([][]uintptr, nModes)
	func() {
		defer func() {
			_ = runMarkProbeLoop(markProbeModes[:nModes], panicCaptures)
			_ = recover()
		}()
		panic("ehwrap-mark-isolation")
	}()
	assertExactProbeFrameDropped(t, "active-panic", panicCaptures[0], panicCaptures[1])
}

type stwBudgetSnap struct {
	refN   int
	refPCs [3]uintptr
	refFlg [3]byte

	dropN   int
	dropPCs [2]uintptr
	dropFlg [2]byte

	keepN   int
	keepPCs [2]uintptr
	keepFlg [2]byte
}

//go:noinline
func stwBudgetCapture(out *stwBudgetSnap) int {
	mp := rtCurrentM()
	rtSaveSTWFrame(mp)
	out.refN = rtWalkSTWMStack(mp, &out.refPCs[0], &out.refFlg[0], 3, false)
	out.dropN = rtWalkSTWMStack(mp, &out.dropPCs[0], &out.dropFlg[0], 2, true)
	out.keepN = rtWalkSTWMStack(mp, &out.keepPCs[0], &out.keepFlg[0], 2, false)
	rtClearSTWFrame(mp)
	runtime.KeepAlive(out)
	return out.dropN + 1
}

//go:noinline
func stwBudgetMarkedWrapper(out *stwBudgetSnap) int {
	tok := rtEHEnterWrap(3)
	n := stwBudgetCapture(out)
	rtEHLeaveWrap(tok)
	runtime.KeepAlive(out)
	return n + 1
}

//go:noinline
func stwBudgetUserA(out *stwBudgetSnap) int {
	n := stwBudgetMarkedWrapper(out)
	runtime.KeepAlive(out)
	return n + 1
}

//go:noinline
func stwBudgetUserB(out *stwBudgetSnap) int {
	n := stwBudgetUserA(out)
	runtime.KeepAlive(out)
	return n + 1
}

// TestRTWalkSTWMStackDropMarkedBudget exercises the REAL production Unix
// rtWalkSTWMStack with a 2-slot buffer over [marked wrapper, user A, user B]:
//   - dropMarked=true MUST skip the marked wrapper without consuming a dst slot
//     so BOTH user A and user B fit in the 2-slot buffer.
//   - dropMarked=false MUST keep the marked wrapper at slot 0 with flags[0]==1
//     and user A at slot 1 with flags[1]==0.
func TestRTWalkSTWMStackDropMarkedBudget(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") ||
		(runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64" && runtime.GOARCH != "386") {
		t.Skip("Unix FP-chain rtWalkSTWMStack test only applies to darwin/linux on arm64/amd64/386")
	}
	_, file, _, _ := runtime.Caller(0)
	if file != "" && file != "???" {
		t.Skip("dropMarked ehWrap path is active when PCLN is absent (-pclntab=none)")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var snap stwBudgetSnap
	_ = stwBudgetUserB(&snap)
	if snap.refN != 3 {
		t.Fatalf("refN=%d, want 3 (refPCs=%x refFlg=%v)", snap.refN, snap.refPCs, snap.refFlg)
	}
	if snap.refFlg[0] != 1 || snap.refFlg[1] != 0 || snap.refFlg[2] != 0 {
		t.Fatalf("refFlg=%v, want [1 0 0] (refPCs=%x)", snap.refFlg, snap.refPCs)
	}
	if snap.dropN != 2 || snap.dropPCs[0] != snap.refPCs[1] || snap.dropPCs[1] != snap.refPCs[2] ||
		snap.dropFlg[0] != 0 || snap.dropFlg[1] != 0 {
		t.Fatalf("dropMarked=true failed to preserve 2-slot PC budget: dropN=%d dropPCs=%x dropFlg=%v, want [%x %x] [0 0]",
			snap.dropN, snap.dropPCs, snap.dropFlg, snap.refPCs[1], snap.refPCs[2])
	}
	if snap.keepN != 2 || snap.keepPCs[0] != snap.refPCs[0] || snap.keepPCs[1] != snap.refPCs[1] ||
		snap.keepFlg[0] != 1 || snap.keepFlg[1] != 0 {
		t.Fatalf("dropMarked=false mismatch: keepN=%d keepPCs=%x keepFlg=%v, want [%x %x] [1 0]",
			snap.keepN, snap.keepPCs, snap.keepFlg, snap.refPCs[0], snap.refPCs[1])
	}
}
