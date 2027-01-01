package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

const (
	freestandingEHUnwindSym = "runtime.ehUnwindPtr"
	freestandingEHDepthSym  = "runtime.ehCallDepth"
)

func ehSlotSizeForTarget(spec *target.Spec, wordSize, addrSize int64) int64 {
	if spec != nil && spec.UsesReturnFlagEH() && wordSize <= 4 {
		if addrSize == 2 {
			return 16
		}
		return 32
	}
	return 64
}

// lowerFreestandingEH rewrites all DWARF/Itanium EH constructs (BlockInvoke,
// OpLandingPad, OpResume) and unwinding calls on targets where
// target.Spec.UsesReturnFlagEH() is true (Wasm, bare-metal, and non-amd64
// Windows) into portable return-flag unwinding backed by the globals
// runtime.ehUnwindPtr and runtime.ehCallDepth.
//
// Functions proven not to unwind and not participating in recover() frame
// depth tracking are left completely untouched (zero overhead), and every
// function receives lir.AttrNoUnwind so LLVM emits zero unwind tables, zero
// Wasm EH proposals, and zero C++ ABI personalities.
func lowerFreestandingEH(
	cgu *lir.CGU,
	pkg *goir.Package,
	facts *ipa.ProgramFacts,
	opts Options,
	mayRecover map[string]bool,
) {
	if cgu == nil || opts.Target == nil || !opts.Target.UsesReturnFlagEH() {
		return
	}
	types := ensureFreestandingEHTypes(cgu)
	usedUnwindPtr := false
	usedCallDepth := false

	for fnIdx, preFn := range cgu.Funcs {
		if preFn == nil || preFn.NumBlocks() == 0 {
			continue
		}
		preFn.Spec.Attr |= lir.AttrNoUnwind
		if preFn.Spec.Linkage == lir.LinkAvailableExternally {
			continue
		}
		if isFreestandingEHInternalSym(preFn.Spec.Sym) {
			continue
		}
		var goFn goir.Func
		if pkg != nil {
			goFn = pkg.Func(preFn.Spec.Sym)
		}
		trackDepth := shouldTrackFreestandingDepth(pkg, preFn, goFn, facts, mayRecover)
		hasEH, hasUnwindCall := scanFreestandingEHNeeds(preFn, facts)
		if !hasEH && !hasUnwindCall && !trackDepth {
			continue
		}
		postFn, uPtr, uDepth := rewriteFuncFreestandingEH(cgu, preFn, types, facts, trackDepth)
		cgu.Funcs[fnIdx] = postFn
		if uPtr {
			usedUnwindPtr = true
		}
		if uDepth {
			usedCallDepth = true
		}
	}

	if pkg == nil || pkg.PkgPath() != "runtime" {
		if usedUnwindPtr {
			ensureFreestandingExternGlobal(cgu, freestandingEHUnwindSym, types.ptrT, types.ptrAlign)
		}
		if usedCallDepth {
			ensureFreestandingExternGlobal(cgu, freestandingEHDepthSym, types.i32T, types.i32Align)
		}
	}
}

type freestandingEHTypes struct {
	voidT    lir.TypeID
	i1T      lir.TypeID
	i32T     lir.TypeID
	ptrT     lir.TypeID
	ptrAlign int64
	i32Align int64
}

func ensureFreestandingEHTypes(cgu *lir.CGU) freestandingEHTypes {
	ptrAlign := cgu.AddrSize
	i32Align := int64(4)
	if cgu.AddrSize == 2 {
		ptrAlign = 1
		i32Align = 1
	}
	var t freestandingEHTypes
	t.ptrAlign = ptrAlign
	t.i32Align = i32Align
	for i := 0; i < cgu.NumTypes(); i++ {
		tid := lir.TypeID(i)
		pt := cgu.Type(tid)
		switch pt.Kind() {
		case lir.PhysVoid:
			if t.voidT == 0 {
				t.voidT = tid
			}
		case lir.PhysI1:
			if t.i1T == 0 {
				t.i1T = tid
			}
		case lir.PhysI32:
			if t.i32T == 0 && pt.Align() == i32Align {
				t.i32T = tid
			}
		case lir.PhysPtr:
			if t.ptrT == 0 && pt.Align() == ptrAlign {
				t.ptrT = tid
			}
		}
	}
	if t.voidT == 0 {
		t.voidT = cgu.AddType(lir.PhysVoid, 0, 1)
	}
	if t.i1T == 0 {
		t.i1T = cgu.AddType(lir.PhysI1, 1, 1)
	}
	if t.i32T == 0 {
		t.i32T = cgu.AddType(lir.PhysI32, 4, i32Align)
	}
	if t.ptrT == 0 {
		t.ptrT = cgu.AddType(lir.PhysPtr, cgu.AddrSize, ptrAlign)
	}
	return t
}

