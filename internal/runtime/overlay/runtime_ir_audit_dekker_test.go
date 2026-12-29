package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type gate6DekkerSpec struct {
	sym       string
	seedEntry string
	watchCall map[string]bool
}

// gate6ExternalBarrierCalls lists only OS/syscall barrier primitives (plus
// non-inlined rtAtomicFence) whose full memory ordering is established outside
// pure-Go LIR atomics. All same-CGU Go runtime callees are inferred
// automatically by gate6ClearsPendingAnalyzer.
var gate6ExternalBarrierCalls = map[string]bool{
	"runtime.osFutexWait":   true,
	"runtime.osFutexWake":   true,
	"runtime.netpollPoll":   true,
	"runtime.netpollBreak":  true,
	"runtime.rtAtomicFence": true,
}

type gate6ClearsPendingAnalyzer struct {
	cgu    *lir.CGU
	memo   map[string]bool
	active map[string]bool
}

func newGate6ClearsPendingAnalyzer(cgu *lir.CGU) *gate6ClearsPendingAnalyzer {
	return &gate6ClearsPendingAnalyzer{
		cgu:    cgu,
		memo:   make(map[string]bool),
		active: make(map[string]bool),
	}
}

// clears reports whether sym is proven to execute a SeqCst fence, SeqCst load,
// or transitive clearing call on every path from entry to any returning exit.
func (a *gate6ClearsPendingAnalyzer) clears(sym string) bool {
	res, _ := a.clearsTracked(sym)
	return res
}

func (a *gate6ClearsPendingAnalyzer) clearsTracked(sym string) (clears bool, sawCycle bool) {
	if gate6ExternalBarrierCalls[sym] {
		return true, false
	}
	if res, ok := a.memo[sym]; ok {
		return res, false
	}
	if a.active[sym] {
		return false, true
	}
	fn := a.cgu.Func(sym)
	if fn == nil || fn.NumBlocks() == 0 {
		a.memo[sym] = false
		return false, false
	}
	a.active[sym] = true
	defer delete(a.active, sym)

	unbarred := make([]bool, fn.NumBlocks())
	unbarred[0] = true
	queue := []ssa.BlockID{0}
	sawBarrier := false
	reachedUnbarredRet := false
	hitCycle := false

	for head := 0; head < len(queue); head++ {
		bid := queue[head]
		blk := fn.Block(bid)
		barred := false
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			switch v.Op {
			case lir.OpFence:
				if lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst {
					barred = true
				}
			case lir.OpAtomicLoad:
				if lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst {
					barred = true
				}
			case lir.OpCall:
				if v.AuxSym != "" {
					c, cyc := a.clearsTracked(v.AuxSym)
					if cyc {
						hitCycle = true
					}
					if c {
						barred = true
					}
				}
			}
			if barred {
				break
			}
		}
		if barred {
			sawBarrier = true
			continue
		}
		switch blk.Kind() {
		case lir.BlockRet:
			reachedUnbarredRet = true
		case lir.BlockUnreachable:
			// Non-returning exit does not expose any post-call load to the caller.
		default:
			for si := range blk.NumSuccs() {
				succ := blk.Succ(si)
				if !unbarred[succ] {
					unbarred[succ] = true
					queue = append(queue, succ)
				}
			}
		}
		if reachedUnbarredRet {
			break
		}
	}

	res := !reachedUnbarredRet && sawBarrier
	if !hitCycle {
		a.memo[sym] = res
	}
	return res, hitCycle
}

