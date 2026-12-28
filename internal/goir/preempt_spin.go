package goir

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/ssa"
)

// IsAtomicCall reports whether sym is a sync/atomic or internal/runtime/atomic
// function or method symbol.
func IsAtomicCall(sym string) bool {
	return strings.HasPrefix(sym, "sync/atomic.") ||
		strings.HasPrefix(sym, "internal/runtime/atomic.") ||
		strings.HasPrefix(sym, "(*sync/atomic.") ||
		strings.HasPrefix(sym, "(*internal/runtime/atomic.")
}

// isSingleStepAtomicCall reports whether sym is a single-instruction atomic
// helper that contains no internal spin loop (excluding atomic.Value.{Store,
// Swap,CompareAndSwap}, which spin while another writer initializes typ).
func isSingleStepAtomicCall(sym string) bool {
	if !IsAtomicCall(sym) {
		return false
	}
	if strings.HasPrefix(sym, "(*sync/atomic.Value).") {
		return sym == "(*sync/atomic.Value).Load"
	}
	return true
}

func atomicCallBaseName(sym string) string {
	if !IsAtomicCall(sym) {
		return ""
	}
	if idx := strings.LastIndex(sym, ")."); idx >= 0 {
		return sym[idx+2:]
	}
	if idx := strings.LastIndexByte(sym, '.'); idx >= 0 {
		return sym[idx+1:]
	}
	return ""
}

func isAtomicLoadCall(sym string) bool {
	return strings.HasPrefix(atomicCallBaseName(sym), "Load")
}

func isAtomicCASCall(sym string) bool {
	if strings.HasPrefix(sym, "(*sync/atomic.Value).") {
		return false
	}
	name := atomicCallBaseName(sym)
	return strings.HasPrefix(name, "CompareAndSwap") || strings.HasPrefix(name, "Cas")
}

// IsAtomicOrSyncCall reports whether sym is an atomic or synchronization helper
// whose presence inside a loop indicates potential cross-goroutine spin-waiting.
func IsAtomicOrSyncCall(sym string) bool {
	return sym == "runtime.GC" || IsAtomicCall(sym)
}

type loopSpinKind uint8

const (
	loopSpinNone loopSpinKind = iota
	loopSpinNeedsNoAtomicCall
	loopSpinYes
)

func unwrapAddr(v Value) Value {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if v.AuxInt() == 0 && v.NumArgs() == 1 {
				v = v.Arg(0)
				continue
			}
		}
		return v
	}
	return v
}

func sameAddrVal(a, b Value) bool {
	a, b = unwrapAddr(a), unwrapAddr(b)
	if !a.Valid() || !b.Valid() {
		return false
	}
	if a.ID() == b.ID() {
		return true
	}
	if a.Op() != b.Op() {
		return false
	}
	switch a.Op() {
	case OpGlobalAddr:
		return a.AuxSym() == b.AuxSym()
	case OpFieldAddr:
		return a.AuxInt() == b.AuxInt() && a.NumArgs() == 1 && b.NumArgs() == 1 && sameAddrVal(a.Arg(0), b.Arg(0))
	case OpIndexAddr, OpPtrAdd:
		return a.NumArgs() == 2 && b.NumArgs() == 2 && sameAddrVal(a.Arg(0), b.Arg(0)) && a.ArgID(1) == b.ArgID(1)
	}
	return false
}

func unwrapScalarVal(v Value) Value {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				v = v.Arg(0)
				continue
			}
		}
		return v
	}
	return v
}

func isLoadOfSameAddr(v, addr Value, inLoop map[ssa.BlockID]bool) bool {
	v = unwrapScalarVal(v)
	if !v.Valid() || !inLoop[v.BlockID()] {
		return false
	}
	switch v.Op() {
	case OpLoad:
		return v.NumArgs() >= 1 && sameAddrVal(v.Arg(0), addr)
	case OpCall:
		return isAtomicLoadCall(v.SymName()) && v.NumArgs() >= 1 && sameAddrVal(v.Arg(0), addr)
	}
	return false
}

func isConstFalseVal(v Value) bool {
	return v.Valid() && ((v.Op() == OpConstInt && v.AuxInt() == 0) || v.Op() == OpConstZero)
}

