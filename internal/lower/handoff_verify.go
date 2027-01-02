package lower

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// PreHandoffMode specifies which CFG region of an audited runtime function
// must never transitively reach a GC safepoint.
type PreHandoffMode uint8

const (
	// PreHandoffWholeFunc requires zero paths anywhere in the function to
	// transitively reach any GC safepoint.
	PreHandoffWholeFunc PreHandoffMode = iota

	// PreHandoffBeforeBarrier requires zero CFG paths from Block 0 up to any
	// handoff barrier instruction (matching BarrierCallees, or OpCallIndirect
	// when BarrierIndirect is true) to transitively reach any GC safepoint.
	PreHandoffBeforeBarrier

	// PreHandoffBetweenWindow requires zero CFG paths strictly between a
	// WindowStartCallee call and a WindowEndCallee call (or strictly after
	// WindowStartCallee through function exit when WindowEndCallee is empty)
	// to transitively reach any GC safepoint.
	PreHandoffBetweenWindow
)

// PreHandoffRule defines one compile-time pre-handoff or boundary contract
// verified over the real lowered LIR CFG and transitive call graph.
type PreHandoffRule struct {
	Sym                string
	Mode               PreHandoffMode
	BarrierCallees     []string
	BarrierIndirect    bool
	WindowStartCallee  string
	WindowEndCallee    string
	OnlyWhenSymDefined string
}

