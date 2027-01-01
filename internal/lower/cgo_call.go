package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// canElideCCallState reports whether blocking C calls in this package can
// safely omit per-M cState/exitsyscall transitions under closed-world IPA:
// no reachable `go` statement, no C-to-Go callback, no plugin host open-world,
// not package runtime, not a shared stdlib package (whose SliceHash ignores
// UsesGoSpawn), and enabled for executable stackless builds.
func (pl *pkgLowerer) canElideCCallState() bool {
	if pl.facts == nil || pl.opts.DisableSingleThreadCCallElision {
		return false
	}
	pkgPath := pl.pkg.PkgPath()
	if pkgPath == "runtime" || pl.facts.IsSharedStdPkg(pkgPath) {
		return false
	}
	caps := pl.facts.ProgramCaps()
	if caps.PluginHostOpenWorld || pl.facts.HasCCallback() || pl.facts.LoopPreemptActive() {
		return false
	}
	return (caps.RuntimeInitFlags & goir.UsesGoSpawn) == 0
}

// needsNativeCCallEH reports whether blocking C/C++ calls require a Tier-3
// native invoke/landingpad boundary (callback-capable or open-world builds on
// DWARF/SEH targets, or conservative facts == nil fallback). Pure closed-world
// C-only calls (!HasCCallback && !PluginHostOpenWorld) emit 0 landingpads.
func (pl *pkgLowerer) needsNativeCCallEH() bool {
	if !targetUsesNativeEH(pl.opts.Target) {
		return false
	}
	if pl.facts == nil {
		return true
	}
	return pl.facts.HasCCallback() || pl.facts.ProgramCaps().PluginHostOpenWorld
}

// targetSupportsAsymCBarrier reports whether spec has OS process-wide
// asymmetric memory-barrier support (Linux sys_membarrier(PRIVATE_EXPEDITED)
// or Windows FlushProcessWriteBuffers) on 64-bit threaded builds.
func targetSupportsAsymCBarrier(spec *target.Spec) bool {
	if spec == nil || spec.IsFreestanding() || spec.PtrSize() < 8 {
		return false
	}
	return spec.GOOS == "linux" || spec.GOOS == "windows"
}

// emitCCallAsymSetup prepares runtime.rtAsymCBarrier flag and m.cSlow pointer
// in entryBlk when asymmetric C-call barriers are supported on the target.
func emitCCallAsymSetup(fn *lir.Func, tl *typeLowerer, entryBlk ssa.BlockID, mPtr ssa.ValueID, tlsLayout gc.TLSLayout) (asymOn, cSlowPtr ssa.ValueID) {
	asymAddr := fn.AddValue(entryBlk, lir.OpSymAddr, tl.ptrT, 0, "runtime.rtAsymCBarrier")
	asymRaw := fn.AddValue(entryBlk, lir.OpLoad, tl.i32T, 4, "", asymAddr)
	zero32 := fn.AddValue(entryBlk, lir.OpConstInt, tl.i32T, 0, "")
	asymOn = fn.AddValue(entryBlk, lir.OpICmp, tl.i1T, lir.ICmpNE, "", asymRaw, zero32)
	fn.Value(asymOn).AddFlags(lir.FlagLikely)
	cSlowPtr = fn.AddValue(entryBlk, lir.OpFieldPtr, tl.ptrT, tlsLayout.MCSlowOffset, "m.cSlow", mPtr)
	return asymOn, cSlowPtr
}

