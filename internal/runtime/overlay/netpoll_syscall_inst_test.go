package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
)

func auditNetpollSyscallLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()

	// 1. Batched netpoll dispatch paths must never heap-allocate via gcAlloc
	// (no stack-local array escapes under //go:nosplit) and netpollPollDispatch
	// must never issue rtWakeP/rtWakePN while holding rtNetpollBusy/Owner.
	for _, fnName := range []string{
		"runtime.netpollPollDispatch",
		"runtime.netpollPollNonBlock",
		"runtime.netpollSpinNonBlock",
		"runtime.rtWorkerNetpollBlock",
		"runtime.rtPollUnblockSlot",
		"runtime.rtPollHasWaiters",
		"runtime.netpollArm",
	} {
		fn := cgu.Func(fnName)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, fnName)
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				if v.AuxSym == "runtime.gcAlloc" || v.AuxSym == "runtime.gcAllocObject" {
					t.Errorf("[%s] %s calls forbidden %s (stack-local escape under //go:nosplit)", label, fnName, v.AuxSym)
				}
				if v.AuxSym == "runtime.rtPollReady" {
					t.Errorf("[%s] %s calls removed per-event runtime.rtPollReady", label, fnName)
				}
				if fnName == "runtime.netpollPollDispatch" &&
					(v.AuxSym == "runtime.rtWakeP" || v.AuxSym == "runtime.rtWakePN") {
					t.Errorf("[%s] netpollPollDispatch must defer wakeups until after releasing rtNetpollBusy/Owner (found call to %s)", label, v.AuxSym)
				}
			}
		}
	}

	// 2. entersyscall must not emit atomic RMWs (relaxed syscallTick++ instead
	// of ldadd/lock xadd) and must keep cold multi-M bootstrap out-of-line.
	enterFn := cgu.Func("runtime.entersyscall")
	if enterFn == nil {
		t.Fatalf("[%s] missing LIR function runtime.entersyscall", label)
	}
	sawSlowHelper := false
	for bi := range enterFn.NumBlocks() {
		blk := enterFn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpAtomicRMW {
				t.Errorf("[%s] runtime.entersyscall emitted forbidden OpAtomicRMW (syscallTick must use relaxed load/store)", label)
			}
			if v.Op == lir.OpCall {
				if v.AuxSym == "runtime.rtEnterSyscallEnableMultiMSlow" {
					sawSlowHelper = true
				}
				if v.AuxSym == "runtime.rtEnableMultiMForce" || v.AuxSym == "runtime.rtLiveGoroutines" {
					t.Errorf("[%s] runtime.entersyscall directly calls cold %s (must stay behind rtEnterSyscallEnableMultiMSlow)", label, v.AuxSym)
				}
			}
		}
	}
	if !sawSlowHelper {
		t.Errorf("[%s] runtime.entersyscall missing cold call to runtime.rtEnterSyscallEnableMultiMSlow", label)
	}
}

