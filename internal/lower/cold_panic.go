package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) markColdCallsFrom(fromVal int) {
	for id := ssa.ValueID(fromVal); int(id) < fl.lirFn.NumValues(); id++ {
		lv := fl.lirFn.Value(id)
		if lv.Op == lir.OpCall || lv.Op == lir.OpCallIndirect {
			lv.AddFlags(lir.FlagCold)
		}
	}
}

func (fl *funcLowerer) lowerColdBlockIfCond(gb goir.Block, cond ssa.ValueID) ssa.ValueID {
	if fl.goFn.Value(gb.Control(0)).HasFlag(goir.FlagUnlikely) {
		cFalse := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 0, "")
		return fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", cond, cFalse)
	}
	if gb.NumSuccs() == 2 && len(fl.coldBlocks) == fl.goFn.NumBlocks() {
		tCold := fl.coldBlocks[gb.Succ(0)]
		fCold := fl.coldBlocks[gb.Succ(1)]
		if tCold != fCold {
			var want int64
			if fCold {
				want = 1
			}
			cWant := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, want, "")
			return fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.i1T, 0, "llvm.expect.i1", cond, cWant)
		}
	}
	return cond
}

func blockHasGoPanic(gb goir.Block) bool {
	for vi := gb.NumValues() - 1; vi >= 0; vi-- {
		if gb.Value(vi).Op() == goir.OpPanic {
			return true
		}
	}
	return false
}

func (fl *funcLowerer) lowerBlockExit(gb goir.Block) {
	if blockHasGoPanic(gb) {
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockUnreachable, nil, nil)
		return
	}
	payload := fl.getVal(gb.Control(0))
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.gopanic", payload)
	fl.lirFn.Value(callID).AddFlags(lir.FlagCold)
	if fl.pl.opts.DebugInfo {
		if tl := fl.pl.mapLoc(gb.TermLoc()); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
			fl.lirFn.Value(callID).SetLoc(tl)
		}
		if ti := gb.TermInlSite(); ti != 0 {
			fl.lirFn.Value(callID).SetInlSite(ti)
		}
	}
	fl.markSafepoint(callID, nil)
	if fl.hasDefer {
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.getSharedDeferLPad()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bLPad})
		fl.lirFn.SetBlock(bNorm, lir.BlockUnreachable, nil, nil)
	} else {
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockUnreachable, nil, nil)
	}
}

func (fl *funcLowerer) tryLowerPrunedReflectCall(v goir.Value) bool {
	if v.NumArgs() == 2 && fl.pl.facts.IsPrunedReflectCall(fl.pl.pkg.PkgPath(), v.SymName()) {
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, fl.tl.voidT, 0, "llvm.trap")
		fl.bindSingleOrTuple(v, fl.getVal(v.ArgID(1)))
		return true
	}
	return false
}