// DefaultRuntimePreHandoffRules returns the authoritative set of runtime
// naked-adapter entrypoints, pre-handoff marshaling helpers, non-triggering
// allocator internals, and non-GC //go:nosplit boundary helpers audited by
// VerifyPreHandoffSafepoints.
//
// Contract on cold trap/panic exits: calls to no-return trap/panic callees
// (runtime.rtOOM, rtcontract.AttrNoReturn, and rtcontract.AttrPrePopTrap) never
// return to the audited function, so pre-handoff arguments are dead on those
// paths; only returning paths are checked for safepoint reachability.
func DefaultRuntimePreHandoffRules() []PreHandoffRule {
	whole := func(syms ...string) []PreHandoffRule {
		out := make([]PreHandoffRule, len(syms))
		for i, s := range syms {
			out[i] = PreHandoffRule{Sym: s, Mode: PreHandoffWholeFunc}
		}
		return out
	}
	beforeIndirect := func(syms ...string) []PreHandoffRule {
		out := make([]PreHandoffRule, len(syms))
		for i, s := range syms {
			out[i] = PreHandoffRule{Sym: s, Mode: PreHandoffBeforeBarrier, BarrierIndirect: true}
		}
		return out
	}

	rules := []PreHandoffRule{
		// Native MakeFunc / methodValue full dispatch entrypoints.
		{
			Sym:            "runtime.rtReflectMakeFuncCall",
			Mode:           PreHandoffBeforeBarrier,
			BarrierCallees: []string{"runtime.rtCallRawFn2", "runtime.rtCallRawFn4"},
		},
		// Wasm MakeFunc / dynamic-iface / reflectcall dispatch entrypoints.
		{
			Sym:            "runtime.rtWasmMakeFuncCall",
			Mode:           PreHandoffBeforeBarrier,
			BarrierCallees: []string{"runtime.rtWasmInvokeReflectCallback", "runtime.rtWasmCallInvoker4"},
		},
		{
			Sym:                "runtime.reflectcall",
			Mode:               PreHandoffBetweenWindow,
			WindowStartCallee:  "runtime.rtWasmPackReflectCallArgs",
			WindowEndCallee:    "runtime.rtWasmReflectCallInvoke",
			OnlyWhenSymDefined: "runtime.rtWasmPackReflectCallArgs",
		},
		{
			Sym:            "runtime.rtWasmReflectCallInvoke",
			Mode:           PreHandoffBeforeBarrier,
			BarrierCallees: []string{"runtime.rtWasmCallInvoker4"},
		},
		// Coroutine initial-launch and resume handoff boundaries.
		{
			Sym:            "runtime.rtStepGRunInitial",
			Mode:           PreHandoffBeforeBarrier,
			BarrierCallees: []string{"runtime.rtCallFuncVal0", "runtime.rtCallRawFn1", "runtime.rtCallRawFn0"},
		},
		{
			Sym:            "runtime.rtStepGResume",
			Mode:           PreHandoffBeforeBarrier,
			BarrierCallees: []string{"runtime.rtCallResume"},
		},
		{
			Sym:            "runtime.rtStepGHandleUnwind",
			Mode:           PreHandoffBeforeBarrier,
			BarrierCallees: []string{"runtime.rtFinishGOnM"},
		},
		// Detached-M syscall sleep and foreign-thread attach/teardown windows.
		{
			Sym:               "runtime.rtProfWaitWake",
			Mode:              PreHandoffBetweenWindow,
			WindowStartCallee: "runtime.entersyscallblock",
			WindowEndCallee:   "runtime.exitsyscall",
		},
		{
			Sym:               "runtime.rtAttachForeignM",
			Mode:              PreHandoffBetweenWindow,
			WindowStartCallee: "runtime.rtExitIdleM",
		},
		{
			Sym:               "runtime.rtExtThreadDestructor",
			Mode:              PreHandoffBetweenWindow,
			WindowStartCallee: "runtime.cgocallbackExit",
		},
	}

	// Indirect-call pre-handoff trampolines (MakeFunc, coro launch/resume, EH defer resume).
	rules = append(rules, beforeIndirect(
		"runtime.rtCallRawFn2", "runtime.rtCallRawFn4",
		"runtime.rtWasmInvokeReflectCallback", "runtime.rtWasmCallInvoker4",
		"runtime.rtCallFuncVal0", "runtime.rtCallRawFn0", "runtime.rtCallRawFn1",
		"runtime.rtCallResume", "runtime.rtCoroRunInitial", "runtime.rtCoroRunResume",
		"runtime.ehDrivePanicDeferChild",
	)...)

	// Native MakeFunc / reflect pre-handoff helpers.
	rules = append(rules, whole(
		"runtime.rtResolveMethodFuncType", "runtime.rtMakeFuncTypeUncommon",
		"runtime.rtMakeFuncGoFrameLayout", "runtime.rtPlanCCGoReturn",
		"runtime.rtCCGoCountLeaves", "(*runtime.rtCCGoArgReader).init",
		"(*runtime.rtCCGoArgReader).readValue", "(*runtime.rtCCGoArgReader).readIntLeaf",
		"(*runtime.rtCCGoArgReader).readFloatLeaf", "(*runtime.rtCCGoArgReader).readByVal",
		"runtime.rtUnpackCCGoArgsToGoABI", "(*runtime.rtGoABICursor).canRegAssign",
		"(*runtime.rtGoABICursor).addArg", "runtime.rtGoABICopyToRegs",
		"runtime.rtGoABICopyFromRegs", "runtime.rtPackGoABIResultsToCCGo",
		"runtime.rtPackGoABIResultsToTupleBuf", "runtime.rtStructCCGoPadding",
		"runtime.rtReflectFuncConvMismatch", "runtime.ehEnterWrap", "runtime.ehEnterWrapWithCaller",
	)...)

	// Wasm MakeFunc / dynamic-iface / reflectcall pure pre-handoff helpers.
	rules = append(rules, whole(
		"runtime.rtWasmPrepareMakeFuncFrame", "runtime.rtWasmFinishMakeFuncReturn",
		"runtime.rtWasmPrepareCompiledDynIfaceCall", "runtime.rtWasmPlanFuncABI",
		"runtime.rtWasmPlanFuncABIWithRecv", "runtime.rtWasmFlattenType",
		"runtime.rtWasmStructLayoutKind", "runtime.rtWasmLLVMMetrics",
		"runtime.rtWasmUnpackToGo", "runtime.rtWasmPackFromGo",
		"runtime.rtWasmCopyResultGoToSRet", "runtime.rtWasmCopyResultSRetToGo",
		"runtime.rtWasmCopyResultGoToRetOut", "runtime.rtWasmMultiResultSize",
		"runtime.rtWasmPatchMakeFunc", "runtime.rtWasmPatchMethodValue",
		"runtime.rtWasmMethodValueFuncType", "runtime.rtWasmFuncFrameLayout",
		"runtime.rtWasmWrapDynIfaceMethodLocked", "runtime.rtWasmDynIfaceWrapInsertLocked",
		"runtime.rtWasmLookupDynIfaceWrap", "runtime.rtWasmMatchAdapter",
		"runtime.rtWasmLookupSig", "runtime.rtWasmLookupFuncLayout",
		"runtime.rtWasmPlanAndLookupReflectCall", "runtime.rtWasmPackReflectCallArgs",
		"runtime.rtWasmFinishReflectCallReturn", "runtime.rtWasmRegisterFuncLayout",
	)...)

	// Explicitly allowed non-triggering allocators must stay strictly safepoint-free.
	rules = append(rules, whole(
		"runtime.rtAllocZeroed", "runtime.gcAllocObjectNoTrigger",
		"runtime.gcAllocSmall", "runtime.gcAllocSmallRefillNoTrigger",
		"runtime.gcLoadNextTarget", "runtime.gcAllocLarge",
		"runtime.gcAcquireSmallSpan", "runtime.gcRefillTLABFromSpan",
	)...)

	// Non-GC //go:nosplit OS / signal / COW-fork / idle-M / C-callback boundary helpers.
	rules = append(rules, whole(
		"runtime.osFutexWait", "runtime.osFutexWake", "runtime.osSleepNs",
		"runtime.osYield", "runtime.osNanotime", "runtime.osSignalNanotime",
		"runtime.osWalltime", "runtime.osWalltimeNs", "runtime.osWriteFD",
		"runtime.rtMParkFutexWait", "runtime.gcAfterFork",
		"runtime.gcAfterForkInChild", "runtime.gcAfterCOWForkInChild",
		"runtime.cgocallbackExit", "runtime.cgocallbackUnwind",
		"runtime.rtExtCallbackCleanupBeforeIdle", "runtime.rtExtPublishTLS",
		"runtime.rtExtClearTLS", "runtime.rtExtCallbackBegin",
		"runtime.rtExtCallbackEnd", "runtime.rtRegisterExtThreadExitHook",
		"runtime.rtSaveSTWFrame", "runtime.rtClearSTWFrame",
		"runtime.rtSigHandler", "runtime.rtProfSigHandler",
		"runtime.rtProfRecordSample", "runtime.rtProfWaitHandlersDone",
		"runtime.rtLinuxFaultSigHandler", "runtime.rtDarwinFaultSigHandler",
		"runtime.rtWinVEHHandler",
	)...)

	// Coroutine cross-M resume, completion-latch, and frame-pool ABI boundaries.
	rules = append(rules, whole(
		"runtime.rtCompletedChildResume", "runtime.rtStepGResumePopParent",
		"runtime.rtRethrowChildResume", "runtime.rtCommitParkedG",
		"runtime.rtAdvanceCursor", "runtime.rtStepGHandleDoneSusp",
		"runtime.coroAllocFrame", "runtime.coroAllocFrameDesc",
		"runtime.coroFreeFrame", "runtime.coroPoolAlloc",
	)...)

	// Panic / defer / recover Return-Flag EH and native unwind bridge boundaries.
	rules = append(rules, whole(
		"runtime.ehRaisePanicVal", "runtime.ehRaiseGoexit",
		"runtime.ehTakeUnwind", "runtime.ehSetUnwind", "runtime.ehRethrow",
		"__llgo_eh_enter_lpad", "__llgo_eh_end_catch", "runtime.ehRecoverDirect",
		"runtime.ehSaveAndClear", "runtime.ehRestore",
		"runtime.ehBridgeCatchNative", "runtime.ehBridgePrepareNative",
		"__llgo_eh_personality", "runtime.ehWrapSuspendedPanicDefer",
		"runtime.ehWrapSuspendedGoexitDefer", "runtime.rtWrapRecoveredSuspend",
		"runtime.rtWrapAddNamedResult",
	)...)

	return rules
}

