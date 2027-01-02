package overlay_test

import (
	"fmt"
	"strings"
	"testing"
)

func auditGoschedAsm(fn *asmFunc) (soloP1Insts, inlineYieldInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("Gosched whole function has %d memory barrier(s), want 0", ws.barriers))
	}
	if ws.strongAtoms != 0 {
		errs = append(errs, fmt.Sprintf("Gosched whole function has %d strong atomic(s), want 0", ws.strongAtoms))
	}

	brBlk, singleRoot, ok := fn.findZeroBranchFromSym("rtMultiM")
	if !ok {
		errs = append(errs, "Gosched missing rtMultiM == 0 fast-path branch")
	} else {
		pathA, okA := fn.shortestPath(0, func(id int) bool { return id == brBlk }, func(id int) bool {
			return id == brBlk || !fn.blockEndsWithRet(id)
		})
		noCold := func(id int) bool {
			return !fn.blockHasAnyCall(id,
				"runtime.goschedSlow", "runtime.goschedSoloTick64",
				"runtime.goschedAllocFallback", "runtime.gcWriteBarrier",
				"runtime.coroPoolAlloc", "runtime.coroAllocFrame",
			) && !fn.blockHasSym(id, "rtLeafYieldResumePC")
		}
		pathB, okB := fn.shortestPath(singleRoot, fn.blockEndsWithRet, noCold)
		if !okA || !okB {
			errs = append(errs, "Gosched could not trace single-M solo fast path to ret")
		} else {
			full := append(append([]int(nil), pathA...), pathB...)
			st := fn.statsForPath(full, false)
			soloP1Insts = st.insts
			if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 0 {
				errs = append(errs, fmt.Sprintf("Gosched single-M solo path has barriers=%d atomics=%d calls=%v tails=%v indir=%d, want all 0",
					st.barriers, st.anyAtoms, st.directCalls, st.tailCalls, st.indirCalls))
			}
			if st.insts > 56 {
				errs = append(errs, fmt.Sprintf("Gosched single-M solo path = %d insts, budget <= 56", st.insts))
			}
		}
	}

	leafBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "rtLeafYieldResumePC") {
			leafBlk = i
			break
		}
	}
	if leafBlk < 0 {
		errs = append(errs, "Gosched missing cached rtLeafYieldResumePC inline-leaf yield block")
	} else {
		noFallback := func(id int) bool {
			return !fn.blockHasAnyCall(id,
				"runtime.goschedSlow", "runtime.goschedSoloTick64",
				"runtime.goschedAllocFallback", "runtime.gcWriteBarrier",
				"runtime.coroPoolAlloc", "runtime.coroAllocFrame",
			)
		}
		pathA, okA := fn.shortestPath(0, func(id int) bool { return id == leafBlk }, func(id int) bool {
			return noFallback(id) && (id == leafBlk || !fn.blockEndsWithRet(id))
		})
		pathB, okB := fn.shortestPath(leafBlk, fn.blockEndsWithRet, noFallback)
		if !okA || !okB {
			errs = append(errs, "Gosched could not trace inline-leaf yield path through rtLeafYieldResumePC to ret")
		} else {
			full := append(append([]int(nil), pathA...), pathB[1:]...)
			st := fn.statsForPath(full, false)
			inlineYieldInsts = st.insts
			if st.barriers != 0 || st.strongAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 0 {
				errs = append(errs, fmt.Sprintf("Gosched inline-leaf yield path has barriers=%d strongAtoms=%d calls=%v tails=%v indir=%d, want all 0",
					st.barriers, st.strongAtoms, st.directCalls, st.tailCalls, st.indirCalls))
			}
			if st.insts > 78 {
				errs = append(errs, fmt.Sprintf("Gosched inline-leaf yield path = %d insts, budget <= 78", st.insts))
			}
		}
	}
	return soloP1Insts, inlineYieldInsts, errs
}

func auditLeafYieldResumeAsm(fn *asmFunc) (insts int, errs []string) {
	ws := fn.wholeStats()
	insts = ws.insts
	if ws.barriers != 0 || ws.anyAtoms != 0 || len(ws.directCalls) != 0 || len(ws.tailCalls) != 0 || ws.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("leafYieldResume has barriers=%d atomics=%d calls=%v tails=%v indir=%d, want all 0",
			ws.barriers, ws.anyAtoms, ws.directCalls, ws.tailCalls, ws.indirCalls))
	}
	if ws.insts > 28 {
		errs = append(errs, fmt.Sprintf("leafYieldResume = %d insts, budget <= 28", ws.insts))
	}
	return insts, errs
}