func defaultGate6DekkerSpecs() []gate6DekkerSpec {
	return []gate6DekkerSpec{
		{sym: "runtime.gcStopTheWorld"},
		{sym: "runtime.gcStartTheWorld"},
		{sym: "runtime.gcSTWWait"},
		{sym: "runtime.gcSTWPark"},
		{sym: "runtime.exitsyscall"},
		{sym: "runtime.rtExitIdleM"},
		{sym: "runtime.rtTimersPoll"},
		{sym: "runtime.rtWakeMainM"},
		{sym: "runtime.rtWakeDirectParkedG"},
		{sym: "runtime.rtWorkerNetpollBlock"},
		{sym: "runtime.rtWorkerLoop", watchCall: map[string]bool{"runtime.rtNotifyMainIfAllIdle": true}},
		{sym: "runtime.rtTimerNotifySched", seedEntry: "caller:rtTimerLock.unlock"},
	}
}

func collectGate6DekkerViolations(label string, cgu *lir.CGU, specs []gate6DekkerSpec) []string {
	coordGlobals := map[string]bool{
		"runtime.gcSTWRequested": true, "runtime.gcSTWSeq": true, "runtime.gcSTWWaiters": true,
		"runtime.rtNetpollOwner":  true,
		"runtime.rtTimersRunning": true, "runtime.rtTimerNextWhen": true, "runtime.rtTimerActiveMask": true,
		"runtime.rtWorkerPark": true, "runtime.rtSched": true, "runtime.gMainM": true,
	}
	ptrCoordTag := func(fn *lir.Func, id ssa.ValueID) string {
		seen := make(map[ssa.ValueID]bool, 8)
		for cur := id; cur != ssa.NoValue && !seen[cur]; {
			seen[cur] = true
			v := fn.Value(cur)
			switch v.Op {
			case lir.OpSymAddr:
				if coordGlobals[v.AuxSym] {
					return v.AuxSym
				}
				return ""
			case lir.OpParam:
				if v.AuxInt == 0 || v.AuxInt == 1 {
					return fmt.Sprintf("param%d", v.AuxInt)
				}
				return ""
			case lir.OpGEP, lir.OpFieldPtr, lir.OpBitCast, lir.OpIntToPtr, lir.OpPtrToInt:
				if v.NumArgs() > 0 {
					cur = v.ArgID(0)
					continue
				}
				return ""
			case lir.OpLoad:
				if v.NumArgs() > 0 {
					base := v.Arg(0)
					if (base.Op == lir.OpGEP || base.Op == lir.OpFieldPtr) && base.NumArgs() > 0 {
						root := base.Arg(0)
						if (root.Op == lir.OpSymAddr && root.AuxSym == "runtime.gTLS") ||
							(root.Op == lir.OpParam && root.AuxSym == "tls") {
							return "tls.m"
						}
					}
				}
				return ""
			default:
				return ""
			}
		}
		return ""
	}
	isSeqCstStoreOrRMW := func(v *lir.Value) bool {
		switch v.Op {
		case lir.OpAtomicStore:
			return lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst
		case lir.OpAtomicCmpXchg:
			succ, _ := lir.UnpackCmpXchgOrder(v.AuxInt)
			return succ == lir.OrderSeqCst || succ == lir.OrderAcqRel
		case lir.OpAtomicRMW:
			var ord lir.AtomicOrdering
			if lir.IsPackedAtomicRMW(v.AuxInt) {
				_, ord = lir.UnpackAtomicRMW(v.AuxInt)
			} else {
				ord = lir.AtomicOrdering(v.AuxInt)
			}
			return ord == lir.OrderSeqCst || ord == lir.OrderAcqRel
		}
		return false
	}

	analyzer := newGate6ClearsPendingAnalyzer(cgu)
	var violations []string
	for _, sc := range specs {
		fn := cgu.Func(sc.sym)
		if fn == nil {
			violations = append(violations, fmt.Sprintf("[Gate 6] %s: missing Dekker-critical LIR function %s", label, sc.sym))
			continue
		}
		inPending := make([]string, fn.NumBlocks())
		inCASFlag := make([]ssa.ValueID, fn.NumBlocks())
		inPreCAS := make([]string, fn.NumBlocks())
		visited := make([]bool, fn.NumBlocks())
		inPending[0] = sc.seedEntry
		visited[0] = true
		queue := []ssa.BlockID{0}
		reported := make(map[string]bool)
		for head := 0; head < len(queue); head++ {
			bid := queue[head]
			blk := fn.Block(bid)
			pending := inPending[bid]
			casFlag := inCASFlag[bid]
			preCASPending := inPreCAS[bid]
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				switch v.Op {
				case lir.OpPhi:
					if casFlag != ssa.NoValue {
						for ai := range v.NumArgs() {
							if v.ArgID(ai) == casFlag {
								casFlag = v.ID
								break
							}
						}
					}
				case lir.OpSelectN:
					if casFlag != ssa.NoValue && v.NumArgs() > 0 && v.ArgID(0) == casFlag && v.AuxInt == 1 {
						casFlag = v.ID
					}
				case lir.OpFence:
					if lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst {
						pending = ""
						casFlag = ssa.NoValue
					}
				case lir.OpAtomicStore, lir.OpAtomicCmpXchg, lir.OpAtomicRMW:
					if isSeqCstStoreOrRMW(v) && v.NumArgs() > 0 {
						if tag := ptrCoordTag(fn, v.ArgID(0)); tag != "" {
							if v.Op == lir.OpAtomicCmpXchg {
								preCASPending = pending
								casFlag = v.ID
							} else {
								casFlag = ssa.NoValue
							}
							pending = tag
						}
					}
				case lir.OpAtomicLoad:
					if lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst {
						// On ARMv8.3-A RCsc, [STLR]; po; [LDAR]; po; [M] is
						// transitively ordered-before (bob+), so an intervening
						// SeqCst load (LDAR) closes any pending SeqCst store
						// before subsequent Acquire (LDAPR) loads or calls.
						pending = ""
						casFlag = ssa.NoValue
					} else if pending != "" && lir.AtomicOrdering(v.AuxInt) == lir.OrderAcquire && v.NumArgs() > 0 {
						loadTag := ptrCoordTag(fn, v.ArgID(0))
						if loadTag != "" && (loadTag != pending || loadTag == "runtime.gMainM") {
							msg := fmt.Sprintf("[Gate 6] %s: %s Acquire load (%s) after SeqCst store (%s) without SeqCst load or fence",
								label, sc.sym, loadTag, pending)
							if !reported[msg] {
								reported[msg] = true
								violations = append(violations, msg)
							}
						}
					}
				case lir.OpCall:
					if pending != "" && sc.watchCall[v.AuxSym] {
						msg := fmt.Sprintf("[Gate 6] %s: %s calls %s after SeqCst store (%s) without intervening fence",
							label, sc.sym, v.AuxSym, pending)
						if !reported[msg] {
							reported[msg] = true
							violations = append(violations, msg)
						}
					}
					if analyzer.clears(v.AuxSym) {
						pending = ""
						casFlag = ssa.NoValue
					}
				}
			}
			// If blk branches directly on the CAS success flag (or a short-circuit
			// && Phi fed by it), only Succ(0) wrote memory; Succ(1) inherits preCASPending.
			casFailEdge := -1
			if casFlag != ssa.NoValue && blk.Kind() == lir.BlockIf && blk.NumControls() > 0 && blk.NumSuccs() == 2 {
				if blk.Control(0) == casFlag {
					casFailEdge = 1
				}
			}
			for si := range blk.NumSuccs() {
				edgePending := pending
				edgeCAS := casFlag
				if si == casFailEdge {
					edgePending = preCASPending
					edgeCAS = ssa.NoValue
				} else if casFailEdge >= 0 {
					edgeCAS = ssa.NoValue
				}
				succ := blk.Succ(si)
				if !visited[succ] || (inPending[succ] == "" && edgePending != "") {
					visited[succ] = true
					if inPending[succ] == "" {
						inPending[succ] = edgePending
						inCASFlag[succ] = edgeCAS
						inPreCAS[succ] = preCASPending
					}
					queue = append(queue, succ)
				}
			}
		}
	}
	return violations
}