var gcSafepointSeedSyms = map[string]bool{
	// GC collection, STW, and mutator-assist safepoints.
	"runtime.GC":                         true,
	"runtime.rtRunGC":                    true,
	"runtime.gcCollect":                  true,
	"runtime.gcCollectImpl":              true,
	"runtime.gcCollectMultiM":            true,
	"runtime.gcMaybeTrigger":             true,
	"runtime.gcSTWCheck":                 true,
	"runtime.gcSTWPark":                  true,
	"runtime.gcStopTheWorld":             true,
	"runtime.gcMutatorAssist":            true,
	"runtime.gcAccountAssist":            true,
	"runtime.rtInvokeMutatorAssistHook":  true,
	"runtime.rtInvokeDriveConcCycleHook": true,
	"runtime.gcBeforeFork":               true,
	"syscall.runtime_BeforeFork":         true,
	"runtime.SetFinalizer":               true,
	"runtime.gcAddCleanup":               true,

	// Syscall, preemption, and coroutine-suspension safepoints.
	"runtime.entersyscall":                   true,
	"runtime.entersyscallblock":              true,
	"runtime.exitsyscall":                    true,
	"runtime.exitsyscallSlow":                true,
	"runtime.rtExitIdleM":                    true,
	"runtime.rtEnterSyscallEnableMultiMSlow": true,
	"runtime.preemptCheck":                   true,
	"runtime.preemptPoll":                    true,
	"runtime.Gosched":                        true,
	"runtime.goschedSlow":                    true,
	"runtime.coroSuspend":                    true,
	"runtime.coroswitch":                     true,
	"runtime.rtPublishLeafFrame":             true,

	// GC-triggering heap allocation, container, string, and boxing helpers.
	// Explicitly excludes runtime.rtAllocZeroed and runtime.gcAllocObjectNoTrigger.
	"runtime.gcAlloc":                 true,
	"runtime.gcAllocNoScan":           true,
	"runtime.gcAllocFromPM":           true,
	"runtime.gcAllocNoScanFromPM":     true,
	"runtime.gcAllocNoScanUninit":     true,
	"runtime.gcAllocNoScanRaw":        true,
	"runtime.gcAllocObject":           true,
	"runtime.gcAllocObjectSlow":       true,
	"runtime.growslice":               true,
	"runtime.growsliceNoScan":         true,
	"runtime.growsliceImpl":           true,
	"runtime.makeslice":               true,
	"runtime.makesliceNoScan":         true,
	"runtime.makesliceNoScanUninit":   true,
	"runtime.makeByteNoZero":          true,
	"runtime.makeClosure":             true,
	"runtime.makemap":                 true,
	"runtime.makechan":                true,
	"runtime.concatstrings":           true,
	"runtime.stringtoslicebyte":       true,
	"runtime.slicebytetostring":       true,
	"runtime.stringtoslicerune":       true,
	"runtime.slicerunetostring":       true,
	"runtime.intstring":               true,
	"internal/runtime/maps.newobject": true,
	"internal/runtime/maps.newarray":  true,
}

