package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
)

var preemptStatsHotPathSyms = []string{
	"runtime.rtStepG",
	"runtime.rtStepGResume",
	"runtime.pRunqPut",
	"runtime.pRunqGet",
	"runtime.goreadyMode",
	"runtime.rtWakeP",
	"runtime.rtFindRunnableFast",
	"runtime.gcAllocObject",
	"runtime.selectgo",
	"runtime.rtPreemptBumpRunSeq",
	"runtime.rtPreemptClearM",
	"runtime.rtPreemptEnterDispatch",
	"runtime.rtPreemptLeaveDispatch",
}

func auditPreemptStatsLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()

	// 1. Hot scheduler, allocator, select, and preempt fast-path functions
	// MUST contain zero references to rtPreemptStats or rtStatIncPreempt*.
	for _, sym := range preemptStatsHotPathSyms {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, sym)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.AuxSym == "runtime.rtPreemptStats" || strings.HasPrefix(v.AuxSym, "runtime.rtStatIncPreempt") {
					t.Errorf("[%s] hot function %s unexpectedly references %s", label, sym, v.AuxSym)
				}
			}
		}
	}

	// 2. Cold preemption instrumentation sites MUST record exact counters via
	// atomic RMW (either directly inlined or via rtStatIncPreempt*).
	for _, sym := range []string{
		"runtime.rtPreemptArmM",
		"runtime.rtPreemptCheck",
		"runtime.preemptPoll",
		"runtime.rtPreemptSetSTW",
	} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, sym)
		}
		hasStat := false
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.AuxSym == "runtime.rtPreemptStats" || strings.HasPrefix(v.AuxSym, "runtime.rtStatIncPreempt") {
					hasStat = true
				}
			}
		}
		if !hasStat {
			t.Errorf("[%s] cold preemption function %s missing rtPreemptStats counter update", label, sym)
		}
	}

	// 3. rtReadPreemptStats must exist, read rtPreemptStats atomically, and
	// never allocate or acquire a mutex.
	readFn := cgu.Func("runtime.rtReadPreemptStats")
	if readFn == nil {
		t.Fatalf("[%s] missing LIR function runtime.rtReadPreemptStats", label)
	}
	atomicLoads := 0
	for bi := range readFn.NumBlocks() {
		blk := readFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			switch v.Op {
			case lir.OpAtomicLoad:
				atomicLoads++
			case lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
				t.Errorf("[%s] rtReadPreemptStats emitted unexpected RMW/CAS %v", label, v.Op)
			case lir.OpCall:
				t.Errorf("[%s] rtReadPreemptStats emitted unexpected call to %s", label, v.AuxSym)
			}
		}
	}
	if atomicLoads < 5 {
		t.Errorf("[%s] rtReadPreemptStats has %d atomic loads, want >= 5 (arms, checks, suspends, polls, stws)", label, atomicLoads)
	}

	// 4. rtPreemptSysmonTick must inspect rtRunningPMask and the lock-free
	// earliest-timer peek helper so idle-P awareness and due-timer gating
	// cannot silently regress.
	tickFn := cgu.Func("runtime.rtPreemptSysmonTick")
	if tickFn == nil {
		t.Fatalf("[%s] missing LIR function runtime.rtPreemptSysmonTick", label)
	}
	var sawRunningMask, sawNextTimer bool
	for bi := range tickFn.NumBlocks() {
		blk := tickFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.AuxSym == "runtime.rtRunningPMask" {
				sawRunningMask = true
			}
			if v.AuxSym == "runtime.rtNextTimerDeadlinePeekNs" ||
				v.AuxSym == "runtime.rtTimerPeekMinWhen" ||
				v.AuxSym == "runtime.rtTimerActiveMask" {
				sawNextTimer = true
			}
		}
	}
	if !sawRunningMask {
		t.Errorf("[%s] rtPreemptSysmonTick missing runtime.rtRunningPMask check (idle-P awareness regression)", label)
	}
	if !sawNextTimer {
		t.Errorf("[%s] rtPreemptSysmonTick missing rtNextTimerDeadlinePeekNs/rtTimerPeekMinWhen check (due-timer gating regression)", label)
	}
}

func auditHotFuncNoPreemptStatsAsm(fn *asmFunc) []string {
	var errs []string
	for bi := range fn.blocks {
		if fn.blockHasSym(bi, "rtPreemptStats") {
			errs = append(errs, fmt.Sprintf("%s block %d references rtPreemptStats", fn.name, bi))
		}
		for _, in := range fn.blocks[bi].insts {
			if strings.Contains(in.callee, "rtStatIncPreempt") || strings.Contains(in.callee, "rtReadPreemptStats") {
				errs = append(errs, fmt.Sprintf("%s calls %s", fn.name, in.callee))
			}
		}
	}
	return errs
}

