package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/gcshadow"
	"github.com/xgo-dev/llgo/internal/lower/liveness"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// lowerNativeDefinedFunc lowers a defined C/stdcall-exported Go function
// (//export, //go:linkname ... C.* / stdcall.* with body, or //export + //llgo:stdcall)
// into:
//  1. An internal Go-ABI implementation function `<sym>$go` that runs through
//     full Stage 6 lowering, shadow GC, defer/EH, and TLS hoisting.
//  2. An exported backend-agnostic C-ABI wrapper `<sym>` carrying logical
//     CallConv (CCC / CCStdcall) and runtime C-to-Go entry/exit/unwind guards.
//     Stage 7 (internal/backend/llvm/cabi) derives all platform-specific struct
//     coercion, HFA, sret/byval, and signext/zeroext lowering.
func (pl *pkgLowerer) lowerNativeDefinedFunc(fn goir.Func, esc ipa.EscapeSummary) (int, *funcLowerMeta, error) {
	cSym := fn.Sym()
	implSym := cSym + "$go"

	// Lower the Go body as an internal Go-ABI function.
	goSig, err := pl.tl.lowerGoFuncSig(fn.Sig(), esc)
	if err != nil {
		return -1, nil, fmt.Errorf("lower %s Go impl sig: %w", cSym, err)
	}
	implSpec := lir.FuncSpec{
		Sym:     implSym,
		Sig:     goSig.sig,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrPreserveFP,
		Platform: lir.PlatformAttr{
			TargetFeatures: fn.TargetFeatures(),
		},
	}
	if fn.IsNoInline() {
		implSpec.Attr |= lir.AttrNoInline
	}
	if fn.IsNoRace() {
		implSpec.Attr |= lir.AttrNoRace
	}
	if pl.opts.Target != nil && pl.opts.Target.IsBareMetal() {
		implSpec.Attr &^= lir.AttrPreserveFP
		implSpec.Attr |= lir.AttrNoUnwind
	}

	implFn := pl.cgu.AddFunc(implSpec)
	pl.seenFuncs[implSym] = true
	implIdx := len(pl.cgu.Funcs) - 1

	meta := newFuncLowerMeta()
	fl := pl.newFuncLowerer(fn, implFn, goSig, meta)
	fl.forceGoBody = true
	if err := fl.run(); err != nil {
		return -1, nil, fmt.Errorf("lower %s impl: %w", cSym, err)
	}

	linkage := lir.LinkExternal
	vis := lir.VisDefault
	if pl.opts.HideInternalSymbols && !fn.IsExported() {
		vis = lir.VisHidden
	}
	var extraAttr lir.FuncAttr
	if fn.IsWeak() {
		linkage = lir.LinkWeak
		vis = lir.VisDefault
		extraAttr |= lir.AttrNoInline
	} else if fn.IsExported() && pl.pkg.PkgPath() != "runtime" {
		extraAttr |= lir.AttrUsed
	}
	if fn.IsNoRace() {
		extraAttr |= lir.AttrNoRace
	}
	// Scenario 1 (Exported C-ABI: //export, //go:linkname ... C.* with body,
	// //llgo:cdecl defined func):
	//   - Keeps C-to-Go runtime entry/exit/unwind guards (expectInC=0) whenever
	//     the function touches Go globals, TLS, memory/pointers, heap, calls,
	//     loops, or panics, even when marked //go:nosplit or //llgo:nonblocking.
	//   - Uses cbGuardZeroDirect ONLY when strictly proven a pure scalar
	//     register-only leaf (cannot observe Go init(), GC, or m.cState even if
	//     invoked from an unattached C thread before Go main()).
	noGuard := pl.opts.Target.IsFreestanding() || !pl.opts.GCCaps.NeedsShadowRoots || pl.pkg.PkgPath() == "runtime"
	pureLeafDirect := !noGuard && isPureScalarLeafExport(fn, implFn, meta)
	if pureLeafDirect {
		noGuard = true
		implFn.Spec.Attr &^= lir.AttrPreserveFP
		implFn.Spec.Attr |= lir.AttrNoUnwind
	}
	if err := pl.emitCToGoWrapper(cSym, implSym, &fn, fn.Sig(), fn.Sig().CallConv(), linkage, vis, extraAttr, noGuard, false, pureLeafDirect); err != nil {
		return -1, nil, fmt.Errorf("lower %s C export wrapper: %w", cSym, err)
	}
	return implIdx, meta, nil
}