func isGCSafepointSeed(sym string) bool {
	if sym == "" || sym == "runtime.rtAllocZeroed" || sym == "runtime.gcAllocObjectNoTrigger" {
		return false
	}
	if rest, ok := strings.CutPrefix(sym, "__llgo.pm."); ok {
		sym = "runtime." + rest
	} else if rest, ok := strings.CutPrefix(sym, "__llgo.inline."); ok {
		sym = "runtime." + rest
	}
	if gcSafepointSeedSyms[sym] {
		return true
	}
	return strings.HasPrefix(sym, "runtime.convT")
}

// isUnguardedGoIndirectCall reports whether v is a Go-ABI OpCallIndirect that
// may invoke arbitrary user Go code (excluding audited C/OS/vDSO/runtime
// non-suspending indirect trampolines without AttrLocalSafepoint).
func isUnguardedGoIndirectCall(enclosingSym string, v *lir.Value) bool {
	if v == nil || v.Op != lir.OpCallIndirect {
		return false
	}
	if lir.CallConv(v.AuxInt) != lir.CCGo {
		return false
	}
	if rtcontract.HasAttr(enclosingSym, rtcontract.AttrNonSuspendingIndirect) &&
		!rtcontract.HasAttr(enclosingSym, rtcontract.AttrLocalSafepoint) {
		return false
	}
	return true
}