// casFailBranch reports whether blk terminates on the boolean result of an
// atomic CAS call inside L, returning the CAS-failed successor block and CAS value.
func casFailBranch(fn Func, blk Block, inLoop map[ssa.BlockID]bool) (failSucc ssa.BlockID, casVal Value, ok bool) {
	if blk.Kind() != BlockIf || blk.NumControls() == 0 {
		return ssa.NoBlock, Value{}, false
	}
	ctrl := fn.Value(blk.Control(0))
	inverted := false
	for ctrl.Valid() {
		switch ctrl.Op() {
		case OpSelectN:
			if !ctrl.IsMemory() && ctrl.AuxInt() == 0 && ctrl.NumArgs() == 1 {
				ctrl = ctrl.Arg(0)
				continue
			}
		case OpNot:
			if ctrl.NumArgs() == 1 {
				inverted = !inverted
				ctrl = ctrl.Arg(0)
				continue
			}
		case OpCmpEQ:
			if ctrl.NumArgs() == 2 {
				if isConstFalseVal(ctrl.Arg(1)) {
					inverted = !inverted
					ctrl = ctrl.Arg(0)
					continue
				}
				if isConstFalseVal(ctrl.Arg(0)) {
					inverted = !inverted
					ctrl = ctrl.Arg(1)
					continue
				}
			}
		case OpCmpNE:
			if ctrl.NumArgs() == 2 {
				if isConstFalseVal(ctrl.Arg(1)) {
					ctrl = ctrl.Arg(0)
					continue
				}
				if isConstFalseVal(ctrl.Arg(0)) {
					ctrl = ctrl.Arg(1)
					continue
				}
			}
		}
		break
	}
	if !ctrl.Valid() || !inLoop[ctrl.BlockID()] || ctrl.Op() != OpCall || !isAtomicCASCall(ctrl.SymName()) {
		return ssa.NoBlock, Value{}, false
	}
	// Normal BlockIf: Succ(0) is true (CAS succeeded), Succ(1) is false (CAS failed).
	failIdx := 1
	if inverted {
		failIdx = 0
	}
	return blk.Succ(failIdx), ctrl, true
}

// loopAtomicsMaySpin reports whether atomic calls inside L may represent a
// spin-wait or spinlock, returning (maySpin, isCASUpdateLoop).
// It proves two structurally sound non-spinning cases:
//  1. All atomics are single-step and either every atomic is a variant-address
//     load (pointer-chasing `p = p.next.Load()`) or L has a variant normal exit
//     and NO conditional branch inside L (exits or internal branches) depends on
//     an invariant-address atomic load or non-load atomic call.
//  2. Pure load-compute-CAS lock-free update loops where every cycle back to
//     L.Header must fail a CAS whose expected old value is freshly loaded from
//     the same address (in-iteration, on the CAS-fail latch, or proven equal
//     to a constant C via a dominating Load(addr)==C check whose !=C branch
//     exits L, covering lazy-init atomic pointers).
func loopAtomicsMaySpin(fn Func, dt *ssa.DomTree, L *ssa.Loop, inLoop map[ssa.BlockID]bool, isVariant func(ssa.ValueID) bool) (maySpin, isCASLoop bool) {
	hasCAS := false
	allSingleStep := true
	allLoadsVariant := true
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case OpAtomic:
				return true, false
			case OpCall:
				sym := v.SymName()
				if !IsAtomicCall(sym) {
					continue
				}
				if !isSingleStepAtomicCall(sym) {
					allSingleStep = false
				}
				if isAtomicLoadCall(sym) {
					if v.NumArgs() < 1 || !isVariant(v.ArgID(0)) {
						allLoadsVariant = false
					}
				} else if isAtomicCASCall(sym) {
					hasCAS = true
					allLoadsVariant = false
				} else {
					allLoadsVariant = false
				}
			}
		}
	}
	if !allSingleStep {
		return true, false
	}
	// Pattern 1a: Read-only variant-address atomic load traversal.
	if !hasCAS && allLoadsVariant {
		return false, false
	}
	// Pattern 1b: Single-step atomics with a variant normal exit where NO
	// conditional branch anywhere inside L (exits OR internal branches such as
	// `if ready.Load() == 0 { continue }` or `if lock.CAS(0,1) { done = true }`)
	// depends on an invariant-address atomic load or non-load atomic call.
	if loopBranchAtomicsAllVariantOrNone(fn, L, inLoop, isVariant) {
		return false, false
	}
	if !hasCAS {
		return true, false
	}
	// Pattern 2: Pure load-compute-CAS (or lazy-init CAS) lock-free update loop.
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op() == OpCall && IsAtomicCall(v.SymName()) && !isAtomicLoadCall(v.SymName()) && !isAtomicCASCall(v.SymName()) {
				return true, false
			}
		}
	}
	type casCut struct {
		failSucc ssa.BlockID
		casVal   Value
	}
	cuts := make(map[ssa.BlockID]casCut)
	for _, bid := range L.Blocks {
		if fs, cv, ok := casFailBranch(fn, fn.Block(bid), inLoop); ok && inLoop[fs] {
			cuts[bid] = casCut{failSucc: fs, casVal: cv}
		}
	}
	if len(cuts) == 0 {
		return true, false
	}
	// Verify L.Header cannot reach L.Header inside L without crossing a CAS-fail edge,
	// and collect every reachable CAS-fail edge along the way.
	visited := make(map[ssa.BlockID]bool, len(L.Blocks))
	var activeCAS []Value
	stack := []ssa.BlockID{L.Header}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		cut, hasCut := cuts[cur]
		blk := fn.Block(cur)
		for si := range blk.NumSuccs() {
			succ := blk.Succ(si)
			if !inLoop[succ] {
				continue
			}
			if hasCut && succ == cut.failSucc {
				activeCAS = append(activeCAS, cut.casVal)
				continue
			}
			if succ == L.Header {
				// Non-CAS back-edge to header (e.g. spinlock or continue retry).
				return true, false
			}
			if !visited[succ] {
				visited[succ] = true
				stack = append(stack, succ)
			}
		}
	}
	if len(activeCAS) == 0 {
		return true, false
	}
	hBlk := fn.Block(L.Header)
	for _, cv := range activeCAS {
		if cv.NumArgs() < 3 {
			return true, false
		}
		addr := cv.Arg(0)
		oldVal := unwrapScalarVal(cv.Arg(1))
		if isLoadOfSameAddr(oldVal, addr, inLoop) {
			continue
		}
		if oldVal.Valid() && oldVal.Op() == OpPhi && oldVal.BlockID() == L.Header {
			allBackLoads := true
			hasBack := false
			for pi := range hBlk.NumPreds() {
				if !inLoop[hBlk.Pred(pi)] {
					continue
				}
				hasBack = true
				if !isLoadOfSameAddr(oldVal.Arg(pi), addr, inLoop) {
					allBackLoads = false
					break
				}
			}
			if hasBack && allBackLoads {
				continue
			}
		}
		if isLazyInitCASGuard(fn, dt, L, inLoop, cv, addr, oldVal) {
			continue
		}
		return true, false
	}
	return false, true
}