func ensureFreestandingExternGlobal(cgu *lir.CGU, sym string, tid lir.TypeID, align int64) {
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == sym {
			return
		}
	}
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:        sym,
		TypeID:     tid,
		Linkage:    lir.LinkExternal,
		ExternDecl: true,
		Align:      int32(align),
	})
}

func isFreestandingEHInternalSym(sym string) bool {
	switch sym {
	case "runtime.ehRaisePanicVal",
		"runtime.gopanic",
		"runtime.ehRaiseGoexit",
		"runtime.ehRethrow",
		"runtime.ehCheckUncaught",
		"runtime.ehPrintPanicVal",
		"runtime.ehWriteStr",
		"runtime.ehWriteBytes",
		"runtime.ehWriteUint",
		"runtime.ehWriteInt",
		"runtime.ehWriteHex",
		"runtime.ehWriteFloat32",
		"runtime.ehWriteFloat64",
		"runtime.ehWriteComplex64",
		"runtime.ehWriteComplex128",
		"runtime.ehWriteIndented",
		"runtime.ehWriteIndentedStr",
		"runtime.ehEnterLpad", "__llgo_eh_enter_lpad",
		"runtime.ehEndCatch", "__llgo_eh_end_catch",
		"runtime.ehPersonality", "__llgo_eh_personality",
		"runtime.ehUnwindResume", "_Unwind_Resume",
		"runtime.gorecover",
		"runtime.gorecoverDefer",
		"runtime.ehRecoverDirect",
		"runtime.ehAllocException",
		"runtime.ehFreeException",
		"runtime.ehLinkInFlight",
		"runtime.ehUnlinkInFlight",
		"runtime.ehReleaseEx",
		"runtime.ehCatchGoexit",
		"runtime.ehCatchStepResume",
		"runtime.ehFinishOrCrashUnwind",
		"runtime.ehUnlinkAndCrashUncaught",
		"runtime.ehSaveAndClear",
		"runtime.ehRestore",
		"runtime.ehScanRoots",
		"runtime.ehScanPanicPtr",
		"runtime.ehActivePanicPtr",
		"runtime.ehInUnwind",
		"runtime.ehIsGoException",
		"runtime.ehIsFaultException",
		"runtime.ehGetSlot",
		"runtime.ehSetSlot",
		"runtime.ehGetPanic",
		"runtime.ehSetPanic",
		"runtime.ehTryPauseStepResume",
		"runtime.ehHasWorkAndSchedule":
		return true
	}
	return false
}

func isFreestandingNonUnwindingCall(v *lir.Value, facts *ipa.ProgramFacts) bool {
	if v.HasFlag(lir.FlagNoUnwind) {
		return true
	}
	if v.Op != lir.OpCall {
		return false
	}
	sym := v.AuxSym
	if sym == "" {
		return false
	}
	if strings.HasPrefix(sym, "llvm.") ||
		strings.HasPrefix(sym, "wasi_snapshot_preview1.") ||
		strings.HasPrefix(sym, gojsRawImportPrefix) ||
		strings.HasPrefix(sym, "gojs.") ||
		strings.HasPrefix(sym, "__llgo_eh_") ||
		sym == "runtime.ehCheckUncaught" {
		return true
	}
	if isNoUnwindRuntimeCall(sym) {
		return true
	}
	if facts != nil && facts.Func(sym).Reachable() && !facts.Func(sym).MayPanic() {
		return true
	}
	return false
}