// isNoReturnTrapCallSym reports whether sym is a non-returning trap, panic,
// forced-unwind jump, or dead-branch LSDA anchor callee (runtime.rtOOM,
// runtime.ehFaultAnchor, runtime.ehBridgeResumeFault, rtcontract.AttrNoReturn,
// or rtcontract.AttrPrePopTrap). Because such callees never return through a
// GC safepoint to the audited function, pre-handoff arguments cannot be lost
// across them.
func isNoReturnTrapCallSym(sym string) bool {
	return sym == "runtime.rtOOM" ||
		sym == "runtime.ehFaultAnchor" ||
		sym == "runtime.ehBridgeResumeFault" ||
		rtcontract.Lookup(sym).HasAny(rtcontract.AttrNoReturn|rtcontract.AttrPrePopTrap)
}

type safepointGraph struct {
	nextHop map[string]string // sym -> next callee on shortest path to safepoint ("" if seed or direct indirect)
	direct  map[string]string // sym -> reason when sym itself is a seed/indirect
}

func buildSafepointClosure(cgu *lir.CGU) safepointGraph {
	callers := make(map[string][]string, len(cgu.Funcs))
	nextHop := make(map[string]string, 64)
	direct := make(map[string]string, 64)
	var queue []string

	markSeed := func(sym, reason string) {
		if _, exists := nextHop[sym]; exists {
			return
		}
		nextHop[sym] = ""
		direct[sym] = reason
		queue = append(queue, sym)
	}

	for _, fn := range cgu.Funcs {
		if fn == nil {
			continue
		}
		sym := fn.Spec.Sym
		if isGCSafepointSeed(sym) {
			markSeed(sym, sym)
		}
		if fn.NumBlocks() == 0 {
			continue
		}
		seenEdge := make(map[string]bool)
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && v.AuxSym != "" {
					if isNoReturnTrapCallSym(v.AuxSym) {
						continue
					}
					if isGCSafepointSeed(v.AuxSym) {
						markSeed(v.AuxSym, v.AuxSym)
					}
					if !seenEdge[v.AuxSym] {
						seenEdge[v.AuxSym] = true
						callers[v.AuxSym] = append(callers[v.AuxSym], sym)
					}
					continue
				}
				if isUnguardedGoIndirectCall(sym, v) {
					markSeed(sym, "<indirect Go call>")
				}
			}
		}
	}

	// Sort caller lists for deterministic witness chains.
	for dst := range callers {
		slices.Sort(callers[dst])
	}
	slices.Sort(queue)

	for head := 0; head < len(queue); head++ {
		dst := queue[head]
		for _, src := range callers[dst] {
			if _, seen := nextHop[src]; seen {
				continue
			}
			nextHop[src] = dst
			queue = append(queue, src)
		}
	}

	return safepointGraph{nextHop: nextHop, direct: direct}
}

func (g safepointGraph) chainFor(sym string) []string {
	if _, ok := g.nextHop[sym]; !ok {
		return nil
	}
	var chain []string
	cur := sym
	for range len(g.nextHop) + 1 {
		chain = append(chain, cur)
		nxt := g.nextHop[cur]
		if nxt == "" {
			if reason := g.direct[cur]; reason != "" && reason != cur {
				chain = append(chain, reason)
			}
			break
		}
		cur = nxt
	}
	return chain
}