func isPureScalarGoIRType(t goir.Type) bool {
	if !t.Valid() || t.IsTuple() {
		return false
	}
	switch t.Kind() {
	case goir.TypeBool,
		goir.TypeInt, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
		goir.TypeUint, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64, goir.TypeUintptr,
		goir.TypeFloat32, goir.TypeFloat64:
		return true
	}
	return false
}

// isPureScalarLeafExport strictly proves a Scenario-1 //export function is a
// pure scalar register-only leaf: zero Go globals read/written, zero pointer
// params/returns, zero memory ops, zero TLS access, zero heap allocs, zero
// panics/traps, zero safepoints, zero loops, and zero calls.
func isPureScalarLeafExport(fn goir.Func, implFn *lir.Func, meta *funcLowerMeta) bool {
	if !fn.Valid() || !fn.IsDefined() || fn.IsWeak() || fn.HasLoops() || implFn == nil || implFn.NumBlocks() == 0 {
		return false
	}
	sig := fn.Sig()
	if !sig.Valid() || sig.IsVariadic() || sig.NumResults() > 1 {
		return false
	}
	for i := range sig.NumParams() {
		if !isPureScalarGoIRType(sig.Param(i)) {
			return false
		}
	}
	for i := range sig.NumResults() {
		if !isPureScalarGoIRType(sig.Result(i)) {
			return false
		}
	}
	if meta != nil && (len(meta.rootInput.Safepoints) != 0 || len(meta.rootInput.GCRoots) != 0 || meta.hasDefer) {
		return false
	}
	for bi := range fn.NumBlocks() {
		gb := fn.BlockAt(bi)
		if gb.Kind() == goir.BlockExit {
			return false
		}
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpInitMem, goir.OpParam, goir.OpPhi,
				goir.OpConstInt, goir.OpConstFloat, goir.OpConstZero,
				goir.OpAdd, goir.OpSub, goir.OpMul, goir.OpNeg,
				goir.OpAnd, goir.OpOr, goir.OpXor, goir.OpAndNot, goir.OpShl, goir.OpShr, goir.OpNot,
				goir.OpCmpEQ, goir.OpCmpNE, goir.OpCmpLT, goir.OpCmpLE, goir.OpCmpGT, goir.OpCmpGE,
				goir.OpDiv, goir.OpRem:
			case goir.OpConvert:
				if !isPureScalarGoIRType(v.Type()) || v.NumArgs() != 1 || !isPureScalarGoIRType(v.Arg(0).Type()) {
					return false
				}
			default:
				return false
			}
		}
	}
	for bi := range implFn.NumBlocks() {
		b := implFn.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke || b.Kind() == lir.BlockUnreachable {
			return false
		}
		for vi := range b.NumValues() {
			switch b.Value(vi).Op {
			case lir.OpCall, lir.OpCallIndirect, lir.OpInlineAsm,
				lir.OpLandingPad, lir.OpResume, lir.OpSymAddr,
				lir.OpLoad, lir.OpStore, lir.OpStackAlloc,
				lir.OpAtomicLoad, lir.OpAtomicStore, lir.OpAtomicRMW, lir.OpAtomicCmpXchg,
				lir.OpMemset, lir.OpMemcpy, lir.OpMemmove, lir.OpLLVMIntrinsic:
				return false
			}
		}
	}
	return true
}