// emitCCallEnter emits the m.cState = InC transition before a blocking C call,
// returning the call block, the safepoint anchor(s) placed strictly before the
// m.cState = InC store, and any intermediate blocks ending in mCStateInC. When
// asymTarget is true, the hot path executes a monotonic store bracketed by
// single-thread compiler fences (zero hardware barrier/atomic) with a cold
// SeqCst fallback.
func emitCCallEnter(
	fn *lir.Func,
	tl *typeLowerer,
	blk ssa.BlockID,
	cStatePtr, cInCVal, asymOn ssa.ValueID,
	needEnter, asymTarget bool,
) (bCall ssa.BlockID, enterSPs []ssa.ValueID, enterInCBlks []ssa.BlockID) {
	if !needEnter {
		return blk, nil, nil
	}
	if !asymTarget {
		st := fn.AddValue(blk, lir.OpAtomicStore, tl.voidT, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal)
		return blk, []ssa.ValueID{st}, nil
	}
	bAsym := fn.AddBlock()
	bSeq := fn.AddBlock()
	bCall = fn.AddBlock()
	fn.SetBlock(blk, lir.BlockIf, []ssa.ValueID{asymOn}, []ssa.BlockID{bAsym, bSeq})

	fPre := fn.AddValue(bAsym, lir.OpFence, tl.voidT, lir.AtomicSeqCst, "")
	fn.Value(fPre).AddFlags(lir.FlagSingleThread)
	_ = fn.AddValue(bAsym, lir.OpAtomicStore, tl.voidT, lir.AtomicMonotonic, "inCSince", cStatePtr, cInCVal)
	fPost := fn.AddValue(bAsym, lir.OpFence, tl.voidT, lir.AtomicSeqCst, "")
	fn.Value(fPost).AddFlags(lir.FlagSingleThread)
	fn.SetBlock(bAsym, lir.BlockPlain, nil, []ssa.BlockID{bCall})

	stSeq := fn.AddValue(bSeq, lir.OpAtomicStore, tl.voidT, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal)
	fn.SetBlock(bSeq, lir.BlockPlain, nil, []ssa.BlockID{bCall})
	return bCall, []ssa.ValueID{fPre, stSeq}, []ssa.BlockID{bAsym, bSeq}
}

