package lower

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) lowerDeferPush(v goir.Value) error {
	idx := fl.deferByGoIRVal[v.ID()]
	d := fl.defers[idx]
	for ai, at := range d.argTypes {
		av := fl.getVal(v.ArgID(ai))
		if isLargeAggregate(at) {
			sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, at.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(at.Align(), 1), "", d.argSlots[ai], av, sz)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(at.Align(), 1), "", d.argSlots[ai], av)
		}
	}
	mask := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.i64T, fl.tl.i64Align, "", fl.deferMask)
	bitVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i64T, int64(1)<<d.bit, "")
	nextMask := fl.lirFn.AddValue(fl.curBlk, lir.OpOr, fl.tl.i64T, 0, "", mask, bitVal)
	_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, nextMask)
	if resTypes := fl.dataResultTypes(v); len(resTypes) > 0 {
		physT, err := fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
		switch physT {
		case fl.tl.ptrT:
			fl.bindSingleOrTuple(v, fl.deferMask)
		case fl.tl.i64T:
			fl.bindSingleOrTuple(v, nextMask)
		default:
			fl.bindSingleOrTuple(v, fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, ""))
		}
	}
	return nil
}

func (fl *funcLowerer) routeUnwindToDeferDrain(fromBlk ssa.BlockID, exVal ssa.ValueID) {
	if fl.unwindDrainBlk == 0 {
		fl.unwindDrainBlk = fl.lirFn.AddBlock()
	}
	fl.lirFn.SetBlock(fromBlk, lir.BlockPlain, nil, []ssa.BlockID{fl.unwindDrainBlk})
	fl.unwindDrainExIn = append(fl.unwindDrainExIn, exVal)
}

func (fl *funcLowerer) emitDeferDrain(blk ssa.BlockID) ssa.BlockID {
	cur := blk
	for i := len(fl.defers) - 1; i >= 0; i-- {
		d := fl.defers[i]
		mask := fl.lirFn.AddValue(cur, lir.OpLoad, fl.tl.i64T, fl.tl.i64Align, "", fl.deferMask)
		bitVal := fl.lirFn.AddValue(cur, lir.OpConstInt, fl.tl.i64T, int64(1)<<d.bit, "")
		masked := fl.lirFn.AddValue(cur, lir.OpAnd, fl.tl.i64T, 0, "", mask, bitVal)
		zero := fl.lirFn.AddValue(cur, lir.OpConstInt, fl.tl.i64T, 0, "")
		active := fl.lirFn.AddValue(cur, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", masked, zero)

		bRun := fl.lirFn.AddBlock()
		bNext := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(cur, lir.BlockIf, []ssa.ValueID{active}, []ssa.BlockID{bRun, bNext})

		// Clear defer bit BEFORE calling deferred function (prevents infinite
		// re-entry loop on nested panics).
		clearMask := fl.lirFn.AddValue(bRun, lir.OpConstInt, fl.tl.i64T, ^(int64(1) << d.bit), "")
		newMask := fl.lirFn.AddValue(bRun, lir.OpAnd, fl.tl.i64T, 0, "", mask, clearMask)
		_ = fl.lirFn.AddValue(bRun, lir.OpStore, fl.tl.voidT, fl.tl.i64Align, "", fl.deferMask, newMask)

		callArgs := make([]ssa.ValueID, len(d.argTypes))
		for ai, at := range d.argTypes {
			if isLargeAggregate(at) {
				callArgs[ai] = d.argSlots[ai]
			} else {
				physT, _ := fl.tl.lowerSSAType(at.ID())
				callArgs[ai] = fl.lirFn.AddValue(bRun, lir.OpLoad, physT, max(at.Align(), 1), "", d.argSlots[ai])
			}
		}
		if d.sym == "" && len(callArgs) >= 1 {
			fnVal := callArgs[0]
			codePtr := fl.lirFn.AddValue(bRun, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
			setCtx := fl.lirFn.AddValue(bRun, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
			fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
			indirectArgs := make([]ssa.ValueID, 0, len(callArgs))
			indirectArgs = append(indirectArgs, codePtr)
			indirectArgs = append(indirectArgs, callArgs[1:]...)
			dc := fl.lirFn.AddValue(bRun, lir.OpCallIndirect, fl.tl.voidT, 0, "", indirectArgs...)
			fl.markSafepoint(dc, nil)
		} else {
			actualArgs := callArgs
			if len(callArgs) >= 1 && d.argTypes[0].Kind() == goir.TypeFunc {
				if callee := fl.pl.pkg.Func(d.sym); callee.Valid() && callee.Sig().NumParams() == len(callArgs)-1 {
					setCtx := fl.lirFn.AddValue(bRun, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", callArgs[0])
					fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
					actualArgs = callArgs[1:]
				}
			}
			dc := fl.lirFn.AddValue(bRun, lir.OpCall, fl.tl.voidT, 0, d.sym, actualArgs...)
			fl.markSafepoint(dc, nil)
		}
		fl.lirFn.SetBlock(bRun, lir.BlockPlain, nil, []ssa.BlockID{bNext})
		cur = bNext
	}
	return cur
}

func (fl *funcLowerer) finalizeDeferUnwindDrain() error {
	bDrain := fl.unwindDrainBlk
	exPhi := fl.lirFn.AddValue(bDrain, lir.OpPhi, fl.tl.ptrT, 0, "", fl.unwindDrainExIn...)
	afterDrain := fl.emitDeferDrain(bDrain)

	recovered := fl.lirFn.AddValue(afterDrain, lir.OpCall, fl.tl.i1T, 0, "__llgo_eh_end_catch", fl.ehSlot)
	fl.lirFn.Value(recovered).AddFlags(lir.FlagNoUnwind)

	bRecRet := fl.lirFn.AddBlock()
	bResume := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(afterDrain, lir.BlockIf, []ssa.ValueID{recovered}, []ssa.BlockID{bRecRet, bResume})

	// Recovered return path: zero-initialize sret results and return zero scalar results.
	for _, goResIdx := range fl.lsig.sretResultIdx {
		rt := fl.goFn.Sig().Result(goResIdx)
		zeroB := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.i8T, 0, "")
		sz := fl.lirFn.AddValue(bRecRet, lir.OpConstInt, fl.tl.wordT, rt.Size(), "")
		_ = fl.lirFn.AddValue(bRecRet, lir.OpMemset, fl.tl.voidT, max(rt.Align(), 1), "", fl.sretParams[goResIdx], zeroB, sz)
	}
	var retControls []ssa.ValueID
	for _, rt := range fl.lsig.sig.Results {
		if fl.tl.cgu.Type(rt).Kind() == lir.PhysPtr {
			retControls = append(retControls, fl.lirFn.AddValue(bRecRet, lir.OpConstNull, rt, 0, ""))
		} else {
			retControls = append(retControls, fl.lirFn.AddValue(bRecRet, lir.OpConstZero, rt, 0, ""))
		}
	}
	fl.lirFn.SetBlock(bRecRet, lir.BlockRet, retControls, nil)

	// Uncaught exception path: re-propagate exception via OpResume.
	_ = fl.lirFn.AddValue(bResume, lir.OpResume, fl.tl.voidT, 0, "", exPhi)
	fl.lirFn.SetBlock(bResume, lir.BlockUnreachable, nil, nil)
	return nil
}