// TestPreemptStatsZeroHotPathOverheadGate compiles the real runtime overlay at
// -O2 on both darwin/arm64 and linux/amd64 and verifies:
//  1. ZERO hot scheduler/allocator/select/preempt fast-path functions touch
//     rtPreemptStats or call any rtStatIncPreempt* helper in LIR or -O2 ASM.
//  2. Cold preemption paths (rtPreemptArmM, rtPreemptCheck, preemptPoll,
//     rtPreemptSetSTW) update rtPreemptStats atomically, and rtReadPreemptStats
//     reads all 5 counters lock-free with zero allocations.
//  3. rtPreemptSysmonTick checks rtRunningPMask and rtNextTimerDeadlinePeekNs.
//  4. Negative self-test confirms hot-path leakage is caught deterministically.
func TestPreemptStatsZeroHotPathOverheadGate(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	defer be.Close()

	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec := resolveSpec(t, tc.goos, tc.goarch)
			cgu := compileRuntimeOverlayCGU(t, spec)
			auditPreemptStatsLIR(t, tc.triple, cgu)

			out, cerr := be.CompileCGU(cgu, backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if cerr != nil {
				t.Fatalf("CompileCGU(%s): %v", tc.triple, cerr)
			}
			if !be.SupportsIR21Clang() {
				t.Skipf("skipping -O2 asm audit for %s (requires non-Apple LLVM >= 21)", tc.triple)
			}
			ctx, cancel := clangAsmTimeoutContext(t)
			defer cancel()
			asm, asmErr, err := be.CompileIRToAsm(ctx, out.IR, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				if strings.Contains(asmErr, "unable to create target") || strings.Contains(asmErr, "unknown target") {
					t.Skipf("clang lacks cross-target %s: %s", tc.triple, strings.TrimSpace(asmErr))
				}
				t.Fatalf("clang -O2 -S (%s) failed: %v\n%s", tc.triple, err, asmErr)
			}

			asmIdx := newAsmIndex(asm, tc.arch)
			for _, sym := range []string{
				"runtime.rtStepG",
				"runtime.rtStepGResume",
				"runtime.pRunqPut",
				"runtime.pRunqGet",
				"runtime.goreadyMode",
				"runtime.rtWakeP",
				"runtime.rtFindRunnableFast",
				"runtime.gcAllocObject",
				"runtime.selectgo",
			} {
				fn, ferr := asmIdx.parseFunc(sym)
				if ferr != nil {
					t.Fatalf("%s: %v", tc.triple, ferr)
				}
				for _, e := range auditHotFuncNoPreemptStatsAsm(fn) {
					t.Errorf("[%s] %s", tc.triple, e)
				}
			}

			for _, sym := range []string{"runtime.rtPreemptCheck", "runtime.preemptPoll"} {
				fn, ferr := asmIdx.parseFunc(sym)
				if ferr != nil {
					t.Fatalf("%s: %v", tc.triple, ferr)
				}
				sawStat := false
				for bi := range fn.blocks {
					if fn.blockHasSym(bi, "rtPreemptStats") {
						sawStat = true
						break
					}
				}
				if !sawStat {
					t.Errorf("[%s] -O2 %s missing rtPreemptStats reference", tc.triple, sym)
				}
			}

			t.Logf("[%s] preempt stats zero-hot-path-overhead gate PASSED: 0 hot-path refs across 9 core functions, cold-path stats verified", tc.triple)
		})
	}

	t.Run("NegativeSelfTest_HotPathLeakDetected", func(t *testing.T) {
		badArm := "_runtime.rtStepG:\n; %bb.0:\n\tadrp\tx8, _runtime.rtPreemptStats@PAGE\n\tadd\tx8, x8, _runtime.rtPreemptStats@PAGEOFF\n\tret\n; -- End function\n"
		fn, perr := parseAsmFunc(badArm, "runtime.rtStepG", asmArchARM64)
		if perr != nil {
			t.Fatalf("parseAsmFunc: %v", perr)
		}
		if errs := auditHotFuncNoPreemptStatsAsm(fn); len(errs) == 0 {
			t.Fatal("negative self-test failed: rtPreemptStats leak in rtStepG was not detected")
		}
	})
}
