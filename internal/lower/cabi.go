package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/cabi"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// lowerCCall lowers a C/foreign call (OpForeignCall or native CallConv OpCall):
//   - Allowlisted non-blocking C calls (or FlagNonBlock): direct zero-overhead
//     OpCall with FlagNoUnwind (no TLS lookup, no inCSince/cState, no CFence).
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
	cSym := cabi.StripCPrefix(rawSym)
	if cSym == "" {
		cSym = rawSym
	}

	resTypes := fl.dataResultTypes(v)
	argTypes := make([]goir.Type, v.NumArgs())
	for i := range argTypes {
		argTypes[i] = v.Arg(i).Type()
	}
	ls, err := fl.tl.lowerCallSig(argTypes, resTypes, cc, false)
	if err != nil {
		return err
	}

	callArgs, sretSlot := fl.prepareCallArgsAndSRet(v, ls)
	callRetType := fl.callResultType(ls)

	// Fast path 1: Allowlisted or explicitly //llgo:nonblocking C call -> direct
	// zero-overhead call (no inCSince, no TLS, no CFence, no GC safepoint).
	if v.HasFlag(goir.FlagNonBlock) || cabi.IsAllowlistedNonBlockingC(cSym) {
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, callRetType, int64(ls.sig.CallConv), cSym, callArgs...)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.Value(callID).SetPos(v.Pos())
		if ls.needsCallSig() {
			fl.lirFn.SetCallSig(callID, ls.sig)
		}
		return fl.bindCallResults(v, ls, callID, sretSlot)
	}

	// Blocking / non-allowlisted C call.
	keepAlives := fl.collectCallKeepAlives(v, callArgs[ls.paramOffset:])
	needEnter := !v.HasFlag(goir.FlagNoEnterC)
	needExit := !v.HasFlag(goir.FlagNoExitC)
	needsCFence := !v.HasFlag(goir.FlagNoCFence) && !cabi.IsNoCFenceC(cSym) &&
		(v.HasFlag(goir.FlagCWrapSafe) || (fl.pl.facts != nil && fl.pl.facts.HasCCallback()))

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

			exitCall := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall", tlsVal, mPtr)
			fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
			fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
		} else {
			fl.lirFn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
		}

		// Clear tls.suspFrame after reacquiring P and before any Go defer/resume.
		suspPtr := fl.lirFn.AddValue(bHandoff, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "tls.suspFrame", tlsVal)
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
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, callRetType, int64(ls.sig.CallConv), cSym, callArgs...)
		fl.lirFn.Value(callID).SetPos(v.Pos())
		if ls.needsCallSig() {
			fl.lirFn.SetCallSig(callID, ls.sig)
		}
		fl.markSafepoint(callID, keepAlives)

		bNorm := fl.lirFn.AddBlock()
		bUnw := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bUnw})

		if needExit {
			bExitSlow := fl.lirFn.AddBlock()
			okExit := fl.lirFn.AddValue(bNorm, lir.OpAtomicCmpXchg, fl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
			fl.lirFn.Value(okExit).AddFlags(lir.FlagLikely)
			fl.lirFn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{okExit}, []ssa.BlockID{bJoin, bExitSlow})

			exitCall := fl.lirFn.AddValue(bExitSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall", tlsVal, mPtr)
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
	siteSym := fl.pl.addGlobal(lir.Global{
		Sym:     fmt.Sprintf("%s.%s.%d$site", fl.goFn.Sym(), cSym, siteIdx),
		TypeID:  fl.tl.i32T,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Align:   4,
	})
	cfenceSym := fmt.Sprintf("%s.%s.%d$cfence", fl.goFn.Sym(), cSym, siteIdx)
	if !fl.pl.seenFuncs[cfenceSym] {
		cabi.EmitCFenceWrapper(cabi.CFenceSpec{
			CGU:         fl.pl.cgu,
			WordSize:    fl.tl.wordSize,
			AddrSize:    fl.tl.addrSize,
			VoidT:       fl.tl.voidT,
			I1T:         fl.tl.i1T,
			I32T:        fl.tl.i32T,
			PtrT:        fl.tl.ptrT,
			CFenceSym:   cfenceSym,
			CSym:        cSym,
			SiteSym:     siteSym,
			CallSig:     ls.sig,
			CallRetType: callRetType,
			NeedEnter:   needEnter,
			NeedExit:    needExit,
		})
		fl.pl.seenFuncs[cfenceSym] = true
	}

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
	fastCallID := fl.lirFn.AddValue(bFast, lir.OpCall, callRetType, int64(ls.sig.CallConv), cSym, callArgs...)
	fl.lirFn.Value(fastCallID).SetPos(v.Pos())
	if ls.needsCallSig() {
		fl.lirFn.SetCallSig(fastCallID, ls.sig)
	}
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

		exitCall := fl.lirFn.AddValue(bFastSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall", tlsVal, mPtr)
		fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fl.lirFn.SetBlock(bFastSlow, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		joinVals = append(joinVals, fastCallID, fastCallID)
	} else {
		fl.lirFn.SetBlock(bFastNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		joinVals = append(joinVals, fastCallID)
	}
	emitFastUnwind(bFastUnw)

	// Cold path: out-of-line $cfence wrapper handles setjmp fence & cState exit internally.
	coldCallID := fl.lirFn.AddValue(bCold, lir.OpCall, callRetType, int64(ls.sig.CallConv), cfenceSym, callArgs...)
	fl.lirFn.Value(coldCallID).SetPos(v.Pos())
	if ls.needsCallSig() {
		fl.lirFn.SetCallSig(coldCallID, ls.sig)
	}
	fl.markSafepoint(coldCallID, keepAlives)

	bColdNorm := fl.lirFn.AddBlock()
	bColdUnw := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bCold, lir.BlockInvoke, []ssa.ValueID{coldCallID}, []ssa.BlockID{bColdNorm, bColdUnw})
	fl.lirFn.SetBlock(bColdNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	joinVals = append(joinVals, coldCallID)

	exCold := fl.lirFn.AddValue(bColdUnw, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
	suspPtrCold := fl.lirFn.AddValue(bColdUnw, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "tls.suspFrame", tlsVal)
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
