package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func stripCPrefix(sym string) string {
	sym = strings.TrimPrefix(sym, "C.")
	sym = strings.TrimPrefix(sym, "stdcall.")
	return sym
}

// resolveCCallSite inspects a GoIR call op and returns (isC, isIndirect, rawSym,
// cc, variadic, nFixedArgs) so entry_slots.go and lowerCCall stay in exact sync.
func (fl *funcLowerer) resolveCCallSite(v goir.Value) (isC, isIndirect bool, rawSym string, cc directive.CallConv, variadic bool, nFixed int) {
	switch v.Op() {
	case goir.OpForeignCall:
		sym := v.SymName()
		if sym == "" && v.NumArgs() > 0 {
			fnT := v.Arg(0).Type()
			cc = directive.CallConvCdecl
			if fnT.Kind() == goir.TypeFunc && fnT.IsNativeFunc() {
				cc = fnT.CallConv()
				variadic = fnT.IsVariadic()
				nFixed = fnT.NumParams()
			} else {
				nFixed = v.NumArgs() - 1
			}
			return true, true, "", cc, variadic, nFixed
		}
		cc = directive.CallConvCdecl
		if strings.HasPrefix(sym, "stdcall.") {
			cc = directive.CallConvStdcall
		}
		cSym := stripCPrefix(sym)
		if callee := fl.pl.pkg.Func(cSym); callee.Valid() && callee.Sig().IsNativeFunc() {
			cc = callee.Sig().CallConv()
			variadic = callee.Sig().IsVariadic()
			nFixed = callee.Sig().NumParams()
		} else {
			nFixed = v.NumArgs()
		}
		if v.AuxInt() > 0 {
			variadic = true
			nFixed = int(v.AuxInt() - 1)
		}
		return true, false, sym, cc, variadic, nFixed

	case goir.OpCall:
		if callee := fl.pl.pkg.Func(v.SymName()); callee.Valid() && !callee.IsDefined() && callee.Sig().IsNativeFunc() {
			return true, false, v.SymName(), callee.Sig().CallConv(), callee.Sig().IsVariadic(), callee.Sig().NumParams()
		}

	case goir.OpCallIndirect:
		if v.NumArgs() > 0 && v.Arg(0).Type().IsNativeFunc() {
			fnT := v.Arg(0).Type()
			return true, true, "", fnT.CallConv(), fnT.IsVariadic(), fnT.NumParams()
		}
	}
	return false, false, "", directive.CallConvGo, false, 0
}

// promoteVariadicCArg applies ISO C default argument promotions (C11 6.5.2.2p6)
// for variadic actual arguments beyond the fixed parameter prefix:
//   - float32 -> double (OpFPExt)
//   - int8 / int16 -> int32 (OpSExt)
//   - uint8 / uint16 / bool -> int32 (OpZExt)
func (fl *funcLowerer) promoteVariadicCArg(goT goir.Type, lirVal ssa.ValueID) ssa.ValueID {
	switch goT.Kind() {
	case goir.TypeFloat32:
		return fl.lirFn.AddValue(fl.curBlk, lir.OpFPExt, fl.tl.f64T, 0, "", lirVal)
	case goir.TypeInt8, goir.TypeInt16:
		return fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, fl.tl.i32T, 0, "", lirVal)
	case goir.TypeUint8, goir.TypeUint16, goir.TypeBool:
		return fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.i32T, 0, "", lirVal)
	default:
		return lirVal
	}
}