// emitCCallExit emits the m.cState = Go normal-return transition into bJoin
// and returns the number of predecessor edges added to bJoin, the exit blocks
// that must keep the shadow frame active until m.cState returns to Go, and any
// runtime.exitsyscall call IDs emitted on slow paths.
func emitCCallExit(
	fn *lir.Func,
	tl *typeLowerer,
	bNorm, bJoin ssa.BlockID,
	cStatePtr, cSlowPtr, cInCVal, cGoVal, asymOn ssa.ValueID,
	needExit, asymTarget bool,
) (nPreds int, exitBlks []ssa.BlockID, exitCalls []ssa.ValueID) {
	if !needExit {
		fn.SetBlock(bNorm, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		return 1, nil, nil
	}
	if !asymTarget {
		bExitSlow := fn.AddBlock()
		okExit := fn.AddValue(bNorm, lir.OpAtomicCmpXchg, tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
		fn.Value(okExit).AddFlags(lir.FlagLikely)
		fn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{okExit}, []ssa.BlockID{bJoin, bExitSlow})

		exitCall := fn.AddValue(bExitSlow, lir.OpCall, tl.voidT, 0, "runtime.exitsyscall")
		fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bExitSlow, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
		return 2, []ssa.BlockID{bExitSlow}, []ssa.ValueID{exitCall}
	}
	bExitAsym := fn.AddBlock()
	bExitSeq := fn.AddBlock()
	bExitSlow := fn.AddBlock()
	fn.SetBlock(bNorm, lir.BlockIf, []ssa.ValueID{asymOn}, []ssa.BlockID{bExitAsym, bExitSeq})

	fPre := fn.AddValue(bExitAsym, lir.OpFence, tl.voidT, lir.AtomicSeqCst, "")
	fn.Value(fPre).AddFlags(lir.FlagSingleThread)
	_ = fn.AddValue(bExitAsym, lir.OpAtomicStore, tl.voidT, lir.AtomicMonotonic, "inCSince", cStatePtr, cGoVal)
	fPost := fn.AddValue(bExitAsym, lir.OpFence, tl.voidT, lir.AtomicSeqCst, "")
	fn.Value(fPost).AddFlags(lir.FlagSingleThread)
	slowVal := fn.AddValue(bExitAsym, lir.OpAtomicLoad, tl.i32T, lir.AtomicMonotonic, "m.cSlow", cSlowPtr)
	okAsym := fn.AddValue(bExitAsym, lir.OpICmp, tl.i1T, lir.ICmpEQ, "", slowVal, cGoVal)
	fn.Value(okAsym).AddFlags(lir.FlagLikely)
	fn.SetBlock(bExitAsym, lir.BlockIf, []ssa.ValueID{okAsym}, []ssa.BlockID{bJoin, bExitSlow})

	okSeq := fn.AddValue(bExitSeq, lir.OpAtomicCmpXchg, tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
	fn.Value(okSeq).AddFlags(lir.FlagLikely)
	fn.SetBlock(bExitSeq, lir.BlockIf, []ssa.ValueID{okSeq}, []ssa.BlockID{bJoin, bExitSlow})

	exitCall := fn.AddValue(bExitSlow, lir.OpCall, tl.voidT, 0, "runtime.exitsyscall")
	fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
	fn.SetBlock(bExitSlow, lir.BlockPlain, nil, []ssa.BlockID{bJoin})
	return 3, []ssa.BlockID{bExitAsym, bExitSeq, bExitSlow}, []ssa.ValueID{exitCall}
}

func (fl *funcLowerer) markNoSafepoint(ids ...ssa.ValueID) {
	if len(ids) == 0 {
		return
	}
	if fl.meta.noSafepointCalls == nil {
		fl.meta.noSafepointCalls = make(map[ssa.ValueID]bool, len(ids))
	}
	for _, id := range ids {
		fl.meta.noSafepointCalls[id] = true
	}
}

func (fl *funcLowerer) markSafepointHoldBlocks(sp ssa.ValueID, blks []ssa.BlockID) {
	if len(blks) == 0 {
		return
	}
	if fl.meta.safepointHoldBlocks == nil {
		fl.meta.safepointHoldBlocks = make(map[ssa.ValueID][]ssa.BlockID)
	}
	fl.meta.safepointHoldBlocks[sp] = append(fl.meta.safepointHoldBlocks[sp], blks...)
}

func (fl *funcLowerer) markNoEdgeSync(blks ...ssa.BlockID) {
	if len(blks) == 0 {
		return
	}
	if fl.meta.noEdgeSyncBlocks == nil {
		fl.meta.noEdgeSyncBlocks = make(map[ssa.BlockID]bool, len(blks))
	}
	for _, b := range blks {
		fl.meta.noEdgeSyncBlocks[b] = true
	}
}

func isRuntimeOrSyscallCCallPkg(pkgPath string) bool {
	return pkgPath == "runtime" ||
		strings.HasPrefix(pkgPath, "internal/runtime/") ||
		pkgPath == "syscall" ||
		strings.HasPrefix(pkgPath, "internal/syscall/")
}

func isCgoErrnoHelperSym(cSym string) bool {
	return cSym == "__errno_location" || cSym == "__error" || cSym == "_errno"
}

func (pl *pkgLowerer) shouldCountNumCgoCall(cSym string) bool {
	if pl.opts.Target != nil && pl.opts.Target.IsFreestanding() {
		return false
	}
	if pl.facts == nil || !pl.facts.UsesNumCgoCall() {
		return false
	}
	pkgPath := pl.pkg.PkgPath()
	if pl.facts.IsSharedStdPkg(pkgPath) || isRuntimeOrSyscallCCallPkg(pkgPath) || isCgoErrnoHelperSym(cSym) {
		return false
	}
	return true
}

func emitNumCgoCallBump(fn *lir.Func, tl *typeLowerer, blk ssa.BlockID) {
	cntAddr := fn.AddValue(blk, lir.OpSymAddr, tl.ptrT, 0, "runtime.rtNumCgoCalls")
	one64 := fn.AddValue(blk, lir.OpConstInt, tl.i64T, 1, "")
	rmw := fn.AddValue(blk, lir.OpAtomicRMW, tl.i64T, lir.PackAtomicRMW(lir.RMWAdd, lir.OrderMonotonic), "", cntAddr, one64)
	fn.Value(rmw).AddFlags(lir.EncodeAlignFlag(8))
}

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
//   - Standard 32/64-bit targets: float32 -> double, int8/int16 -> int32,
//     uint8/uint16/bool -> int32.
//   - 16-bit C int targets (AVR, addrSize == 2): C int is 16-bit and default C
//     double is 32-bit float, so int8 -> int16, uint8/bool -> int16, and
//     int16/uint16/float32 pass unpromoted.
func (fl *funcLowerer) promoteVariadicCArg(goT goir.Type, lirVal ssa.ValueID) ssa.ValueID {
	if fl.tl.addrSize == 2 {
		switch goT.Kind() {
		case goir.TypeInt8:
			return fl.lirFn.AddValue(fl.curBlk, lir.OpSExt, fl.tl.i16T, 0, "", lirVal)
		case goir.TypeUint8, goir.TypeBool:
			return fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.i16T, 0, "", lirVal)
		default:
			return lirVal
		}
	}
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

	if fl.pl.shouldCountNumCgoCall(cSym) && !fl.goFn.IsNoSplit() && !fl.goFn.IsNoWriteBarrier() {
		emitNumCgoCallBump(fl.lirFn, fl.tl, fl.curBlk)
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

	// Fast path 2: Closed-world single-goroutine executable with no C callbacks
	// (!UsesGoSpawn && !HasCCallback && !PluginHostOpenWorld && !shared stdlib) ->
	// elide m.cState / exitsyscall and emit plain OpCall + FlagNoUnwind (0 LP).
	keepAlives := fl.collectCallKeepAlivesFrom(v, argStart)
	if fl.pl.canElideCCallState() {
		callID := emitDirectOrIndirect(fl.curBlk)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(callID, keepAlives)
		return fl.bindCallResults(v, ls, callID, sretSlot)
	}

	// Blocking / non-allowlisted C call.
	needEnter := !v.HasFlag(goir.FlagNoEnterC)
	needExit := !v.HasFlag(goir.FlagNoExitC)
	nativeEH := fl.pl.needsNativeCCallEH()
	cfenceActive := v.HasFlag(goir.FlagCWrapSafe)
	if fl.pl.facts != nil {
		cfenceActive = fl.pl.facts.HasCCallback() || fl.pl.facts.ProgramCaps().PluginHostOpenWorld
	}
	needsCFence := nativeEH && !v.HasFlag(goir.FlagNoCFence) && (isIndirect || !directive.IsNoCFenceC(cSym)) && cfenceActive
	asymTarget := targetSupportsAsymCBarrier(fl.pl.opts.Target)

	tlsLayout := gc.TLSLayoutForTarget(fl.tl.wordSize, fl.tl.addrSize)
	tlsVal := fl.emitTLSLoad(fl.curBlk)
	mFieldPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.CurMOffset, "tls.m", tlsVal)
	mPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", mFieldPtr)
	cStatePtr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.MCStateOffset, "m.cState", mPtr)
	cGoVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, int64(gc.CStateGo), "")
	cInCVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i32T, int64(gc.CStateInC), "")
	var asymOn, cSlowPtr ssa.ValueID
	if asymTarget && (needEnter || needExit) {
		asymOn, cSlowPtr = emitCCallAsymSetup(fl.lirFn, fl.tl, fl.curBlk, mPtr, tlsLayout)
	}

	bJoin := fl.lirFn.AddBlock()

	// Helper to emit the Tier-3 native unwind boundary for a blocking C/C++
	// invoke: restore CStateGo (exitsyscall), clear tls.suspFrame, and bridge
	// the unwound native exception into Tier-2 Return-Flag via
	// runtime.ehBridgeCatchNative.
	emitFastUnwind := func(bUnw ssa.BlockID) (unwBlks []ssa.BlockID, unwNoSPCalls []ssa.ValueID) {
		unwBlks = append(unwBlks, bUnw)
		rawEx := fl.lirFn.AddValue(bUnw, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		fl.lirFn.Value(rawEx).AddFlags(lir.FlagNativeEH)

		bHandoff := fl.lirFn.AddBlock()
		if needExit {
			if asymTarget {
				exitCall := fl.lirFn.AddValue(bUnw, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall")
				fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
				unwNoSPCalls = append(unwNoSPCalls, exitCall)
				fl.lirFn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
			} else {
				bSlow := fl.lirFn.AddBlock()
				unwBlks = append(unwBlks, bSlow)
				okUnw := fl.lirFn.AddValue(bUnw, lir.OpAtomicCmpXchg, fl.tl.i1T, lir.AtomicSeqCst, "inCSince", cStatePtr, cInCVal, cGoVal)
				fl.lirFn.Value(okUnw).AddFlags(lir.FlagLikely)
				fl.lirFn.SetBlock(bUnw, lir.BlockIf, []ssa.ValueID{okUnw}, []ssa.BlockID{bHandoff, bSlow})

				exitCall := fl.lirFn.AddValue(bSlow, lir.OpCall, fl.tl.voidT, 0, "runtime.exitsyscall")
				fl.lirFn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
				unwNoSPCalls = append(unwNoSPCalls, exitCall)
				fl.lirFn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
			}
		} else {
			fl.lirFn.SetBlock(bUnw, lir.BlockPlain, nil, []ssa.BlockID{bHandoff})
		}

		// Clear tls.suspFrame after reacquiring P and bridge native unwind into Tier-2.
		suspPtr := fl.lirFn.AddValue(bHandoff, lir.OpFieldPtr, fl.tl.ptrT, tlsLayout.SuspFrameOffset, "tls.suspFrame", tlsVal)
		nullPtr := fl.lirFn.AddValue(bHandoff, lir.OpConstNull, fl.tl.ptrT, 0, "")
		_ = fl.lirFn.AddValue(bHandoff, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", suspPtr, nullPtr)

		ex := fl.lirFn.AddValue(bHandoff, lir.OpCall, fl.tl.ptrT, 0, "runtime.ehBridgeCatchNative", rawEx)
		fl.lirFn.Value(ex).AddFlags(lir.FlagNoUnwind)
		if fl.hasDefer {
			ent := fl.lirFn.AddValue(bHandoff, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
			fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
			fl.routeUnwindToDeferDrain(bHandoff, ex)
		} else {
			fl.emitDStackUnwindFromSlot(bHandoff)
			_ = fl.lirFn.AddValue(bHandoff, lir.OpResume, fl.tl.voidT, 0, "", ex)
			fl.lirFn.SetBlock(bHandoff, lir.BlockUnreachable, nil, nil)
		}
		return unwBlks, unwNoSPCalls
	}

	// Anchor GC safepoints strictly before m.cState = CStateInC so STW GC never
	// observes concurrent shadow-frame spills after detaching the M. Keep all
	// InC blocks inside the shadow region until m.cState returns to CStateGo.
	recordInCSafepoints := func(
		enterSPs []ssa.ValueID,
		enterInCBlks []ssa.BlockID,
		bCall, bNorm ssa.BlockID,
		callID ssa.ValueID,
		exitBlks []ssa.BlockID,
		exitCalls []ssa.ValueID,
		unwBlks []ssa.BlockID,
		unwNoSPCalls []ssa.ValueID,
	) {
		if len(enterSPs) == 0 {
			fl.markSafepoint(callID, keepAlives)
			return
		}
		holdBlks := make([]ssa.BlockID, 0, 2+len(exitBlks)+len(unwBlks))
		holdBlks = append(holdBlks, bCall)
		if bNorm != bCall {
			holdBlks = append(holdBlks, bNorm)
		}
		holdBlks = append(holdBlks, exitBlks...)
		holdBlks = append(holdBlks, unwBlks...)
		for _, sp := range enterSPs {
			fl.markSafepoint(sp, keepAlives)
			fl.markSafepointHoldBlocks(sp, holdBlks)
		}
		fl.markNoSafepoint(callID)
		fl.markNoSafepoint(exitCalls...)
		fl.markNoSafepoint(unwNoSPCalls...)
		fl.markNoEdgeSync(enterInCBlks...)
		fl.markNoEdgeSync(holdBlks...)
	}

	if !needsCFence {
		bCall, enterSPs, enterInCBlks := emitCCallEnter(fl.lirFn, fl.tl, fl.curBlk, cStatePtr, cInCVal, asymOn, needEnter, asymTarget)
		callID := emitDirectOrIndirect(bCall)

		if !nativeEH {
			fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
			_, exitBlks, exitCalls := emitCCallExit(fl.lirFn, fl.tl, bCall, bJoin, cStatePtr, cSlowPtr, cInCVal, cGoVal, asymOn, needExit, asymTarget)
			recordInCSafepoints(enterSPs, enterInCBlks, bCall, bCall, callID, exitBlks, exitCalls, nil, nil)
			fl.curBlk = bJoin
			return fl.bindCallResults(v, ls, callID, sretSlot)
		}

		fl.lirFn.Value(callID).AddFlags(lir.FlagNativeEH)
		bNorm := fl.lirFn.AddBlock()
		bUnw := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(bCall, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bUnw})

		_, exitBlks, exitCalls := emitCCallExit(fl.lirFn, fl.tl, bNorm, bJoin, cStatePtr, cSlowPtr, cInCVal, cGoVal, asymOn, needExit, asymTarget)
		unwBlks, unwNoSPCalls := emitFastUnwind(bUnw)
		recordInCSafepoints(enterSPs, enterInCBlks, bCall, bNorm, callID, exitBlks, exitCalls, unwBlks, unwNoSPCalls)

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

	// Fast path: 0 setjmp, balanced inCSince entry + Tier-3 native invoke + exit.
	bFastCall, fastEnterSPs, fastEnterInCBlks := emitCCallEnter(fl.lirFn, fl.tl, bFast, cStatePtr, cInCVal, asymOn, needEnter, asymTarget)
	fastCallID := emitDirectOrIndirect(bFastCall)
	fl.lirFn.Value(fastCallID).AddFlags(lir.FlagNativeEH)

	bFastNorm := fl.lirFn.AddBlock()
	bFastUnw := fl.lirFn.AddBlock()
	fl.lirFn.SetBlock(bFastCall, lir.BlockInvoke, []ssa.ValueID{fastCallID}, []ssa.BlockID{bFastNorm, bFastUnw})

	nFastPreds, fastExitBlks, fastExitCalls := emitCCallExit(fl.lirFn, fl.tl, bFastNorm, bJoin, cStatePtr, cSlowPtr, cInCVal, cGoVal, asymOn, needExit, asymTarget)
	joinVals := make([]ssa.ValueID, 0, nFastPreds+1)
	for range nFastPreds {
		joinVals = append(joinVals, fastCallID)
	}
	fastUnwBlks, fastUnwNoSPCalls := emitFastUnwind(bFastUnw)
	recordInCSafepoints(fastEnterSPs, fastEnterInCBlks, bFastCall, bFastNorm, fastCallID, fastExitBlks, fastExitCalls, fastUnwBlks, fastUnwNoSPCalls)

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
		fl.emitDStackUnwindFromSlot(bColdUnw)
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
