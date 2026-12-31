package ehlocal

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (ac *analyzeCtx) validateRecoverDefer(fn goir.Func, rec *deferInfo) (anyTID goir.TypeID, singleRecID ssa.ValueID, ok bool) {
	d := rec.callee
	if !d.Valid() || !d.IsDefined() || d.IsWrapper() || d.IsNoInline() || d.IsNoSplit() || d.HasUintptrEscapes() {
		return 0, ssa.NoValue, false
	}
	if d.Sym() == fn.Sym() || d.HasFeature(goir.FeatHasDefer|goir.FeatHasCoroOp|goir.FeatHasInvalidOp) {
		return 0, ssa.NoValue, false
	}
	if d.IsNoWriteBarrier() != fn.IsNoWriteBarrier() {
		return 0, ssa.NoValue, false
	}
	if ac.opts.Race && !fn.IsNoRace() && d.IsNoRace() {
		return 0, ssa.NoValue, false
	}
	maxVals := maxRecoverDeferValues
	if ac.opts.OptimizeSize {
		maxVals = maxSizeDeferValues
	}
	if d.NumValues() > maxVals || d.NumBlocks() > maxRecoverDeferBlocks {
		return 0, ssa.NoValue, false
	}

	drpo := d.DomTree().RPO()
	if len(drpo) == 0 {
		return 0, ssa.NoValue, false
	}
	if ac.funcHasSuspendSite(d, drpo) {
		return 0, ssa.NoValue, false
	}
	if ac.funcInspectsStack(d, make(map[string]bool), 0) {
		return 0, ssa.NoValue, false
	}

	inLoop := make(map[ssa.BlockID]bool)
	for _, L := range d.Loops() {
		for _, bid := range L.Blocks {
			inLoop[bid] = true
		}
	}

	recCount := 0
	var firstRecID ssa.ValueID
	var firstRecBlk ssa.BlockID
	for _, bid := range drpo {
		b := d.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpRecover:
				if !v.Type().IsTuple() || v.Type().NumTupleElems() != 2 {
					return 0, ssa.NoValue, false
				}
				rt := v.Type().TupleElem(0)
				if rt.Kind() != goir.TypeInterface || !rt.IsEmptyInterface() {
					return 0, ssa.NoValue, false
				}
				if anyTID == 0 {
					anyTID = rt.ID()
				} else if !ac.pkg.Type(anyTID).Identical(rt) {
					return 0, ssa.NoValue, false
				}
				recCount++
				if recCount == 1 {
					firstRecID = v.ID()
					firstRecBlk = bid
				}
			case goir.OpCall:
				// Reject direct recursion in D (recursive activation must not recover).
				if v.SymName() == d.Sym() {
					return 0, ssa.NoValue, false
				}
			}
		}
	}
	if recCount == 0 || anyTID == 0 {
		return 0, ssa.NoValue, false
	}
	if recCount == 1 && !inLoop[firstRecBlk] {
		singleRecID = firstRecID
	}
	return anyTID, singleRecID, true
}

func (ac *analyzeCtx) funcInspectsStack(fn goir.Func, visiting map[string]bool, depth int) bool {
	if !fn.Valid() || !fn.IsDefined() {
		return true
	}
	sym := fn.Sym()
	if res, cached := ac.stackCheckMemo[sym]; cached {
		return res
	}
	if depth > maxWalkDepth || visiting[sym] {
		return true
	}
	visiting[sym] = true
	defer delete(visiting, sym)

	rpo := fn.DomTree().RPO()
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall:
				ac.stackCheckMemo[sym] = true
				return true
			case goir.OpCall:
				csym := v.SymName()
				if isStackInspectSym(csym) {
					ac.stackCheckMemo[sym] = true
					return true
				}
				if isSafeNoStackInspectSym(csym) {
					continue
				}
				if callee := ac.pkg.Func(csym); callee.Valid() && callee.IsDefined() {
					if ac.funcInspectsStack(callee, visiting, depth+1) {
						ac.stackCheckMemo[sym] = true
						return true
					}
					continue
				}
				if ac.opts.ReadBody != nil {
					if callee, ok := ac.opts.ReadBody(csym); ok && callee.Valid() && callee.IsDefined() {
						if ac.funcInspectsStack(callee, visiting, depth+1) {
							ac.stackCheckMemo[sym] = true
							return true
						}
						continue
					}
				}
				ac.stackCheckMemo[sym] = true
				return true
			}
		}
	}
	ac.stackCheckMemo[sym] = false
	return false
}

func isStackInspectSym(sym string) bool {
	switch sym {
	case "runtime.Caller", "runtime.Callers", "runtime.CallersFrames",
		"runtime.Stack", "runtime.FuncForPC", "runtime.Goexit",
		"runtime/debug.Stack", "runtime/debug.PrintStack":
		return true
	}
	return strings.HasPrefix(sym, "testing.") ||
		strings.HasPrefix(sym, "(*testing.") ||
		strings.HasPrefix(sym, "(testing.")
}