func auditCoroFreeFrameInlineAsm(fn *asmFunc) (inlineInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("coroFreeFrame whole function has %d barrier(s), want 0", ws.barriers))
	}
	noSlabOrSlow := func(id int) bool {
		return !fn.blockHasSym(id, "cframeSlabCache") &&
			!fn.blockHasAnyCall(id, "runtime.coroFreeFrameSlow", "runtime.coroFreePoolFrameSlow")
	}
	p, ok := fn.shortestPath(0, fn.blockEndsWithRet, noSlabOrSlow)
	if !ok {
		errs = append(errs, "coroFreeFrame missing slab-free inline-leaf fast exit")
		return 0, errs
	}
	st := fn.statsForPath(p, false)
	inlineInsts = st.insts
	if st.barriers != 0 || st.anyAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("coroFreeFrame inline fast exit has barriers=%d atomics=%d calls=%v tails=%v indir=%d, want all 0",
			st.barriers, st.anyAtoms, st.directCalls, st.tailCalls, st.indirCalls))
	}
	if st.insts > 20 {
		errs = append(errs, fmt.Sprintf("coroFreeFrame inline fast exit = %d insts, budget <= 20", st.insts))
	}
	return inlineInsts, errs
}

func auditChainCommitMultiMAsm(fn *asmFunc) (errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("rtChainCommitAndPopMultiM whole function has %d memory barrier(s), want 0 (SeqCst CAS orders rtRunningPMask)", ws.barriers))
	}
	maskBlk := -1
	for i := range fn.blocks {
		if fn.blockHasSym(i, "rtRunningPMask") {
			maskBlk = i
			break
		}
	}
	if maskBlk < 0 {
		errs = append(errs, "rtChainCommitAndPopMultiM missing inline rtRunningPMask Dekker check block")
		return errs
	}
	noSlow := func(id int) bool {
		return !fn.blockHasAnyCall(id,
			"runtime.rtCommitParkedG", "runtime.pRunqPut", "runtime.pRunqPutSlow",
			"runtime.pRunqGet", "runtime.rtWakeP", "runtime.rtChainPopNext",
			"runtime.globRunqPush", "runtime.rtReleasePCore", "runtime.rtReleasePToIdle", "runtime.rtReleasePIdle",
		)
	}
	pathA, okA := fn.shortestPath(0, func(id int) bool { return id == maskBlk }, func(id int) bool {
		return noSlow(id) && (id == maskBlk || !fn.blockEndsWithRet(id))
	})
	pathB, okB := fn.shortestPath(maskBlk, fn.blockEndsWithRet, noSlow)
	if !okA || !okB {
		errs = append(errs, "rtChainCommitAndPopMultiM missing call-free all-P-busy push+pop+Dekker fast path")
		return errs
	}
	st := fn.statsForPath(append(append([]int(nil), pathA...), pathB[1:]...), false)
	if st.barriers != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 || st.indirCalls != 0 {
		errs = append(errs, fmt.Sprintf("rtChainCommitAndPopMultiM fused fast path has barriers=%d calls=%v tails=%v indir=%d, want all 0",
			st.barriers, st.directCalls, st.tailCalls, st.indirCalls))
	}
	return errs
}

// TestGoschedHotPathInstructions locks down the real clang -O2 -S machine code
// for runtime.Gosched, runtime.leafYieldResume, runtime.coroFreeFrame (inline
// leaf fast exit), and runtime.rtChainCommitAndPopMultiM on darwin/arm64 and
// linux/amd64.
func TestGoschedHotPathInstructions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeAsmFixture(t, spec, tc.arch)
			if art.skipReason != "" {
				t.Skip(art.skipReason)
			}

			mustParse := func(sym string) *asmFunc {
				fn, perr := art.index.parseFunc(sym)
				if perr != nil {
					t.Fatalf("%s: %v", tc.triple, perr)
				}
				return fn
			}
			report := func(sym string, errs []string) {
				for _, e := range errs {
					t.Errorf("[%s] %s: %s", tc.triple, sym, e)
				}
			}

			soloN, yieldN, errs := auditGoschedAsm(mustParse("runtime.Gosched"))
			report("runtime.Gosched", errs)
			leafN, errs := auditLeafYieldResumeAsm(mustParse("runtime.leafYieldResume"))
			report("runtime.leafYieldResume", errs)
			freeInlineN, errs := auditCoroFreeFrameInlineAsm(mustParse("runtime.coroFreeFrame"))
			report("runtime.coroFreeFrame", errs)
			report("runtime.rtChainCommitAndPopMultiM", auditChainCommitMultiMAsm(mustParse("runtime.rtChainCommitAndPopMultiM")))

			t.Logf("[%s] gosched inst counts: Gosched(soloP1=%d inlineYield=%d) leafYieldResume=%d coroFreeFrame(inline=%d)",
				tc.triple, soloN, yieldN, leafN, freeInlineN)
		})
	}
}