func isZeroOrNilConst(v Value) (int64, bool) {
	v = unwrapScalarVal(v)
	if !v.Valid() {
		return 0, false
	}
	switch v.Op() {
	case OpConstNil, OpConstZero:
		return 0, true
	case OpConstInt:
		return v.AuxInt(), true
	}
	return 0, false
}

// isLazyInitCASGuard reports whether cv (`CAS(addr, constC, new)`) is strictly
// dominated inside L by a guard checking `Load(addr) == constC` whose `!= constC`
// branch immediately exits L (e.g. `d := p.Load(); if d != nil { break }; if p.CAS(nil, newD) { break }`).
func isLazyInitCASGuard(fn Func, dt *ssa.DomTree, L *ssa.Loop, inLoop map[ssa.BlockID]bool, cv, addr, oldVal Value) bool {
	wantConst, ok := isZeroOrNilConst(oldVal)
	if !ok {
		return false
	}
	casBlk := cv.BlockID()
	for _, ebID := range L.Exits {
		if ebID == casBlk || !dt.Dominates(ebID, casBlk) {
			continue
		}
		eb := fn.Block(ebID)
		if eb.Kind() != BlockIf || eb.NumControls() == 0 {
			continue
		}
		ctrl := fn.Value(eb.Control(0))
		if ctrl.NumArgs() != 2 || (ctrl.Op() != OpCmpEQ && ctrl.Op() != OpCmpNE) {
			continue
		}
		a0, a1 := ctrl.Arg(0), ctrl.Arg(1)
		var cmpConst int64
		var matched bool
		if isLoadOfSameAddr(a0, addr, inLoop) {
			if c, okC := isZeroOrNilConst(a1); okC && c == wantConst {
				cmpConst, matched = c, true
			}
		} else if isLoadOfSameAddr(a1, addr, inLoop) {
			if c, okC := isZeroOrNilConst(a0); okC && c == wantConst {
				cmpConst, matched = c, true
			}
		}
		if !matched || cmpConst != wantConst {
			continue
		}
		// eqSucc is the branch where Load(addr) == wantConst; neSucc is != wantConst.
		eqSucc, neSucc := eb.Succ(0), eb.Succ(1)
		if ctrl.Op() == OpCmpNE {
			eqSucc, neSucc = neSucc, eqSucc
		}
		if !inLoop[neSucc] && inLoop[eqSucc] && dt.Dominates(eqSucc, casBlk) {
			return true
		}
	}
	return false
}

