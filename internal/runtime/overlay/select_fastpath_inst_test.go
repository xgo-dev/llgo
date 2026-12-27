package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
)

func auditSelectFastPathLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()

	// 1. Lock-free Pass-1 hints MUST use Acquire atomic loads and emit zero
	// RMWs, CAS, fences, or mutex/allocation calls.
	for _, sym := range []string{"runtime.chanCanSendHint", "runtime.chanCanRecvHint"} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, sym)
		}
		acqLoads := 0
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				switch v.Op {
				case lir.OpAtomicLoad:
					if lir.AtomicOrdering(v.AuxInt) == lir.OrderAcquire {
						acqLoads++
					}
				case lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
					t.Errorf("[%s] %s emitted forbidden atomic RMW/CAS %v", label, sym, v.Op)
				case lir.OpFence:
					t.Errorf("[%s] %s emitted forbidden fence", label, sym)
				case lir.OpCall:
					t.Errorf("[%s] %s emitted unexpected call to %s", label, sym, v.AuxSym)
				}
			}
		}
		if acqLoads < 3 {
			t.Errorf("[%s] %s has %d Acquire loads, want >= 3 (qcount, waitq.head, closedFlag)", label, sym, acqLoads)
		}
	}

	// 2. selectgo, selectgoSmall, and leafSelectResume MUST emit zero fences,
	// zero triggering GC allocations (including accidental stack-array heap
	// escape), and zero sudog pool allocations on the <=4-case path.
	for _, tc := range []struct {
		sym       string
		forbid    map[string]bool
		wantCalls []string
	}{
		{
			sym: "runtime.selectgo",
			forbid: map[string]bool{
				"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true, "runtime.gcAllocObject": true,
				"runtime.acquireSudog": true, "runtime.chansend": true, "runtime.chanrecv": true,
			},
			wantCalls: []string{"runtime.selectgoSmall", "runtime.selectgoLarge"},
		},
		{
			sym: "runtime.selectgoSmall",
			forbid: map[string]bool{
				"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true, "runtime.gcAllocObject": true,
				"runtime.acquireSudog": true, "runtime.chansend": true, "runtime.chanrecv": true,
			},
			wantCalls: []string{"runtime.selectAllocStateSlow"},
		},
		{
			sym: "runtime.leafSelectResume",
			forbid: map[string]bool{
				"runtime.gcAlloc": true, "runtime.gcAllocNoScan": true, "runtime.gcAllocObject": true,
				"runtime.coroPoolAlloc": true, "runtime.acquireSudog": true, "runtime.releaseSudog": true,
			},
		},
	} {
		fn := cgu.Func(tc.sym)
		if fn == nil {
			t.Fatalf("[%s] missing LIR function %s", label, tc.sym)
		}
		seenCalls := make(map[string]bool)
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpFence {
					t.Errorf("[%s] %s emitted forbidden fence", label, tc.sym)
				}
				if v.Op == lir.OpCall {
					seenCalls[v.AuxSym] = true
					if tc.forbid[v.AuxSym] {
						t.Errorf("[%s] %s emitted forbidden call to %s", label, tc.sym, v.AuxSym)
					}
				}
			}
		}
		for _, want := range tc.wantCalls {
			if !seenCalls[want] {
				t.Errorf("[%s] %s missing expected call to %s", label, tc.sym, want)
			}
		}
	}
}

