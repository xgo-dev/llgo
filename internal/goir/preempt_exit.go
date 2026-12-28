package goir

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func makeLoopVariantClassifier(fn Func, L *ssa.Loop, loops []*ssa.Loop, inLoop map[ssa.BlockID]bool) func(ssa.ValueID) bool {
	loopHeaders := make(map[ssa.BlockID]bool, 4)
	loopHeaders[L.Header] = true
	for _, other := range loops {
		if other != L && inLoop[other.Header] {
			loopHeaders[other.Header] = true
		}
	}
	varState := make(map[ssa.ValueID]uint8) // 1=visiting/false, 2=variant, 3=invariant
	var isVariant func(id ssa.ValueID) bool
	isVariant = func(id ssa.ValueID) bool {
		if id == ssa.NoValue {
			return false
		}
		if st := varState[id]; st != 0 {
			return st == 2
		}
		v := fn.Value(id)
		if !inLoop[v.BlockID()] {
			varState[id] = 3
			return false
		}
		switch v.Op() {
		case OpMapIterNext:
			varState[id] = 2
			return true
		case OpPhi:
			if loopHeaders[v.BlockID()] {
				varState[id] = 2
				return true
			}
		}
		varState[id] = 1
		for ai := range v.NumArgs() {
			arg := v.Arg(ai)
			if arg.IsMemory() {
				continue
			}
			if isVariant(arg.ID()) {
				varState[id] = 2
				return true
			}
		}
		varState[id] = 3
		return false
	}
	return isVariant
}

func loopMutatesMemory(fn Func, L *ssa.Loop) bool {
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			switch b.Value(vi).Op() {
			case OpStore, OpMemCopy, OpMemZero, OpSliceCopy,
				OpSliceAppend, OpMapAssign, OpMapDelete, OpMapClear:
				return true
			}
		}
	}
	return false
}

func collectLoopBodyCalls(fn Func, L *ssa.Loop) (calls []string, hasDynamic bool, paramMask uint64) {
	var set map[string]struct{}
	addDirect := func(sym string) {
		if !IsAtomicOrSyncCall(sym) {
			if set == nil {
				set = make(map[string]struct{})
			}
			set[sym] = struct{}{}
		}
	}
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case OpCall:
				sym := v.SymName()
				if sym == "" {
					hasDynamic = true
				} else {
					addDirect(sym)
				}
			case OpCallIndirect:
				if v.NumArgs() > 0 {
					sym, isP, pIdx, isNil := resolveLocalFuncVal(v.Arg(0))
					switch {
					case sym != "":
						addDirect(sym)
					case isNil:
						// Literal nil call panics without spinning.
					case isP:
						paramMask |= 1 << uint(pIdx)
					default:
						hasDynamic = true
					}
				} else {
					hasDynamic = true
				}
			case OpIfaceCall, OpForeignCall:
				hasDynamic = true
			}
		}
	}
	if len(set) > 0 {
		calls = make([]string, 0, len(set))
		for c := range set {
			calls = append(calls, c)
		}
		slices.Sort(calls)
	}
	return calls, hasDynamic, paramMask
}

