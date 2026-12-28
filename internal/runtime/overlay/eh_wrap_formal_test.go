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

	binarySearch := func(marksDesc []uintptr, lo, hi int, fp uintptr) (bool, int, int) {
		steps := 0
		for lo < hi {
			steps++
			mid := lo + (hi-lo)/2
			efp := marksDesc[mid]
			if efp == fp {
				return true, mid, steps
			}
			if efp > fp {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return false, lo, steps
	}

	filterLinear := func(pcs, fps []uintptr, marksDesc []uintptr) (kept []uintptr, steps int) {
		// Mirror ehWrapCursorKind 1:1: marksDesc stores largest FP at 0,
		// smallest FP at len-1. Out-of-range FPs return false in O(1);
		// out-of-order FPs recover via O(log M) binary search without
		// discarding any valid mark.
		if len(marksDesc) == 0 {
			return append([]uintptr(nil), pcs...), 0
		}
		maxFP := marksDesc[0]
		minFP := marksDesc[len(marksDesc)-1]
		cur := len(marksDesc)
		for i, fp := range fps {
			marked := false
			if fp >= minFP && fp <= maxFP {
				idx := cur
				if idx < len(marksDesc) && fp <= marksDesc[idx] {
					var bSteps int
					marked, cur, bSteps = binarySearch(marksDesc, idx, len(marksDesc), fp)
					steps += bSteps
				} else {
					scanSteps := 0
					for idx > 0 {
						steps++
						efp := marksDesc[idx-1]
						if efp < fp {
							idx--
							scanSteps++
							if scanSteps >= 8 && idx > 0 {
								var bSteps int
								marked, cur, bSteps = binarySearch(marksDesc, 0, idx, fp)
								steps += bSteps
								idx = -1
								break
							}
							continue
						}
						if efp == fp {
							cur = idx - 1
							marked = true
						} else {
							cur = idx
						}
						idx = -1
						break
					}
					if idx == 0 {
						cur = 0
					}
				}
			}
			if !marked {
				kept = append(kept, pcs[i])
			}
		}
		return kept, steps
	}

	trimDescLinear := func(fpsDesc []uintptr, marksDesc []uintptr) (trimmed int, steps int) {
		// Mirror ehWrapCursorKindDesc 1:1 for rtSplicePanicStack prefix trim.
		if len(marksDesc) == 0 {
			return 0, 0
		}
		maxFP := marksDesc[0]
		minFP := marksDesc[len(marksDesc)-1]
		cur := 0
		for _, fp := range fpsDesc {
			marked := false
			if fp >= minFP && fp <= maxFP {
				idx := cur
				if idx > 0 && fp >= marksDesc[idx-1] {
					var pos, bSteps int
					marked, pos, bSteps = binarySearch(marksDesc, 0, idx, fp)
					steps += bSteps
					if marked {
						cur = pos + 1
					} else {
						cur = pos
					}
				} else {
					scanSteps := 0
					for idx < len(marksDesc) {
						steps++
						efp := marksDesc[idx]
						if efp > fp {
							idx++
							scanSteps++
							if scanSteps >= 8 && idx < len(marksDesc) {
								var pos, bSteps int
								marked, pos, bSteps = binarySearch(marksDesc, idx, len(marksDesc), fp)
								steps += bSteps
								if marked {
									cur = pos + 1
								} else {
									cur = pos
								}
								idx = -1
								break
							}
							continue
						}
						if efp == fp {
							cur = idx + 1
							marked = true
						} else {
							cur = idx
						}
						idx = -1
						break
					}
					if idx == len(marksDesc) {
						cur = len(marksDesc)
					}
				}
			}
			if !marked {
				break
			}
			trimmed++
		}
		return trimmed, steps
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

	// 1d. Out-of-order / non-stack GP-register FP values (e.g. amd64 frameless
	//     helper reusing RBP as a GP register) must NEVER discard valid marks:
	//     - High out-of-range FP (0x7000) above maxMarkFP (0x2000) -> 0x2000 still filtered.
	//     - Mid-range out-of-order FP (0x2500) between [0x2000, 0x3000] -> both 0x2000 and 0x3000 still filtered.
	ooStack1 := []rawFrame{
		{pc: 0x201, fp: 0x1100},
		{pc: 0x202, fp: 0x7000},
		{pc: 0x203, fp: 0x2000},
		{pc: 0x204, fp: 0x3000},
	}
	ooPCs1, ooFPs1 := captureAndDisambig(ooStack1, 8, true)
	ooKept1, _ := filterLinear(ooPCs1, ooFPs1, []uintptr{0x2000})
	wantOO1 := []uintptr{0x201, 0x202, 0x204}
	if len(ooKept1) != len(wantOO1) || ooKept1[0] != 0x201 || ooKept1[1] != 0x202 || ooKept1[2] != 0x204 {
		t.Fatalf("high out-of-order FP discarded mark 0x2000: kept=%x, want %x", ooKept1, wantOO1)
	}

	ooStack2 := []rawFrame{
		{pc: 0x301, fp: 0x1100},
		{pc: 0x302, fp: 0x2500},
		{pc: 0x303, fp: 0x2000},
		{pc: 0x304, fp: 0x3000},
	}
	ooPCs2, ooFPs2 := captureAndDisambig(ooStack2, 8, true)
	ooKept2, _ := filterLinear(ooPCs2, ooFPs2, []uintptr{0x3000, 0x2000})
	wantOO2 := []uintptr{0x301, 0x302}
	if len(ooKept2) != len(wantOO2) || ooKept2[0] != 0x301 || ooKept2[1] != 0x302 {
		t.Fatalf("mid-range out-of-order FP discarded marks: kept=%x, want %x", ooKept2, wantOO2)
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

	// 2b. O(N + M) descending cursor verification for rtSplicePanicStack prefix
	//     trimming over 1024 consecutive defer-unwind/recover-wrap marks.
	const spliceMarks = 1024
	descMarks := make([]uintptr, spliceMarks)
	for i := range spliceMarks {
		descMarks[i] = uintptr((spliceMarks - i) * 0x40)
	}
	descFPs := make([]uintptr, spliceMarks+1)
	copy(descFPs, descMarks)
	descFPs[spliceMarks] = 0x20 // stops trim cleanly
	trimmed, descSteps := trimDescLinear(descFPs, descMarks)
	if trimmed != spliceMarks {
		t.Fatalf("descending splice trim stopped at %d, want %d", trimmed, spliceMarks)
	}
	if descSteps > 2*spliceMarks {
		t.Fatalf("descending splice trim took %d steps (> %d); expected O(N+M)", descSteps, 2*spliceMarks)
	}
	_ = kindSingleBody

	// 3. LIR audit: verify real Unix runtime uses _Unwind_GetGR in ehBacktraceCallback,
	//    linear ehWrapCursorKind in ehFilterSingleBodyPCs, and linear ehWrapCursorKindDesc
	//    in rtSplicePanicStack (no O(N^2) ehWrapLookupKind).
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
	} {
		t.Run("LIR_"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			cgu := getSharedRuntimePipeline(t, resolveSpec(t, tc.goos, tc.goarch), fullClosedO2Config()).cgu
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

			splice := cgu.Func("runtime.rtSplicePanicStack")
			if splice == nil {
				t.Fatal("missing runtime.rtSplicePanicStack")
			}
			hasDescCursor := false
			for bi := range splice.NumBlocks() {
				b := splice.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := b.Value(vi)
					if v.Op == lir.OpCall && v.AuxSym == "runtime.ehWrapCursorKindDesc" {
						hasDescCursor = true
					}
					if v.Op == lir.OpCall && (v.AuxSym == "runtime.ehWrapLookupKind" ||
						v.AuxSym == "runtime.ehIsMarkedDeferUnwind" ||
						v.AuxSym == "runtime.ehIsMarkedCoroRecoverWrap") {
						t.Fatalf("%s/%s: runtime.rtSplicePanicStack must use O(N+M) ehWrapCursorKindDesc, not %s", tc.goos, tc.goarch, v.AuxSym)
					}
				}
			}
			if !hasDescCursor {
				t.Fatalf("%s/%s: runtime.rtSplicePanicStack missing call to runtime.ehWrapCursorKindDesc", tc.goos, tc.goarch)
			}
		})
	}
}
