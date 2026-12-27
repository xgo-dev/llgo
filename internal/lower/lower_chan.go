package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) allocChanEntrySlot(v goir.Value, allocSlot func(size, align int64, name string) ssa.ValueID) {
	switch v.Op() {
	case goir.OpChanSend:
		if v.NumArgs() >= 2 {
			valT := v.Arg(1).Type()
			if !isLargeAggregate(valT) {
				slot := allocSlot(max(valT.Size(), 1), valT.Align(), fmt.Sprintf("chsend_%d", v.ID()))
				fl.preChanSlot[v.ID()] = slot
				fl.registerStackRange(slot, 0, valT)
			}
		}
	case goir.OpChanRecv:
		if resTypes := fl.dataResultTypes(v); len(resTypes) >= 1 && resTypes[0].Size() <= maxStackSlotBytes {
			slot := allocSlot(max(resTypes[0].Size(), 1), resTypes[0].Align(), fmt.Sprintf("chrecv_%d", v.ID()))
			fl.preChanSlot[v.ID()] = slot
			fl.registerStackRange(slot, 0, resTypes[0])
		}
	}
}

// needsChanRecvZero reports whether lowerChanRecv must zero valSlot before
// calling runtime.chanrecvGo. When GC shadow roots are active and valSlot is
// registered in ShadowFrame.Ranges, gcshadow already emits a dominating zeroing
// OpMemset (at function entry or cold-region push) and subsequent loop
// iterations always hold valid pointers written or zeroed by chanrecvGo. When
// neither write barriers nor shadow roots are active, chanrecvGo unconditionally
// overwrites or zeroes *valSlot on every returning path.
func (fl *funcLowerer) needsChanRecvZero(valSlot ssa.ValueID) bool {
	caps := fl.pl.opts.GCCaps
	if !caps.NeedsWriteBarrier && !caps.NeedsShadowRoots {
		return false
	}
	if caps.NeedsShadowRoots && !(fl.pl.pkg.PkgPath() == "runtime" && fl.goFn.IsNoSplit()) {
		for _, sr := range fl.meta.stackRanges {
			if sr.Slot == valSlot {
				return false
			}
		}
	}
	return true
}

// lowerChanSend lowers `ch <- val` to `runtime.chansend(ch, &val, true)`.
// When the goroutine suspends, runtime.chansend copies ch.elemSize bytes out
// of &val into its persistent leafChanSendFrame before returning.
func (fl *funcLowerer) lowerChanSend(v goir.Value) error {
	chVal := fl.getVal(v.ArgID(0))
	elemGo := v.Arg(1)
	elemVal := fl.getVal(v.ArgID(1))
	elemT := elemGo.Type()

	var valPtr ssa.ValueID
	if isLargeAggregate(elemT) {
		valPtr = elemVal
	} else {
		valPtr = fl.preChanSlot[v.ID()]
		if elemT.Size() > 0 {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(elemT.Align(), 1), "", valPtr, elemVal)
		}
	}
	blockTrue := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 1, "")
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, int64(lir.CCGo), "runtime.chansend", chVal, valPtr, blockTrue)
	fl.setValDebug(callID, v)
	fl.markSafepoint(callID, nil)
	fl.wrapDeferInvokeIfNeeded(callID)
	return nil
}

// lowerChanRecv lowers `v, ok := <-ch` to `ok := runtime.chanrecvGo(ch, &slot, hasOk)`
// followed by loading v from &slot. On stackless suspension, runtime.chanrecvGo
// receives into its persistent leafChanRecvGoFrame and leafChanRecvGoResume
// populates the resuming caller's {T, bool} retOut buffer.
func (fl *funcLowerer) lowerChanRecv(v goir.Value) error {
	chVal := fl.getVal(v.ArgID(0))
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) == 0 {
		hasOk := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, 0, "")
		nilPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, int64(lir.CCGo), "runtime.chanrecvGo", chVal, nilPtr, hasOk)
		fl.setValDebug(callID, v)
		fl.markSafepoint(callID, nil)
		fl.wrapDeferInvokeIfNeeded(callID)
		return nil
	}

	elemT := resTypes[0]
	valSlot := fl.preChanSlot[v.ID()]
	if valSlot == ssa.NoValue {
		valSlot = fl.emitHeapTempAlloc(fl.curBlk, elemT, v)
	} else if elemT.Size() > 0 && elemT.HasPointers() && fl.needsChanRecvZero(valSlot) {
		zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
		szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, elemT.Size(), "")
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, max(elemT.Align(), 1), "", valSlot, zeroB, szVal)
	}
	hasOkVal := int64(0)
	if len(resTypes) >= 2 {
		hasOkVal = 1
	}
	hasOk := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i1T, hasOkVal, "")
	okVal := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.i1T, int64(lir.CCGo), "runtime.chanrecvGo", chVal, valSlot, hasOk)
	fl.setValDebug(okVal, v)
	fl.markSafepoint(okVal, nil)
	fl.wrapDeferInvokeIfNeeded(okVal)

	var elemVal ssa.ValueID
	if isLargeAggregate(elemT) {
		elemVal = valSlot
	} else {
		physT, err := fl.tl.lowerSSAType(elemT.ID())
		if err != nil {
			return err
		}
		if elemT.Size() == 0 {
			elemVal = fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
		} else {
			elemVal = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, physT, max(elemT.Align(), 1), "", valSlot)
		}
		if elemT.HasPointers() {
			fl.registerGCRoot(elemVal, elemT.ID())
		}
	}

	out := make([]ssa.ValueID, len(resTypes))
	out[0] = elemVal
	if len(resTypes) >= 2 {
		out[1] = okVal
	}
	if v.Type().IsTuple() {
		fl.tupleResults[v.ID()] = out
	} else {
		fl.valMap[v.ID()] = out[0]
	}
	return nil
}