// VerifyPreHandoffSafepoints verifies all DefaultRuntimePreHandoffRules over
// the compiled LIR CGU, rejecting any pre-handoff/boundary path that
// transitively reaches a GC safepoint with diagnostic code LLGO0180 and the
// exact witness call chain.
func VerifyPreHandoffSafepoints(cgu *lir.CGU) error {
	return VerifyPreHandoffSafepointsWithRules(cgu, DefaultRuntimePreHandoffRules())
}

// VerifyPreHandoffSafepointsWithRules verifies custom pre-handoff rules over
// cgu. Rules whose function is absent (bodyless/uncompiled on the target) or
// whose OnlyWhenSymDefined guard is absent are skipped cleanly.
func VerifyPreHandoffSafepointsWithRules(cgu *lir.CGU, rules []PreHandoffRule) error {
	if cgu == nil || len(rules) == 0 {
		return nil
	}
	sg := buildSafepointClosure(cgu)
	for _, rule := range rules {
		if rule.OnlyWhenSymDefined != "" {
			guard := cgu.Func(rule.OnlyWhenSymDefined)
			if guard == nil || guard.NumBlocks() == 0 {
				continue
			}
		}
		fn := cgu.Func(rule.Sym)
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if err := verifyFuncPreHandoffRule(fn, rule, sg); err != nil {
			return err
		}
	}
	return nil
}

func lirForwardReach(fn *lir.Func, seeds []int, stopAt []int) []bool {
	n := fn.NumBlocks()
	reach := make([]bool, n)
	queue := make([]int, 0, len(seeds))
	for _, s := range seeds {
		if s >= 0 && s < n && !reach[s] {
			reach[s] = true
			queue = append(queue, s)
		}
	}
	for head := 0; head < len(queue); head++ {
		bi := queue[head]
		if stopAt != nil && stopAt[bi] >= 0 {
			continue
		}
		blk := fn.Block(ssa.BlockID(bi))
		for si := range blk.NumSuccs() {
			succ := int(blk.Succ(si))
			if succ >= 0 && succ < n && !reach[succ] {
				reach[succ] = true
				queue = append(queue, succ)
			}
		}
	}
	return reach
}

func lirBackwardFromEnds(fn *lir.Func, fwd []bool, firstEnd []int) ([]bool, bool) {
	n := fn.NumBlocks()
	preds := make([][]int, n)
	for bi := range n {
		blk := fn.Block(ssa.BlockID(bi))
		for si := range blk.NumSuccs() {
			succ := int(blk.Succ(si))
			if succ >= 0 && succ < n {
				preds[succ] = append(preds[succ], bi)
			}
		}
	}
	bwd := make([]bool, n)
	var queue []int
	foundEnd := false
	for bi := range n {
		if !fwd[bi] || firstEnd[bi] < 0 {
			continue
		}
		foundEnd = true
		for _, p := range preds[bi] {
			if fwd[p] && firstEnd[p] < 0 && !bwd[p] {
				bwd[p] = true
				queue = append(queue, p)
			}
		}
	}
	for head := 0; head < len(queue); head++ {
		bi := queue[head]
		for _, p := range preds[bi] {
			if fwd[p] && firstEnd[p] < 0 && !bwd[p] {
				bwd[p] = true
				queue = append(queue, p)
			}
		}
	}
	return bwd, foundEnd
}

func findFirstMatchingInstr(fn *lir.Func, match func(*lir.Value) bool) []int {
	n := fn.NumBlocks()
	first := make([]int, n)
	for bi := range n {
		first[bi] = -1
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			if match(blk.Value(vi)) {
				first[bi] = vi
				break
			}
		}
	}
	return first
}