func auditEnterExitSyscallAsm(fn *asmFunc, isEnter bool) (fastInsts int, errs []string) {
	ws := fn.wholeStats()
	if isEnter {
		if ws.barriers != 0 {
			errs = append(errs, fmt.Sprintf("whole entersyscall has %d barrier(s), want 0", ws.barriers))
		}
		for _, b := range fn.blocks {
			for _, in := range b.insts {
				op := strings.ToLower(in.op)
				if strings.HasPrefix(op, "ldadd") || strings.Contains(strings.ToLower(in.raw), "lock xadd") ||
					strings.Contains(strings.ToLower(in.raw), "lock add") {
					errs = append(errs, fmt.Sprintf("entersyscall emitted atomic RMW %q on syscallTick", in.raw))
				}
			}
		}
		noCold := func(id int) bool {
			return !fn.blockHasAnyCall(id,
				"runtime.rtInitMainThread",
				"runtime.rtEnterSyscallEnableMultiMSlow",
				"runtime.rtSysmonWake",
			)
		}
		if path, ok := fn.shortestPath(0, fn.blockEndsWithRet, noCold); ok {
			st := fn.statsForPath(path, false)
			fastInsts = st.insts
			if st.barriers != 0 {
				errs = append(errs, fmt.Sprintf("entersyscall fast path has %d barriers, want 0", st.barriers))
			}
			if len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
				errs = append(errs, fmt.Sprintf("entersyscall fast path calls %v / tails %v, want none", st.directCalls, st.tailCalls))
			}
			if st.insts > 45 {
				errs = append(errs, fmt.Sprintf("entersyscall fast path = %d insts, budget <= 45", st.insts))
			}
		} else {
			errs = append(errs, "could not trace entersyscall fast path")
		}
		return fastInsts, errs
	}

	// exitsyscall fast path: CAS(InC -> Go) succeeds and gcSTWRequested == 0;
	// must NOT call gcSTWPark, rtReleasePIdle, rtEnsurePForGo, or exitsyscallSlow,
	// and must NOT reference rtNumProcs on the non-STW path.
	noCold := func(id int) bool {
		if fn.blockHasSym(id, "rtMaxProcsVal") {
			return false
		}
		return !fn.blockHasAnyCall(id,
			"runtime.rtInitMainThread",
			"runtime.gcSTWPark",
			"runtime.rtReleasePIdle",
			"runtime.rtEnsurePForGo",
			"runtime.exitsyscallSlow",
		)
	}
	if path, ok := fn.shortestPath(0, fn.blockEndsWithRet, noCold); ok {
		st := fn.statsForPath(path, false)
		fastInsts = st.insts
		if len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
			errs = append(errs, fmt.Sprintf("exitsyscall fast path calls %v / tails %v, want none", st.directCalls, st.tailCalls))
		}
		if st.insts > 45 {
			errs = append(errs, fmt.Sprintf("exitsyscall fast path = %d insts, budget <= 45", st.insts))
		}
	} else {
		errs = append(errs, "could not trace exitsyscall fast path (retired-P check must stay inside cold STW branch)")
	}
	return fastInsts, errs
}

