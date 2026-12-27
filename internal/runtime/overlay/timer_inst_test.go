package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

var forbiddenTimerFastCalls = map[string]bool{
	"runtime.netpollBreak":           true,
	"runtime.rtTimerNotifySched":     true,
	"runtime.rtTimerNotifySchedSlow": true,
	"runtime.rtWakeP":                true,
	"runtime.rtWakeMainM":            true,
}

func auditTimerLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()

	for _, fnName := range []string{
		"runtime.rtTimerReset",
		"runtime.rtTimerResetMulti",
		"runtime.rtTimerStop",
		"runtime.rtTimerStopMulti",
		"runtime.rtTimerNotifySchedIfEarlier",
	} {
		fn := cgu.Func(fnName)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, fnName)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				switch v.Op {
				case lir.OpFence:
					t.Errorf("[%s] %s emitted forbidden fence op", label, fnName)
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.rtTimerLock" || v.AuxSym == "runtime.rtTimerHeapBuf" || v.AuxSym == "runtime.rtTimerFireBatch" {
						t.Errorf("[%s] %s references removed global %s", label, fnName, v.AuxSym)
					}
				case lir.OpCall:
					if v.AuxSym == "runtime.netpollBreak" || v.AuxSym == "runtime.rtTimerNotifySched" ||
						v.AuxSym == "runtime.rtWakeP" || v.AuxSym == "runtime.rtWakeMainM" {
						t.Errorf("[%s] %s directly calls %s (must stay gated behind rtTimerNotifySchedSlow)", label, fnName, v.AuxSym)
					}
				}
			}
		}
	}
}

func auditTimerFastAsm(fn *asmFunc, allowedCalls map[string]bool, requireNoGlobalTimerLock bool) (whole instStats, fastInsts int, errs []string) {
	whole = fn.wholeStats()
	if whole.barriers != 0 {
		errs = append(errs, fmt.Sprintf("whole function has %d memory barrier(s), want 0", whole.barriers))
	}
	for i := range fn.blocks {
		if requireNoGlobalTimerLock && (fn.blockHasSym(i, "rtTimerLock") || fn.blockHasSym(i, "rtTimerHeapBuf") || fn.blockHasSym(i, "rtTimerFireBatch")) {
			errs = append(errs, fmt.Sprintf("block %d references removed global timer symbol", i))
		}
		for _, in := range fn.blocks[i].insts {
			if (in.isDirectCall || in.isTailCall) && in.callee != "" && forbiddenTimerFastCalls[in.callee] {
				if !allowedCalls[in.callee] {
					errs = append(errs, fmt.Sprintf("block %d calls forbidden wakeup helper %s", i, in.callee))
				}
			}
		}
	}
	for _, c := range append(append([]string(nil), whole.directCalls...), whole.tailCalls...) {
		if !allowedCalls[c] {
			errs = append(errs, fmt.Sprintf("calls unexpected %s", c))
		}
	}

	// Shortest non-slow path from entry to ret must avoid all slow/wakeup calls and barriers.
	noSlow := func(id int) bool {
		for _, in := range fn.blocks[id].insts {
			if (in.isDirectCall || in.isTailCall) && in.callee != "" {
				if strings.HasSuffix(in.callee, "Slow") ||
					strings.HasSuffix(in.callee, "Multi") ||
					strings.Contains(in.callee, "maybeAdd") ||
					strings.Contains(in.callee, "SysmonWake") ||
					forbiddenTimerFastCalls[in.callee] {
					return false
				}
			}
		}
		return true
	}
	if path, ok := fn.shortestPath(0, fn.blockEndsWithRet, noSlow); ok {
		st := fn.statsForPath(path, false)
		fastInsts = st.insts
		if st.barriers != 0 || st.osWakes != 0 || st.osWaits != 0 {
			errs = append(errs, fmt.Sprintf("fast path has barriers=%d osWakes=%d osWaits=%d, want 0", st.barriers, st.osWakes, st.osWaits))
		}
	}
	return whole, fastInsts, errs
}