func classifyLoopExitSpin(
	fn Func,
	L *ssa.Loop,
	inLoop map[ssa.BlockID]bool,
	isVariant func(ssa.ValueID) bool,
	atomicsVerified bool,
	casOrLockRetryVerified bool,
) (loopSpinKind, bool, []string, uint64) {
	coldBlks := ColdPanicBlocks(fn, ConstReachableBlocks(fn))
	hasNormalExit := false
	hasVariantNormalExit := false
	headerExitCtrl := ssa.NoValue
	var exitCtrls []ssa.ValueID
	for _, ebID := range L.Exits {
		eb := fn.Block(ebID)
		exitsNormally := false
		for si := range eb.NumSuccs() {
			s := eb.Succ(si)
			if !inLoop[s] && !coldBlks[s] {
				exitsNormally = true
				break
			}
		}
		if !exitsNormally {
			continue
		}
		hasNormalExit = true
		if (eb.Kind() != BlockIf && eb.Kind() != BlockSwitch) || eb.NumControls() == 0 {
			continue
		}
		ctrl := eb.Control(0)
		if isVariant(ctrl) {
			hasVariantNormalExit = true
		} else {
			exitCtrls = append(exitCtrls, ctrl)
			if ebID == L.Header {
				headerExitCtrl = ctrl
			}
		}
	}
	if !hasNormalExit {
		return loopSpinYes, false, nil, 0
	}
	if hasVariantNormalExit {
		return loopSpinNone, false, nil, 0
	}
	// When L.Header itself is a normal loop-controlling exit (e.g.
	// `for len(d.buf) > 0`, `for !raw.Empty()`, `for !iter.done()`,
	// `for !isDone(stop)`), inspect the header exit condition directly so
	// unrelated error-return exits inside the body do not mask or override it.
	if headerExitCtrl != ssa.NoValue {
		exitCtrls = []ssa.ValueID{headerExitCtrl}
	}

	exitHasLoad := false
	exitHasAtomic := false
	exitDynamic := false
	var exitParamMask uint64
	var directSet map[string]struct{}
	addDirect := func(sym string) {
		if directSet == nil {
			directSet = make(map[string]struct{})
		}
		directSet[sym] = struct{}{}
	}
	seen := make(map[ssa.ValueID]bool, 16)
	stack := append([]ssa.ValueID(nil), exitCtrls...)
	for len(stack) > 0 {
		curID := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if curID == ssa.NoValue || seen[curID] {
			continue
		}
		seen[curID] = true
		v := fn.Value(curID)
		if !inLoop[v.BlockID()] {
			continue
		}
		switch v.Op() {
		case OpLoad:
			exitHasLoad = true
		case OpAtomic:
			exitHasAtomic = true
		case OpCall:
			sym := v.SymName()
			if IsAtomicOrSyncCall(sym) {
				if !atomicsVerified || (!isAtomicLoadCall(sym) && !isAtomicCASCall(sym)) {
					exitHasAtomic = true
				}
			} else if sym != "" {
				addDirect(sym)
			} else {
				exitDynamic = true
			}
		case OpCallIndirect:
			if v.NumArgs() > 0 {
				sym, isP, pIdx, isNil := resolveLocalFuncVal(v.Arg(0))
				switch {
				case sym != "":
					if IsAtomicOrSyncCall(sym) {
						exitHasAtomic = true
					} else {
						addDirect(sym)
					}
				case isNil:
					// Literal nil call panics without spinning.
				case isP:
					exitParamMask |= 1 << uint(pIdx)
				default:
					exitDynamic = true
				}
			} else {
				exitDynamic = true
			}
		case OpIfaceCall, OpForeignCall:
			exitDynamic = true
		}
		for ai := range v.NumArgs() {
			arg := v.Arg(ai)
			if !arg.IsMemory() {
				stack = append(stack, arg.ID())
			}
		}
	}
	if exitHasAtomic {
		return loopSpinYes, false, nil, 0
	}
	if exitDynamic || len(directSet) > 0 || exitParamMask != 0 {
		var calls []string
		if len(directSet) > 0 {
			calls = make([]string, 0, len(directSet))
			for c := range directSet {
				calls = append(calls, c)
			}
			slices.Sort(calls)
		}
		return loopSpinNeedsNoAtomicCall, exitDynamic, calls, exitParamMask
	}
	if exitHasLoad && !casOrLockRetryVerified && !loopMutatesMemory(fn, L) {
		bodyCalls, bodyDyn, bodyParamMask := collectLoopBodyCalls(fn, L)
		if len(bodyCalls) == 0 && !bodyDyn && bodyParamMask == 0 {
			// Pure read-only load loop with zero local writes and zero calls
			// (e.g. `for *flag == 0 {}`): treat as concurrent spin-wait.
			return loopSpinYes, false, nil, 0
		}
		// Loop mutates memory only through body call(s) (e.g. `for j[0] > byte(i) { H.Read(j) }`
		// or `for bv.n < target { bv.append(0) }`): safe iff no body call is atomic.
		return loopSpinNeedsNoAtomicCall, bodyDyn, bodyCalls, bodyParamMask
	}
	return loopSpinNone, false, nil, 0
}