func TestGoschedHotPathInstMutants(t *testing.T) {
	check := func(name, sym string, arch asmArch, asm, wantReject string, run func(*asmFunc) []string) {
		t.Helper()
		fn, err := parseAsmFunc(asm, sym, arch)
		if err != nil {
			t.Fatalf("%s: parse failed: %v", name, err)
		}
		errs := run(fn)
		if wantReject == "" {
			if len(errs) != 0 {
				t.Fatalf("clean baseline %s unexpectedly failed: %v", name, errs)
			}
			return
		}
		if len(errs) == 0 {
			t.Fatalf("mutant %s was NOT rejected", name)
		}
		for _, e := range errs {
			if strings.Contains(e, wantReject) {
				return
			}
		}
		t.Fatalf("mutant %s rejected with %v, want substring %q", name, errs, wantReject)
	}

	goschedA := func(fn *asmFunc) []string { _, _, e := auditGoschedAsm(fn); return e }
	leafA := func(fn *asmFunc) []string { _, e := auditLeafYieldResumeAsm(fn); return e }
	freeA := func(fn *asmFunc) []string { _, e := auditCoroFreeFrameInlineAsm(fn); return e }
	chainA := func(fn *asmFunc) []string { return auditChainCommitMultiMAsm(fn) }

	armGosched := "_runtime.Gosched:\n; %bb.0:\n\tadrp\tx8, _runtime.rtMultiM@PAGE\n\tldr\tw8, [x8, _runtime.rtMultiM@PAGEOFF]\n\tcbz\tw8, LBB0_1\n; %bb.1:\n\tadrp\tx9, _runtime.rtLeafYieldResumePC@PAGE\n\tldr\tx9, [x9, _runtime.rtLeafYieldResumePC@PAGEOFF]\n\tstr\tx9, [x1, #8]\n\tret\nLBB0_1:\n\tadd\tw8, w8, #1\n\tret\n; -- End function\n"
	check("arm64_gosched_clean", "runtime.Gosched", asmArchARM64, armGosched, "", goschedA)
	check("arm64_gosched_barrier", "runtime.Gosched", asmArchARM64, strings.Replace(armGosched, "add\tw8", "dmb\tish\n\tadd\tw8", 1), "barrier", goschedA)
	check("arm64_gosched_wb", "runtime.Gosched", asmArchARM64, strings.Replace(armGosched, "str\tx9, [x1, #8]", "bl\t_runtime.gcWriteBarrier\n\tstr\tx9, [x1, #8]", 1), "could not trace inline-leaf", goschedA)

	armLeaf := "_runtime.leafYieldResume:\n; %bb.0:\n\tmov\tw0, #0\n\tret\n; -- End function\n"
	check("arm64_leaf_clean", "runtime.leafYieldResume", asmArchARM64, armLeaf, "", leafA)
	check("arm64_leaf_call", "runtime.leafYieldResume", asmArchARM64, strings.Replace(armLeaf, "mov\tw0", "bl\t_runtime.foo\n\tmov\tw0", 1), "calls=[runtime.foo]", leafA)

	armFree := "_runtime.coroFreeFrame:\n; %bb.0:\n\tcbz\tx0, LBB2_2\n\tcmp\tx0, x9\n\tb.ne\tLBB2_1\nLBB2_2:\n\tret\nLBB2_1:\n\tadrp\tx8, _runtime.cframeSlabCache@PAGE\n\tldapr\tx8, [x8]\n\tret\n; -- End function\n"
	check("arm64_free_clean", "runtime.coroFreeFrame", asmArchARM64, armFree, "", freeA)
	check("arm64_free_ldapr_first", "runtime.coroFreeFrame", asmArchARM64, strings.Replace(armFree, "cbz\tx0", "ldapr\tx8, [x0]\n\tcbz\tx0", 1), "atomics=1", freeA)

	armChain := "_runtime.rtChainCommitAndPopMultiM:\n; %bb.0:\n\tcasal\tw8, w9, [x0]\n\tadrp\tx9, _runtime.rtRunningPMask@PAGE\n\tldar\tx9, [x9]\n\tret\n; -- End function\n"
	check("arm64_chain_clean", "runtime.rtChainCommitAndPopMultiM", asmArchARM64, armChain, "", chainA)
	check("arm64_chain_dmb", "runtime.rtChainCommitAndPopMultiM", asmArchARM64, strings.Replace(armChain, "ldar", "dmb\tish\n\tldar", 1), "barrier", chainA)
	check("arm64_chain_wakep", "runtime.rtChainCommitAndPopMultiM", asmArchARM64, strings.Replace(armChain, "ret", "bl\t_runtime.rtWakeP\n\tret", 1), "missing call-free all-P-busy", chainA)
}
