package goir

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// MaxUnpolledSmallLoopTrips caps total iterations of a statically bounded loop
// whose cooperative preemption poll can be safely elided.
const MaxUnpolledSmallLoopTrips int64 = 1024

// FindIrreducibleCycleEntries returns all block IDs in fn that are targets of
// DFS back-edges whose target does not dominate the source (irreducible loops).
func FindIrreducibleCycleEntries(fn Func, dt *ssa.DomTree) map[ssa.BlockID]bool {
	n := fn.NumBlocks()
	if n == 0 {
		return nil
	}
	state := make([]uint8, n)
	type frame struct {
		b    ssa.BlockID
		succ int
	}
	var irred map[ssa.BlockID]bool
	stack := make([]frame, 0, min(n, 32))
	state[0] = 1
	stack = append(stack, frame{b: 0})
	for len(stack) > 0 {
		tos := len(stack) - 1
		b := stack[tos].b
		blk := fn.Block(b)
		if idx := stack[tos].succ; idx < blk.NumSuccs() {
			stack[tos].succ++
			next := blk.Succ(idx)
			switch state[next] {
			case 0:
				state[next] = 1
				stack = append(stack, frame{b: next})
			case 1:
				if !dt.Dominates(next, b) {
					if irred == nil {
						irred = make(map[ssa.BlockID]bool)
					}
					irred[next] = true
				}
			}
		} else {
			state[b] = 2
			stack = stack[:tos]
		}
	}
	return irred
}

// FindSmallBoundedLoops returns the set of natural loops in fn whose preemption
// poll may be safely elided because their total iteration work (including all
// nested child loops) is statically proven <= MaxUnpolledSmallLoopTrips.
// Top-level loops additionally require no blocking concurrency ops, runtime.GC,
// spinning atomic.Value writes, dynamic/foreign calls, or direct self-recursion.
func FindSmallBoundedLoops(fn Func, loops []*ssa.Loop, irred map[ssa.BlockID]bool) map[*ssa.Loop]bool {
	if len(loops) == 0 || !fn.Valid() || fn.rec.pkg == nil {
		return nil
	}
	pkg := fn.rec.pkg
	children := make(map[*ssa.Loop][]*ssa.Loop, len(loops))
	for _, L := range loops {
		if L.Parent != nil {
			children[L.Parent] = append(children[L.Parent], L)
		}
	}

	order := slices.Clone(loops)
	slices.SortFunc(order, func(a, b *ssa.Loop) int {
		if a.Depth != b.Depth {
			return b.Depth - a.Depth
		}
		return int(a.Header) - int(b.Header)
	})

	ivRanges := make(map[ssa.ValueID]loopIVRange)
	for i := len(order) - 1; i >= 0; i-- {
		L := order[i]
		if iv, lo, hi, _, ok := analyzeCountedLoop(pkg, fn, L, ivRanges); ok {
			ivRanges[iv] = loopIVRange{lo: lo, hi: hi}
		}
	}

	totalWork := make(map[*ssa.Loop]int64, len(loops))
	skip := make(map[*ssa.Loop]bool)
	for _, L := range order {
		if irred[L.Header] {
			continue
		}
		_, _, _, trips, ok := analyzeCountedLoop(pkg, fn, L, ivRanges)
		if !ok || trips <= 0 || trips > MaxUnpolledSmallLoopTrips {
			continue
		}
		var childSum int64
		allChildrenBounded := true
		for _, ch := range children[L] {
			w := totalWork[ch]
			if w <= 0 || w > MaxUnpolledSmallLoopTrips {
				allChildrenBounded = false
				break
			}
			childSum += w
			if childSum > MaxUnpolledSmallLoopTrips {
				allChildrenBounded = false
				break
			}
		}
		if !allChildrenBounded {
			continue
		}
		perIter := max(int64(1), childSum)
		if trips > MaxUnpolledSmallLoopTrips/perIter {
			continue
		}
		if L.Parent == nil && !topLevelSmallLoopSafe(fn, L) {
			continue
		}
		totalWork[L] = trips * perIter
		skip[L] = true
	}
	return skip
}

