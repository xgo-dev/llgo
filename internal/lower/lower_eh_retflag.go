package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

const (
	retFlagGlobalDepthSym = "runtime.ehCallDepth"
	retFlagCoroUnwindCode = 2
)

// lowerReturnFlagEH is the single unified Tier-2 Return-Flag EH lowering pass
// for all targets (Darwin, Linux, Windows, WebAssembly, and bare-metal).
//
// Pure-Go functions unwind via the 4-byte gTLS.ehPending flag (pinned in
// swiftself %tls+60 on 64-bit native targets, TLS on 32-bit native targets,
// static global on Wasm/Embedded) with zero BlockInvoke/OpLandingPad/LSDA.
// Preserved Tier-3 native boundaries (FlagNativeEH on C++/callback cgo_call
// sites and Decision B1 fault-only landingpads under HasPanicOnFault) keep
// zero-normal-cost native landingpads and bridge back into Tier-2 Return-Flag.
func lowerReturnFlagEH(
	cgu *lir.CGU,
	pkg *goir.Package,
	facts *ipa.ProgramFacts,
	opts Options,
	mayRecover map[string]bool,
	cCallbackWrappers map[string]bool,
	implicitNilFuncs map[string]bool,
) {
	if cgu == nil || opts.Target == nil {
		return
	}
	wordSize := cgu.AddrSize
	if pkg != nil && pkg.WordSize() > 0 {
		wordSize = pkg.WordSize()
	}
	tlsLayout := gc.TLSLayoutForTarget(wordSize, cgu.AddrSize)
	types := ensureRetFlagEHTypes(cgu)
	useNativeTLS := targetSupportsNativeTLS(opts.Target)
	usesNativeEH := targetUsesNativeEH(opts.Target)
	hasFaultB1 := usesNativeEH && facts != nil && facts.HasPanicOnFault()
	implicitNilActive := usesNativeEH && supportsImplicitNilCheck(opts)
	faultUWAttr := faultUWTableAttr(opts.Target)
	needCxxWalkTable := opts.Target.UsesDwarfEH() && !hasFaultB1 && facts != nil &&
		(facts.HasCCallback() || facts.ProgramCaps().PluginHostOpenWorld)
	isRuntimePkg := pkg != nil && pkg.PkgPath() == "runtime"

	var cguNoUnwind map[string]bool
	if !hasFaultB1 {
		cguNoUnwind = computeCGUNoUnwind(cgu, facts, implicitNilFuncs)
	}
	var cguDef, cguMayNilFault map[string]bool
	if implicitNilActive && !hasFaultB1 {
		cguDef, cguMayNilFault = computeCGUMayNilFault(cgu, pkg, facts, implicitNilFuncs)
	}
	rttiSizes := buildCGURTTISizes(cgu, wordSize)

	usedGTLS := false
	usedGlobalDepth := false

	for fnIdx, preFn := range cgu.Funcs {
		if preFn == nil || preFn.NumBlocks() == 0 {
			continue
		}
		if preFn.Spec.Linkage == lir.LinkAvailableExternally {
			continue
		}
		sym := preFn.Spec.Sym
		if isTier3BridgeSym(sym) {
			continue
		}
		if cCallbackWrappers[sym] || strings.HasPrefix(sym, "__llgo.ctrap.") {
			if !isRuntimePkg && !TargetSupportsSwiftSelfTLS(opts.Target) {
				usedGTLS = true
			}
			continue
		}
		if isReturnFlagEHInternalSym(sym) {
			if !usesNativeEH || !rtcontract.HasAttr(sym, rtcontract.AttrNeedsUnwindTable) {
				preFn.Spec.Attr |= lir.AttrNoUnwind
			}
			continue
		}

		var goFn goir.Func
		if pkg != nil {
			goFn = pkg.Func(sym)
		}
		needs := scanRetFlagEHNeeds(preFn, facts, cguNoUnwind, wordSize, rttiSizes)
		trackDepth := shouldTrackReturnFlagDepth(pkg, preFn, goFn, facts, mayRecover)

		usedImplicitNil := implicitNilFuncs[sym]
		_, factsKnown := factsMayNilFaultForSym(pkg, facts, sym)
		fnMayNilFault := implicitNilActive && (usedImplicitNil || isRuntimePkg || funcMayNilFaultForSym(pkg, facts, preFn, implicitNilFuncs, sym) ||
			(!factsKnown && cguMayNilFault[sym]))
		fnFaultB1 := (hasFaultB1 && !isRuntimePkg) || (implicitNilActive && (isRuntimePkg || usedImplicitNil ||
			(fnMayNilFault && needs.hasTier2LPad && hasNilFaultingTier2Invoke(preFn, cguDef, cguMayNilFault, facts, implicitNilFuncs))))
		fnFaultUWAttr := faultUWAttr
		if !hasFaultB1 {
			if usedImplicitNil {
				fnFaultUWAttr = lir.AttrUWTableAsync
			} else {
				fnFaultUWAttr = lir.AttrUWTableSync
			}
		}
		needSyncUW := needCxxWalkTable || (fnMayNilFault && (needs.hasUnwindCall || needs.hasTier2EH))

		keepUnwindable := needs.hasNativeTier3 ||
			(hasFaultB1 && !isRuntimePkg) ||
			(usesNativeEH && rtcontract.HasAttr(sym, rtcontract.AttrNeedsUnwindTable))
		if !keepUnwindable {
			preFn.Spec.Attr |= lir.AttrNoUnwind
			if usedImplicitNil {
				preFn.Spec.Attr |= lir.AttrUWTableAsync
			} else if needSyncUW {
				preFn.Spec.Attr |= lir.AttrUWTableSync
			}
		}

		if !needs.hasTier2EH && !needs.hasUnwindCall && !trackDepth && !needs.hasNativeTier3 {
			continue
		}
		coroUnwRet := isCoroUnwindRetFunc(pkg, goFn, preFn)
		cBoundaryUncaught := !isRuntimePkg && preFn.Spec.Sig.CallConv != lir.CCGo
		postFn, uTLS, uGlobDepth := rewriteFuncReturnFlagEH(
			cgu, preFn, types, tlsLayout, facts, cguNoUnwind, wordSize, rttiSizes,
			trackDepth, useNativeTLS, fnFaultB1,
			fnFaultUWAttr, coroUnwRet, cBoundaryUncaught, needs, keepUnwindable, needSyncUW,
		)
		cgu.Funcs[fnIdx] = postFn
		usedGTLS = usedGTLS || uTLS
		usedGlobalDepth = usedGlobalDepth || uGlobDepth
	}

	if !isRuntimePkg {
		if usedGTLS {
			tlsModel := lir.TLSNone
			if useNativeTLS {
				tlsModel = lir.TLSInitialExec
			}
			ensureRetFlagExternGlobal(cgu, "runtime.gTLS", types.i8T, 1, tlsModel)
		}
		if usedGlobalDepth {
			ensureRetFlagExternGlobal(cgu, retFlagGlobalDepthSym, types.i32T, types.i32Align, lir.TLSNone)
		}
	}
}

