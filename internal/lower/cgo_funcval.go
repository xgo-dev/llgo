package lower

import (
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// internNativeGoFuncVal synthesizes an internal Go-calling-convention wrapper
// function `<sym>$gowrap` and its static `$fval` funcval for an external native
// C/stdcall function (e.g. `defer C.f(&x)`, `go C.f(&x)`, or `fn := C.f`).
//
// Returning a real Go *funcval pointing to a CCGo wrapper guarantees indirect
// Go callers (defer drains, goroutine spawn thunks, and Go func values) never
// dereference raw C machine code as a *funcval and always invoke the foreign
// symbol with its native C/stdcall ABI and balanced inCSince/exitsyscall.
func (pl *pkgLowerer) internNativeGoFuncVal(callee goir.Func) (string, error) {
	rawSym := callee.Sym()
	wrapSym := rawSym + "$gowrap"
	if pl.seenFuncs[wrapSym] {
		return pl.internFuncVal(wrapSym), nil
	}

	sigType := callee.Sig()
	goLS, err := pl.tl.lowerGoFuncSig(sigType, ipa.EscapeSummary{})
	if err != nil {
		return "", err
	}
	cLS, err := pl.tl.lowerFuncSig(sigType, ipa.EscapeSummary{}, directive.CallConvGo)
	if err != nil {
		return "", err
	}

	cSym := stripCPrefix(rawSym)
	if cSym == "" {
		cSym = rawSym
	}
	nonBlock := (callee.Policy()&goir.PolicyNonBlocking != 0) ||
		directive.IsAllowlistedNonBlockingC(cSym) ||
		(pl.opts.Target != nil && pl.opts.Target.IsBareMetal())

	spec := lir.FuncSpec{
		Sym:     wrapSym,
		Sig:     goLS.sig,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrPreserveFP,
	}
	if nonBlock {
		spec.Attr |= lir.AttrNoUnwind
	}
	wrapFn := pl.cgu.AddFunc(spec)
	pl.seenFuncs[wrapSym] = true

	b0 := wrapFn.AddBlock()
	params := make([]ssa.ValueID, len(goLS.sig.Params))
	for i, ps := range goLS.sig.Params {
		params[i] = wrapFn.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), "")
	}

	var callArgs []ssa.ValueID
	if cLS.hasSRet {
		if goLS.hasSRet {
			callArgs = append(callArgs, params[0])
		} else {
			sretSlot := wrapFn.AddValue(b0, lir.OpStackAlloc, pl.tl.ptrT, cLS.sretSize, "")
			callArgs = append(callArgs, sretSlot)
		}
	}
	callArgs = append(callArgs, params[goLS.paramOffset:]...)

	callRetType := pl.tl.voidT
	switch len(cLS.sig.Results) {
	case 1:
		callRetType = cLS.sig.Results[0]
	default:
		if len(cLS.sig.Results) > 1 {
			callRetType = cLS.multiRetStruct
		}
	}

	emitRet := func(blk ssa.BlockID, callVal ssa.ValueID) {
		if goLS.hasSRet || len(goLS.sig.Results) == 0 {
			wrapFn.SetBlock(blk, lir.BlockRet, nil, nil)
			return
		}
		if len(goLS.sig.Results) == 1 {
			wrapFn.SetBlock(blk, lir.BlockRet, []ssa.ValueID{callVal}, nil)
			return
		}
		retVals := make([]ssa.ValueID, len(goLS.sig.Results))
		for i, rt := range goLS.sig.Results {
			retVals[i] = wrapFn.AddValue(blk, lir.OpSelectN, rt, int64(i), "", callVal)
		}
		wrapFn.SetBlock(blk, lir.BlockRet, retVals, nil)
	}

	if pl.shouldCountNumCgoCall(cSym) {
		emitNumCgoCallBump(wrapFn, pl.tl, b0)
	}

	if nonBlock {
		cid := wrapFn.AddValue(b0, lir.OpCall, callRetType, int64(cLS.sig.CallConv), cSym, callArgs...)
		wrapFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		if cLS.needsCallSig() {
			wrapFn.SetCallSig(cid, cLS.sig)
		}
		emitRet(b0, cid)
		return pl.internFuncVal(wrapSym), nil
	}

	if pl.canElideCCallState() {
		cid := wrapFn.AddValue(b0, lir.OpCall, callRetType, int64(cLS.sig.CallConv), cSym, callArgs...)
		if cLS.needsCallSig() {
			wrapFn.SetCallSig(cid, cLS.sig)
		}
		emitRet(b0, cid)
		return pl.internFuncVal(wrapSym), nil
	}

	asymTarget := targetSupportsAsymCBarrier(pl.opts.Target)
	tlsLayout := gc.TLSLayoutForTarget(pl.tl.wordSize, pl.tl.addrSize)
	tlsVal := wrapFn.AddValue(b0, lir.OpCall, pl.tl.ptrT, 0, "runtime.tlsPtr")
	wrapFn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
	mFieldPtr := wrapFn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, tlsLayout.CurMOffset, "tls.m", tlsVal)
	mPtr := wrapFn.AddValue(b0, lir.OpLoad, pl.tl.ptrT, pl.tl.addrSize, "", mFieldPtr)
	cStatePtr := wrapFn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, tlsLayout.MCStateOffset, "m.cState", mPtr)
	cGoVal := wrapFn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, int64(gc.CStateGo), "")
	cInCVal := wrapFn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, int64(gc.CStateInC), "")
	var asymOn, cSlowPtr ssa.ValueID
	if asymTarget {
		asymOn, cSlowPtr = emitCCallAsymSetup(wrapFn, pl.tl, b0, mPtr, tlsLayout)
	}

	bCall, _, _ := emitCCallEnter(wrapFn, pl.tl, b0, cStatePtr, cInCVal, asymOn, true, asymTarget)
	cid := wrapFn.AddValue(bCall, lir.OpCall, callRetType, int64(cLS.sig.CallConv), cSym, callArgs...)
	if cLS.needsCallSig() {
		wrapFn.SetCallSig(cid, cLS.sig)
	}

	bNorm := wrapFn.AddBlock()
	bRet := wrapFn.AddBlock()
	bUnw := wrapFn.AddBlock()
	bResume := wrapFn.AddBlock()
	wrapFn.SetBlock(bCall, lir.BlockInvoke, []ssa.ValueID{cid}, []ssa.BlockID{bNorm, bUnw})

	_, _, _ = emitCCallExit(wrapFn, pl.tl, bNorm, bRet, cStatePtr, cSlowPtr, cInCVal, cGoVal, asymOn, true, asymTarget)
	emitRet(bRet, cid)

	ex := wrapFn.AddValue(bUnw, lir.OpLandingPad, pl.tl.ptrT, 0, "__llgo_eh_personality")
	if asymTarget {
		exitUnw := wrapFn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.exitsyscall")
		wrapFn.Value(exitUnw).AddFlags(lir.FlagNoUnwind)
		wrapFn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bResume})
	} else {
		bUnwSlow := wrapFn.AddBlock()
		okUnw := wrapFn.AddValue(bUnw, lir.OpAtomicCmpXchg, pl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
		wrapFn.Value(okUnw).AddFlags(lir.FlagLikely)
		wrapFn.SetBlock(bUnw, lir.BlockIf, []ssa.ValueID{okUnw}, []ssa.BlockID{bResume, bUnwSlow})

		exitUnw := wrapFn.AddValue(bUnwSlow, lir.OpCall, pl.tl.voidT, 0, "runtime.exitsyscall")
		wrapFn.Value(exitUnw).AddFlags(lir.FlagNoUnwind)
		wrapFn.SetBlock(bUnwSlow, lir.BlockPlain, nil, []ssa.BlockID{bResume})
	}

	suspPtr := wrapFn.AddValue(bResume, lir.OpFieldPtr, pl.tl.ptrT, tlsLayout.SuspFrameOffset, "tls.suspFrame", tlsVal)
	nullPtr := wrapFn.AddValue(bResume, lir.OpConstNull, pl.tl.ptrT, 0, "")
	_ = wrapFn.AddValue(bResume, lir.OpStore, pl.tl.voidT, pl.tl.addrSize, "", suspPtr, nullPtr)
	_ = wrapFn.AddValue(bResume, lir.OpResume, pl.tl.voidT, 0, "", ex)
	wrapFn.SetBlock(bResume, lir.BlockUnreachable, nil, nil)

	return pl.internFuncVal(wrapSym), nil
}