// pendingCCallbackTrampoline records a Scenario-2 internal Go->C callback
// trampoline ($ctram.cdecl / $ctram.stdcall) whose body is synthesized after
// all package functions have finalized post-shadow LIR so pure-leaf zero-guard
// classification inspects the exact lowered callee graph.
type pendingCCallbackTrampoline struct {
	wrapSym   string
	targetSym string
	goSigType goir.Type
	cc        directive.CallConv
}

// internCCallbackTrampoline reserves and returns the symbol of a deduplicated
// Scenario-2 C-callable trampoline wrapping Go-ABI function targetSym with
// calling convention cc (cdecl or stdcall). Emission is deferred to
// emitPendingCCallbackTrampolines after package function lowering completes.
func (pl *pkgLowerer) internCCallbackTrampoline(targetSym string, goSigType goir.Type, cc directive.CallConv) (string, error) {
	key := fmt.Sprintf("%s\x00%d\x00%d", targetSym, cc, goSigType.ID())
	if sym, ok := pl.trampolineSyms[key]; ok {
		return sym, nil
	}
	base := fmt.Sprintf("%s$ctram.%s", targetSym, cc.String())
	sym := base
	for n := 1; pl.seenFuncs[sym]; n++ {
		sym = fmt.Sprintf("%s.%d", base, n)
	}
	pl.seenFuncs[sym] = true
	pl.trampolineSyms[key] = sym
	pl.pendingTrampolines = append(pl.pendingTrampolines, pendingCCallbackTrampoline{
		wrapSym:   sym,
		targetSym: targetSym,
		goSigType: goSigType,
		cc:        cc,
	})
	return sym, nil
}

func emitExtractLIRPtrPath(fn *lir.Func, blk ssa.BlockID, root ssa.ValueID, path []int, ptrT lir.TypeID) ssa.ValueID {
	cur := root
	for _, idx := range path {
		curT := fn.Value(cur).Type()
		var nextT lir.TypeID
		switch curT.Kind() {
		case lir.PhysStruct:
			nextT = curT.FieldID(idx)
		case lir.PhysArray:
			nextT = curT.Elem().ID()
		default:
			nextT = ptrT
		}
		cur = fn.AddValue(blk, lir.OpSelectN, nextT, int64(idx), "", cur)
	}
	return cur
}

