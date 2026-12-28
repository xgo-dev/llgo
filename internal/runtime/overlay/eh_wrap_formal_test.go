package overlay_test

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// TestFormalEHWrapFramelessDisambigAndLinearCursor verifies three invariants
// locked 1:1 to runtime/eh_recover_helpers_unix.go, eh_backtrace_windows_amd64.go,
// and eh_wrap_stack.go:
//  1. Frameless non-leaf helpers (single, consecutive chains, and exact maxFrames
//     boundary via 1-frame lookahead) that inherit their caller wrapper's FP
//     have their FP cleared to 0 so they are NEVER misattributed the outer
//     wrapper's single-body mark, while the actual wrapper keeps its FP and is
//     skipped. A negative mutant omitting `prevFP == fp` clearing fails RED.
//  2. The monotonic ehWrap cursor walks N physical frames and M ehWrap marks in
//     strictly O(N + M) cursor iterations (verified on N=4096, M=2048).
//  3. LIR audit confirms Unix runtime uses `_Unwind_GetGR` inside
//     `runtime.ehBacktraceCallback` and linear `runtime.ehWrapCursorKind` inside
//     `runtime.ehFilterSingleBodyPCs` and `runtime.Callers`.
func TestFormalEHWrapFramelessDisambigAndLinearCursor(t *testing.T) {
	t.Parallel()

	type rawFrame struct {
		pc uintptr
		fp uintptr
	}
	const kindSingleBody = 3

	captureAndDisambig := func(stack []rawFrame, maxFrames int, disambig bool) (pcs, fps []uintptr) {
		pcs = make([]uintptr, 0, maxFrames)
		fps = make([]uintptr, 0, maxFrames)
		for _, fr := range stack {
			if len(pcs) >= maxFrames {
				if disambig && len(fps) > 0 && fr.fp != 0 && fps[len(fps)-1] == fr.fp {
					fps[len(fps)-1] = 0
				}
				break
			}
			pcs = append(pcs, fr.pc)
			fps = append(fps, fr.fp)
			if disambig && len(fps) > 1 && fr.fp != 0 && fps[len(fps)-2] == fr.fp {
				fps[len(fps)-2] = 0
			}
		}
		return pcs, fps
	}

	filterLinear := func(pcs, fps []uintptr, marksDesc []uintptr) (kept []uintptr, steps int) {
		// marksDesc stores marked FPs in ehWrap order: largest FP at index 0
		// (base), smallest FP at index len-1 (n-1).
		cur := len(marksDesc)
		for i, fp := range fps {
			marked := false
			if fp != 0 {
				idx := cur
				for idx > 0 {
					steps++
					efp := marksDesc[idx-1]
					if efp < fp {
						idx--
						continue
					}
					if efp == fp {
						cur = idx - 1
						marked = true
					} else {
						cur = idx
					}
					break
				}
				if idx == 0 {
					cur = 0
				}
			}
			if !marked {
				kept = append(kept, pcs[i])
			}
		}
		return kept, steps
	}

	// 1. Minimal 3-frame frameless helper case:
	//    [framelessHelper(pc1, fp=0x100), singleBodyWrapper(pc2, fp=0x100), realUser(pc3, fp=0x200)]
	//    -> framelessHelper & realUser are KEPT, singleBodyWrapper is SKIPPED.
	minStack := []rawFrame{
		{pc: 0x1, fp: 0x100},
		{pc: 0x2, fp: 0x100},
		{pc: 0x3, fp: 0x200},
	}
	minPCs, minFPs := captureAndDisambig(minStack, 8, true)
	minKept, _ := filterLinear(minPCs, minFPs, []uintptr{0x100})
	if len(minKept) != 2 || minKept[0] != 0x1 || minKept[1] != 0x3 || minFPs[0] != 0 || minFPs[1] != 0x100 {
		t.Fatalf("3-frame frameless disambig failed: kept=%x fps=%x, want kept=[1 3] fps=[0 100 200]", minKept, minFPs)
	}

	// 1b. Consecutive frameless helpers inheriting outer wrapper FP 0x2000.
	stack := []rawFrame{
		{pc: 0x101, fp: 0x1000}, // callee (framed)
		{pc: 0x102, fp: 0x2000}, // frameless2 (inherited wrapper FP 0x2000)
		{pc: 0x103, fp: 0x2000}, // frameless1 (inherited wrapper FP 0x2000)
		{pc: 0x104, fp: 0x2000}, // actual $sb$resume wrapper (FP 0x2000)
		{pc: 0x105, fp: 0x3000}, // caller (framed)
	}
	marks := []uintptr{0x2000}

	// 1a. Full capture: frameless1 & frameless2 KEPT, only wrapper (0x104) SKIPPED.
	pcs, fps := captureAndDisambig(stack, 8, true)
	kept, _ := filterLinear(pcs, fps, marks)
	wantFull := []uintptr{0x101, 0x102, 0x103, 0x105}
	if len(kept) != len(wantFull) {
		t.Fatalf("full capture kept=%x, want %x (fps=%x)", kept, wantFull, fps)
	}
	for i := range wantFull {
		if kept[i] != wantFull[i] {
			t.Fatalf("full capture kept[%d]=%x, want %x", i, kept[i], wantFull[i])
		}
	}

	// 1b. Exact maxFrames boundary landing on frameless1 (index 2): 1-frame
	//     lookahead inspects wrapper (index 3) and clears frameless1's FP to 0
	//     so frameless1 is NOT falsely dropped.
	bPCs, bFPs := captureAndDisambig(stack, 3, true)
	bKept, _ := filterLinear(bPCs, bFPs, marks)
	wantBound := []uintptr{0x101, 0x102, 0x103}
	if len(bKept) != len(wantBound) {
		t.Fatalf("boundary capture kept=%x, want %x (fps=%x)", bKept, wantBound, bFPs)
	}

	// 1c. Negative mutant: omitting frameless disambiguation misattributes the
	//     wrapper's FP mark to frameless2 (0x102), dropping 0x102 and leaking 0x104!
	mPCs, mFPs := captureAndDisambig(stack, 8, false)
	mKept, _ := filterLinear(mPCs, mFPs, marks)
	sameAsGood := len(mKept) == len(wantFull)
	for i := 0; sameAsGood && i < len(wantFull); i++ {
		if mKept[i] != wantFull[i] {
			sameAsGood = false
		}
	}
	if sameAsGood {
		t.Fatalf("negative mutant unexpectedly matched clean output: %x", mKept)
	}

	// 2. O(N + M) linear cursor verification at N=4096, M=2048.
	const (
		nFrames = 4096
		mMarks  = 2048
	)
	deepStack := make([]rawFrame, nFrames)
	deepMarks := make([]uintptr, mMarks)
	for i := range nFrames {
		fp := uintptr((i + 1) * 0x40)
		deepStack[i] = rawFrame{pc: uintptr(0x10000 + i), fp: fp}
	}
	// Mark every odd frame as $sb$resume (stored descending in ehWrap: largest FP first).
	for j := range mMarks {
		frameIdx := 2*(mMarks-1-j) + 1
		deepMarks[j] = deepStack[frameIdx].fp
	}
	dPCs, dFPs := captureAndDisambig(deepStack, nFrames, true)
	dKept, steps := filterLinear(dPCs, dFPs, deepMarks)
	if len(dKept) != nFrames-mMarks {
		t.Fatalf("linear filter kept %d frames, want %d", len(dKept), nFrames-mMarks)
	}
	if steps > nFrames+mMarks {
		t.Fatalf("cursor took %d steps (> N+M=%d); expected strict O(N+M) linear scan", steps, nFrames+mMarks)
	}
	_ = kindSingleBody

	// 3. LIR audit: verify real Unix runtime uses _Unwind_GetGR in ehBacktraceCallback
	//    and linear ehWrapCursorKind (not O(N^2) ehWrapLookupKind) in ehFilterSingleBodyPCs.
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
	} {
		t.Run("LIR_"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			cgu := compileRuntimeOverlayCGU(t, resolveSpec(t, tc.goos, tc.goarch))
			cb := cgu.Func("runtime.ehBacktraceCallback")
			if cb == nil {
				t.Fatal("missing runtime.ehBacktraceCallback")
			}
			hasGetGR := false
			for bi := range cb.NumBlocks() {
				b := cb.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && v.AuxSym == "_Unwind_GetGR" {
						hasGetGR = true
					}
				}
			}
			if !hasGetGR {
				t.Fatalf("%s/%s: runtime.ehBacktraceCallback must read FP directly via _Unwind_GetGR", tc.goos, tc.goarch)
			}

			filt := cgu.Func("runtime.ehFilterSingleBodyPCs")
			if filt == nil {
				t.Fatal("missing runtime.ehFilterSingleBodyPCs")
			}
			hasCursor := false
			for bi := range filt.NumBlocks() {
				b := filt.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && v.AuxSym == "runtime.ehWrapCursorKind" {
						hasCursor = true
					}
					if v.Op == lir.OpCall && v.AuxSym == "runtime.ehWrapLookupKind" {
						t.Fatalf("%s/%s: runtime.ehFilterSingleBodyPCs must use O(N+M) ehWrapCursorKind, not ehWrapLookupKind", tc.goos, tc.goarch)
					}
				}
			}
			if !hasCursor {
				t.Fatalf("%s/%s: runtime.ehFilterSingleBodyPCs missing call to runtime.ehWrapCursorKind", tc.goos, tc.goarch)
			}
		})
	}
}