// tryLowerRuntimeCEnvCall lowers runtime.rtCallCSetenv and
// runtime.rtCallCUnsetenv into direct non-blocking CCC indirect calls so the
// runtime overlay can invoke registered POSIX setenv/unsetenv pointers without
// introducing libc C.* linknames or Go-closure suspend edges in package runtime.
func (fl *funcLowerer) tryLowerRuntimeCEnvCall(v goir.Value, sym string) bool {
	if fl.goFn.Sym() == sym {
		return false
	}
	switch sym {
	case "runtime.rtCallCSetenv":
		if v.NumArgs() != 4 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		namePtr := fl.getVal(v.ArgID(1))
		valPtr := fl.getVal(v.ArgID(2))
		overwrite := fl.getVal(v.ArgID(3))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, namePtr, valPtr, overwrite)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: fl.tl.ptrT},
				{TypeID: fl.tl.ptrT},
				{TypeID: fl.tl.i32T, Sign: lir.SignSigned},
			},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.bindSingleOrTuple(v, cid)
		return true

	case "runtime.rtCallCUnsetenv":
		if v.NumArgs() != 2 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		namePtr := fl.getVal(v.ArgID(1))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, namePtr)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: fl.tl.ptrT},
			},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.bindSingleOrTuple(v, cid)
		return true

	case "runtime.rtCallWinVoid0":
		if v.NumArgs() != 1 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.voidT, int64(lir.CCStdcall), "", fnPtr)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCStdcall,
		})
		return true

	case "runtime.rtRawCCallPtrInt32":
		if v.NumArgs() != 2 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		argPtr := fl.getVal(v.ArgID(1))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, argPtr)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv:    lir.CCC,
			Params:      []lir.ParamSpec{{TypeID: fl.tl.ptrT}},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.markSafepoint(cid, []ssa.ValueID{argPtr})
		fl.wrapDeferInvokeIfNeeded(cid)
		fl.bindSingleOrTuple(v, cid)
		return true

	case "runtime.rtRawCCallPtrVoid":
		if v.NumArgs() != 2 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		argPtr := fl.getVal(v.ArgID(1))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.voidT, int64(lir.CCC), "", fnPtr, argPtr)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCC,
			Params:   []lir.ParamSpec{{TypeID: fl.tl.ptrT}},
		})
		fl.markSafepoint(cid, []ssa.ValueID{argPtr})
		fl.wrapDeferInvokeIfNeeded(cid)
		return true

	case "runtime.rtRawCCallCred1":
		if v.NumArgs() != 2 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		a0 := fl.getVal(v.ArgID(1))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, a0)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv:    lir.CCC,
			Params:      []lir.ParamSpec{{TypeID: fl.tl.i32T, Sign: lir.SignUnsigned}},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.bindSingleOrTuple(v, cid)
		return true

	case "runtime.rtRawCCallCred2":
		if v.NumArgs() != 3 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		a0 := fl.getVal(v.ArgID(1))
		a1 := fl.getVal(v.ArgID(2))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, a0, a1)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: fl.tl.i32T, Sign: lir.SignUnsigned},
				{TypeID: fl.tl.i32T, Sign: lir.SignUnsigned},
			},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.bindSingleOrTuple(v, cid)
		return true

	case "runtime.rtRawCCallCred3":
		if v.NumArgs() != 4 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		a0 := fl.getVal(v.ArgID(1))
		a1 := fl.getVal(v.ArgID(2))
		a2 := fl.getVal(v.ArgID(3))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, a0, a1, a2)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: fl.tl.i32T, Sign: lir.SignUnsigned},
				{TypeID: fl.tl.i32T, Sign: lir.SignUnsigned},
				{TypeID: fl.tl.i32T, Sign: lir.SignUnsigned},
			},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.bindSingleOrTuple(v, cid)
		return true

	case "runtime.rtRawCCallCredGroups":
		if v.NumArgs() != 3 {
			return false
		}
		fnPtr := fl.getVal(v.ArgID(0))
		sz := fl.getVal(v.ArgID(1))
		listPtr := fl.getVal(v.ArgID(2))
		cid := fl.lirFn.AddValue(fl.curBlk, lir.OpCallIndirect, fl.tl.i32T, int64(lir.CCC), "", fnPtr, sz, listPtr)
		fl.lirFn.Value(cid).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetCallSig(cid, lir.FuncSig{
			CallConv: lir.CCC,
			Params: []lir.ParamSpec{
				{TypeID: fl.tl.wordT, Sign: lir.SignUnsigned},
				{TypeID: fl.tl.ptrT},
			},
			Results:     []lir.TypeID{fl.tl.i32T},
			ResultSpecs: []lir.ResultSpec{{TypeID: fl.tl.i32T, Sign: lir.SignSigned}},
		})
		fl.bindSingleOrTuple(v, cid)
		return true
	}
	return false
}