// TestPerPTimerHotPathInstructionGate locks down on both darwin/arm64 and
// linux/amd64 at -O2 that:
//  1. Removed global timer state (rtTimerLock, rtTimerHeapBuf, rtTimerFireBatch)
//     does not exist in runtime overlay sources or compiled LIR/ASM.
//  2. rtTimerReset, rtTimerResetMulti, rtTimerStop, rtTimerStopMulti, and
//     rtTimerNotifySchedIfEarlier emit ZERO memory barrier instructions and
//     NEVER call netpollBreak, rtTimerNotifySched, rtWakeP, or rtWakeMainM on
//     their non-earlier / already-heaped fast paths.
func TestPerPTimerHotPathInstructionGate(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("overlay.Resolve: %v", err)
	}
	for _, sf := range ps.Sources {
		if sf.FromGOROOT {
			continue
		}
		src := string(sf.Src)
		for _, removed := range []string{"rtTimerLock", "rtTimerHeapBuf", "rtTimerFireBatch"} {
			if strings.Contains(src, removed) {
				t.Errorf("%s still references removed global %s", sf.Name, removed)
			}
		}
	}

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
			auditTimerLIR(t, tc.triple, cgu)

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
			checks := []struct {
				sym     string
				allowed map[string]bool
			}{
				{
					sym: "runtime.rtTimerNotifySchedIfEarlier",
					allowed: map[string]bool{
						"runtime.rtSysmonWake":           true,
						"runtime.rtTimerNotifySchedSlow": true,
					},
				},
				{
					sym: "runtime.rtTimerStop",
					allowed: map[string]bool{
						"runtime.rtTimerStopMulti": true,
						"runtime.rtTimerStopSlow":  true,
					},
				},
				{
					sym: "runtime.rtTimerStopMulti",
					allowed: map[string]bool{
						"(*runtime.rtMutex).lockSlow":   true,
						"(*runtime.rtMutex).unlockSlow": true,
						"runtime.rtTimerStopSlow":       true,
					},
				},
				{
					sym: "runtime.rtTimerReset",
					allowed: map[string]bool{
						"runtime.rtTimerStop":         true,
						"runtime.rtTimerStopMulti":    true,
						"runtime.rtTimerStopSlow":     true,
						"runtime.rtTimerResetMulti":   true,
						"runtime.rtTimerResetSlow":    true,
						"(*runtime.rtTimer).maybeAdd": true,
						"runtime.rtSysmonWake":        true,
					},
				},
				{
					sym: "runtime.rtTimerResetMulti",
					allowed: map[string]bool{
						"(*runtime.rtMutex).lockSlow":                  true,
						"(*runtime.rtMutex).unlockSlow":                true,
						"runtime.rtTimerResetSlow":                     true,
						"(*runtime.pTimers).updateMinWhenModifiedSlow": true,
						"(*runtime.rtTimer).maybeAdd":                  true,
						"runtime.rtTimerNotifySchedIfEarlier":          true,
						"runtime.rtTimerNotifySchedSlow":               true,
						"runtime.rtSysmonWake":                         true,
					},
				},
			}
			for _, ck := range checks {
				fn, perr := asmIdx.parseFunc(ck.sym)
				if perr != nil {
					t.Fatalf("[%s] %v", tc.triple, perr)
				}
				ws, fastN, errs := auditTimerFastAsm(fn, ck.allowed, true)
				for _, e := range errs {
					t.Errorf("[%s] %s: %s", tc.triple, ck.sym, e)
				}
				t.Logf("[%s] %s: whole_insts=%d fast_insts=%d barriers=%d calls=%v tails=%v",
					tc.triple, ck.sym, ws.insts, fastN, ws.barriers, ws.directCalls, ws.tailCalls)
			}
		})
	}
}