// lowerGoSpawn lowers `go callee(args...)` to the pure-Go runtime scheduler:
//   - Direct 0-arg call:       runtime.newproc(callee, nil)
//   - 0-arg closure/funcval:   runtime.newprocFunc(funcval)
//   - General N-arg call:      heap-allocate packed args struct, synthesize a
//     tail-calling $gowrap(argsPtr) thunk, and call runtime.newproc(thunk, argsBuf).
func (fl *funcLowerer) lowerGoSpawn(v goir.Value) error {
	sym := v.SymName()
	nArgs := v.NumArgs()

	// Fast path 1: direct 0-arg function `go f()`.
	if sym != "" && nArgs == 0 {
		fnPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
		nilPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, int64(lir.CCGo), "runtime.newproc", fnPtr, nilPtr)
		fl.setValDebug(callID, v)
		fl.markSafepoint(callID, nil)
		fl.wrapDeferInvokeIfNeeded(callID)
		return nil
	}

	// Detect capturing closure form: sym != "" with arg[0] = *funcval and callee
	// taking nArgs-1 parameters.
	isCapturingClosure := false
	if sym != "" && nArgs >= 1 && v.Arg(0).Type().Kind() == goir.TypeFunc {
		if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().NumParams() == nArgs-1 {
			isCapturingClosure = true
		}
	}

	// Fast path 2: 0-arg closure/funcval `go fn()`.
	if (sym == "" || isCapturingClosure) && nArgs == 1 {
		fnVal := fl.getVal(v.ArgID(0))
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, int64(lir.CCGo), "runtime.newprocFunc", fnVal)
		fl.setValDebug(callID, v)
		fl.markSafepoint(callID, nil)
		fl.wrapDeferInvokeIfNeeded(callID)
		return nil
	}

	// General path: pack evaluated arguments into a heap-allocated args struct
	// and spawn a tiny LinkInternal thunk that unpacks and invokes the target.
	argTypes := make([]goir.Type, nArgs)
	fieldOffs := make([]int64, nArgs)
	var off int64
	hasPtrs := false
	for i := range nArgs {
		at := v.Arg(i).Type()
		argTypes[i] = at
		if at.HasPointers() {
			hasPtrs = true
		}
		off = alignUp(off, max(at.Align(), 1))
		fieldOffs[i] = off
		off += at.Size()
	}
	totalSz := max(alignUp(off, fl.tl.wordSize), fl.tl.wordSize)
	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, totalSz, "")
	var argsBuf ssa.ValueID
	if hasPtrs {
		nilRTTI := fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		argsBuf = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, int64(lir.CCGo), "runtime.gcAlloc", szVal, nilRTTI)
	} else {
		argsBuf = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, int64(lir.CCGo), "runtime.gcAllocNoScan", szVal)
	}
	fl.setValDebug(argsBuf, v)
	fl.lirFn.Value(argsBuf).AddFlags(lir.FlagNoUnwind)
	fl.markSafepoint(argsBuf, nil)
	fl.meta.rootInput.GCRoots[argsBuf] = true

	for i := range nArgs {
		at := argTypes[i]
		if at.Size() == 0 {
			continue
		}
		av := fl.getVal(v.ArgID(i))
		fp := argsBuf
		if fieldOffs[i] > 0 {
			fp = fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fieldOffs[i], "", argsBuf)
			fl.registerBaseOf(fp, argsBuf)
		}
		fl.emitHeapStoreWithBarrier(fp, av, at, max(at.Align(), 1))
	}

	wrapSym, err := fl.synthesizeGoSpawnThunk(sym, isCapturingClosure, argTypes, fieldOffs)
	if err != nil {
		return err
	}
	wrapPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, wrapSym)
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, int64(lir.CCGo), "runtime.newproc", wrapPtr, argsBuf)
	fl.setValDebug(callID, v)
	fl.markSafepoint(callID, nil)
	fl.wrapDeferInvokeIfNeeded(callID)
	return nil
}

