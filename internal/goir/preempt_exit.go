package goir

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func localAllocBase(v Value) ssa.ValueID {
	for v.Valid() {
		switch v.Op() {
		case OpAlloc, OpHeapAlloc, OpSliceMake:
			return v.ID()
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				v = v.Arg(0)
				continue
			}
		case OpFieldAddr, OpIndexAddr, OpPtrAdd, OpConvert, OpSliceSub, OpSlicePtr:
			if v.NumArgs() >= 1 {
				v = v.Arg(0)
				continue
			}
		}
		return ssa.NoValue
	}
	return ssa.NoValue
}

func makeLoopVariantClassifier(fn Func, L *ssa.Loop, loops []*ssa.Loop, inLoop map[ssa.BlockID]bool) func(ssa.ValueID) bool {
	loopHeaders := make(map[ssa.BlockID]bool, 4)
	loopHeaders[L.Header] = true
	for _, other := range loops {
		if other != L && inLoop[other.Header] {
			loopHeaders[other.Header] = true
		}
	}

	// Track local OpAlloc/OpHeapAlloc slots written from a loop-variant value
	// inside L (e.g. variadic `fmt.Sprintf("%s*%d", key, n)` boxing induction
	// variable n through a temp alloc + []any slice alloc).
	variantAllocs := make(map[ssa.ValueID]bool)
	var varState map[ssa.ValueID]uint8 // 1=visiting/false, 2=variant, 3=invariant
	var isVariant func(id ssa.ValueID) bool
	isVariant = func(id ssa.ValueID) bool {
		if id == ssa.NoValue {
			return false
		}
		if variantAllocs[id] {
			return true
		}
		if st := varState[id]; st != 0 {
			return st == 2
		}
		v := fn.Value(id)
		if !inLoop[v.BlockID()] {
			if base := localAllocBase(v); base != ssa.NoValue && variantAllocs[base] {
				varState[id] = 2
				return true
			}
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

	// Propagate variant writes to local allocs inside L to a small fixed point
	// (handles multi-hop boxing like temp alloc -> convT -> []any slice alloc).
	for range 4 {
		varState = make(map[ssa.ValueID]uint8)
		changed := false
		for _, bid := range L.Blocks {
			b := fn.Block(bid)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op() {
				case OpStore, OpMemCopy:
					if v.NumArgs() >= 2 {
						dstBase := localAllocBase(v.Arg(0))
						if dstBase != ssa.NoValue && !variantAllocs[dstBase] && isVariant(v.ArgID(1)) {
							variantAllocs[dstBase] = true
							changed = true
						}
					}
				}
			}
		}
		if !changed {
			break
		}
	}
	varState = make(map[ssa.ValueID]uint8)
	return isVariant
}

// collectLoopStoreAddrs collects every address written directly inside L via
// OpStore, OpMemCopy, or OpMemZero so we can prove whether an exit load reads
// an address actually mutated by L (rather than an unrelated store like `*spins++`).
func collectLoopStoreAddrs(fn Func, L *ssa.Loop) []Value {
	var addrs []Value
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case OpStore, OpMemCopy, OpMemZero:
				if v.NumArgs() >= 1 {
					addrs = append(addrs, v.Arg(0))
				}
			}
		}
	}
	return addrs
}

// addrMutatedByStore reports whether loadAddr matches a direct store address in
// storeAddrs (either exact sameAddrVal, or loadAddr is a sub-field/element of
// a whole-struct/slice OpStore/OpMemCopy/OpMemZero base address).
func addrMutatedByStore(loadAddr Value, storeAddrs []Value) bool {
	if len(storeAddrs) == 0 {
		return false
	}
	for _, sa := range storeAddrs {
		if sameAddrVal(loadAddr, sa) {
			return true
		}
		// Loading a field (e.g. `p.buf.len`) when `p.buf` or `p` is stored as a whole.
		cur := unwrapAddr(loadAddr)
		for cur.Valid() && (cur.Op() == OpFieldAddr || cur.Op() == OpIndexAddr || cur.Op() == OpPtrAdd) && cur.NumArgs() >= 1 {
			cur = unwrapAddr(cur.Arg(0))
			if sameAddrVal(cur, sa) {
				return true
			}
		}
	}
	return false
}