// emitCToGoWrapper synthesizes a backend-agnostic LIR wrapper `wrapSym` with
// logical CallConv `cc` (CCC or CCStdcall) that:
//  1. Delegates foreign-thread TLS lazy-init and m.cState save/transition to
//     `runtime.cgocallbackEnter` (marked //go:nosplit so AttachRuntimeInlineHooks
//     never strips it), returning a per-frame saved-state token for nested
//     C->Go->C->Go callbacks.
//  2. Keeps pointer-bearing parameters, return values, and unwind exception
//     payloads (`runtime.ehPayloadData(ex)`) continuously GC-enumerable under
//     precise-shadow GC before re-entering CStateInC.
//  3. Explicitly emits BOTH normal-return (`runtime.cgocallbackExit`) and
//     exceptional-unwind (`OpLandingPad` -> `runtime.cgocallbackUnwind` ->
//     `OpResume`) CFG edges for exact single state restoration.
func (pl *pkgLowerer) emitCToGoWrapper(
	wrapSym string,
	goTargetSym string,
	srcFn *goir.Func,
	sigType goir.Type,
	cc directive.CallConv,
	linkage lir.Linkage,
	vis lir.Visibility,
	extraAttr lir.FuncAttr,
	noGuard bool,
	expectInC bool,
	pureLeafDirect bool,
) error {
	if pl.seenFuncs[wrapSym] {
		return nil
	}
	paramTypes := make([]goir.Type, sigType.NumParams())
	for i := range paramTypes {
		paramTypes[i] = sigType.Param(i)
	}
	resTypes := make([]goir.Type, sigType.NumResults())
	for i := range resTypes {
		resTypes[i] = sigType.Result(i)
	}

	cSig, err := pl.tl.lowerCallSig(paramTypes, resTypes, cc, false)
	if err != nil {
		return err
	}
	goSig, err := pl.tl.lowerCallSig(paramTypes, resTypes, directive.CallConvGo, false)
	if err != nil {
		return err
	}

	calleeCanUnwind := true
	if pl.facts != nil && !pl.facts.HasPanicOnFault() {
		factsSym := strings.TrimSuffix(goTargetSym, "$go")
		if ff := pl.facts.Func(factsSym); ff.Reachable() && !ff.MayPanic() {
			calleeCanUnwind = false
		} else if goTargetSym != factsSym {
			if ff2 := pl.facts.Func(goTargetSym); ff2.Reachable() && !ff2.MayPanic() {
				calleeCanUnwind = false
			}
		}
	}
	useEH := !noGuard && calleeCanUnwind
	useNativeEH := useEH && targetUsesNativeEH(pl.opts.Target)

	wrapAttr := lir.AttrPreserveFP | extraAttr
	if pureLeafDirect || (pl.opts.Target != nil && pl.opts.Target.IsBareMetal()) {
		wrapAttr &^= lir.AttrPreserveFP
		wrapAttr |= lir.AttrNoUnwind
	} else if !noGuard && !useNativeEH && (pl.facts == nil || !pl.facts.HasPanicOnFault()) {
		wrapAttr |= lir.AttrNoUnwind
	}
	fn := pl.cgu.AddFunc(lir.FuncSpec{
		Sym:     wrapSym,
		Sig:     cSig.sig,
		Linkage: linkage,
		Vis:     vis,
		Attr:    wrapAttr,
	})
	pl.seenFuncs[wrapSym] = true
	if !noGuard {
		pl.cCallbackWrappers[wrapSym] = true
	}

	b0 := fn.AddBlock()
	allocSlot := func(size, align int64, name string) ssa.ValueID {
		if size < 1 {
			size = 1
		}
		id := fn.AddValue(b0, lir.OpStackAlloc, pl.tl.ptrT, size, name)
		if align > 1 {
			fn.Value(id).AddFlags(lir.EncodeAlignFlag(align))
		}
		return id
	}

	// 1. Bind logical LIR parameters (sret at index 0 for >64B returns, then user params).
	cParams := make([]ssa.ValueID, len(cSig.sig.Params))
	for i, ps := range cSig.sig.Params {
		name := fmt.Sprintf("p%d", i-cSig.paramOffset)
		if ps.IsSRet() {
			name = "sret"
		}
		cParams[i] = fn.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), name)
	}

	needShadow := !noGuard && pl.opts.GCCaps.NeedsShadowRoots

	// Discover GC-traceable pointer paths in parameters and direct results.
	type ptrPathRef struct {
		idx  int
		path []int
	}
	var paramPtrs, retPtrs []ptrPathRef
	if needShadow {
		for i, pt := range paramTypes {
			for _, p := range pl.tl.ptrExtractPaths(pt) {
				paramPtrs = append(paramPtrs, ptrPathRef{idx: i, path: p})
			}
		}
		if !goSig.hasSRet {
			for i, rt := range resTypes {
				for _, p := range pl.tl.ptrExtractPaths(rt) {
					retPtrs = append(retPtrs, ptrPathRef{idx: i, path: p})
				}
			}
		}
	}
	nShadowSlots := max(len(paramPtrs), len(retPtrs))

	var cbFrame ssa.ValueID
	if needShadow && nShadowSlots > 0 {
		frameSz := pl.tl.shadowHeaderSize() + int64(nShadowSlots)*pl.tl.wordSize
		cbFrame = allocSlot(frameSz, pl.tl.wordSize, "cb_gc_frame")
	}

	// 2. Runtime C-to-Go entry guard via pure-Go //go:nosplit helper.
	var savedTok, tlsVal ssa.ValueID
	if !noGuard {
		var expectArg int64
		if expectInC {
			expectArg = 1
		}
		expectVal := fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, expectArg, "")
		savedTok = fn.AddValue(b0, lir.OpCall, pl.tl.i32T, 0, "runtime.cgocallbackEnter", expectVal)
		fn.Value(savedTok).AddFlags(lir.FlagNoUnwind)
	}

	storeFrameSlot := func(blk ssa.BlockID, frame ssa.ValueID, slot int, val ssa.ValueID) {
		sp := fn.AddValue(blk, lir.OpFieldPtr, pl.tl.ptrT, pl.tl.shadowSlotOffset(int32(slot)), "", frame)
		_ = fn.AddValue(blk, lir.OpStore, pl.tl.voidT, pl.tl.wordSize, "", sp, val)
	}

	if cbFrame != ssa.NoValue {
		tlsVal = fn.AddValue(b0, lir.OpCall, pl.tl.ptrT, 0, "runtime.tlsPtr")
		fn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
		nullPtr := fn.AddValue(b0, lir.OpConstNull, pl.tl.ptrT, 0, "")
		for s := range nShadowSlots {
			if s < len(paramPtrs) {
				pr := paramPtrs[s]
				pv := emitExtractLIRPtrPath(fn, b0, cParams[pr.idx+cSig.paramOffset], pr.path, pl.tl.ptrT)
				storeFrameSlot(b0, cbFrame, s, pv)
			} else {
				storeFrameSlot(b0, cbFrame, s, nullPtr)
			}
		}
		if nShadowSlots > 4 {
			nsPtr := fn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, pl.tl.sfLayout.NSlotsOffset, "", cbFrame)
			_ = fn.AddValue(b0, lir.OpStore, pl.tl.voidT, 4, "", nsPtr, fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, int64(nShadowSlots), ""))
			nrPtr := fn.AddValue(b0, lir.OpFieldPtr, pl.tl.ptrT, pl.tl.sfLayout.NRangesOffset, "", cbFrame)
			_ = fn.AddValue(b0, lir.OpStore, pl.tl.voidT, 4, "", nrPtr, fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, 0, ""))
		}
		pushCall := fn.AddValue(b0, lir.OpCall, pl.tl.voidT, 0, gcshadow.PushHelperName(int32(nShadowSlots)), tlsVal, cbFrame)
		fn.Value(pushCall).AddFlags(lir.FlagNoUnwind)
	}

	// 3. Invoke Go implementation using Go ABI (same 64B threshold => 1:1 params).
	goRetType := pl.tl.voidT
	switch len(goSig.sig.Results) {
	case 1:
		goRetType = goSig.sig.Results[0]
	default:
		if len(goSig.sig.Results) >= 2 {
			goRetType = goSig.multiRetStruct
		}
	}
	goCallID := fn.AddValue(b0, lir.OpCall, goRetType, int64(goSig.sig.CallConv), goTargetSym, cParams...)
	if pureLeafDirect || !noGuard {
		fn.Value(goCallID).AddFlags(lir.FlagNoUnwind)
	}
	if srcFn != nil && pl.opts.DebugInfo {
		if loc := pl.mapLoc(srcFn.Loc()); loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
			fn.Value(goCallID).SetLoc(loc)
		}
	}
	if goSig.needsCallSig() {
		fn.SetCallSig(goCallID, goSig.sig)
	}

	curBlk := b0
	if useEH {
		tlsLayout := gc.TLSLayoutForTarget(pl.tl.wordSize, pl.tl.addrSize)
		ehPtr := fn.AddValue(b0, lir.OpSymAddr, pl.tl.ptrT, tlsLayout.EHPendingOffset, "runtime.gTLS")
		ehFlag := fn.AddValue(b0, lir.OpLoad, pl.tl.i32T, 4, "", ehPtr)
		zero32 := fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, 0, "")
		isUnw := fn.AddValue(b0, lir.OpICmp, pl.tl.i1T, lir.ICmpNE, "", ehFlag, zero32)
		fn.Value(isUnw).AddFlags(lir.FlagUnlikely)

		bNorm := fn.AddBlock()
		bUnw := fn.AddBlock()
		fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{isUnw}, []ssa.BlockID{bUnw, bNorm})

		// Tier-3 unwind bridge: take the pending Tier-2 exception, pop cbFrame
		// in mCStateGo, unwrap any foreign C++ exception cleanly in mCStateGo,
		// restore m.cState via cgocallbackUnwind (rooting Go *llgoException in
		// mp.cbUnwindRoot), then raise natively into C++ RAII/catch.
		ex := fn.AddValue(bUnw, lir.OpCall, pl.tl.ptrT, 0, "runtime.ehTakeUnwind")
		fn.Value(ex).AddFlags(lir.FlagNoUnwind)
		if cbFrame != ssa.NoValue {
			popCall := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.gcPop", tlsVal, cbFrame)
			fn.Value(popCall).AddFlags(lir.FlagNoUnwind)
		}
		rawEx := fn.AddValue(bUnw, lir.OpCall, pl.tl.ptrT, 0, "runtime.ehBridgePrepareNative", ex)
		fn.Value(rawEx).AddFlags(lir.FlagNoUnwind)
		unwExit := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.cgocallbackUnwind", savedTok, rawEx)
		fn.Value(unwExit).AddFlags(lir.FlagNoUnwind)
		raiseCall := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.ehBridgeRaiseNative", rawEx)
		fn.Value(raiseCall).AddFlags(lir.FlagCold)
		fn.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)

		curBlk = bNorm
	}

	// 4. Normal return exit edge: extract Go results, anchor any returned Go
	// pointers in cbFrame before popping shadow frame in CStateGo, then restore
	// m.cState via runtime.cgocallbackExit and return logical LIR results.
	var retVals []ssa.ValueID
	if !goSig.hasSRet && len(goSig.sig.Results) > 0 {
		retVals = make([]ssa.ValueID, len(goSig.sig.Results))
		if len(goSig.sig.Results) == 1 {
			retVals[0] = goCallID
		} else {
			for i, rt := range goSig.sig.Results {
				retVals[i] = fn.AddValue(curBlk, lir.OpSelectN, rt, int64(goSig.resultFieldIndex(i)), "", goCallID)
			}
		}
	}
	if cbFrame != ssa.NoValue {
		if len(retPtrs) > 0 {
			nullPtr := fn.AddValue(curBlk, lir.OpConstNull, pl.tl.ptrT, 0, "")
			for s := range nShadowSlots {
				if s < len(retPtrs) {
					rp := retPtrs[s]
					rv := emitExtractLIRPtrPath(fn, curBlk, retVals[rp.idx], rp.path, pl.tl.ptrT)
					storeFrameSlot(curBlk, cbFrame, s, rv)
				} else {
					storeFrameSlot(curBlk, cbFrame, s, nullPtr)
				}
			}
		}
		popCall := fn.AddValue(curBlk, lir.OpCall, pl.tl.voidT, 0, "runtime.gcPop", tlsVal, cbFrame)
		fn.Value(popCall).AddFlags(lir.FlagNoUnwind)
	}
	if !noGuard {
		exitCall := fn.AddValue(curBlk, lir.OpCall, pl.tl.voidT, 0, "runtime.cgocallbackExit", savedTok)
		fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
	}

	fn.SetBlock(curBlk, lir.BlockRet, retVals, nil)
	pl.populateCWrapperDebugMeta(fn, srcFn, sigType, cSig, cParams)
	return nil
}