func rewriteFuncReturnFlagEH(
	cgu *lir.CGU,
	preFn *lir.Func,
	types retFlagEHTypes,
	tlsLayout gc.TLSLayout,
	facts *ipa.ProgramFacts,
	cguNoUnwind map[string]bool,
	wordSize int64,
	rttiSizes map[string]uint64,
	trackDepth bool,
	useNativeTLS bool,
	hasFaultB1 bool,
	faultUWAttr lir.FuncAttr,
	coroUnwRet bool,
	cBoundaryUncaught bool,
	needs retFlagEHNeeds,
	keepUnwindable bool,
	needCxxWalkTable bool,
) (*lir.Func, bool, bool) {
	spec := preFn.Spec
	injectB1 := hasFaultB1 && needs.hasTier2LPad && !needs.hasNativeTier3 && needs.firstTier2LPad != ssa.NoBlock
	if !keepUnwindable && !injectB1 {
		spec.Attr |= lir.AttrNoUnwind
		if needCxxWalkTable {
			spec.Attr |= lir.AttrUWTableSync
		}
	} else if injectB1 {
		spec.Attr &^= lir.AttrNoUnwind
		spec.Attr |= faultUWAttr
	}

	postFn := cgu.NewDetachedFunc(spec)
	nPreBlks := preFn.NumBlocks()
	nPreVals := preFn.NumValues()
	extraBlks := min(nPreBlks+2, 12)
	extraVals := min(nPreVals/2+6, 32)
	postFn.Reserve(nPreBlks+extraBlks, nPreVals+extraVals, nPreVals*2+min(nPreVals+4, 16))

	pureDStack := analyzePureDStackCleanup(preFn, needs)
	dstackAnchor := findDStackAnchorSlot(preFn)
	preTrapSafeFrames := computePreTrapSafeShadowFrames(preFn)

	nBlocks := preFn.NumBlocks()
	newBlk := make([]ssa.BlockID, nBlocks)
	for bi := range nBlocks {
		if pureDStack.active && pureDStack.lpadBlks[bi] {
			newBlk[bi] = ssa.NoBlock
			continue
		}
		newBlk[bi] = postFn.AddBlock()
	}
	exitBlk := make([]ssa.BlockID, nBlocks)
	copy(exitBlk, newBlk)

	dt := preFn.DomTree()
	rpo := dt.RPO()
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

	var b1TargetOrig, b1AnchorOrig ssa.BlockID = ssa.NoBlock, ssa.NoBlock
	var b1Tier2Take, b1FaultLP ssa.BlockID
	var b1Ex2Val, b1Ex3Val ssa.ValueID
	b1AnchorInTier2 := false
	if injectB1 {
		if pureDStack.active {
			b1AnchorInTier2 = pureDStackHasTier2Invoke(preFn, rpo, pureDStack)
			if !b1AnchorInTier2 {
				b1AnchorOrig = ssa.BlockID(0)
			}
			b1Tier2Take = postFn.AddBlock()
			b1FaultLP = postFn.AddBlock()
		} else {
			b1TargetOrig = needs.firstTier2LPad
			b1AnchorInTier2 = preFnHasTier2PredTo(preFn, rpo, b1TargetOrig)
			if !b1AnchorInTier2 {
				b1AnchorOrig = findB1AnchorBlock(preFn, dt, b1TargetOrig)
			}
			b1Tier2Take = postFn.AddBlock()
			b1FaultLP = postFn.AddBlock()
		}
	}

	tier2TargetBlk := func(origLPad ssa.BlockID) ssa.BlockID {
		if injectB1 && origLPad == b1TargetOrig {
			return b1Tier2Take
		}
		return newBlk[origLPad]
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

	usedGTLS := false
	usedGlobalDepth := false
	savedEntryDepth := ssa.NoValue
	needSavedDepth := trackDepth && (needs.hasNativeTier3 || injectB1)

	emitDepthAddr := func(blk ssa.BlockID) ssa.ValueID {
		if useNativeTLS {
			usedGTLS = true
			mField := postFn.AddValue(blk, lir.OpSymAddr, types.ptrT, tlsLayout.CurMOffset, "runtime.gTLS")
			mPtr := postFn.AddValue(blk, lir.OpLoad, types.ptrT, types.ptrAlign, "", mField)
			return postFn.AddValue(blk, lir.OpFieldPtr, types.ptrT, tlsLayout.MEHCallDepthOffset, "m.ehCallDepth", mPtr)
		}
		usedGlobalDepth = true
		return postFn.AddValue(blk, lir.OpSymAddr, types.ptrT, 0, retFlagGlobalDepthSym)
	}

	emitDepthDelta := func(blk ssa.BlockID, deltaOp lir.Op) ssa.ValueID {
		addr := emitDepthAddr(blk)
		cur := postFn.AddValue(blk, lir.OpLoad, types.i32T, types.i32Align, "", addr)
		one := postFn.AddValue(blk, lir.OpConstInt, types.i32T, 1, "")
		next := postFn.AddValue(blk, deltaOp, types.i32T, 0, "", cur, one)
		_ = postFn.AddValue(blk, lir.OpStore, types.voidT, types.i32Align, "", addr, next)
		return next
	}

	emitDepthRestore := func(blk ssa.BlockID) {
		if savedEntryDepth == ssa.NoValue {
			return
		}
		addr := emitDepthAddr(blk)
		_ = postFn.AddValue(blk, lir.OpStore, types.voidT, types.i32Align, "", addr, savedEntryDepth)
	}

	emitUnwindCleanup := func(blk ssa.BlockID, activeShadow []shadowPair) {
		for i := len(activeShadow) - 1; i >= 0; i-- {
			p := activeShadow[i]
			pop := postFn.AddValue(blk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.gcPop", p.tls, p.frame)
			postFn.Value(pop).AddFlags(lir.FlagNoUnwind)
		}
		if needs.entryWrapTokVal != ssa.NoValue {
			if tok := valMap[needs.entryWrapTokVal]; tok != ssa.NoValue {
				lv := postFn.AddValue(blk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehLeaveWrap", tok)
				postFn.Value(lv).AddFlags(lir.FlagNoUnwind)
			}
		}
		if trackDepth {
			emitDepthDelta(blk, lir.OpISub)
		}
	}

	emitZeroOrCoroRet := func(blk ssa.BlockID) {
		emitRetFlagZeroOrCoroRet(cgu, postFn, blk, coroUnwRet)
	}

	emitUnwindRet := func(blk ssa.BlockID, activeShadow []shadowPair) {
		emitUnwindCleanup(blk, activeShadow)
		if cBoundaryUncaught {
			chk := postFn.AddValue(blk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehCheckUncaught")
			postFn.Value(chk).AddFlags(lir.FlagCold | lir.FlagNoUnwind)
		}
		emitZeroOrCoroRet(blk)
	}

	var unwExits []retFlagShadowExit
	var dstackUnwExits []retFlagShadowExit
	getUnwExit := func(active []shadowPair) ssa.BlockID {
		return getRetFlagShadowExit(postFn, &unwExits, active)
	}
	getDStackUnwExit := func(active []shadowPair) ssa.BlockID {
		return getRetFlagShadowExit(postFn, &dstackUnwExits, active)
	}

	emitCheckUnwindBranch := func(blk, unwTarget, normTarget ssa.BlockID) {
		usedGTLS = true
		ehPtr := postFn.AddValue(blk, lir.OpSymAddr, types.ptrT, tlsLayout.EHPendingOffset, "runtime.gTLS")
		flag := postFn.AddValue(blk, lir.OpLoad, types.i32T, types.i32Align, "", ehPtr)
		zero32 := postFn.AddValue(blk, lir.OpConstInt, types.i32T, 0, "")
		isUnw := postFn.AddValue(blk, lir.OpICmp, types.i1T, lir.ICmpNE, "", flag, zero32)
		postFn.Value(isUnw).AddFlags(lir.FlagUnlikely)
		postFn.SetBlock(blk, lir.BlockIf, []ssa.ValueID{isUnw}, []ssa.BlockID{unwTarget, normTarget})
	}

	emitB1FaultAnchor := func(blk ssa.BlockID) ssa.BlockID {
		usedGTLS = true
		ehPtr := postFn.AddValue(blk, lir.OpSymAddr, types.ptrT, tlsLayout.EHPendingOffset, "runtime.gTLS")
		flagVal := postFn.AddValue(blk, lir.OpLoad, types.i32T, types.i32Align, "", ehPtr)
		zero32 := postFn.AddValue(blk, lir.OpConstInt, types.i32T, 0, "")
		wantAnchor := postFn.AddValue(blk, lir.OpICmp, types.i1T, lir.ICmpNE, "", flagVal, zero32)
		postFn.Value(wantAnchor).AddFlags(lir.FlagUnlikely)

		bAnchor := postFn.AddBlock()
		bCont := postFn.AddBlock()
		postFn.SetBlock(blk, lir.BlockIf, []ssa.ValueID{wantAnchor}, []ssa.BlockID{bAnchor, bCont})

		anc := postFn.AddValue(bAnchor, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehFaultAnchor")
		postFn.Value(anc).AddFlags(lir.FlagCold | lir.FlagNoInline | lir.FlagNativeEH)
		postFn.SetBlock(bAnchor, lir.BlockInvoke, []ssa.ValueID{anc}, []ssa.BlockID{bCont, b1FaultLP})
		return bCont
	}

	var argBuf []ssa.ValueID
	var ctrlBuf []ssa.ValueID
	var succBuf []ssa.BlockID
	var caseBuf []int64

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
	b1AnchorEmitted := b1AnchorInTier2
	b1EntrySavedTop := ssa.NoValue
	entrySavedTopCaptured := !(pureDStack.active && injectB1 && pureDStack.needEntryShadowRestore && pureDStack.existingEntrySavedTop == ssa.NoValue)

	for _, origBID := range blockOrder {
		if pureDStack.active && pureDStack.lpadBlks[origBID] {
			continue
		}
		ob := preFn.Block(origBID)
		curBlk := newBlk[origBID]
		curShadow := append([]shadowPair(nil), shadowIn[origBID]...)

		invokeCtrl := ssa.NoValue
		invokeIsNative := false
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invokeCtrl = ob.Control(0)
			invokeIsNative = preFn.Value(invokeCtrl).HasFlag(lir.FlagNativeEH)
		}

		depthEntered := origBID != 0 || !trackDepth
		terminated := false
		var blkNonNilMaps map[ssa.ValueID]bool

		for vi := range ob.NumValues() {
			pv := preFn.Value(ob.ValueID(vi))
			if origBID == 0 && !entrySavedTopCaptured && pv.Op != lir.OpParam && pv.Op != lir.OpStackAlloc {
				usedGTLS = true
				tlsAddr := postFn.AddValue(curBlk, lir.OpSymAddr, types.ptrT, tlsLayout.GCFrameOffset, "runtime.gTLS")
				b1EntrySavedTop = postFn.AddValue(curBlk, lir.OpLoad, types.ptrT, types.ptrAlign, "", tlsAddr)
				postFn.Value(b1EntrySavedTop).AddFlags(lir.FlagVolatile)
				entrySavedTopCaptured = true
			}
			if !depthEntered && pv.Op != lir.OpParam && pv.Op != lir.OpStackAlloc {
				dVal := emitDepthDelta(curBlk, lir.OpIAdd)
				if needSavedDepth {
					savedEntryDepth = dVal
				}
				depthEntered = true
			}
			if injectB1 && !b1AnchorEmitted && origBID == b1AnchorOrig && pv.ID == invokeCtrl {
				curBlk = emitB1FaultAnchor(curBlk)
				b1AnchorEmitted = true
			}
			switch pv.Op {
			case lir.OpPhi:
				nv := postFn.AddValue(curBlk, lir.OpPhi, pv.TypeID, pv.AuxInt, pv.AuxSym)
				postFn.Value(nv).AddFlags(pv.Flags)
				copyRetFlagValDebug(postFn.Value(nv), pv)
				valMap[pv.ID] = nv
				pendingPhis = append(pendingPhis, phiPending{prePhi: pv.ID, postPhi: nv, origBlk: origBID})
				continue

			case lir.OpLandingPad:
				if pv.HasFlag(lir.FlagNativeEH) {
					nv := postFn.AddValue(curBlk, lir.OpLandingPad, pv.TypeID, pv.AuxInt, pv.AuxSym)
					postFn.Value(nv).AddFlags(pv.Flags)
					copyRetFlagValDebug(postFn.Value(nv), pv)
					valMap[pv.ID] = nv
					if needSavedDepth {
						emitDepthRestore(curBlk)
					}
					continue
				}
				if injectB1 && origBID == b1TargetOrig {
					takeBlk := b1Tier2Take
					if b1AnchorInTier2 {
						takeCont := postFn.AddBlock()
						anc := postFn.AddValue(b1Tier2Take, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehFaultAnchor")
						postFn.Value(anc).AddFlags(lir.FlagCold | lir.FlagNoInline | lir.FlagNativeEH)
						postFn.SetBlock(b1Tier2Take, lir.BlockInvoke, []ssa.ValueID{anc}, []ssa.BlockID{takeCont, b1FaultLP})
						takeBlk = takeCont
					}
					ex2 := postFn.AddValue(takeBlk, lir.OpCall, types.ptrT, int64(lir.CCGo), "runtime.ehTakeUnwind")
					postFn.Value(ex2).AddFlags(lir.FlagNoUnwind)
					postFn.SetBlock(takeBlk, lir.BlockPlain, nil, []ssa.BlockID{curBlk})
					b1Ex2Val = ex2

					rawEx := postFn.AddValue(b1FaultLP, lir.OpLandingPad, types.ptrT, 0, "__llgo_eh_personality")
					postFn.Value(rawEx).AddFlags(lir.FlagNativeEH)
					if needSavedDepth {
						emitDepthRestore(b1FaultLP)
					}
					ex3 := postFn.AddValue(b1FaultLP, lir.OpCall, types.ptrT, int64(lir.CCGo), "runtime.ehBridgeCatchNative", rawEx)
					postFn.Value(ex3).AddFlags(lir.FlagNoUnwind)
					postFn.SetBlock(b1FaultLP, lir.BlockPlain, nil, []ssa.BlockID{curBlk})
					b1Ex3Val = ex3

					exPhi := postFn.AddValue(curBlk, lir.OpPhi, types.ptrT, 0, "", b1Ex2Val, b1Ex3Val)
					copyRetFlagValDebug(postFn.Value(exPhi), pv)
					valMap[pv.ID] = exPhi
					continue
				}
				ex := postFn.AddValue(curBlk, lir.OpCall, types.ptrT, int64(lir.CCGo), "runtime.ehTakeUnwind")
				postFn.Value(ex).AddFlags(lir.FlagNoUnwind)
				copyRetFlagValDebug(postFn.Value(ex), pv)
				valMap[pv.ID] = ex
				continue

			case lir.OpResume:
				exArg := valMap[pv.ArgID(0)]
				emitUnwindCleanup(curBlk, curShadow)
				if hasFaultB1 && needs.hasTier2LPad && !coroUnwRet {
					_ = postFn.AddValue(curBlk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehResumeFaultOrSetUnwind", exArg)
				} else {
					setU := postFn.AddValue(curBlk, lir.OpCall, types.voidT, int64(lir.CCGo), "runtime.ehSetUnwind", exArg)
					postFn.Value(setU).AddFlags(lir.FlagNoUnwind)
				}
				emitZeroOrCoroRet(curBlk)
				copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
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
			if isRetFlagGCPop(pv) && !needDefer && isPreTrapElidableGCPop(
				preFn, ob, vi, invokeCtrl, curShadow, argBuf[0], argBuf[1], pv.ArgID(1),
				facts, cguNoUnwind, wordSize, rttiSizes, preTrapSafeFrames,
			) {
				continue
			}
			var nv ssa.ValueID
			if needDefer {
				nv = postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym)
				deferred = append(deferred, deferredArgs{preID: pv.ID, postID: nv})
			} else {
				nv = postFn.AddValue(curBlk, pv.Op, pv.TypeID, pv.AuxInt, pv.AuxSym, argBuf...)
			}
			flags := pv.Flags
			if injectB1 && dstackAnchor != ssa.NoValue &&
				(pv.Op == lir.OpLoad || pv.Op == lir.OpStore) && pv.NumArgs() > 0 && pv.ArgID(0) == dstackAnchor {
				flags |= lir.FlagVolatile
			}
			if pureDStack.active && injectB1 && pv.ID == pureDStack.existingEntrySavedTop {
				flags |= lir.FlagVolatile
				b1EntrySavedTop = nv
			}
			isUnwPlainCall := (pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) &&
				pv.ID != invokeCtrl && !isReturnFlagNonUnwindingCall(pv, facts, cguNoUnwind) &&
				!isCallSiteSafeNoPanicMapOp(preFn, pv, cgu.AddrSize, blkNonNilMaps) &&
				!isCallSiteSafeNoPanicSliceOrStrOp(preFn, pv, wordSize, rttiSizes)
			if pv.Op == lir.OpCall && pv.ID != invokeCtrl && pv.NumArgs() >= 2 &&
				(pv.AuxSym == "runtime.mapassign_faststr" || pv.AuxSym == "runtime.mapassign_fast64" || pv.AuxSym == "runtime.mapassign_fast32") {
				if blkNonNilMaps == nil {
					blkNonNilMaps = make(map[ssa.ValueID]bool, 4)
				}
				blkNonNilMaps[pv.ArgID(1)] = true
			}
			// Elide ehPending checks on calls whose remaining path to BlockRet
			// performs the exact same cleanup (matching gcPop + depth--) and only
			// pure non-memory/non-trapping ops: if callee unwinds, gTLS.ehPending
			// stays set and the caller immediately branches to its unwind exit.
			passThrough, canTail := false, false
			if isUnwPlainCall && !cBoundaryUncaught && !coroUnwRet && needs.entryWrapTokVal == ssa.NoValue {
				passThrough, canTail = isPassThroughUnwindCall(preFn, origBID, vi, len(curShadow), trackDepth)
			}
			if passThrough {
				isUnwPlainCall = false
			}
			if (pv.Op == lir.OpCall || pv.Op == lir.OpCallIndirect) &&
				(trackDepth || isUnwPlainCall || pv.ID == invokeCtrl || (passThrough && !canTail)) {
				flags &^= lir.FlagMustTail | lir.FlagTail
			}
			if flags != 0 {
				postFn.Value(nv).AddFlags(flags)
			}
			if sig, ok := preFn.CallSig(pv.ID); ok {
				postFn.SetCallSig(nv, sig)
			}
			copyRetFlagValDebug(postFn.Value(nv), pv)
			valMap[pv.ID] = nv

			if isRetFlagGCPush(pv) && !needDefer {
				curShadow = append(curShadow, shadowPair{tls: argBuf[0], frame: argBuf[1]})
			} else if isRetFlagGCPop(pv) && len(curShadow) > 0 {
				curShadow = curShadow[:len(curShadow)-1]
			}

			if isUnwPlainCall {
				if vi == ob.NumValues()-1 && ob.Kind() == lir.BlockUnreachable {
					postFn.SetBlock(curBlk, lir.BlockPlain, nil, []ssa.BlockID{getUnwExit(curShadow)})
					copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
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
		if origBID == 0 && !entrySavedTopCaptured {
			usedGTLS = true
			tlsAddr := postFn.AddValue(curBlk, lir.OpSymAddr, types.ptrT, tlsLayout.GCFrameOffset, "runtime.gTLS")
			b1EntrySavedTop = postFn.AddValue(curBlk, lir.OpLoad, types.ptrT, types.ptrAlign, "", tlsAddr)
			postFn.Value(b1EntrySavedTop).AddFlags(lir.FlagVolatile)
			entrySavedTopCaptured = true
		}
		if !depthEntered {
			dVal := emitDepthDelta(curBlk, lir.OpIAdd)
			if needSavedDepth {
				savedEntryDepth = dVal
			}
		}
		if injectB1 && !b1AnchorEmitted && origBID == b1AnchorOrig {
			curBlk = emitB1FaultAnchor(curBlk)
			b1AnchorEmitted = true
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
			if invokeIsNative {
				recordPred(origBID, bNorm)
				recordPred(origBID, bLPad)
				postFn.SetBlock(curBlk, lir.BlockInvoke, []ssa.ValueID{valMap[invokeCtrl]}, []ssa.BlockID{newBlk[bNorm], newBlk[bLPad]})
				copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
			} else if invokeCtrl != ssa.NoValue &&
				preFn.Value(invokeCtrl).HasFlag(lir.FlagNoUnwind) &&
				!blockStartsWithPhi(preFn.Block(bLPad)) {
				recordPred(origBID, bNorm)
				postFn.SetBlock(curBlk, lir.BlockPlain, nil, []ssa.BlockID{newBlk[bNorm]})
				copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
			} else if pureDStack.active && pureDStack.lpadBlks[bLPad] {
				unwBlk := b1Tier2Take
				if !injectB1 {
					unwBlk = getDStackUnwExit(curShadow)
				}
				if preFn.Block(bNorm).Kind() == lir.BlockUnreachable && preFn.Block(bNorm).NumValues() == 0 {
					postFn.SetBlock(curBlk, lir.BlockPlain, nil, []ssa.BlockID{unwBlk})
				} else {
					recordPred(origBID, bNorm)
					emitCheckUnwindBranch(curBlk, unwBlk, newBlk[bNorm])
				}
				copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
			} else if preFn.Block(bNorm).Kind() == lir.BlockUnreachable && preFn.Block(bNorm).NumValues() == 0 {
				recordPred(origBID, bLPad)
				postFn.SetBlock(curBlk, lir.BlockPlain, nil, []ssa.BlockID{tier2TargetBlk(bLPad)})
				copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
			} else {
				recordPred(origBID, bLPad)
				recordPred(origBID, bNorm)
				emitCheckUnwindBranch(curBlk, tier2TargetBlk(bLPad), newBlk[bNorm])
				copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
			}

		case lir.BlockRet:
			if trackDepth {
				emitDepthDelta(curBlk, lir.OpISub)
			}
			ctrlBuf = ctrlBuf[:0]
			for ci := range ob.NumControls() {
				ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
			}
			postFn.SetBlock(curBlk, lir.BlockRet, ctrlBuf, nil)
			copyRetFlagBlockDebug(postFn.Block(curBlk), ob)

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
			copyRetFlagBlockDebug(postFn.Block(curBlk), ob)
		}
		exitBlk[origBID] = curBlk
	}

	if pureDStack.active {
		if finalizePureDStackExits(
			postFn, dstackUnwExits, injectB1, b1AnchorInTier2, b1Tier2Take, b1FaultLP,
			types, tlsLayout, valMap[pureDStack.anchorSlot], b1EntrySavedTop,
			needs.entryWrapTokVal, valMap, coroUnwRet, needSavedDepth, trackDepth,
			getUnwExit, emitDepthRestore, emitDepthDelta, emitZeroOrCoroRet,
		) {
			usedGTLS = true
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

	postFn.DebugMeta = remapRetFlagDebugMeta(preFn.DebugMeta, valMap, exitBlk)
	return postFn, usedGTLS, usedGlobalDepth
}