func isSafeNoStackInspectSym(sym string) bool {
	if sym == "" || sym == "internal/abi.NoEscape" {
		return true
	}
	if strings.HasPrefix(sym, "internal/bytealg.") || strings.HasPrefix(sym, "internal/stringslite.") {
		return true
	}
	if strings.HasPrefix(sym, "runtime.") {
		if isStackInspectSym(sym) {
			return false
		}
		if rtcontract.HasAttr(sym, rtcontract.AttrNoPanic) ||
			rtcontract.HasAttr(sym, rtcontract.AttrNoSafepoint) ||
			rtcontract.HasAttr(sym, rtcontract.AttrAlloc) ||
			rtcontract.HasAttr(sym, rtcontract.AttrReadOnly) {
			return true
		}
		switch sym {
		case "runtime.ifaceeq", "runtime.efaceeq", "runtime.convT", "runtime.convT64",
			"runtime.convT32", "runtime.convT16", "runtime.convTstring", "runtime.convTslice",
			"runtime.assertE2I", "runtime.assertE2I2", "runtime.assertI2I", "runtime.assertI2I2",
			"runtime.growslice", "runtime.concatstring2", "runtime.concatstring3",
			"runtime.concatstring4", "runtime.concatstring5", "runtime.concatstrings",
			"runtime.slicebytetostring", "runtime.stringtoslicebyte":
			return true
		}
	}
	return false
}

// evalRecoverReachable simulates constant conditions derived from OpRecover
// returning either nil (recIsNil=true) or non-nil (recIsNil=false) and returns
// the set of reachable blocks in D under that assumption.
func evalRecoverReachable(d goir.Func, recIsNil bool) []bool {
	live, _ := evalRecoverBranchState(d, recIsNil)
	return live
}

func evalRecoverBranchState(d goir.Func, recIsNil bool) ([]bool, []int8) {
	n := d.NumBlocks()
	live := make([]bool, n)
	if n == 0 {
		return live, nil
	}
	recVals := make([]bool, d.NumValues())
	ifaceOfRec := make([]bool, d.NumValues())
	constBool := make([]int8, d.NumValues()) // 0=unknown, 1=false, 2=true
	isNilVal := func(v goir.Value) bool {
		return v.Op() == goir.OpConstNil || v.Op() == goir.OpConstZero
	}
	for _, bid := range d.DomTree().RPO() {
		b := d.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			vid := v.ID()
			switch v.Op() {
			case goir.OpRecover:
				recVals[vid] = true
			case goir.OpSelectN:
				if v.NumArgs() == 1 && v.AuxInt() == 0 && !v.IsMemory() && recVals[v.ArgID(0)] {
					recVals[vid] = true
				}
			case goir.OpIfaceType:
				if v.NumArgs() == 1 && recVals[v.ArgID(0)] {
					ifaceOfRec[vid] = true
				}
			case goir.OpConstInt:
				if v.Type().Kind() == goir.TypeBool {
					if v.AuxInt() != 0 {
						constBool[vid] = 2
					} else {
						constBool[vid] = 1
					}
				}
			case goir.OpNot:
				if v.NumArgs() == 1 {
					if cb := constBool[v.ArgID(0)]; cb == 1 {
						constBool[vid] = 2
					} else if cb == 2 {
						constBool[vid] = 1
					}
				}
			case goir.OpCmpEQ, goir.OpCmpNE:
				if v.NumArgs() == 2 {
					a0, a1 := v.Arg(0), v.Arg(1)
					isRecCmp := ((recVals[a0.ID()] || ifaceOfRec[a0.ID()]) && isNilVal(a1)) ||
						((recVals[a1.ID()] || ifaceOfRec[a1.ID()]) && isNilVal(a0))
					if isRecCmp {
						res := recIsNil
						if v.Op() == goir.OpCmpNE {
							res = !recIsNil
						}
						if res {
							constBool[vid] = 2
						} else {
							constBool[vid] = 1
						}
					}
				}
			}
		}
	}

	live[0] = true
	queue := []ssa.BlockID{0}
	for head := 0; head < len(queue); head++ {
		b := d.Block(queue[head])
		if b.Kind() == goir.BlockIf && b.NumControls() == 1 && b.NumSuccs() == 2 {
			if cb := constBool[b.Control(0)]; cb != 0 {
				tgt := b.Succ(1)
				if cb == 2 {
					tgt = b.Succ(0)
				}
				if !live[tgt] {
					live[tgt] = true
					queue = append(queue, tgt)
				}
				continue
			}
		}
		for si := range b.NumSuccs() {
			s := b.Succ(si)
			if !live[s] {
				live[s] = true
				queue = append(queue, s)
			}
		}
	}
	return live, constBool
}