// isSideEffectOnlyLoopBranch reports whether conditional branch b inside L is
// a 1-block pure-atomic side-effect diamond (such as
// `if c.tail.CompareAndSwap(d, d2) { d2.prev.Store(nil) }`) that cannot affect
// loop termination, back-edges, SSA phis, or non-atomic memory state.
func isSideEffectOnlyLoopBranch(fn Func, L *ssa.Loop, b Block, inLoop map[ssa.BlockID]bool) bool {
	if b.Kind() != BlockIf || b.NumSuccs() != 2 {
		return false
	}
	s0, s1 := b.Succ(0), b.Succ(1)
	if !inLoop[s0] || !inLoop[s1] || s0 == L.Header || s1 == L.Header {
		return false
	}
	stepToMerge := func(id ssa.BlockID) (ssa.BlockID, bool) {
		blk := fn.Block(id)
		if blk.Kind() == BlockPlain && blk.NumSuccs() == 1 {
			return blk.Succ(0), true
		}
		return ssa.NoBlock, false
	}
	var merge ssa.BlockID
	var arms []ssa.BlockID
	if n0, ok0 := stepToMerge(s0); ok0 && n0 == s1 {
		merge = s1
		arms = []ssa.BlockID{s0}
	} else if n1, ok1 := stepToMerge(s1); ok1 && n1 == s0 {
		merge = s0
		arms = []ssa.BlockID{s1}
	} else if ok0 && ok1 && n0 == n1 {
		merge = n0
		arms = []ssa.BlockID{s0, s1}
	} else {
		return false
	}
	if !inLoop[merge] || merge == L.Header {
		return false
	}
	// Merge block must have zero non-memory OpPhi (rules out `if cas { done = true }`).
	mBlk := fn.Block(merge)
	for vi := range mBlk.NumValues() {
		v := mBlk.Value(vi)
		if v.Op() == OpPhi && !v.IsMemory() {
			return false
		}
	}
	// Side-effect arms may only execute pure ops and single-step atomic Store/Add
	// (rules out `if cas { *donePtr = true }` or arbitrary mutating calls).
	for _, armID := range arms {
		arm := fn.Block(armID)
		for vi := range arm.NumValues() {
			v := arm.Value(vi)
			switch v.Op() {
			case OpStore, OpMemCopy, OpMemZero, OpSliceCopy, OpSliceAppend,
				OpMapAssign, OpMapDelete, OpMapClear, OpCallIndirect,
				OpIfaceCall, OpForeignCall, OpAtomic:
				return false
			case OpCall:
				sym := v.SymName()
				if !isSingleStepAtomicCall(sym) || isAtomicLoadCall(sym) || isAtomicCASCall(sym) {
					return false
				}
			}
		}
	}
	return true
}

// loopBranchAtomicsAllVariantOrNone reports whether L has a variant normal exit
// AND no control-flow-relevant conditional branch inside L (neither L.Exits nor
// internal BlockIf/BlockSwitch blocks, excluding pure side-effect diamonds)
// depends on an invariant-address atomic load or non-load atomic call.
func loopBranchAtomicsAllVariantOrNone(fn Func, L *ssa.Loop, inLoop map[ssa.BlockID]bool, isVariant func(ssa.ValueID) bool) bool {
	coldBlks := ColdPanicBlocks(fn, ConstReachableBlocks(fn))
	hasVariantExit := false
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
		if !exitsNormally || (eb.Kind() != BlockIf && eb.Kind() != BlockSwitch) || eb.NumControls() == 0 {
			continue
		}
		if isVariant(eb.Control(0)) {
			hasVariantExit = true
			break
		}
	}
	if !hasVariantExit {
		return false
	}
	var ctrls []ssa.ValueID
	for _, bid := range L.Blocks {
		b := fn.Block(bid)
		if (b.Kind() == BlockIf || b.Kind() == BlockSwitch) && b.NumControls() > 0 {
			if isSideEffectOnlyLoopBranch(fn, L, b, inLoop) {
				continue
			}
			ctrls = append(ctrls, b.Control(0))
		}
	}
	seen := make(map[ssa.ValueID]bool, 16)
	stack := ctrls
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
		case OpAtomic:
			return false
		case OpCall:
			sym := v.SymName()
			if IsAtomicCall(sym) {
				if !isAtomicLoadCall(sym) || v.NumArgs() < 1 || !isVariant(v.ArgID(0)) {
					return false
				}
			}
		}
		for ai := range v.NumArgs() {
			if arg := v.Arg(ai); !arg.IsMemory() {
				stack = append(stack, arg.ID())
			}
		}
	}
	return true
}