// lowerFuncToNativeCallback lowers GoIR OpConvert(GoFunc -> NativeFunc) by
// resolving the underlying Go function symbol and emitting a C-callable
// trampoline (or returning the symbol directly when it already uses dstCC).
func (fl *funcLowerer) lowerFuncToNativeCallback(v goir.Value, srcGo goir.Value, srcT, dstT goir.Type) error {
	dstCC := dstT.CallConv()
	if srcT.IsNativeFunc() {
		fl.valMap[v.ID()] = fl.getVal(v.ArgID(0))
		return nil
	}
	cur := srcGo
	for cur.Op() == goir.OpConvert && cur.NumArgs() == 1 {
		cur = cur.Arg(0)
	}
	if cur.Op() == goir.OpConstNil || cur.Op() == goir.OpConstZero {
		fl.valMap[v.ID()] = fl.lirFn.AddValue(fl.curBlk, lir.OpConstNull, fl.tl.ptrT, 0, "")
		return nil
	}
	if cur.Op() != goir.OpFuncAddr {
		return fmt.Errorf("lower %s: converting dynamic Go function value to native %s callback is unsupported", fl.goFn.Sym(), dstCC)
	}
	sym := cur.SymName()
	targetSym := sym
	if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().IsNativeFunc() {
		if callee.Sig().CallConv() == dstCC {
			fnAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, sym)
			fl.lirFn.Value(fnAddr).AddFlags(lir.FlagFuncSym)
			fl.valMap[v.ID()] = fnAddr
			return nil
		}
		if callee.IsDefined() && !callee.IsWeak() {
			targetSym = sym + "$go"
		} else {
			return fmt.Errorf("lower %s: cannot convert external %s symbol %q to %s callback", fl.goFn.Sym(), callee.Sig().CallConv(), sym, dstCC)
		}
	}
	trampSym, err := fl.pl.internCCallbackTrampoline(targetSym, srcT, dstCC)
	if err != nil {
		return err
	}
	trampAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, trampSym)
	fl.lirFn.Value(trampAddr).AddFlags(lir.FlagFuncSym)
	fl.valMap[v.ID()] = trampAddr
	return nil
}