func shouldTrackFreestandingDepth(
	pkg *goir.Package,
	fn *lir.Func,
	goFn goir.Func,
	facts *ipa.ProgramFacts,
	mayRecover map[string]bool,
) bool {
	if pkg == nil || fn.Spec.Sig.CallConv != lir.CCGo {
		return false
	}
	pkgPath := pkg.PkgPath()
	sym := fn.Spec.Sym
	if pkgPath == "runtime" || strings.HasPrefix(sym, "rtti.") || strings.HasPrefix(sym, "__llgo") {
		return false
	}
	if fn.Spec.HasAttr(lir.AttrWrapper) {
		return false
	}
	if isReflectTransparentBridgeSym(pkgPath, sym) {
		return false
	}
	if isDeferThunkSym(sym) || isAnyDeferChainWrapSym(sym) {
		return false
	}
	if goFn.Valid() {
		if goFn.IsWrapper() || isCoroDeferUnwindFunc(pkg, goFn) {
			return false
		}
		if goFn.IsCoroResume() || goFn.IsCoroResumeUnwind() {
			return false
		}
	}
	return symMayRecoverForPkg(pkg, facts, mayRecover, sym)
}

func scanFreestandingEHNeeds(fn *lir.Func, facts *ipa.ProgramFacts) (hasEH, hasUnwindCall bool) {
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		invokeCtrl := ssa.NoValue
		if b.Kind() == lir.BlockInvoke {
			hasEH = true
			if b.NumControls() > 0 {
				invokeCtrl = b.Control(0)
			}
		}
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpLandingPad, lir.OpResume:
				hasEH = true
			case lir.OpCall, lir.OpCallIndirect:
				if v.ID != invokeCtrl && !isFreestandingNonUnwindingCall(v, facts) {
					hasUnwindCall = true
				}
			}
		}
	}
	return hasEH, hasUnwindCall
}

type shadowPair struct {
	tls   ssa.ValueID
	frame ssa.ValueID
}

func isFreestandingGCPush(v *lir.Value) bool {
	return v.Op == lir.OpCall && v.NumArgs() >= 2 && strings.HasPrefix(v.AuxSym, "runtime.gcPush")
}

func isFreestandingGCPop(v *lir.Value) bool {
	return v.Op == lir.OpCall && v.NumArgs() >= 2 && v.AuxSym == "runtime.gcPop"
}

