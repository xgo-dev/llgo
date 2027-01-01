package lower

import (
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// emitCFenceWrapper emits the out-of-line cold `$cfence` helper called when a
// blocking C call site has not yet matched `__llgo_cfence_safe_token`. It uses
// Go calling convention externally so direct, indirect, and variadic C calls
// share one uniform cold wrapper, performs balanced inCSince entry/exit
// (including unwind cleanup) using canonical gc.TLSLayoutForTarget offsets,
// and caches the current safe epoch token into siteSym so subsequent calls
// take the zero-setjmp fast path.
func (pl *pkgLowerer) emitCFenceWrapper(
	cfenceSym string,
	cSym string,
	isIndirect bool,
	siteSym string,
	callSig lir.FuncSig,
	wrapParamTypes []lir.TypeID,
	callRetType lir.TypeID,
	needEnter bool,
	needExit bool,
) {
	if pl.seenFuncs[cfenceSym] {
		return
	}
	tlsLayout := gc.TLSLayoutForTarget(pl.tl.wordSize, pl.tl.addrSize)

	var wrapResults []lir.TypeID
	if callRetType != pl.tl.voidT {
		wrapResults = []lir.TypeID{callRetType}
	}
	wrapParams := make([]lir.ParamSpec, len(wrapParamTypes))
	for i, tid := range wrapParamTypes {
		wrapParams[i] = lir.ParamSpec{TypeID: tid}
	}
	wrapSig := lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   wrapParams,
		Results:  wrapResults,
	}
	fn := pl.cgu.AddFunc(lir.FuncSpec{
		Sym:     cfenceSym,
		Sig:     wrapSig,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrCold | lir.AttrNoInline | lir.AttrPreserveFP,
	})
	pl.seenFuncs[cfenceSym] = true

	b0 := fn.AddBlock()
	paramVals := make([]ssa.ValueID, len(wrapSig.Params))
	for i, ps := range wrapSig.Params {
		paramVals[i] = fn.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), "")
	}

	tlsVal := fn.AddValue(b0, lir.OpCall, pl.tl.ptrT, 0, "runtime.tlsPtr")
	fn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
	var savedGCFrame ssa.ValueID
	if pl.opts.GCCaps.NeedsShadowRoots {
		savedGCFrame = fn.AddValue(b0, lir.OpLoad, pl.tl.ptrT, pl.tl.addrSize, "", tlsVal)
	}
	mFieldPtr := fn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, tlsLayout.CurMOffset, "tls.m", tlsVal)
	mPtr := fn.AddValue(b0, lir.OpLoad, pl.tl.ptrT, pl.tl.addrSize, "", mFieldPtr)
	cStatePtr := fn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, tlsLayout.MCStateOffset, "m.cState", mPtr)
	cGoVal := fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, int64(gc.CStateGo), "")
	cInCVal := fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, int64(gc.CStateInC), "")

	if needEnter {
		_ = fn.AddValue(b0, lir.OpAtomicStore, pl.tl.voidT, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal)
	}
	var callID ssa.ValueID
	if isIndirect {
		callID = fn.AddValue(b0, lir.OpCallIndirect, callRetType, int64(callSig.CallConv), "", paramVals...)
		fn.SetCallSig(callID, callSig)
	} else {
		callID = fn.AddValue(b0, lir.OpCall, callRetType, int64(callSig.CallConv), cSym, paramVals...)
		if callSig.CallConv.Spec().RequiresExplicitCallSig || callSig.Variadic {
			fn.SetCallSig(callID, callSig)
		} else {
			for _, p := range callSig.Params {
				if p.IsSRet() || p.IsByVal() {
					fn.SetCallSig(callID, callSig)
					break
				}
			}
		}
	}

	fn.Value(callID).AddFlags(lir.FlagNativeEH)
	bNorm := fn.AddBlock()
	bUnw := fn.AddBlock()
	fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bUnw})

	bAfterExit := fn.AddBlock()
	asymTarget := targetSupportsAsymCBarrier(pl.opts.Target)
	if needExit {
		if asymTarget {
			exitCall := fn.AddValue(bNorm, lir.OpCall, pl.tl.voidT, 0, "runtime.exitsyscall")
			fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fn.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bAfterExit})
		} else {
			bExitSlow := fn.AddBlock()
			okExit := fn.AddValue(bNorm, lir.OpAtomicCmpXchg, pl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
			fn.Value(okExit).AddFlags(lir.FlagLikely)
			fn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{okExit}, []ssa.BlockID{bAfterExit, bExitSlow})

			exitCall := fn.AddValue(bExitSlow, lir.OpCall, pl.tl.voidT, 0, "runtime.exitsyscall")
			fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fn.SetBlock(bExitSlow, lir.BlockPlain, nil, []ssa.BlockID{bAfterExit})
		}
	} else {
		fn.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bAfterExit})
	}

	// Promote this call site's epoch to the current safe token unless saturated.
	tokAddr := fn.AddValue(bAfterExit, lir.OpSymAddr, pl.tl.ptrT, 0, "__llgo_cfence_safe_token")
	tokVal := fn.AddValue(bAfterExit, lir.OpAtomicLoad, pl.tl.i32T, lir.AtomicSeqCst, "", tokAddr)
	satVal := fn.AddValue(bAfterExit, lir.OpConstInt, pl.tl.i32T, -1, "")
	unsat := fn.AddValue(bAfterExit, lir.OpICmp, pl.tl.i1T, lir.ICmpNE, "", tokVal, satVal)
	bStoreSite := fn.AddBlock()
	bRet := fn.AddBlock()
	fn.SetBlock(bAfterExit, lir.BlockIf, []ssa.ValueID{unsat}, []ssa.BlockID{bStoreSite, bRet})

	siteAddr := fn.AddValue(bStoreSite, lir.OpSymAddr, pl.tl.ptrT, 0, siteSym)
	_ = fn.AddValue(bStoreSite, lir.OpAtomicStore, pl.tl.voidT, lir.AtomicSeqCst, "", siteAddr, tokVal)
	fn.SetBlock(bStoreSite, lir.BlockPlain, nil, []ssa.BlockID{bRet})

	if callRetType != pl.tl.voidT {
		fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{callID}, nil)
	} else {
		fn.SetBlock(bRet, lir.BlockRet, nil, nil)
	}

	rawEx := fn.AddValue(bUnw, lir.OpLandingPad, pl.tl.ptrT, 0, "__llgo_eh_personality")
	fn.Value(rawEx).AddFlags(lir.FlagNativeEH)
	if savedGCFrame != ssa.NoValue {
		_ = fn.AddValue(bUnw, lir.OpStore, pl.tl.voidT, pl.tl.addrSize, "", tlsVal, savedGCFrame)
	}
	bUnwDone := fn.AddBlock()
	if needExit {
		if asymTarget {
			exitCall := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.exitsyscall")
			fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bUnwDone})
		} else {
			bUnwSlow := fn.AddBlock()
			okUnw := fn.AddValue(bUnw, lir.OpAtomicCmpXchg, pl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
			fn.Value(okUnw).AddFlags(lir.FlagLikely)
			fn.SetBlock(bUnw, lir.BlockIf, []ssa.ValueID{okUnw}, []ssa.BlockID{bUnwDone, bUnwSlow})

			exitCall := fn.AddValue(bUnwSlow, lir.OpCall, pl.tl.voidT, 0, "runtime.exitsyscall")
			fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fn.SetBlock(bUnwSlow, lir.BlockPlain, nil, []ssa.BlockID{bUnwDone})
		}
	} else {
		fn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bUnwDone})
	}

	suspPtr := fn.AddValue(bUnwDone, lir.OpFieldPtr, pl.tl.ptrT, tlsLayout.SuspFrameOffset, "tls.suspFrame", tlsVal)
	nullPtr := fn.AddValue(bUnwDone, lir.OpConstNull, pl.tl.ptrT, 0, "")
	_ = fn.AddValue(bUnwDone, lir.OpStore, pl.tl.voidT, pl.tl.addrSize, "", suspPtr, nullPtr)
	ex := fn.AddValue(bUnwDone, lir.OpCall, pl.tl.ptrT, 0, "runtime.ehBridgeCatchNative", rawEx)
	fn.Value(ex).AddFlags(lir.FlagNoUnwind)
	_ = fn.AddValue(bUnwDone, lir.OpResume, pl.tl.voidT, 0, "", ex)
	fn.SetBlock(bUnwDone, lir.BlockUnreachable, nil, nil)
}