// addrDerivedFromArg reports whether loadAddr (or any containing pointer/slice/struct
// base of loadAddr) matches arg passed to a body call (e.g. `b.consume(1)` mutating
// `b.data`, or `H.Read(j)` mutating `j[0]`). Unrelated calls like `bump(spins)`
// do NOT match `flag` and therefore cannot clear spin status.
func addrDerivedFromArg(loadAddr Value, arg Value) bool {
	arg = unwrapAddr(arg)
	if !arg.Valid() {
		return false
	}
	// Peel OpSlice/OpSliceDataPtr/OpConvert/OpMakeIface on arg too (e.g.
	// `heap.Pop(&ready)` passing `&ready` boxed into container/heap.Interface).
	for arg.Valid() {
		if arg.Op() == OpSelectN && !arg.IsMemory() && arg.AuxInt() == 0 && arg.NumArgs() == 1 && arg.Arg(0).Op() == OpMakeIface {
			arg = unwrapAddr(arg.Arg(0))
			continue
		}
		if (arg.Op() == OpSliceSub || arg.Op() == OpSlicePtr || arg.Op() == OpConvert || arg.Op() == OpMakeIface) && arg.NumArgs() >= 1 {
			if sameAddrVal(loadAddr, arg) {
				return true
			}
			arg = unwrapAddr(arg.Arg(0))
			continue
		}
		break
	}
	cur := unwrapAddr(loadAddr)
	for cur.Valid() {
		if sameAddrVal(cur, arg) {
			return true
		}
		switch cur.Op() {
		case OpFieldAddr, OpIndexAddr, OpPtrAdd, OpSlicePtr, OpSliceSub, OpLoad:
			if cur.NumArgs() >= 1 {
				cur = unwrapAddr(cur.Arg(0))
				continue
			}
		}
		break
	}
	return false
}

func collectLoopBodyCallsTouching(fn Func, L *ssa.Loop, exitLoads []Value) (calls []string, hasDynamic bool, paramMask uint64) {
	if len(exitLoads) == 0 {
		return nil, false, 0
	}
	touchesExitLoad := func(v Value, startArg int) bool {
		for ai := startArg; ai < v.NumArgs(); ai++ {
			arg := v.Arg(ai)
			if arg.IsMemory() {
				continue
			}
			for _, la := range exitLoads {
				if addrDerivedFromArg(la, arg) {
					return true
				}
			}
		}
		return false
	}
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
				if !touchesExitLoad(v, 0) {
					continue
				}
				sym := v.SymName()
				if sym == "" {
					hasDynamic = true
				} else {
					addDirect(sym)
				}
			case OpCallIndirect:
				if v.NumArgs() > 0 && touchesExitLoad(v, 1) {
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
				}
			case OpIfaceCall, OpForeignCall:
				if touchesExitLoad(v, 0) {
					hasDynamic = true
				}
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

// exitSliceInfo analyzes one exit control value's backward data slice within L.
type exitSliceInfo struct {
	loads     []Value
	hasAtomic bool
	hasDyn    bool
	paramMask uint64
	directs   []string
}

func inspectExitCtrl(fn Func, ctrl ssa.ValueID, inLoop map[ssa.BlockID]bool, atomicsVerified bool) exitSliceInfo {
	var info exitSliceInfo
	var directSet map[string]struct{}
	addDirect := func(sym string) {
		if directSet == nil {
			directSet = make(map[string]struct{})
		}
		directSet[sym] = struct{}{}
	}
	seen := make(map[ssa.ValueID]bool, 16)
	stack := []ssa.ValueID{ctrl}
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
			if v.NumArgs() >= 1 {
				info.loads = append(info.loads, v.Arg(0))
			}
		case OpAtomic:
			info.hasAtomic = true
		case OpCall:
			sym := v.SymName()
			if IsAtomicOrSyncCall(sym) {
				if !atomicsVerified || (!isAtomicLoadCall(sym) && !isAtomicCASCall(sym)) {
					info.hasAtomic = true
				}
			} else if sym != "" {
				addDirect(sym)
			} else {
				info.hasDyn = true
			}
		case OpCallIndirect:
			if v.NumArgs() > 0 {
				sym, isP, pIdx, isNil := resolveLocalFuncVal(v.Arg(0))
				switch {
				case sym != "":
					if IsAtomicOrSyncCall(sym) {
						info.hasAtomic = true
					} else {
						addDirect(sym)
					}
				case isNil:
					// Literal nil call panics without spinning.
				case isP:
					info.paramMask |= 1 << uint(pIdx)
				default:
					info.hasDyn = true
				}
			} else {
				info.hasDyn = true
			}
		case OpIfaceCall, OpForeignCall:
			info.hasDyn = true
		}
		for ai := range v.NumArgs() {
			arg := v.Arg(ai)
			if !arg.IsMemory() {
				stack = append(stack, arg.ID())
			}
		}
	}
	if len(directSet) > 0 {
		info.directs = make([]string, 0, len(directSet))
		for c := range directSet {
			info.directs = append(info.directs, c)
		}
		slices.Sort(info.directs)
	}
	return info
}

