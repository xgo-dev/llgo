package overlay_test

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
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
		// Mirror ehWrapCursorKind 1:1 (exponential galloping search):
		// strictly O(N + M) for dense and sparse ascending FP walks, O(1) for
		// out-of-range FPs, and O(log M) recovery on out-of-order reversals.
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
				} else if idx > 0 {
					steps++
					efp0 := marksDesc[idx-1]
					if efp0 == fp {
						cur = idx - 1
						marked = true
					} else if efp0 > fp {
						cur = idx
					} else {
						hi := idx - 1
						step := 1
						for hi > 0 {
							next := hi - step
							if next < 0 {
								next = 0
							}
							steps++
							efp := marksDesc[next]
							if efp == fp {
								cur = next
								marked = true
								break
							}
							if efp < fp {
								hi = next
								step <<= 1
								continue
							}
							var bSteps int
							marked, cur, bSteps = binarySearch(marksDesc, next+1, hi, fp)
							steps += bSteps
							break
						}
						if hi == 0 && !marked {
							cur = 0
						}
					}
				}
			}
			if !marked {
				kept = append(kept, pcs[i])
			}
		}
		return kept, steps
	}

	trimDescLinear := func(fpsDesc []uintptr, marksDesc []uintptr, stopOnMiss bool) (matched int, steps int) {
		// Mirror ehWrapCursorKindDesc 1:1 (exponential galloping search).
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
				} else if idx < len(marksDesc) {
					steps++
					efp0 := marksDesc[idx]
					if efp0 == fp {
						cur = idx + 1
						marked = true
					} else if efp0 < fp {
						cur = idx
					} else {
						lo := idx
						step := 1
						for lo+1 < len(marksDesc) {
							next := lo + step
							if next >= len(marksDesc) {
								next = len(marksDesc) - 1
							}
							steps++
							efp := marksDesc[next]
							if efp == fp {
								cur = next + 1
								marked = true
								break
							}
							if efp > fp {
								lo = next
								step <<= 1
								continue
							}
							var pos, bSteps int
							marked, pos, bSteps = binarySearch(marksDesc, lo+1, next, fp)
							steps += bSteps
							if marked {
								cur = pos + 1
							} else {
								cur = pos
							}
							break
						}
						if lo+1 >= len(marksDesc) && !marked {
							cur = len(marksDesc)
						}
					}
				}
			}
			if marked {
				matched++
			} else if stopOnMiss {
				break
			}
		}
		return matched, steps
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
	trimmed, descSteps := trimDescLinear(descFPs, descMarks, true)
	if trimmed != spliceMarks {
		t.Fatalf("descending splice trim stopped at %d, want %d", trimmed, spliceMarks)
	}
	if descSteps > 2*spliceMarks {
		t.Fatalf("descending splice trim took %d steps (> %d); expected O(N+M)", descSteps, 2*spliceMarks)
	}

	// 2c. Sparse monotone walks (querying every 9th mark over M=1024 marks)
	//     must remain strictly O(N + M) in BOTH ascending and descending
	//     directions (galloping search avoids Theta(N log M) full-range rescans).
	var sparseAscPCs, sparseAscFPs, sparseDescFPs []uintptr
	for i := spliceMarks - 1; i >= 0; i -= 9 {
		sparseAscPCs = append(sparseAscPCs, uintptr(0x5000+i))
		sparseAscFPs = append(sparseAscFPs, descMarks[i])
	}
	for i := 0; i < spliceMarks; i += 9 {
		sparseDescFPs = append(sparseDescFPs, descMarks[i])
	}
	sparseKept, sparseAscSteps := filterLinear(sparseAscPCs, sparseAscFPs, descMarks)
	if len(sparseKept) != 0 {
		t.Fatalf("sparse ascending walk missed %d marked frames", len(sparseKept))
	}
	if sparseAscSteps > len(sparseAscFPs)+spliceMarks {
		t.Fatalf("sparse ascending walk took %d steps (> N+M=%d)", sparseAscSteps, len(sparseAscFPs)+spliceMarks)
	}
	sparseDescMatched, sparseDescSteps := trimDescLinear(sparseDescFPs, descMarks, false)
	if sparseDescMatched != len(sparseDescFPs) {
		t.Fatalf("sparse descending walk matched %d/%d marks", sparseDescMatched, len(sparseDescFPs))
	}
	if sparseDescSteps > len(sparseDescFPs)+spliceMarks {
		t.Fatalf("sparse descending walk took %d steps (> N+M=%d)", sparseDescSteps, len(sparseDescFPs)+spliceMarks)
	}

	// 2d. STW PC-budget preservation: with a 2-slot buffer over
	//     [marked wrapper, user A, user B], dropMarked=true skips the marked
	//     frame during capture so BOTH user A and user B survive.
	walkSTWModel := func(frames []rawFrame, marks map[uintptr]bool, maxN int, dropMarked bool) []uintptr {
		dst := make([]uintptr, 0, maxN)
		for _, fr := range frames {
			if len(dst) >= maxN {
				break
			}
			if marks[fr.fp] && dropMarked {
				continue
			}
			dst = append(dst, fr.pc)
		}
		return dst
	}
	stwFrames := []rawFrame{{pc: 0xA0, fp: 0x2000}, {pc: 0xA1, fp: 0x3000}, {pc: 0xA2, fp: 0x4000}}
	stwMarks := map[uintptr]bool{0x2000: true}
	gotDrop := walkSTWModel(stwFrames, stwMarks, 2, true)
	if len(gotDrop) != 2 || gotDrop[0] != 0xA1 || gotDrop[1] != 0xA2 {
		t.Fatalf("dropMarked=true STW walk got %x, want [a1 a2]", gotDrop)
	}
	gotKeep := walkSTWModel(stwFrames, stwMarks, 2, false)
	if len(gotKeep) != 2 || gotKeep[0] != 0xA0 || gotKeep[1] != 0xA1 {
		t.Fatalf("dropMarked=false negative control got %x, want [a0 a1]", gotKeep)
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

			// Verify rtLocalSymProbeAnchor stays LinkInternal + VisHidden even
			// after CGU sharding (so Darwin c-shared strip -x strips it identically
			// to compiler-synthesized LinkInternal $sb$resume trampolines).
			var anchor *lir.Global
			for i := range cgu.Globals {
				if cgu.Globals[i].Sym == "runtime.rtLocalSymProbeAnchor" {
					anchor = &cgu.Globals[i]
					break
				}
			}
			if anchor == nil || anchor.Linkage != lir.LinkInternal || anchor.Vis != lir.VisHidden {
				t.Fatalf("%s/%s: runtime.rtLocalSymProbeAnchor linkage/vis invalid: %+v", tc.goos, tc.goarch, anchor)
			}
			shards, err := lir.ShardCGU(cgu, lir.ShardOptions{})
			if err != nil {
				t.Fatalf("%s/%s: ShardCGU: %v", tc.goos, tc.goarch, err)
			}
			var shardedAnchor *lir.Global
			for _, sc := range shards {
				for i := range sc.Globals {
					if sc.Globals[i].Sym == "runtime.rtLocalSymProbeAnchor" && !sc.Globals[i].ExternDecl {
						shardedAnchor = &sc.Globals[i]
					}
				}
			}
			if shardedAnchor == nil || shardedAnchor.Linkage != lir.LinkInternal || shardedAnchor.Vis != lir.VisHidden {
				t.Fatalf("%s/%s: sharded runtime.rtLocalSymProbeAnchor lost LinkInternal/VisHidden: %+v", tc.goos, tc.goarch, shardedAnchor)
			}

			// Verify arm64 hardware-fault leaf classification runs in normal
			// execution context via rtArm64PatchFaultLR -> rtArm64ProbeAndPatchLR
			// -> _Unwind_Backtrace (zero instruction scans, zero lr-4/callerFP+8
			// heuristics, zero _Unwind_FindEnclosingFunction dependency).
			if tc.goarch == "arm64" {
				if cgu.Func("runtime.rtArm64IsLeafFrame") != nil {
					t.Fatalf("%s/%s: obsolete signal-handler runtime.rtArm64IsLeafFrame must not exist", tc.goos, tc.goarch)
				}
				pf := cgu.Func("runtime.rtPanicFault")
				patchFn := cgu.Func("runtime.rtArm64PatchFaultLR")
				probeFn := cgu.Func("runtime.rtArm64ProbeAndPatchLR")
				if pf == nil || patchFn == nil || probeFn == nil {
					t.Fatalf("%s/%s: missing rtPanicFault (%v), rtArm64PatchFaultLR (%v), or rtArm64ProbeAndPatchLR (%v)",
						tc.goos, tc.goarch, pf != nil, patchFn != nil, probeFn != nil)
				}
				hasCall := func(fn *lir.Func, sym string) bool {
					for bi := range fn.NumBlocks() {
						b := fn.Block(ssa.BlockID(bi))
						for vi := range b.NumValues() {
							v := b.Value(vi)
							if v.Op == lir.OpCall && v.AuxSym == sym {
								return true
							}
						}
					}
					return false
				}
				if !hasCall(pf, "runtime.rtArm64PatchFaultLR") {
					t.Fatalf("%s/%s: runtime.rtPanicFault must call runtime.rtArm64PatchFaultLR", tc.goos, tc.goarch)
				}
				if !hasCall(patchFn, "runtime.rtArm64ProbeAndPatchLR") {
					t.Fatalf("%s/%s: runtime.rtArm64PatchFaultLR must call runtime.rtArm64ProbeAndPatchLR", tc.goos, tc.goarch)
				}
				if !hasCall(probeFn, "_Unwind_Backtrace") {
					t.Fatalf("%s/%s: runtime.rtArm64ProbeAndPatchLR must call _Unwind_Backtrace", tc.goos, tc.goarch)
				}
				if hasCall(patchFn, "_Unwind_FindEnclosingFunction") || hasCall(probeFn, "_Unwind_FindEnclosingFunction") {
					t.Fatalf("%s/%s: arm64 fault probe must not depend on _Unwind_FindEnclosingFunction", tc.goos, tc.goarch)
				}
			}
		})
	}
}