func topLevelSmallLoopSafe(fn Func, L *ssa.Loop) bool {
	selfSym := fn.Sym()
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case OpChanSend, OpChanRecv, OpChanSelect,
				OpGoSpawn, OpCoroSuspend,
				OpIfaceCall, OpCallIndirect, OpForeignCall:
				return false
			case OpCall:
				sym := v.SymName()
				if sym == "" || sym == selfSym || sym == "runtime.GC" {
					return false
				}
				if IsAtomicCall(sym) && !isSingleStepAtomicCall(sym) {
					return false
				}
			}
		}
	}
	return true
}

// LoopMaySpinOrBlock reports whether loop L may spin-wait on external/concurrent
// state, run indefinitely without exit, or execute a blocking/suspending call,
// requiring coroutine-suspending preemption rather than a non-suspending poll.
func LoopMaySpinOrBlock(
	fn Func,
	dt *ssa.DomTree,
	L *ssa.Loop,
	loops []*ssa.Loop,
	irred map[ssa.BlockID]bool,
	maySuspendCall func(Value) bool,
) bool {
	kind, _, _, _ := classifyLoopSpin(fn, dt, L, loops, irred, maySuspendCall)
	return kind != loopSpinNone
}

func classifyLoopSpin(
	fn Func,
	dt *ssa.DomTree,
	L *ssa.Loop,
	loops []*ssa.Loop,
	irred map[ssa.BlockID]bool,
	maySuspendCall func(Value) bool,
) (kind loopSpinKind, exitDynamic bool, exitDirectCalls []string, exitParamMask uint64) {
	if L == nil || irred[L.Header] || len(L.Exits) == 0 {
		return loopSpinYes, false, nil, 0
	}
	inLoop := make(map[ssa.BlockID]bool, len(L.Blocks))
	for _, bid := range L.Blocks {
		inLoop[bid] = true
	}
	hasAtomics := false
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case OpChanSend, OpChanRecv, OpChanSelect:
				if !v.HasFlag(FlagNonBlock) {
					return loopSpinYes, false, nil, 0
				}
			case OpGoSpawn, OpCoroSuspend:
				return loopSpinYes, false, nil, 0
			case OpAtomic:
				hasAtomics = true
			case OpCall:
				sym := v.SymName()
				if sym == "runtime.GC" {
					return loopSpinYes, false, nil, 0
				}
				if IsAtomicCall(sym) {
					hasAtomics = true
				}
				if maySuspendCall != nil && maySuspendCall(v) {
					return loopSpinYes, false, nil, 0
				}
			case OpIfaceCall, OpCallIndirect, OpForeignCall:
				if maySuspendCall != nil && maySuspendCall(v) {
					return loopSpinYes, false, nil, 0
				}
			}
		}
	}

	isVariant := makeLoopVariantClassifier(fn, L, loops, inLoop)
	casVerified := false
	if hasAtomics {
		maySpin, isCAS := loopAtomicsMaySpin(fn, dt, L, inLoop, isVariant)
		if maySpin {
			return loopSpinYes, false, nil, 0
		}
		casVerified = isCAS
	}
	return classifyLoopExitSpin(fn, L, inLoop, isVariant, hasAtomics, casVerified)
}

// FuncHasStackAllocPressure reports whether marking fn MaySuspend=true would
// force stack-allocated objects in fn or its callers onto the heap (either via
// local stack-eligible allocation sites or pointer-bearing no-escape parameters).
func FuncHasStackAllocPressure(fn Func, esc LocalEscape) bool {
	if !fn.Valid() || !fn.IsDefined() {
		return false
	}
	noEscMask := esc.NoEscapeParamMask
	if len(esc.CallEdges) > 0 {
		noEscMask |= esc.BaseNoEscapeMask
	}
	if noEscMask != 0 {
		sig := fn.Sig()
		n := min(sig.NumParams(), 64)
		for i := range n {
			if noEscMask&(1<<uint(i)) != 0 && sig.Param(i).HasAnyPointer() {
				return true
			}
		}
	}
	if esc.EnvFieldNoEscapeMask != 0 && funcHasPointerEnvField(fn, esc.EnvFieldNoEscapeMask) {
		return true
	}
	if !fn.HasFeature(FeatHasAllocSite) {
		return false
	}
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case OpAlloc, OpHeapAlloc, OpSliceMake, OpMapMake, OpMakeIface:
				return true
			case OpMakeClosure:
				if !IsZeroAllocClosure(v) {
					return true
				}
			case OpConvert:
				if isStringBytesConvert(v) {
					return true
				}
			}
		}
	}
	return false
}