func newFuncLowerMeta() *funcLowerMeta {
	return &funcLowerMeta{
		deferMaskSlot: ssa.NoValue,
		rootInput: liveness.RootInput{
			GCRoots:    make(map[ssa.ValueID]bool),
			BaseOf:     make(map[ssa.ValueID]ssa.ValueID),
			Safepoints: make(map[ssa.ValueID]bool),
			KeepAlives: make(map[ssa.ValueID][]ssa.ValueID),
		},
		rootType: make(map[ssa.ValueID]goir.TypeID),
	}
}

func (pl *pkgLowerer) newFuncLowerer(fn goir.Func, lirFn *lir.Func, lsig loweredSig, meta *funcLowerMeta) *funcLowerer {
	return &funcLowerer{
		pl:             pl,
		tl:             pl.tl,
		goFn:           fn,
		lirFn:          lirFn,
		lsig:           lsig,
		meta:           meta,
		entryBlk:       make([]ssa.BlockID, fn.NumBlocks()),
		lirPredOrder:   make([][]int, fn.NumBlocks()),
		valMap:         make(map[ssa.ValueID]ssa.ValueID, fn.NumValues()),
		tupleResults:   make(map[ssa.ValueID][]ssa.ValueID),
		stackAllocSet:  make(map[ssa.ValueID]bool),
		noWBSet:        make(map[ssa.ValueID]bool),
		preAllocSlot:   make(map[ssa.ValueID]ssa.ValueID),
		preSRetSlot:    make(map[ssa.ValueID]ssa.ValueID),
		preBoxSlot:     make(map[ssa.ValueID]ssa.ValueID),
		preWordSlot:    make(map[ssa.ValueID]ssa.ValueID),
		preMapSlots:    make(map[ssa.ValueID]mapOpSlots),
		preChanSlot:    make(map[ssa.ValueID]ssa.ValueID),
		preCmpSlot:     make(map[ssa.ValueID][2]ssa.ValueID),
		blockTLS:       make(map[ssa.BlockID]ssa.ValueID),
		uintptrBaseOf:  make(map[ssa.ValueID]ssa.ValueID),
		deferByGoIRVal: make(map[ssa.ValueID]int),
	}
}