// TestNetpollAndSyscallFastPathGate locks down on both darwin/arm64 and
// linux/amd64 at -O2 that:
//  1. entersyscall emits zero atomic RMW instructions (relaxed syscallTick++),
//     zero memory barriers, and outlines multi-M bootstrap behind
//     rtEnterSyscallEnableMultiMSlow.
//  2. exitsyscall keeps the retired-P / rtNumProcs check strictly inside the
//     cold gcSTWRequested != 0 branch.
//  3. Batched netpoll dispatch (netpollPollDispatch, netpollPollNonBlock,
//     rtWorkerNetpollBlock) has zero gcAlloc escapes, zero per-event rtPollReady
//     calls, zero wakeups while holding rtNetpollBusy/Owner, and keeps the
//     large-batch [128]*g buffer split out-of-line in netpollFinish*Many.
func TestNetpollAndSyscallFastPathGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		goos, goarch string
		triple       string
		arch         asmArch
		manyHelper   string
		largeHelper  string
		armHelper    string
	}{
		{"darwin", "arm64", "arm64-apple-macosx", asmArchARM64, "runtime.netpollFinishDarwinMany", "runtime.netpollFinishDarwinLarge", "runtime.netpollArmDarwinWrite"},
		{"linux", "amd64", "x86_64-unknown-linux-gnu", asmArchAMD64, "runtime.netpollFinishLinuxMany", "runtime.netpollFinishLinuxLarge", "runtime.netpollArmLinuxWrite"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			art := getSharedRuntimeAsmFixture(t, spec, tc.arch)
			auditNetpollSyscallLIR(t, tc.triple, art.cgu)
			if art.skipReason != "" {
				t.Skip(art.skipReason)
			}

			enterFn, err := art.index.parseFunc("runtime.entersyscall")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			enterFast, enterErrs := auditEnterExitSyscallAsm(enterFn, true)
			for _, e := range enterErrs {
				t.Errorf("[%s] entersyscall: %s", tc.triple, e)
			}

			exitFn, err := art.index.parseFunc("runtime.exitsyscall")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			exitFast, exitErrs := auditEnterExitSyscallAsm(exitFn, false)
			for _, e := range exitErrs {
				t.Errorf("[%s] exitsyscall: %s", tc.triple, e)
			}

			dispFn, err := art.index.parseFunc("runtime.netpollPollDispatch")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			ws := dispFn.wholeStats()
			sawMany := false
			for _, c := range append(append([]string(nil), ws.directCalls...), ws.tailCalls...) {
				if c == tc.manyHelper {
					sawMany = true
				}
				if c == "runtime.rtWakeP" || c == "runtime.rtWakePN" || c == "runtime.gcAlloc" || c == "runtime.gcAllocObject" {
					t.Errorf("[%s] netpollPollDispatch calls forbidden %s", tc.triple, c)
				}
			}
			if !sawMany {
				t.Errorf("[%s] netpollPollDispatch missing out-of-line large-batch call %s", tc.triple, tc.manyHelper)
			}

			tryParkFn, err := art.index.parseFunc("runtime.rtPollTryPark")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			tpStats := tryParkFn.wholeStats()
			if tpStats.barriers != 0 {
				t.Errorf("[%s] rtPollTryPark emitted %d explicit memory barrier(s), want 0 (SC CASAL -> LDAR ordering)",
					tc.triple, tpStats.barriers)
			}
			sawDirect := false
			for _, c := range append(append([]string(nil), tpStats.directCalls...), tpStats.tailCalls...) {
				if c == "runtime.rtPollTryParkDirect" {
					sawDirect = true
				}
			}
			if !sawDirect {
				t.Errorf("[%s] rtPollTryPark missing out-of-line direct-park helper runtime.rtPollTryParkDirect", tc.triple)
			}

			manyFn, err := art.index.parseFunc(tc.manyHelper)
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			manyStats := manyFn.wholeStats()
			sawLarge := false
			for _, c := range append(append([]string(nil), manyStats.directCalls...), manyStats.tailCalls...) {
				if c == tc.largeHelper {
					sawLarge = true
				}
			}
			if !sawLarge {
				t.Errorf("[%s] %s missing out-of-line overflow helper %s", tc.triple, tc.manyHelper, tc.largeHelper)
			}

			armFn, err := art.index.parseFunc("runtime.netpollArm")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			armStats := armFn.wholeStats()
			sawArmSlow := false
			for _, c := range append(append([]string(nil), armStats.directCalls...), armStats.tailCalls...) {
				if c == tc.armHelper {
					sawArmSlow = true
				}
			}
			if !sawArmSlow {
				t.Errorf("[%s] netpollArm missing out-of-line write-arm helper %s", tc.triple, tc.armHelper)
			}

			unblockFn, err := art.index.parseFunc("runtime.rtPollUnblockSlot")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			if ubStats := unblockFn.wholeStats(); ubStats.barriers != 0 {
				t.Errorf("[%s] rtPollUnblockSlot emitted %d explicit barrier(s), want 0", tc.triple, ubStats.barriers)
			}

			hasWaitersFn, err := art.index.parseFunc("runtime.rtPollHasWaiters")
			if err != nil {
				t.Fatalf("[%s] %v", tc.triple, err)
			}
			if hwStats := hasWaitersFn.wholeStats(); hwStats.barriers != 0 {
				t.Errorf("[%s] rtPollHasWaiters emitted %d explicit barrier(s), want 0", tc.triple, hwStats.barriers)
			}

			if tc.goos == "darwin" {
				for _, sym := range []string{"syscall.syscalln", "syscall.rawsyscalln"} {
					fn, ferr := art.index.parseFunc(sym)
					if ferr != nil {
						t.Fatalf("[%s] %v", tc.triple, ferr)
					}
					st := fn.wholeStats()
					sawSlow := false
					for _, c := range append(append([]string(nil), st.directCalls...), st.tailCalls...) {
						if c == "runtime.darwinSyscallRawNSlow" {
							sawSlow = true
						}
						if c == "runtime.gcWriteBarrier" || c == "runtime.gcAlloc" || c == "runtime.gcAllocObject" {
							t.Errorf("[%s] %s calls forbidden %s on syscall hot path", tc.triple, sym, c)
						}
					}
					if !sawSlow {
						t.Errorf("[%s] %s missing out-of-line cold helper runtime.darwinSyscallRawNSlow", tc.triple, sym)
					}
				}
			}
			t.Logf("[%s] entersyscall fast=%d insts, exitsyscall fast=%d insts, rtPollTryPark barriers=%d, netpollPollDispatch calls=%v",
				tc.triple, enterFast, exitFast, tpStats.barriers, ws.directCalls)
		})
	}
}