func funcHasPointerEnvField(fn Func, noEscMask uint64) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() != OpClosureEnv {
				continue
			}
			envT := v.Type()
			if !envT.Valid() || envT.Kind() != TypePointer || envT.Elem().Kind() != TypeStruct {
				continue
			}
			st := envT.Elem()
			n := min(st.NumFields(), 64)
			for fi := range n {
				if noEscMask&(1<<uint(fi)) != 0 && st.FieldType(fi).HasAnyPointer() {
					return true
				}
			}
		}
	}
	return false
}

func isStringBytesConvert(v Value) bool {
	if v.NumArgs() < 1 {
		return false
	}
	srcT := v.Arg(0).Type()
	dstT := v.Type()
	if IsTupleWithTrailingMem(dstT) {
		dstT = dstT.TupleElem(0)
	}
	if !srcT.Valid() || !dstT.Valid() {
		return false
	}
	if srcT.Kind() == TypeString && dstT.Kind() == TypeSlice && dstT.Elem().Kind() == TypeUint8 {
		return true
	}
	return srcT.Kind() == TypeSlice && srcT.Elem().Kind() == TypeUint8 && dstT.Kind() == TypeString
}

// FuncLoopsNoSuspend reports whether every reachable loop in fn can be handled
// without coroutine suspension (either constant-unreachable, elided as small
// statically bounded, or polled via non-suspending FlagNonBlock STW+step polls
// because no loop may spin-wait or block).
func FuncLoopsNoSuspend(fn Func, _ LocalEscape, maySuspendCall func(Value) bool) bool {
	noSusp, _, _, _, _ := AnalyzeFuncLoops(fn, maySuspendCall)
	return noSusp
}

// AnalyzeFuncLoops classifies all reachable loops in fn for summary
// extraction and preempt poll selection:
//   - noSuspend: every non-elided reachable loop is unconditionally non-spinning.
//   - noSuspendIfNoAtomicCall: every non-elided loop is non-spinning provided
//     no exit-controlling call transitively executes an atomic operation.
//   - exitDynamic: under noSuspendIfNoAtomicCall, at least one exit depends on
//     an interface/indirect/foreign call.
//   - exitDirectCalls: sorted direct call symbols controlling loop exits under
//     noSuspendIfNoAtomicCall.
//   - exitParamMask: bit k set when a loop exit invokes OpParam(k).
func AnalyzeFuncLoops(fn Func, maySuspendCall func(Value) bool) (
	noSuspend bool,
	noSuspendIfNoAtomicCall bool,
	exitDynamic bool,
	exitDirectCalls []string,
	exitParamMask uint64,
) {
	if !fn.Valid() || !fn.IsDefined() || !fn.HasLoops() {
		return true, false, false, nil, 0
	}
	dt := fn.DomTree()
	constReach := ConstReachableBlocks(fn)
	irred := FindIrreducibleCycleEntries(fn, dt)
	for h := range irred {
		if h != 0 && constReach[h] {
			return false, false, false, nil, 0
		}
	}
	loops := fn.Loops()
	skip := FindSmallBoundedLoops(fn, loops, irred)
	needsAtomicCheck := false
	var callSet map[string]struct{}
	for _, L := range loops {
		if L.Header == 0 || !constReach[L.Header] || skip[L] {
			continue
		}
		kind, dyn, calls, pMask := classifyLoopSpin(fn, dt, L, loops, irred, maySuspendCall)
		switch kind {
		case loopSpinYes:
			return false, false, false, nil, 0
		case loopSpinNeedsNoAtomicCall:
			needsAtomicCheck = true
			if dyn {
				exitDynamic = true
			}
			exitParamMask |= pMask
			for _, c := range calls {
				if callSet == nil {
					callSet = make(map[string]struct{})
				}
				callSet[c] = struct{}{}
			}
		}
	}
	if !needsAtomicCheck {
		return true, false, false, nil, 0
	}
	if len(callSet) > 0 {
		exitDirectCalls = make([]string, 0, len(callSet))
		for c := range callSet {
			exitDirectCalls = append(exitDirectCalls, c)
		}
		slices.Sort(exitDirectCalls)
	}
	return false, true, exitDynamic, exitDirectCalls, exitParamMask
}