// TestFaultPanicStackRealignX86_64 verifies that runtime.rtPanicFault emits
// LLVM "frame-pointer"="all" and "stackrealign" on linux/amd64 and darwin/amd64
// so a shrink-wrapped leaf hardware fault entering rtPanicFault with rsp%16==0
// realigns %rsp (andq $-16, %rsp) with CFA=RBP+16 before calling libgcc/libunwind.
func TestFaultPanicStackRealignX86_64(t *testing.T) {
	t.Parallel()
	be, _ := llvm.New(llvm.Config{})
	if be != nil {
		defer be.Close()
	}
	for _, tc := range []struct {
		goos, goarch, triple string
	}{
		{"linux", "amd64", "x86_64-unknown-linux-gnu"},
		{"darwin", "amd64", "x86_64-apple-macosx14.0.0"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			irArt := getSharedRuntimeIR(t, spec, fullClosedO2Config(), backend.OptO2)
			ir := irArt.ir
			defMarker := `define `
			idx := strings.Index(ir, `@"runtime.rtPanicFault"(`)
			if idx < 0 {
				idx = strings.Index(ir, `@runtime.rtPanicFault(`)
			}
			if idx < 0 {
				t.Fatalf("%s/%s: missing runtime.rtPanicFault in IR", tc.goos, tc.goarch)
			}
			lineStart := strings.LastIndexByte(ir[:idx], '\n') + 1
			lineEnd := strings.IndexByte(ir[idx:], '\n')
			if lineEnd < 0 {
				lineEnd = len(ir) - idx
			}
			defLine := ir[lineStart : idx+lineEnd]
			if !strings.Contains(defLine, defMarker) {
				t.Fatalf("%s/%s: unexpected rtPanicFault line: %q", tc.goos, tc.goarch, defLine)
			}
			hashIdx := strings.LastIndexByte(defLine, '#')
			if hashIdx < 0 {
				t.Fatalf("%s/%s: missing attr group on rtPanicFault: %q", tc.goos, tc.goarch, defLine)
			}
			grp := strings.Fields(defLine[hashIdx:])[0]
			attrMarker := "attributes " + grp + " = {"
			aIdx := strings.Index(ir, attrMarker)
			if aIdx < 0 {
				t.Fatalf("%s/%s: missing %q in IR", tc.goos, tc.goarch, attrMarker)
			}
			aEnd := strings.IndexByte(ir[aIdx:], '\n')
			attrLine := ir[aIdx : aIdx+aEnd]
			if !strings.Contains(attrLine, `"frame-pointer"="all"`) || !strings.Contains(attrLine, `"stackrealign"`) {
				t.Fatalf("%s/%s: rtPanicFault attrs missing frame-pointer=all / stackrealign: %s", tc.goos, tc.goarch, attrLine)
			}

			// Gate clang -O2 -S ASM inspection on IR21 clang + target availability
			// while keeping the IR assertions above unconditional everywhere.
			if be == nil || !be.SupportsIR21Clang() || be.ClangPath() == "" {
				return
			}
			cmd := exec.Command(be.ClangPath(), "--target="+tc.triple, "-x", "ir", "-O2", "-S", "-Wno-override-module", "-", "-o", "-")
			cmd.Stdin = strings.NewReader(ir)
			var out, stderr bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				errTxt := stderr.String()
				if strings.Contains(errTxt, "unable to create target") || strings.Contains(errTxt, "unknown target") {
					t.Skipf("%s/%s: clang lacks target %s: %s", tc.goos, tc.goarch, tc.triple, errTxt)
				}
				t.Fatalf("%s/%s: clang -O2 -S failed: %v\n%s", tc.goos, tc.goarch, err, errTxt)
			}
			asm := out.String()
			fnIdx := strings.Index(asm, "runtime.rtPanicFault:")
			if fnIdx < 0 {
				t.Fatalf("%s/%s: missing runtime.rtPanicFault label in ASM", tc.goos, tc.goarch)
			}
			// Bound rtPanicFault strictly to its own function body: strip
			// inline comments (# or //), never stop on .p2align, and terminate
			// at the next non-local function symbol label (or after ELF
			// .size runtime.rtPanicFault + its trailing .cfi_endproc).
			rest := asm[fnIdx:]
			lines := strings.Split(rest, "\n")
			var bodyLines []string
			sawSize := false
			for li, line := range lines {
				if li > 0 {
					code := line
					if ci := strings.IndexByte(code, '#'); ci >= 0 {
						code = code[:ci]
					}
					if ci := strings.Index(code, "//"); ci >= 0 {
						code = code[:ci]
					}
					trim := strings.TrimSpace(code)
					if sawSize {
						if trim == ".cfi_endproc" {
							bodyLines = append(bodyLines, line)
						}
						break
					}
					if strings.HasSuffix(trim, ":") && !strings.HasPrefix(trim, ".") && !strings.HasPrefix(trim, "L") {
						break
					}
					if strings.HasPrefix(trim, ".size") && strings.Contains(trim, "runtime.rtPanicFault") {
						sawSize = true
					}
				}
				bodyLines = append(bodyLines, line)
			}
			body := strings.Join(bodyLines, "\n")
			endIdx := strings.Index(body, ".cfi_endproc")
			if endIdx < 0 {
				t.Fatalf("%s/%s: runtime.rtPanicFault ASM missing its own .cfi_endproc:\n%s", tc.goos, tc.goarch, body)
			}
			offIdx := strings.Index(body, ".cfi_def_cfa_offset 16")
			regIdx := strings.Index(body, ".cfi_def_cfa_register %rbp")
			andIdx := strings.Index(body, "andq\t$-16, %rsp")
			if andIdx < 0 {
				andIdx = strings.Index(body, "andq $-16, %rsp")
			}
			if offIdx < 0 {
				t.Fatalf("%s/%s: rtPanicFault ASM missing .cfi_def_cfa_offset 16:\n%s", tc.goos, tc.goarch, body)
			}
			if regIdx < 0 {
				t.Fatalf("%s/%s: rtPanicFault ASM missing .cfi_def_cfa_register %%rbp:\n%s", tc.goos, tc.goarch, body)
			}
			if andIdx < 0 {
				t.Fatalf("%s/%s: rtPanicFault ASM missing stack realignment (andq $-16, %%rsp):\n%s", tc.goos, tc.goarch, body)
			}
			if !(offIdx < regIdx && regIdx < andIdx && andIdx < endIdx) {
				t.Fatalf("%s/%s: expected .cfi_def_cfa_offset 16 (%d) < .cfi_def_cfa_register %%rbp (%d) < andq $-16, %%rsp (%d) < .cfi_endproc (%d):\n%s",
					tc.goos, tc.goarch, offIdx, regIdx, andIdx, endIdx, body)
			}
		})
	}
}