func auditGate6DekkerRCscLIR(t *testing.T, label string, cgu *lir.CGU) {
	t.Helper()
	for _, msg := range collectGate6DekkerViolations(label, cgu, defaultGate6DekkerSpecs()) {
		t.Error(msg)
	}
}

// TestGate6DekkerAutoSeqCstInference verifies that Gate 6 automatically infers
// SeqCst barrier properties of same-CGU callees without any internal-Go
// whitelist, accepts callees that unconditionally execute a SeqCst fence/load
// (directly or transitively on all return paths), and rejects callees that
// omit a barrier on any returning path (including conditional or cyclic paths).
func TestGate6DekkerAutoSeqCstInference(t *testing.T) {
	t.Parallel()
	cgu := lir.NewCGU("runtime", 8)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	ptrT := cgu.AddType(lir.PhysPtr, 8, 8)
	cgu.Globals = append(cgu.Globals,
		lir.Global{Sym: "runtime.gcSTWRequested", TypeID: i32T, Linkage: lir.LinkInternal, Align: 4, Data: make([]byte, 4)},
		lir.Global{Sym: "runtime.rtNetpollOwner", TypeID: i32T, Linkage: lir.LinkInternal, Align: 4, Data: make([]byte, 4)},
	)

	// 1. Unconditional entry OpFence(OrderSeqCst) -> must auto-clear.
	fnFence := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.synthUncondFence", Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{},
	})
	b := fnFence.AddBlock()
	fnFence.AddValue(b, lir.OpFence, voidT, int64(lir.OrderSeqCst), "")
	fnFence.SetBlock(b, lir.BlockRet, nil, nil)

	// 2. Unconditional OpAtomicLoad(OrderSeqCst) -> must auto-clear.
	fnSeqLoad := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.synthUncondSeqLoad", Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{},
	})
	b = fnSeqLoad.AddBlock()
	p := fnSeqLoad.AddValue(b, lir.OpSymAddr, ptrT, 0, "runtime.gcSTWRequested")
	fnSeqLoad.AddValue(b, lir.OpAtomicLoad, i32T, int64(lir.OrderSeqCst), "", p)
	fnSeqLoad.SetBlock(b, lir.BlockRet, nil, nil)

	// 3. All-paths diamond: true branch fences, false branch calls synthUncondSeqLoad -> must auto-clear.
	fnDiamond := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.synthAllPathsDiamond", Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1T}}},
	})
	b0, bT, bF, bM := fnDiamond.AddBlock(), fnDiamond.AddBlock(), fnDiamond.AddBlock(), fnDiamond.AddBlock()
	cond := fnDiamond.AddValue(b0, lir.OpParam, i1T, 0, "")
	fnDiamond.SetBlock(b0, lir.BlockIf, []ssa.ValueID{cond}, []ssa.BlockID{bT, bF})
	fnDiamond.AddValue(bT, lir.OpFence, voidT, int64(lir.OrderSeqCst), "")
	fnDiamond.SetBlock(bT, lir.BlockPlain, nil, []ssa.BlockID{bM})
	fnDiamond.AddValue(bF, lir.OpCall, voidT, 0, "runtime.synthUncondSeqLoad")
	fnDiamond.SetBlock(bF, lir.BlockPlain, nil, []ssa.BlockID{bM})
	fnDiamond.SetBlock(bM, lir.BlockRet, nil, nil)

	// 4. Partial fence: true branch fences, false branch returns WITHOUT fence -> must NOT clear.
	fnPartial := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.synthPartialFence", Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1T}}},
	})
	pb0, pbT, pbF := fnPartial.AddBlock(), fnPartial.AddBlock(), fnPartial.AddBlock()
	pCond := fnPartial.AddValue(pb0, lir.OpParam, i1T, 0, "")
	fnPartial.SetBlock(pb0, lir.BlockIf, []ssa.ValueID{pCond}, []ssa.BlockID{pbT, pbF})
	fnPartial.AddValue(pbT, lir.OpFence, voidT, int64(lir.OrderSeqCst), "")
	fnPartial.SetBlock(pbT, lir.BlockRet, nil, nil)
	fnPartial.SetBlock(pbF, lir.BlockRet, nil, nil)

	// 5. Acquire-only helper -> must NOT clear.
	fnAcqOnly := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.synthAcquireOnly", Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{},
	})
	ab := fnAcqOnly.AddBlock()
	ap := fnAcqOnly.AddValue(ab, lir.OpSymAddr, ptrT, 0, "runtime.gcSTWRequested")
	fnAcqOnly.AddValue(ab, lir.OpAtomicLoad, i32T, int64(lir.OrderAcquire), "", ap)
	fnAcqOnly.SetBlock(ab, lir.BlockRet, nil, nil)

	// 6. Self-recursive helper without barrier -> must terminate cleanly and NOT clear.
	fnCycle := cgu.AddFunc(lir.FuncSpec{
		Sym: "runtime.synthCyclicNoBarrier", Linkage: lir.LinkInternal,
		Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1T}}},
	})
	cb0, cbRec, cbRet := fnCycle.AddBlock(), fnCycle.AddBlock(), fnCycle.AddBlock()
	cCond := fnCycle.AddValue(cb0, lir.OpParam, i1T, 0, "")
	fnCycle.SetBlock(cb0, lir.BlockIf, []ssa.ValueID{cCond}, []ssa.BlockID{cbRec, cbRet})
	fnCycle.AddValue(cbRec, lir.OpCall, voidT, 0, "runtime.synthCyclicNoBarrier", cCond)
	fnCycle.SetBlock(cbRec, lir.BlockRet, nil, nil)
	fnCycle.SetBlock(cbRet, lir.BlockRet, nil, nil)

	addCaller := func(name, callee string, passCond bool) {
		fn := cgu.AddFunc(lir.FuncSpec{
			Sym: name, Linkage: lir.LinkInternal,
			Sig: lir.FuncSig{Params: []lir.ParamSpec{{TypeID: i1T}}},
		})
		blk := fn.AddBlock()
		c := fn.AddValue(blk, lir.OpParam, i1T, 0, "")
		pStore := fn.AddValue(blk, lir.OpSymAddr, ptrT, 0, "runtime.gcSTWRequested")
		one := fn.AddValue(blk, lir.OpConstInt, i32T, 1, "")
		fn.AddValue(blk, lir.OpAtomicStore, voidT, int64(lir.OrderSeqCst), "", pStore, one)
		if passCond {
			fn.AddValue(blk, lir.OpCall, voidT, 0, callee, c)
		} else {
			fn.AddValue(blk, lir.OpCall, voidT, 0, callee)
		}
		pLoad := fn.AddValue(blk, lir.OpSymAddr, ptrT, 0, "runtime.rtNetpollOwner")
		fn.AddValue(blk, lir.OpAtomicLoad, i32T, int64(lir.OrderAcquire), "", pLoad)
		fn.SetBlock(blk, lir.BlockRet, nil, nil)
	}

	addCaller("runtime.callerUncondFence", "runtime.synthUncondFence", false)
	addCaller("runtime.callerUncondSeqLoad", "runtime.synthUncondSeqLoad", false)
	addCaller("runtime.callerAllPathsDiamond", "runtime.synthAllPathsDiamond", true)
	addCaller("runtime.callerPartialFence", "runtime.synthPartialFence", true)
	addCaller("runtime.callerAcquireOnly", "runtime.synthAcquireOnly", false)
	addCaller("runtime.callerCyclicNoBarrier", "runtime.synthCyclicNoBarrier", true)

	an := newGate6ClearsPendingAnalyzer(cgu)
	for _, tc := range []struct {
		sym  string
		want bool
	}{
		{"runtime.synthUncondFence", true},
		{"runtime.synthUncondSeqLoad", true},
		{"runtime.synthAllPathsDiamond", true},
		{"runtime.synthPartialFence", false},
		{"runtime.synthAcquireOnly", false},
		{"runtime.synthCyclicNoBarrier", false},
	} {
		if got := an.clears(tc.sym); got != tc.want {
			t.Errorf("analyzer.clears(%s) = %v, want %v", tc.sym, got, tc.want)
		}
	}

	for _, sym := range []string{
		"runtime.callerUncondFence",
		"runtime.callerUncondSeqLoad",
		"runtime.callerAllPathsDiamond",
	} {
		if vs := collectGate6DekkerViolations("synthetic", cgu, []gate6DekkerSpec{{sym: sym}}); len(vs) != 0 {
			t.Errorf("%s expected 0 Gate 6 violations, got: %v", sym, vs)
		}
	}

	for _, sym := range []string{
		"runtime.callerPartialFence",
		"runtime.callerAcquireOnly",
		"runtime.callerCyclicNoBarrier",
	} {
		vs := collectGate6DekkerViolations("synthetic", cgu, []gate6DekkerSpec{{sym: sym}})
		if len(vs) != 1 || !strings.Contains(vs[0], "Acquire load (runtime.rtNetpollOwner) after SeqCst store (runtime.gcSTWRequested)") {
			t.Errorf("%s expected 1 Gate 6 violation catching missing SeqCst barrier, got: %v", sym, vs)
		}
	}

	// Verify auto-inference on real compiled darwin/arm64 runtime CGU without any whitelist entry.
	realCGU := compileRuntimeOverlayCGU(t, resolveSpec(t, "darwin", "arm64"))
	realAn := newGate6ClearsPendingAnalyzer(realCGU)
	for _, sym := range []string{"runtime.rtExitIdleM", "runtime.rtWorkerNetpollBlock"} {
		if gate6ExternalBarrierCalls[sym] {
			t.Fatalf("%s must not be hardcoded in gate6ExternalBarrierCalls", sym)
		}
		if !realAn.clears(sym) {
			t.Errorf("real darwin/arm64 runtime CGU: expected %s to auto-infer clears=true", sym)
		}
	}
	if realAn.clears("runtime.rtStepG") {
		t.Errorf("real darwin/arm64 runtime CGU: runtime.rtStepG has barrier-free early return and must not auto-infer clears=true")
	}

	// Verify runtime.gcStartTheWorld guards osFutexWake behind a SeqCst load of
	// runtime.gcSTWWaiters so uncontended STW exits skip the wake syscall.
	stwFn := realCGU.Func("runtime.gcStartTheWorld")
	if stwFn == nil || stwFn.NumBlocks() == 0 {
		t.Fatal("real darwin/arm64 runtime CGU missing runtime.gcStartTheWorld")
	}
	entryWake := false
	hasWaitersSeqLoad := false
	hasWakeCall := false
	for bi := range stwFn.NumBlocks() {
		blk := stwFn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpAtomicLoad && lir.AtomicOrdering(v.AuxInt) == lir.OrderSeqCst &&
				v.NumArgs() > 0 && v.Arg(0).Op == lir.OpSymAddr && v.Arg(0).AuxSym == "runtime.gcSTWWaiters" {
				hasWaitersSeqLoad = true
			}
			if v.Op == lir.OpCall && (v.AuxSym == "runtime.osFutexWake" || v.AuxSym == "__ulock_wake") {
				hasWakeCall = true
				if bi == 0 {
					entryWake = true
				}
			}
		}
	}
	if !hasWaitersSeqLoad || !hasWakeCall || entryWake {
		t.Fatalf("runtime.gcStartTheWorld must guard osFutexWake behind a SeqCst load of gcSTWWaiters (seqLoad=%v wake=%v entryWake=%v)",
			hasWaitersSeqLoad, hasWakeCall, entryWake)
	}
}