func deferCanReturnOnNonNilRecover(d goir.Func) bool {
	live := evalRecoverReachable(d, false)
	cold := goir.ColdPanicBlocks(d, live)
	for bi := range d.NumBlocks() {
		if live[bi] && !cold[bi] && d.BlockAt(bi).Kind() == goir.BlockRet {
			return true
		}
	}
	return false
}

func deferIsNoOpOnNilRecover(d goir.Func) bool {
	live := evalRecoverReachable(d, true)
	hasRet := false
	for bi := range d.NumBlocks() {
		if !live[bi] {
			continue
		}
		b := d.BlockAt(bi)
		switch b.Kind() {
		case goir.BlockRet:
			hasRet = true
		case goir.BlockExit, goir.BlockUnreachable:
			return false
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpInitMem, goir.OpParam, goir.OpPhi, goir.OpSelectN,
				goir.OpConstInt, goir.OpConstFloat, goir.OpConstString,
				goir.OpConstNil, goir.OpConstZero, goir.OpUndef,
				goir.OpGlobalAddr, goir.OpFuncAddr,
				goir.OpClosureEnv, goir.OpFieldAddr, goir.OpIfaceType,
				goir.OpCmpEQ, goir.OpCmpNE, goir.OpNot, goir.OpRecover:
				continue
			case goir.OpLoad:
				if v.NumArgs() == 1 && v.Arg(0).Op() == goir.OpFieldAddr && v.Arg(0).NumArgs() == 1 &&
					v.Arg(0).Arg(0).Op() == goir.OpClosureEnv {
					continue
				}
				return false
			default:
				return false
			}
		}
	}
	return hasRet
}

func findTailOpPanic(fn goir.Func, b goir.Block) (pos int, panicID, payloadID ssa.ValueID, ok bool) {
	for vi := b.NumValues() - 1; vi >= 0; vi-- {
		v := b.Value(vi)
		if v.Op() == goir.OpPanic {
			if v.NumArgs() != 1 || v.Type().IsTuple() {
				return 0, ssa.NoValue, ssa.NoValue, false
			}
			return vi, v.ID(), v.ArgID(0), true
		}
		if !v.IsPure() {
			return 0, ssa.NoValue, ssa.NoValue, false
		}
	}
	return 0, ssa.NoValue, ssa.NoValue, false
}

func (ac *analyzeCtx) isEligiblePanicHelper(caller, helper goir.Func, recAnyTID goir.TypeID) bool {
	if !helper.Valid() || !helper.IsDefined() || helper.Sym() == caller.Sym() {
		return false
	}
	if helper.IsNoInline() || helper.IsNoSplit() || helper.IsWrapper() || helper.HasUintptrEscapes() {
		return false
	}
	if helper.IsNoWriteBarrier() != caller.IsNoWriteBarrier() {
		return false
	}
	if ac.opts.Race && !caller.IsNoRace() && helper.IsNoRace() {
		return false
	}
	if helper.HasFeature(goir.FeatHasDefer | goir.FeatHasCoroOp | goir.FeatHasInvalidOp) {
		return false
	}
	if helper.HasLoops() {
		return false
	}
	maxVals := maxPanicHelperValues
	if ac.opts.OptimizeSize {
		maxVals = maxSizeHelperValues
	}
	if helper.NumValues() > maxVals || helper.NumBlocks() > maxPanicHelperBlocks {
		return false
	}
	if cached, ok := ac.panicHelperMemo[helper.Sym()]; ok {
		return cached
	}

	hrpo := helper.DomTree().RPO()
	if len(hrpo) == 0 {
		ac.panicHelperMemo[helper.Sym()] = false
		return false
	}
	if ac.funcHasSuspendSite(helper, hrpo) {
		ac.panicHelperMemo[helper.Sym()] = false
		return false
	}

	hasPanicExit := false
	anyT := ac.pkg.Type(recAnyTID)
	for _, bid := range hrpo {
		b := helper.Block(bid)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op() {
			case goir.OpRecover, goir.OpClosureEnv, goir.OpGoSpawn:
				ac.panicHelperMemo[helper.Sym()] = false
				return false
			case goir.OpCall:
				if isStackInspectSym(v.SymName()) {
					ac.panicHelperMemo[helper.Sym()] = false
					return false
				}
			}
		}
		switch b.Kind() {
		case goir.BlockRet:
			ac.panicHelperMemo[helper.Sym()] = false
			return false
		case goir.BlockExit:
			_, _, payID, ok := findTailOpPanic(helper, b)
			if !ok || !helper.Value(payID).Type().Identical(anyT) {
				ac.panicHelperMemo[helper.Sym()] = false
				return false
			}
			hasPanicExit = true
		case goir.BlockPlain, goir.BlockIf, goir.BlockSwitch, goir.BlockUnreachable:
		default:
			ac.panicHelperMemo[helper.Sym()] = false
			return false
		}
	}
	ac.panicHelperMemo[helper.Sym()] = hasPanicExit
	return hasPanicExit
}