func rewriteFuncFreestandingEH(
	cgu *lir.CGU,
	preFn *lir.Func,
	types freestandingEHTypes,
	facts *ipa.ProgramFacts,
	trackDepth bool,
) (*lir.Func, bool, bool) {
	spec := preFn.Spec
	spec.Attr |= lir.AttrNoUnwind
	postFn := cgu.NewDetachedFunc(spec)
	postFn.Reserve(preFn.NumBlocks()+8, preFn.NumValues()+24, preFn.NumValues()*2)

	nBlocks := preFn.NumBlocks()
	newBlk := make([]ssa.BlockID, nBlocks)
	for bi := range nBlocks {
		newBlk[bi] = postFn.AddBlock()
	}

	valMap := make([]ssa.ValueID, preFn.NumValues())
	type phiPending struct {
		prePhi  ssa.ValueID
		postPhi ssa.ValueID
		origBlk ssa.BlockID
	}
	var pendingPhis []phiPending

	type blockEdge struct {
		from, to ssa.BlockID
	}
	postPredSources := make([][]int, nBlocks)
	usedEdgeCount := make(map[blockEdge]int)
	recordPred := func(fromOrig, toOrig ssa.BlockID) {
		tb := preFn.Block(toOrig)
		if tb.NumValues() == 0 || tb.Value(0).Op != lir.OpPhi {
			return
		}
		key := blockEdge{from: fromOrig, to: toOrig}
		nth := usedEdgeCount[key]
		usedEdgeCount[key] = nth + 1
		seen := 0
		for pi := range tb.NumPreds() {
			if tb.Pred(pi) == fromOrig {
				if seen == nth {
					postPredSources[toOrig] = append(postPredSources[toOrig], pi)
					return
				}
				seen++
			}
		}
	}

	usedUnwindPtr := false
	usedCallDepth := false

	emitDepthDelta := func(blk ssa.BlockID, deltaOp lir.Op) {
		usedCallDepth = true
		addr := postFn.AddValue(blk, lir.OpSymAddr, types.ptrT, 0, freestandingEHDepthSym)
		cur := postFn.AddValue(blk, lir.OpLoad, types.i32T, types.i32Align, "", addr)
		one := postFn.AddValue(blk, lir.OpConstInt, types.i32T, 1, "")
		next := postFn.AddValue(blk, deltaOp, types.i32T, 0, "", cur, one)
		_ = postFn.AddValue(blk, lir.OpStore, types.voidT, types.i32Align, "", addr, next)
	}

	emitUnwindRet := func(blk ssa.BlockID, activeShadow []shadowPair) {
		for i := len(activeShadow) - 1; i >= 0; i-- {
			p := activeShadow[i]
			pop := postFn.AddValue(blk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.gcPop", p.tls, p.frame)
			postFn.Value(pop).AddFlags(lir.FlagNoUnwind)
		}
		if trackDepth {
			emitDepthDelta(blk, lir.OpISub)
		}
		resTys := postFn.Spec.Sig.Results
		var rets []ssa.ValueID
		if len(resTys) > 0 {
			rets = make([]ssa.ValueID, len(resTys))
			for i, rt := range resTys {
				if cgu.Type(rt).Kind() == lir.PhysPtr {
					rets[i] = postFn.AddValue(blk, lir.OpConstNull, rt, 0, "")
				} else {
					rets[i] = postFn.AddValue(blk, lir.OpConstZero, rt, 0, "")
				}
			}
		}
		postFn.SetBlock(blk, lir.BlockRet, rets, nil)
	}

	type unwExitEntry struct {
		blk    ssa.BlockID
		shadow []shadowPair
	}
	var unwExits []unwExitEntry
	getUnwExit := func(active []shadowPair) ssa.BlockID {
		for i := range unwExits {
			if len(unwExits[i].shadow) == len(active) {
				match := true
				for j := range active {
					if unwExits[i].shadow[j] != active[j] {
						match = false
						break
					}
				}
				if match {
					return unwExits[i].blk
				}
			}
		}
		blk := postFn.AddBlock()
		cp := make([]shadowPair, len(active))
		copy(cp, active)
		unwExits = append(unwExits, unwExitEntry{blk: blk, shadow: cp})
		return blk
	}

	emitCheckUnwindBranch := func(blk, unwTarget, normTarget ssa.BlockID) {
		usedUnwindPtr = true
		addr := postFn.AddValue(blk, lir.OpSymAddr, types.ptrT, 0, freestandingEHUnwindSym)
		ex := postFn.AddValue(blk, lir.OpLoad, types.ptrT, types.ptrAlign, "", addr)
		nullP := postFn.AddValue(blk, lir.OpConstNull, types.ptrT, 0, "")
		isUnw := postFn.AddValue(blk, lir.OpICmp, types.i1T, lir.ICmpNE, "", ex, nullP)
		postFn.Value(isUnw).AddFlags(lir.FlagUnlikely)
		postFn.SetBlock(blk, lir.BlockIf, []ssa.ValueID{isUnw}, []ssa.BlockID{unwTarget, normTarget})
	}

	var argBuf []ssa.ValueID
	var ctrlBuf []ssa.ValueID
	var succBuf []ssa.BlockID
	var caseBuf []int64

	// Visit reachable blocks in RPO so every SSA definition is mapped in valMap
	// strictly before any non-Phi use (BlockID order is not guaranteed RPO).
	rpo := preFn.DomTree().RPO()
	inOrder := make([]bool, nBlocks)
	blockOrder := make([]ssa.BlockID, 0, nBlocks)
	for _, bid := range rpo {
		if int(bid) < nBlocks && !inOrder[bid] {
			inOrder[bid] = true
			blockOrder = append(blockOrder, bid)
		}
	}
	for bi := range nBlocks {
		if !inOrder[bi] {
			blockOrder = append(blockOrder, ssa.BlockID(bi))
		}
	}

	shadowIn := make([][]shadowPair, nBlocks)
	shadowSeen := make([]bool, nBlocks)
	if nBlocks > 0 {
		shadowSeen[0] = true
	}

	type deferredArgs struct {
		preID  ssa.ValueID
		postID ssa.ValueID
	}
	var deferred []deferredArgs

	for _, origBID := range blockOrder {
		ob := preFn.Block(origBID)
		curBlk := newBlk[origBID]
		curShadow := append([]shadowPair(nil), shadowIn[origBID]...)

		invokeCtrl := ssa.NoValue
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invokeCtrl = ob.Control(0)
		}

		depthEntered := origBID != 0 || !trackDepth
		terminated := false

		for vi := range ob.NumValues() {
			pv := preFn.Value(ob.ValueID(vi))
			if !depthEntered && pv.Op != lir.OpParam && pv.Op != lir.OpStackAlloc {
				emitDepthDelta(curBlk, lir.OpIAdd)
				depthEntered = true
			}
			switch pv.Op {
			case lir.OpPhi:
				nv := postFn.AddValue(curBlk, lir.OpPhi, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.Value(nv).AddFlags(pv.Flags)
				copyFreestandingValDebug(postFn.Value(nv), pv)
				valMap[pv.ID] = nv
				pendingPhis = append(pendingPhis, phiPending{prePhi: pv.ID, postPhi: nv, origBlk: origBID})
				continue

			case lir.OpLandingPad:
				usedUnwindPtr = true
				addr := postFn.AddValue(curBlk, lir.OpSymAddr, types.ptrT, 0, freestandingEHUnwindSym)
				ex := postFn.AddValue(curBlk, lir.OpLoad, types.ptrT, types.ptrAlign, "", addr)
				nullP := postFn.AddValue(curBlk, lir.OpConstNull, types.ptrT, 0, "")
				_ = postFn.AddValue(curBlk, lir.OpStore, types.voidT, types.ptrAlign, "", addr, nullP)
				copyFreestandingValDebug(postFn.Value(ex), pv)
				valMap[pv.ID] = ex
				continue

			case lir.OpResume:
				usedUnwindPtr = true
				addr := postFn.AddValue(curBlk, lir.OpSymAddr, types.ptrT, 0, freestandingEHUnwindSym)
				exArg := valMap[pv.ArgID(0)]
				_ = postFn.AddValue(curBlk, lir.OpStore, types.voidT, types.ptrAlign, "", addr, exArg)
				emitUnwindRet(curBlk, curShadow)
				copyFreestandingBlockDebug(postFn.Block(curBlk), ob)
				terminated = true
				break
			}
			if terminated {
				break
			}

			argBuf = argBuf[:0]
			needDefer := false
			for ai := range pv.NumArgs() {
				mapped := valMap[pv.ArgID(ai)]
				if mapped == ssa.NoValue {
					needDefer = true
				}
				argBuf = append(argBuf, mapped)
			}
			var nv ssa.ValueID
			if needDefer {
				nv = postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym)
				deferred = append(deferred, deferredArgs{preID: pv.ID, postID: nv})
			} else {
				nv = postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
			}
			flags := pv.Flags
			isUnwPlainCall := (pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) &&
				pv.ID != invokeCtrl && !isFreestandingNonUnwindingCall(pv, facts)
			if (pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) && (trackDepth || isUnwPlainCall || pv.ID == invokeCtrl) {
				flags &^= lir.FlagMustTail | lir.FlagTail
			}
			if flags != 0 {
				postFn.Value(nv).AddFlags(flags)
			}
			if sig, ok := preFn.CallSig(pv.ID); ok {
				postFn.SetCallSig(nv, sig)
			}
			copyFreestandingValDebug(postFn.Value(nv), pv)
			valMap[pv.ID] = nv

			if isFreestandingGCPush(pv) && !needDefer {
				curShadow = append(curShadow, shadowPair{tls: argBuf[0], frame: argBuf[1]})
			} else if isFreestandingGCPop(pv) && len(curShadow) > 0 {
				curShadow = curShadow[:len(curShadow)-1]
			}

			if isUnwPlainCall {
				if vi == ob.NumValues()-1 && ob.Kind() == lir.BlockUnreachable {
					postFn.SetBlock(curBlk, lir.BlockPlain, nil, []ssa.BlockID{getUnwExit(curShadow)})
					copyFreestandingBlockDebug(postFn.Block(curBlk), ob)
					terminated = true
					break
				}
				bCont := postFn.AddBlock()
				emitCheckUnwindBranch(curBlk, getUnwExit(curShadow), bCont)
				curBlk = bCont
			}
		}

		if terminated {
			continue
		}
		if !depthEntered {
			emitDepthDelta(curBlk, lir.OpIAdd)
		}
		for si := range ob.NumSuccs() {
			s := ob.Succ(si)
			if !shadowSeen[s] {
				shadowSeen[s] = true
				shadowIn[s] = append([]shadowPair(nil), curShadow...)
			}
		}

		switch ob.Kind() {
		case lir.BlockInvoke:
			bNorm := ob.Succ(0)
			bLPad := ob.Succ(1)
			recordPred(origBID, bLPad)
			recordPred(origBID, bNorm)
			emitCheckUnwindBranch(curBlk, newBlk[bLPad], newBlk[bNorm])
			copyFreestandingBlockDebug(postFn.Block(curBlk), ob)

		case lir.BlockRet:
			if trackDepth {
				emitDepthDelta(curBlk, lir.OpISub)
			}
			ctrlBuf = ctrlBuf[:0]
			for ci := range ob.NumControls() {
				ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
			}
			postFn.SetBlock(curBlk, lir.BlockRet, ctrlBuf, nil)
			copyFreestandingBlockDebug(postFn.Block(curBlk), ob)

		default:
			ctrlBuf = ctrlBuf[:0]
			for ci := range ob.NumControls() {
				ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
			}
			succBuf = succBuf[:0]
			for si := range ob.NumSuccs() {
				origSucc := ob.Succ(si)
				succBuf = append(succBuf, newBlk[origSucc])
				recordPred(origBID, origSucc)
			}
			caseBuf = caseBuf[:0]
			if ob.Kind() == lir.BlockSwitch {
				for ci := range ob.NumSwitchCases() {
					caseBuf = append(caseBuf, ob.SwitchCase(ci))
				}
			}
			postFn.SetBlock(curBlk, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
			copyFreestandingBlockDebug(postFn.Block(curBlk), ob)
		}
	}

	for i := range unwExits {
		emitUnwindRet(unwExits[i].blk, unwExits[i].shadow)
	}

	for _, da := range deferred {
		pv := preFn.Value(da.preID)
		argBuf = argBuf[:0]
		for ai := range pv.NumArgs() {
			argBuf = append(argBuf, valMap[pv.ArgID(ai)])
		}
		postFn.SetValueArgs(da.postID, argBuf...)
	}

	for _, pp := range pendingPhis {
		prePhi := preFn.Value(pp.prePhi)
		order := postPredSources[pp.origBlk]
		argBuf = argBuf[:0]
		for _, prePredIdx := range order {
			argBuf = append(argBuf, valMap[prePhi.ArgID(prePredIdx)])
		}
		postFn.SetValueArgs(pp.postPhi, argBuf...)
	}

	postFn.DebugMeta = remapFreestandingDebugMeta(preFn.DebugMeta, valMap)
	return postFn, usedUnwindPtr, usedCallDepth
}

func copyFreestandingValDebug(dst, src *lir.Value) {
	if src.Loc.FileIdx != 0 || src.Loc.Line != 0 || src.Loc.Col != 0 {
		dst.SetLoc(src.Loc)
	}
	if src.InlSite != 0 {
		dst.SetInlSite(src.InlSite)
	}
}

func copyFreestandingBlockDebug(dst, src *lir.Block) {
	if tl := src.TermLoc(); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
		dst.SetTermLoc(tl)
	}
	if ti := src.TermInlSite(); ti != 0 {
		dst.SetTermInlSite(ti)
	}
}

func remapFreestandingDebugMeta(src *lir.FuncDebugMeta, valMap []ssa.ValueID) *lir.FuncDebugMeta {
	if src == nil {
		return nil
	}
	dst := &lir.FuncDebugMeta{
		Name:         src.Name,
		Loc:          src.Loc,
		IsGlue:       src.IsGlue,
		RetDebugType: src.RetDebugType,
	}
	lookup := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue || int(id) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[id]
	}
	if len(src.Vars) > 0 {
		dst.Vars = make([]lir.FuncVarMeta, 0, len(src.Vars))
		for _, vm := range src.Vars {
			cp := vm
			switch vm.LocKind {
			case lir.DebugLocValue:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue && cp.ArgIdx == 0 {
					continue
				}
			case lir.DebugLocAddr:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue {
					continue
				}
			}
			dst.Vars = append(dst.Vars, cp)
		}
	}
	if len(src.InlSites) > 0 {
		dst.InlSites = make([]lir.DebugInlSite, len(src.InlSites))
		for i, inl := range src.InlSites {
			cp := inl
			if cp.CallVal != ssa.NoValue {
				cp.CallVal = lookup(cp.CallVal)
			}
			dst.InlSites[i] = cp
		}
	}
	return dst
}