func classifyLoopExitSpin(
	fn Func,
	L *ssa.Loop,
	inLoop map[ssa.BlockID]bool,
	isVariant func(ssa.ValueID) bool,
	atomicsVerified bool,
	casVerified bool,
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

	storeAddrs := collectLoopStoreAddrs(fn, L)

	// Check whether any individual normal exit is a pure self-mutating progress
	// exit (zero calls, zero atomics, reading an exact address that L directly
	// stores to, e.g. `s.index` in deflateLazy or `p.buf` in a parser loop even
	// when another exit is an early error-return call).
	if !atomicsVerified && len(storeAddrs) > 0 {
		for _, ctrl := range exitCtrls {
			si := inspectExitCtrl(fn, ctrl, inLoop, false)
			if si.hasAtomic || si.hasDyn || si.paramMask != 0 || len(si.directs) > 0 {
				continue
			}
			for _, la := range si.loads {
				if addrMutatedByStore(la, storeAddrs) {
					return loopSpinNone, false, nil, 0
				}
			}
		}
	}

	// When L.Header itself is a normal loop-controlling exit (e.g.
	// `for len(d.buf) > 0`, `for !raw.Empty()`, `for !iter.done()`,
	// `for !isDone(stop)`), inspect the header exit condition directly so
	// unrelated error-return exits inside the body do not mask or override it.
	if headerExitCtrl != ssa.NoValue {
		exitCtrls = []ssa.ValueID{headerExitCtrl}
	}

	var allLoads []Value
	exitHasAtomic := false
	exitDynamic := false
	var exitParamMask uint64
	var directSet map[string]struct{}
	for _, ctrl := range exitCtrls {
		si := inspectExitCtrl(fn, ctrl, inLoop, atomicsVerified)
		allLoads = append(allLoads, si.loads...)
		if si.hasAtomic {
			exitHasAtomic = true
		}
		if si.hasDyn {
			exitDynamic = true
		}
		exitParamMask |= si.paramMask
		for _, c := range si.directs {
			if directSet == nil {
				directSet = make(map[string]struct{})
			}
			directSet[c] = struct{}{}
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
	if len(allLoads) > 0 && !casVerified {
		// Check whether L directly stores to an exit-loaded address (e.g.
		// `for len(p.buf) > 0 { p.buf = p.buf[1:] }`). Unrelated stores such as
		// `for *flag == 0 { *spins++ }` do NOT match and fall through.
		for _, la := range allLoads {
			if addrMutatedByStore(la, storeAddrs) {
				return loopSpinNone, false, nil, 0
			}
		}
		// Check whether a body call takes a pointer/slice/struct containing an
		// exit-loaded address (e.g. `for len(b.data) > 0 { b.consume(1) }` or
		// `for j[0] > byte(i) { H.Read(j) }`). Unrelated calls like
		// `for *flag == 0 { bump(spins) }` do NOT match and stay loopSpinYes.
		bodyCalls, bodyDyn, bodyParamMask := collectLoopBodyCallsTouching(fn, L, allLoads)
		if len(bodyCalls) == 0 && !bodyDyn && bodyParamMask == 0 {
			return loopSpinYes, false, nil, 0
		}
		return loopSpinNeedsNoAtomicCall, bodyDyn, bodyCalls, bodyParamMask
	}
	return loopSpinNone, false, nil, 0
}