func (fl *funcLowerer) synthesizeGoSpawnThunk(sym string, isCapturingClosure bool, argTypes []goir.Type, fieldOffs []int64) (string, error) {
	fl.nextGoWrap++
	wrapSym := fmt.Sprintf("%s$gowrap.%d", fl.goFn.Sym(), fl.nextGoWrap)
	for fl.pl.seenFuncs[wrapSym] {
		fl.nextGoWrap++
		wrapSym = fmt.Sprintf("%s$gowrap.%d", fl.goFn.Sym(), fl.nextGoWrap)
	}
	fl.pl.seenFuncs[wrapSym] = true

	wrapLinkage := lir.LinkInternal
	if fl.goFn.IsLinkOnce() || isGenericInstSym(fl.goFn.Sym()) {
		wrapLinkage = lir.LinkWeakODR
	}
	wrapFn := fl.pl.cgu.AddFunc(lir.FuncSpec{
		Sym: wrapSym,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: fl.tl.ptrT}},
		},
		Linkage: wrapLinkage,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrPreserveFP,
	})
	b0 := wrapFn.AddBlock()
	argsPtr := wrapFn.AddValue(b0, lir.OpParam, fl.tl.ptrT, 0, "")

	loaded := make([]ssa.ValueID, len(argTypes))
	for i, at := range argTypes {
		fp := argsPtr
		if fieldOffs[i] > 0 {
			fp = wrapFn.AddValue(b0, lir.OpFieldPtr, fl.tl.ptrT, fieldOffs[i], "", argsPtr)
		}
		if isLargeAggregate(at) {
			loaded[i] = fp
			continue
		}
		physT, err := fl.tl.lowerSSAType(at.ID())
		if err != nil {
			return "", err
		}
		if at.Size() == 0 {
			loaded[i] = wrapFn.AddValue(b0, lir.OpConstZero, physT, 0, "")
		} else {
			loaded[i] = wrapFn.AddValue(b0, lir.OpLoad, physT, max(at.Align(), 1), "", fp)
		}
	}

	// Determine target results so multi-return/sret callees called via `go f(...)`
	// match the exact physical signature and discard return values cleanly.
	var resTypes []goir.Type
	var callArgTypes []goir.Type
	var callArgs []ssa.ValueID
	var codePtr ssa.ValueID
	indirect := false

	if sym == "" {
		indirect = true
		fnVal := loaded[0]
		setCtx := wrapFn.AddValue(b0, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
		wrapFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
		codePtr = wrapFn.AddValue(b0, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
		callArgTypes = argTypes[1:]
		callArgs = loaded[1:]
		if fnT := argTypes[0]; fnT.Kind() == goir.TypeFunc {
			for ri := range fnT.NumResults() {
				resTypes = append(resTypes, fnT.Result(ri))
			}
		}
	} else {
		if isCapturingClosure {
			setCtx := wrapFn.AddValue(b0, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", loaded[0])
			wrapFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
			callArgTypes = argTypes[1:]
			callArgs = loaded[1:]
		} else {
			callArgTypes = argTypes
			callArgs = loaded
		}
		if callee := fl.pl.pkg.Func(sym); callee.Valid() {
			sig := callee.Sig()
			for ri := range sig.NumResults() {
				resTypes = append(resTypes, sig.Result(ri))
			}
		}
	}

	ls, err := fl.tl.lowerCallSig(callArgTypes, resTypes, directive.CallConvGo, false)
	if err != nil {
		return "", err
	}
	finalArgs := make([]ssa.ValueID, 0, len(callArgs)+2)
	if indirect {
		finalArgs = append(finalArgs, codePtr)
	}
	if ls.hasSRet {
		sretSlot := wrapFn.AddValue(b0, lir.OpStackAlloc, fl.tl.ptrT, ls.sretSize, "go_sret")
		if ls.sretAlign > fl.tl.wordSize {
			wrapFn.Value(sretSlot).AddFlags(lir.EncodeAlignFlag(ls.sretAlign))
		}
		finalArgs = append(finalArgs, sretSlot)
	}
	finalArgs = append(finalArgs, callArgs...)

	retType := fl.callResultType(ls)
	var cid ssa.ValueID
	if indirect {
		cid = wrapFn.AddValue(b0, lir.OpCallIndirect, retType, int64(ls.sig.CallConv), "", finalArgs...)
	} else {
		cid = wrapFn.AddValue(b0, lir.OpCall, retType, int64(ls.sig.CallConv), sym, finalArgs...)
	}
	if ls.needsCallSig() {
		wrapFn.SetCallSig(cid, ls.sig)
	}
	wrapFn.SetBlock(b0, lir.BlockRet, nil, nil)
	return wrapSym, nil
}

func (fl *funcLowerer) wrapDeferInvokeIfNeeded(callID ssa.ValueID) {
	if !fl.hasDefer {
		return
	}
	bNorm := fl.lirFn.AddBlock()
	bLPad := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bLPad})
	ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
	ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
	fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
	fl.routeUnwindToDeferDrain(bLPad, ex)
	fl.curBlk = bNorm
}