// lowerCCall lowers a direct or indirect C/foreign call (OpForeignCall or
// native CallConv OpCall / OpCallIndirect) into clean,
// backend-agnostic LIR with logical CallConv (CCC / CCStdcall), leaving all
// target-specific struct coercion, HFA, sret/byval, and signext/zeroext
// classification to Stage 7 (internal/backend/llvm/cabi):
//   - Allowlisted non-blocking C calls (or FlagNonBlock): direct zero-overhead
//     call with FlagNoUnwind (no TLS lookup, no inCSince/cState, no CFence).
//   - Blocking / non-allowlisted C calls:
//   - Single-state-word inCSince/cState entry (atomic.store seq_cst 1) and
//     balanced exit (atomic.cmpxchg seq_cst 1->0 + cold runtime.exitsyscall)
//     on BOTH normal return AND exceptional unwind (OpLandingPad -> OpResume
//     or defer unwind cleanup).
//   - Optional per-site 4-byte epoch CFence guard (SATURATED = 0xFFFF_FFFF
//     never wraps; safe fast path executes 0 setjmp, cold path calls $cfence).
//   - Honors NewGen's Call-Boundary Root-Handoff ABI Contract by registering
//     traceable Go base roots of all pointer/uintptr arguments in KeepAlives.
func (fl *funcLowerer) lowerCCall(v goir.Value, rawSym string, cc directive.CallConv) error {
	_, isIndirect, _, _, variadic, nFixed := fl.resolveCCallSite(v)
	cSym := ""
	if !isIndirect {
		cSym = stripCPrefix(rawSym)
		if cSym == "" {
			cSym = rawSym
		}
	}

	argStart := 0
	var calleePtr ssa.ValueID
	if isIndirect {
		argStart = 1
		calleePtr = fl.getVal(v.ArgID(0))
	}

	nActual := max(v.NumArgs()-argStart, 0)
	if !variadic || nFixed > nActual {
		nFixed = nActual
	}
	resTypes := fl.dataResultTypes(v)

	// When variadic, lir.FuncSig.Params holds ONLY the fixed prefix (len(Params)
	// is the fixed prefix count); actual callArgs carry all fixed + variadic args.
	fixedArgTypes := make([]goir.Type, nFixed)
	for i := range nFixed {
		fixedArgTypes[i] = v.Arg(argStart + i).Type()
	}
	ls, err := fl.tl.lowerCallSig(fixedArgTypes, resTypes, cc, variadic)
	if err != nil {
		return err
	}

	callArgs := make([]ssa.ValueID, 0, nActual+ls.paramOffset)
	var sretSlot ssa.ValueID
	if ls.hasSRet {
		sretSlot = fl.resolveSRetSlot(v, ls)
		callArgs = append(callArgs, sretSlot)
	}
	for i := range nActual {
		goArg := v.Arg(argStart + i)
		argVal := fl.getVal(v.ArgID(argStart + i))
		if ls.sig.Variadic && i >= nFixed {
			argVal = fl.promoteVariadicCArg(goArg.Type(), argVal)
		}
		callArgs = append(callArgs, argVal)
	}
	callRetType := fl.callResultType(ls)

	emitDirectOrIndirect := func(blk ssa.BlockID) ssa.ValueID {
		var cid ssa.ValueID
		if isIndirect {
			indArgs := make([]ssa.ValueID, 0, 1+len(callArgs))
			indArgs = append(indArgs, calleePtr)
			indArgs = append(indArgs, callArgs...)
			cid = fl.lirFn.AddValue(blk, lir.OpCallIndirect, callRetType, int64(ls.sig.CallConv), "", indArgs...)
		} else {
			cid = fl.lirFn.AddValue(blk, lir.OpCall, callRetType, int64(ls.sig.CallConv), cSym, callArgs...)
		}
		fl.setValDebug(cid, v)
		if ls.needsCallSig() || isIndirect {
			fl.lirFn.SetCallSig(cid, ls.sig)
		}
		return cid
	}

	// Fast path 1: Allowlisted, explicitly //llgo:nonblocking, or freestanding
	// (bare-metal or WebAssembly) C call -> direct zero-overhead call (no
	// inCSince, no TLS, no CFence, no DWARF EH landingpad, no GC safepoint).
	calleeNonBlock := false
	if !isIndirect {
		if callee := fl.pl.pkg.Func(cSym); callee.Valid() && callee.Policy()&goir.PolicyNonBlocking != 0 {
			calleeNonBlock = true
		}
	}
	if v.HasFlag(goir.FlagNonBlock) || calleeNonBlock || (!isIndirect && directive.IsAllowlistedNonBlockingC(cSym)) || (fl.pl.opts.Target != nil && fl.pl.opts.Target.IsFreestanding()) {
		callID := emitDirectOrIndirect(fl.curBlk)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		return fl.bindCallResults(v, ls, callID, sretSlot)
	}

	// Blocking / non-allowlisted C call.
	keepAlives := fl.collectCallKeepAlivesFrom(v, argStart)
	needEnter := !v.HasFlag(goir.FlagNoEnterC)
	needExit := !v.HasFlag(goir.FlagNoExitC)
	cfenceActive := v.HasFlag(goir.FlagCWrapSafe)
	if fl.pl.facts != nil {
		cfenceActive = fl.pl.facts.HasCCallback() || fl.pl.facts.ProgramCaps().PluginHostOpenWorld
	}
	needsCFence := !v.HasFlag(goir.FlagNoCFence) && (isIndirect || !directive.IsNoCFenceC(cSym)) && cfenceActive

	tlsLayout := gc.TLSLayoutForTarget(fl.tl.wordSize, fl.tl.addrSize)
	tlsVal := fl.emitTLSLoad(fl.curBlk)
	mFieldPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.CurMOffset, "tls.m", tlsVal)
	mPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", mFieldPtr)
	cStatePtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.MCStateOffset, "m.cState", mPtr)
	cGoVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, int64(gc.CStateGo), "")
	cInCVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, int64(gc.CStateInC), "")

	bJoin := fl.lirFn.AddBlock()

	// Helper to emit the unwind exit transition for a blocking C invoke that
	// entered cInC (CAS 1->0, exitsyscall slow path, clear tls.suspFrame, and
	// balanced exRootSlot handoff when NeedsShadowRoots is active).
	emitFastUnwind := func(bUnw ssa.BlockID) {
		ex := fl.lirFn.AddValue(bUnw, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		if fl.pl.opts.GCCaps.NeedsShadowRoots {
			exData := fl.lirFn.AddValue(bUnw, lir.OpCall, fl.tl.ptrT, 0, "runtime.ehPayloadData", ex)
			fl.lirFn.Value(exData).AddFlags(lir.FlagNoUnwind)
			exSlotPtr := fl.lirFn.AddValue(bUnw, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.shadowHeaderSize(), "", fl.exRootSlot)
			_ = fl.lirFn.AddValue(bUnw, lir.OpStore, fl.tl.voidT, fl.tl.wordSize, "", exSlotPtr, exData)
			pushEx := fl.lirFn.AddValue(bUnw, lir.OpCall, fl.tl.voidT, 0, "runtime.gcPush1", tlsVal, fl.exRootSlot)
			fl.lirFn.Value(pushEx).AddFlags(lir.FlagNoUnwind)
		}

		bHandoff := fl.lirFn.AddBlock()
		if needExit {
			bSlow := fl.lirFn.AddBlock()
			okUnw := fl.lirFn.AddValue(bUnw, lir.OpAtomicCmpXchg, fl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
			fl.lirFn.Value(okUnw).AddFlags(lir.FlagLikely)
			fl.lirFn.SetBlock(bUnw, lir.BlockIf, []ssa.ValueID{okUnw}, []ssa.BlockID{bHandoff, bSlow})

			exitCall := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall")
			fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
		} else {
			fl.lirFn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
		}

		// Clear tls.suspFrame after reacquiring P and before any Go defer/resume.
		suspPtr := fl.lirFn.AddValue(bHandoff, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.SuspFrameOffset, "tls.suspFrame", tlsVal)
		nullPtr := fl.lirFn.AddValue(bHandoff, lir.OpConstNull, fl.tl.ptrT, 0, "")
		_ = fl.lirFn.AddValue(bHandoff, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", suspPtr, nullPtr)

		if fl.hasDefer {
			ent := fl.lirFn.AddValue(bHandoff, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
			fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		}
		if fl.pl.opts.GCCaps.NeedsShadowRoots {
			popEx := fl.lirFn.AddValue(bHandoff, lir.OpCall, fl.tl.voidT, 0, "runtime.gcPop", tlsVal, fl.exRootSlot)
			fl.lirFn.Value(popEx).AddFlags(lir.FlagNoUnwind)
		}
		if fl.hasDefer {
			fl.routeUnwindToDeferDrain(bHandoff, ex)
		} else {
			_ = fl.lirFn.AddValue(bHandoff, lir.OpResume, fl.tl.voidT, 0, "", ex)
			fl.lirFn.SetBlock(bHandoff, lir.BlockUnreachable, nil, nil)
		}
	}

	if !needsCFence {
		if needEnter {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicStore, fl.tl.voidT, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal)
		}
		callID := emitDirectOrIndirect(fl.curBlk)
		fl.markSafepoint(callID, keepAlives)

		bNorm := fl.lirFn.AddBlock()
		bUnw := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bUnw})

		if needExit {
			bExitSlow := fl.lirFn.AddBlock()
			okExit := fl.lirFn.AddValue(bNorm, lir.OpAtomicCmpXchg, fl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
			fl.lirFn.Value(okExit).AddFlags(lir.FlagLikely)
			fl.lirFn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{okExit}, []ssa.BlockID{bJoin, bExitSlow})

			exitCall := fl.lirFn.AddValue(bExitSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall")
			fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fl.lirFn.SetBlock(bExitSlow, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		} else {
			fl.lirFn.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		}

		emitFastUnwind(bUnw)

		fl.curBlk = bJoin
		return fl.bindCallResults(v, ls, callID, sretSlot)
	}

	// Blocking C call WITH per-site 4-byte epoch CFence guard:
	// fastPath(site, tok) = (tok != 0xFFFF_FFFF && site == tok).
	fl.pl.cfenceSiteCount++
	siteIdx := fl.pl.cfenceSiteCount
	siteLabel := cSym
	if isIndirect {
		siteLabel = "indirect"
	}
	siteSym := fl.pl.addGlobal(lir.Global{
		Sym:     fmt.Sprintf("%s.%s.%d$site", fl.goFn.Sym(), siteLabel, siteIdx),
		TypeID:  fl.tl.i32T,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Align:   4,
	})
	cfenceSym := fmt.Sprintf("%s.%s.%d$cfence", fl.goFn.Sym(), siteLabel, siteIdx)
	coldArgs := callArgs
	coldParamTypes := make([]lir.TypeID, 0, len(callArgs)+1)
	if isIndirect {
		coldArgs = make([]ssa.ValueID, 0, 1+len(callArgs))
		coldArgs = append(coldArgs, calleePtr)
		coldArgs = append(coldArgs, callArgs...)
		coldParamTypes = append(coldParamTypes, fl.tl.ptrT)
	}
	for _, a := range callArgs {
		coldParamTypes = append(coldParamTypes, fl.lirFn.Value(a).TypeID)
	}
	fl.pl.emitCFenceWrapper(cfenceSym, cSym, isIndirect, siteSym, ls.sig, coldParamTypes, callRetType, needEnter, needExit)

	siteAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, siteSym)
	tokAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, "__llgo_cfence_safe_token")
	siteVal := fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicLoad, fl.tl.i32T, lir.AtomicSeqCst, "", siteAddr)
	tokVal := fl.lirFn.AddValue(fl.curBlk, lir.OpAtomicLoad, fl.tl.i32T, lir.AtomicSeqCst, "", tokAddr)
	satVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, -1, "") // 0xFFFF_FFFF SATURATED
	unsat := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpNE, "", tokVal, satVal)
	eqTok := fl.lirFn.AddValue(fl.curBlk, lir.OpICmp, fl.tl.i1T, lir.ICmpEQ, "", siteVal, tokVal)
	fastOK := fl.lirFn.AddValue(fl.curBlk, lir.OpAnd, fl.tl.i1T, 0, "", unsat, eqTok)
	fl.lirFn.Value(fastOK).AddFlags(lir.FlagLikely)

	bFast := fl.lirFn.AddBlock()
	bCold := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(fl.curBlk, lir.BlockIf, []ssa.ValueID{fastOK}, []ssa.BlockID{bFast, bCold})

	// Fast path: 0 setjmp, single-state-word inCSince entry + invoke + balanced exit.
	if needEnter {
		_ = fl.lirFn.AddValue(bFast, lir.OpAtomicStore, fl.tl.voidT, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal)
	}
	fastCallID := emitDirectOrIndirect(bFast)
	fl.markSafepoint(fastCallID, keepAlives)

	bFastNorm := fl.lirFn.AddBlock()
	bFastUnw := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bFast, lir.BlockInvoke, []ssa.ValueID{fastCallID}, []ssa.BlockID{bFastNorm, bFastUnw})

	var joinVals []ssa.ValueID
	if needExit {
		bFastSlow := fl.lirFn.AddBlock()
		okExit := fl.lirFn.AddValue(bFastNorm, lir.OpAtomicCmpXchg, fl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
		fl.lirFn.Value(okExit).AddFlags(lir.FlagLikely)
		fl.lirFn.SetBlock(bFastNorm, lir.BlockIf, []ssa.ValueID{okExit}, []ssa.BlockID{bJoin, bFastSlow})

		exitCall := fl.lirFn.AddValue(bFastSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall")
		fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetBlock(bFastSlow, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		joinVals = append(joinVals, fastCallID, fastCallID)
	} else {
		fl.lirFn.SetBlock(bFastNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		joinVals = append(joinVals, fastCallID)
	}
	emitFastUnwind(bFastUnw)

	// Cold path: out-of-line $cfence wrapper handles setjmp fence & cState exit internally.
	coldCallID := fl.lirFn.AddValue(bCold, lir.OpCall, callRetType, int64(lir.CCGo), cfenceSym, coldArgs...)
	fl.setValDebug(coldCallID, v)
	fl.markSafepoint(coldCallID, keepAlives)

	bColdNorm := fl.lirFn.AddBlock()
	bColdUnw := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bCold, lir.BlockInvoke, []ssa.ValueID{coldCallID}, []ssa.BlockID{bColdNorm, bColdUnw})
	fl.lirFn.SetBlock(bColdNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	joinVals = append(joinVals, coldCallID)

	exCold := fl.lirFn.AddValue(bColdUnw, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
	suspPtrCold := fl.lirFn.AddValue(bColdUnw, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.SuspFrameOffset, "tls.suspFrame", tlsVal)
	nullPtrCold := fl.lirFn.AddValue(bColdUnw, lir.OpConstNull, fl.tl.ptrT, 0, "")
	_ = fl.lirFn.AddValue(bColdUnw, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", suspPtrCold, nullPtrCold)
	if fl.hasDefer {
		ent := fl.lirFn.AddValue(bColdUnw, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, exCold)
		fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		fl.routeUnwindToDeferDrain(bColdUnw, exCold)
	} else {
		_ = fl.lirFn.AddValue(bColdUnw, lir.OpResume, fl.tl.voidT, 0, "", exCold)
		fl.lirFn.SetBlock(bColdUnw, lir.BlockUnreachable, nil, nil)
	}

	fl.curBlk = bJoin
	finalCallID := fastCallID
	if callRetType != fl.tl.voidT {
		finalCallID = fl.lirFn.AddValue(bJoin, lir.OpPhi, callRetType, 0, "", joinVals...)
	}
	return fl.bindCallResults(v, ls, finalCallID, sretSlot)
}