func auditSelectGoAsm(fn *asmFunc) (unreadyDefInsts int, errs []string) {
	ws := fn.wholeStats()
	if ws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("whole function has %d memory barrier(s), want 0", ws.barriers))
	}
	for _, c := range append(ws.directCalls, ws.tailCalls...) {
		if c == "runtime.gcAlloc" || c == "runtime.gcAllocNoScan" || c == "runtime.chansend" || c == "runtime.chanrecv" {
			errs = append(errs, fmt.Sprintf("unexpected call to %s in selectgo", c))
		}
	}

	// Verify there is a lock-free Pass-1 path from entry to ret (the 2-way
	// unready+default fast path) with ZERO RMWs/locks, ZERO barriers, and ZERO
	// calls to selectTrySendHinted/selectTryRecvHinted/selectgoSmall/selectgoLarge.
	isLockFreeFastBlk := func(id int) bool {
		if fn.blockHasAnyCall(id,
			"runtime.selectTrySendHinted", "runtime.selectTryRecvHinted",
			"runtime.selectTryHintedCase",
			"runtime.selectgoSmall", "runtime.selectgoLarge",
			"runtime.selectSynctestCheckAll", "runtime.rtCanSuspend",
			"runtime.rtScheduleStepWait", "runtime.coroAllocFrame",
			"runtime.selectSeedRand",
		) {
			return false
		}
		for _, in := range fn.blocks[id].insts {
			if in.isStrongAtom || in.isBarrier {
				return false
			}
		}
		return true
	}

	// Require passing through a block containing an Acquire hint load on ARM64
	// (ldapr/ldapur) or a closedFlag/head/qcount load/compare on AMD64 before
	// returning lock-free.
	hintBlk := -1
	for i := range fn.blocks {
		if !isLockFreeFastBlk(i) {
			continue
		}
		hasHint := false
		for _, in := range fn.blocks[i].insts {
			if fn.arch == asmArchARM64 && (strings.HasPrefix(in.op, "ldapr") || strings.HasPrefix(in.op, "ldapur")) {
				hasHint = true
				break
			}
			if fn.arch == asmArchAMD64 && strings.Contains(in.operands, "52(") {
				// closedFlag at offset 52 (0x34) in rtChan.
				hasHint = true
				break
			}
		}
		if !hasHint {
			continue
		}
		// Pick a hint block on the default-case path that can reach ret lock-free.
		if _, ok1 := fn.shortestPath(0, func(id int) bool { return id == i }, func(id int) bool {
			return isLockFreeFastBlk(id) && (id == i || !fn.blockEndsWithRet(id))
		}); ok1 {
			if _, ok2 := fn.shortestPath(i, fn.blockEndsWithRet, isLockFreeFastBlk); ok2 {
				hintBlk = i
				break
			}
		}
	}
	if hintBlk < 0 {
		errs = append(errs, "could not locate lock-free Pass-1 readiness hint block in selectgo")
		return 0, errs
	}
	prefixPath, ok1 := fn.shortestPath(0, func(id int) bool { return id == hintBlk }, func(id int) bool {
		return isLockFreeFastBlk(id) && (id == hintBlk || !fn.blockEndsWithRet(id))
	})
	suffixPath, ok2 := fn.shortestPath(hintBlk, fn.blockEndsWithRet, isLockFreeFastBlk)
	if !ok1 || !ok2 {
		errs = append(errs, "could not trace lock-free Pass-1 unready+default fast path through hint load to ret without locking")
		return 0, errs
	}
	full := append(append([]int(nil), prefixPath...), suffixPath[1:]...)
	st := fn.statsForPath(full, false)
	unreadyDefInsts = st.insts
	if st.barriers != 0 || st.strongAtoms != 0 || len(st.directCalls) != 0 || len(st.tailCalls) != 0 {
		errs = append(errs, fmt.Sprintf("lock-free Pass-1 path has barriers=%d strongAtoms=%d calls=%v tails=%v, want all 0",
			st.barriers, st.strongAtoms, st.directCalls, st.tailCalls))
	}
	return unreadyDefInsts, errs
}

func auditSelectSmallAndResumeAsm(smallFn, resumeFn *asmFunc) []string {
	var errs []string
	sws := smallFn.wholeStats()
	if sws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("selectgoSmall has %d memory barrier(s), want 0", sws.barriers))
	}
	for _, c := range append(sws.directCalls, sws.tailCalls...) {
		if c == "runtime.gcAlloc" || c == "runtime.gcAllocNoScan" || c == "runtime.acquireSudog" {
			errs = append(errs, fmt.Sprintf("selectgoSmall calls forbidden %s", c))
		}
	}

	rws := resumeFn.wholeStats()
	if rws.barriers != 0 {
		errs = append(errs, fmt.Sprintf("leafSelectResume has %d memory barrier(s), want 0", rws.barriers))
	}
	for _, c := range append(rws.directCalls, rws.tailCalls...) {
		if c == "runtime.gcAlloc" || c == "runtime.gcAllocNoScan" || c == "runtime.coroPoolAlloc" || c == "runtime.acquireSudog" || c == "runtime.releaseSudog" {
			errs = append(errs, fmt.Sprintf("leafSelectResume calls forbidden %s", c))
		}
	}
	return errs
}

// TestSelectGoFastPathInstAudit verifies on both darwin/arm64 and linux/amd64
// at -O2 that:
//  1. chanCanSendHint/chanCanRecvHint use pure Acquire atomic loads with zero
//     RMWs/locks/fences.
//  2. selectgo Pass-1 probes readiness hints lock-free and skips unready
//     channels without acquiring ch.lock.
//  3. selectgoSmall and leafSelectResume emit zero gcAlloc, zero acquireSudog,
//     and zero memory barriers on the <=4-case cached inline path.
func TestSelectGoFastPathInstAudit(t *testing.T) {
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
			auditSelectFastPathLIR(t, tc.triple, cgu)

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
			selFn, serr := asmIdx.parseFunc("runtime.selectgo")
			if serr != nil {
				t.Fatalf("%s: %v", tc.triple, serr)
			}
			fastN, errs := auditSelectGoAsm(selFn)
			for _, e := range errs {
				t.Errorf("[%s] runtime.selectgo: %s", tc.triple, e)
			}

			smallFn, smErr := asmIdx.parseFunc("runtime.selectgoSmall")
			if smErr != nil {
				t.Fatalf("%s: %v", tc.triple, smErr)
			}
			resFn, rErr := asmIdx.parseFunc("runtime.leafSelectResume")
			if rErr != nil {
				t.Fatalf("%s: %v", tc.triple, rErr)
			}
			for _, e := range auditSelectSmallAndResumeAsm(smallFn, resFn) {
				t.Errorf("[%s] %s", tc.triple, e)
			}

			t.Logf("[%s] selectgo fast-path audit PASSED: lock-free unready+default path=%d insts, selectgoSmall blocks=%d, leafSelectResume blocks=%d",
				tc.triple, fastN, len(smallFn.blocks), len(resFn.blocks))
		})
	}
}