func scanBlockRangeSafepoint(fn *lir.Func, bi, from, to int, sg safepointGraph) []string {
	blk := fn.Block(ssa.BlockID(bi))
	for vi := from; vi < to; vi++ {
		v := blk.Value(vi)
		if v.Op == lir.OpCall && v.AuxSym != "" {
			if isNoReturnTrapCallSym(v.AuxSym) {
				continue
			}
			if chain := sg.chainFor(v.AuxSym); len(chain) > 0 {
				return append([]string{fn.Spec.Sym}, chain...)
			}
		} else if isUnguardedGoIndirectCall(fn.Spec.Sym, v) {
			return []string{fn.Spec.Sym, "<indirect Go call>"}
		}
	}
	return nil
}

func verifyFuncPreHandoffRule(fn *lir.Func, rule PreHandoffRule, sg safepointGraph) error {
	n := fn.NumBlocks()
	switch rule.Mode {
	case PreHandoffWholeFunc:
		reach := lirForwardReach(fn, []int{0}, nil)
		for bi := range n {
			if !reach[bi] {
				continue
			}
			blk := fn.Block(ssa.BlockID(bi))
			if chain := scanBlockRangeSafepoint(fn, bi, 0, blk.NumValues(), sg); len(chain) > 0 {
				return fmt.Errorf(
					"LLGO0180: runtime pre-handoff/boundary function %s transitively reaches GC safepoint: %s",
					fn.Spec.Sym, strings.Join(chain, " -> "),
				)
			}
		}
		return nil

	case PreHandoffBeforeBarrier:
		firstBarrier := findFirstMatchingInstr(fn, func(v *lir.Value) bool {
			return (rule.BarrierIndirect && v.Op == lir.OpCallIndirect) ||
				(v.Op == lir.OpCall && slices.Contains(rule.BarrierCallees, v.AuxSym))
		})
		// Check EVERY block forward-reachable from Block 0 without crossing a
		// handoff barrier (including non-barrier early-return paths; cold
		// noreturn panic calls are filtered by isNoReturnTrapCallSym).
		fwd := lirForwardReach(fn, []int{0}, firstBarrier)
		foundBarrier := false
		for bi := range n {
			if !fwd[bi] {
				continue
			}
			limit := fn.Block(ssa.BlockID(bi)).NumValues()
			if firstBarrier[bi] >= 0 {
				foundBarrier = true
				limit = firstBarrier[bi]
			}
			if chain := scanBlockRangeSafepoint(fn, bi, 0, limit, sg); len(chain) > 0 {
				return fmt.Errorf(
					"LLGO0180: runtime pre-handoff function %s reaches GC safepoint before handoff barrier: %s",
					fn.Spec.Sym, strings.Join(chain, " -> "),
				)
			}
		}
		if !foundBarrier {
			return fmt.Errorf("LLGO0180: runtime pre-handoff function %s missing expected handoff barrier", fn.Spec.Sym)
		}
		return nil

	case PreHandoffBetweenWindow:
		reach := lirForwardReach(fn, []int{0}, nil)
		openEnd := rule.WindowEndCallee == ""
		var firstEnd []int
		if !openEnd {
			firstEnd = findFirstMatchingInstr(fn, func(v *lir.Value) bool {
				return v.Op == lir.OpCall && v.AuxSym == rule.WindowEndCallee
			})
		}
		startTail := make([]int, n)
		for bi := range n {
			startTail[bi] = -1
		}
		var startSuccs []int
		foundStart, foundSameBlkEnd := false, false
		for bi := range n {
			if !reach[bi] {
				continue
			}
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op != lir.OpCall || v.AuxSym != rule.WindowStartCallee {
					continue
				}
				foundStart = true
				if !openEnd {
					sameBlkEnd := -1
					for j := vi + 1; j < blk.NumValues(); j++ {
						w := blk.Value(j)
						if w.Op == lir.OpCall && w.AuxSym == rule.WindowEndCallee {
							sameBlkEnd = j
							break
						}
					}
					if sameBlkEnd >= 0 {
						foundSameBlkEnd = true
						if chain := scanBlockRangeSafepoint(fn, bi, vi+1, sameBlkEnd, sg); len(chain) > 0 {
							return fmt.Errorf(
								"LLGO0180: runtime pre-handoff/boundary function %s reaches GC safepoint inside %s..%s window: %s",
								fn.Spec.Sym, rule.WindowStartCallee, rule.WindowEndCallee, strings.Join(chain, " -> "),
							)
						}
						continue
					}
				}
				if startTail[bi] < 0 {
					startTail[bi] = vi + 1
				}
				for si := range blk.NumSuccs() {
					startSuccs = append(startSuccs, int(blk.Succ(si)))
				}
			}
		}
		if !foundStart {
			return fmt.Errorf("LLGO0180: runtime pre-handoff/boundary function %s missing expected window start %s", fn.Spec.Sym, rule.WindowStartCallee)
		}
		if openEnd {
			for bi := range n {
				if startTail[bi] >= 0 {
					blk := fn.Block(ssa.BlockID(bi))
					if chain := scanBlockRangeSafepoint(fn, bi, startTail[bi], blk.NumValues(), sg); len(chain) > 0 {
						return fmt.Errorf(
							"LLGO0180: runtime pre-handoff/boundary function %s reaches GC safepoint after %s: %s",
							fn.Spec.Sym, rule.WindowStartCallee, strings.Join(chain, " -> "),
						)
					}
				}
			}
			fwd := lirForwardReach(fn, startSuccs, nil)
			for bi := range n {
				if !fwd[bi] {
					continue
				}
				blk := fn.Block(ssa.BlockID(bi))
				if chain := scanBlockRangeSafepoint(fn, bi, 0, blk.NumValues(), sg); len(chain) > 0 {
					return fmt.Errorf(
						"LLGO0180: runtime pre-handoff/boundary function %s reaches GC safepoint after %s: %s",
						fn.Spec.Sym, rule.WindowStartCallee, strings.Join(chain, " -> "),
					)
				}
			}
			return nil
		}
		fwd := lirForwardReach(fn, startSuccs, firstEnd)
		bwd, foundCrossEnd := lirBackwardFromEnds(fn, fwd, firstEnd)
		if !foundSameBlkEnd && !foundCrossEnd {
			return fmt.Errorf("LLGO0180: runtime pre-handoff/boundary function %s missing expected window end %s", fn.Spec.Sym, rule.WindowEndCallee)
		}
		for bi := range n {
			blk := fn.Block(ssa.BlockID(bi))
			if startTail[bi] >= 0 {
				for si := range blk.NumSuccs() {
					succ := int(blk.Succ(si))
					if succ >= 0 && succ < n && (bwd[succ] || (fwd[succ] && firstEnd[succ] >= 0)) {
						if chain := scanBlockRangeSafepoint(fn, bi, startTail[bi], blk.NumValues(), sg); len(chain) > 0 {
							return fmt.Errorf(
								"LLGO0180: runtime pre-handoff/boundary function %s reaches GC safepoint inside %s..%s window: %s",
								fn.Spec.Sym, rule.WindowStartCallee, rule.WindowEndCallee, strings.Join(chain, " -> "),
							)
						}
						break
					}
				}
			}
			limit := 0
			if fwd[bi] && firstEnd[bi] >= 0 {
				limit = firstEnd[bi]
			} else if bwd[bi] {
				limit = blk.NumValues()
			} else {
				continue
			}
			if chain := scanBlockRangeSafepoint(fn, bi, 0, limit, sg); len(chain) > 0 {
				return fmt.Errorf(
					"LLGO0180: runtime pre-handoff/boundary function %s reaches GC safepoint inside %s..%s window: %s",
					fn.Spec.Sym, rule.WindowStartCallee, rule.WindowEndCallee, strings.Join(chain, " -> "),
				)
			}
		}
		return nil
	}
	return nil
}
