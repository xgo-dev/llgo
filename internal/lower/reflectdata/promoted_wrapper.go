package reflectdata

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

// ensurePromotedMethodWrapper lazily emits a LinkOnceODR + VisHidden LIR
// forwarding wrapper for promoted embedded methods (such as foreign unexported
// struct/interface methods skipped by Stage 2) when referenced by an itab or
// callable UncommonType slot.
func (e *emitter) ensurePromotedMethodWrapper(m concreteMethod) {
	spec := m.promoted
	if spec == nil || e.seenFuncs[m.sym] || e.pkg.Func(m.sym).IsDefined() {
		return
	}
	if spec.sig == 0 || uint64(spec.sig) >= uint64(e.pkg.NumTypes()) {
		return
	}
	sig := e.pkg.Type(spec.sig)
	if !sig.Valid() || sig.Kind() != goir.TypeFunc {
		return
	}
	e.seenFuncs[m.sym] = true
	e.ensureTypes()

	paramStart := 0
	if spec.sigHasRecv {
		paramStart = 1
	}
	nExplicit := max(sig.NumParams()-paramStart, 0)
	explicitTypes := make([]goir.Type, nExplicit)
	for i := range nExplicit {
		explicitTypes[i] = sig.Param(paramStart + i)
	}
	resTypes := make([]goir.Type, sig.NumResults())
	for i := range resTypes {
		resTypes[i] = sig.Result(i)
	}

	cc := typelayout.LowerCallConv(sig.CallConv())
	if cc == lir.CCGo && e.callConv != lir.CCGo {
		cc = e.callConv
	}

	wrapParams := make([]lir.ParamSpec, 0, 2+len(explicitTypes))
	if !m.isValRecv {
		wrapParams = append(wrapParams, lir.ParamSpec{TypeID: e.ptrT})
	} else {
		rs, _, err := e.tm.ParamSpecFor(spec.recvT)
		if err != nil {
			rs = lir.ParamSpec{TypeID: e.lowerSSAType(spec.recvT)}
		}
		wrapParams = append(wrapParams, rs)
	}
	explicitSpecs := make([]lir.ParamSpec, len(explicitTypes))
	for i, pt := range explicitTypes {
		ps, _, err := e.tm.ParamSpecFor(pt)
		if err != nil {
			ps = lir.ParamSpec{TypeID: e.lowerSSAType(pt)}
		}
		explicitSpecs[i] = ps
		wrapParams = append(wrapParams, ps)
	}

	rl, err := e.tm.PlanResultLayout(resTypes)
	if err != nil {
		rl = typelayout.ResultLayout{}
	}
	paramOffset := 0
	if rl.HasSRet {
		wrapParams = append([]lir.ParamSpec{rl.SRetSpec}, wrapParams...)
		paramOffset = 1
	}

	needEHWrap := e.opts.EmitEHWrap && (spec.isIface || e.opts.MayRecover == nil || e.opts.MayRecover(spec.targetSym))
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     m.sym,
		Sig:     lir.FuncSig{CallConv: cc, Params: wrapParams, Results: rl.Results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    e.ehWrapAttr(needEHWrap),
	})
	cur := fn.NewBlock()

	emitNilGuard := func(ptr lir.ValueID) {
		nullPtr := cur.AddValue(lir.OpConstNull, e.ptrT, 0, "").ID
		isNil := cur.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", ptr, nullPtr).ID
		bTrap := fn.NewBlock()
		bOK := fn.NewBlock()
		cur.Set(lir.BlockIf, []lir.ValueID{isNil}, []lir.BlockID{bTrap.BlockID(), bOK.BlockID()})
		bTrap.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.panicNil")
		bTrap.Set(lir.BlockUnreachable, nil, nil)
		cur = bOK
	}

	var sretArg lir.ValueID
	if rl.HasSRet {
		sretArg = cur.AddValue(lir.OpParam, e.ptrT, 0, "sret").ID
	}
	recvParam := cur.AddValue(lir.OpParam, wrapParams[paramOffset].TypeID, int64(paramOffset), "recv").ID
	explicitArgs := make([]lir.ValueID, 0, len(explicitSpecs))
	for i := paramOffset + 1; i < len(wrapParams); i++ {
		explicitArgs = append(explicitArgs, cur.AddValue(lir.OpParam, wrapParams[i].TypeID, int64(i), "").ID)
	}

	var curPtr lir.ValueID
	usedLocalRecvSlot := false
	if !m.isValRecv {
		curPtr = recvParam
		emitNilGuard(curPtr)
	} else if isLargeAggregate(spec.recvT) {
		curPtr = recvParam
	} else if spec.recvT.Size() == 0 {
		curPtr = cur.AddValue(lir.OpSymAddr, e.ptrT, 0, "runtime.gcZeroBase").ID
	} else {
		usedLocalRecvSlot = true
		slotVal := cur.AddValue(lir.OpStackAlloc, e.ptrT, spec.recvT.Size(), "recv_slot")
		if align := spec.recvT.Align(); align > e.wordSize {
			slotVal.AddFlags(lir.EncodeAlignFlag(align))
		}
		slot := slotVal.ID
		cur.AddValue(lir.OpStore, e.voidT, max(spec.recvT.Align(), 1), "", slot, recvParam)
		curPtr = slot
	}

	for idxPos, step := range spec.path {
		if step.offset != 0 {
			curPtr = cur.AddValue(lir.OpFieldPtr, e.ptrT, step.offset, "", curPtr).ID
		}
		if step.derefPtr {
			curPtr = cur.AddValue(lir.OpLoad, e.ptrT, e.addrSize, "", curPtr).ID
			if idxPos < len(spec.path)-1 || spec.isIface || !spec.targetWantPtr {
				emitNilGuard(curPtr)
			}
		}
	}

	emitForwardRet := func(calleeSig lir.FuncSig, op lir.Op, sym string, args []lir.ValueID) {
		needSig := op == lir.OpCallIndirect || rl.HasSRet || cc.Spec().RequiresExplicitCallSig
		if !needSig {
			for _, p := range calleeSig.Params {
				if p.Attr != 0 {
					needSig = true
					break
				}
			}
		}
		wrapTok := e.emitEHWrapEnter(cur, needEHWrap)
		callFlags := lir.FlagNoInline
		if !needEHWrap && !usedLocalRecvSlot {
			callFlags |= lir.FlagTail
		}
		switch len(rl.Results) {
		case 0:
			cv := cur.AddValue(op, e.voidT, int64(cc), sym, args...)
			cv.AddFlags(callFlags)
			if needSig {
				fn.SetCallSig(cv.ID, calleeSig)
			}
			e.emitEHWrapLeave(cur, needEHWrap, wrapTok)
			cur.Set(lir.BlockRet, nil, nil)
		case 1:
			rv := cur.AddValue(op, rl.Results[0], int64(cc), sym, args...)
			rv.AddFlags(callFlags)
			if needSig {
				fn.SetCallSig(rv.ID, calleeSig)
			}
			e.emitEHWrapLeave(cur, needEHWrap, wrapTok)
			cur.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
		default:
			tup := cur.AddValue(op, rl.MultiRetStruct, int64(cc), sym, args...)
			tup.AddFlags(callFlags)
			if needSig {
				fn.SetCallSig(tup.ID, calleeSig)
			}
			rets := make([]lir.ValueID, len(rl.Results))
			for ri, rt := range rl.Results {
				rets[ri] = cur.AddValue(lir.OpSelectN, rt, int64(rl.ResultFieldIndex(ri)), "", tup.ID).ID
			}
			e.emitEHWrapLeave(cur, needEHWrap, wrapTok)
			cur.Set(lir.BlockRet, rets, nil)
		}
	}

	if spec.isIface {
		ifc := cur.AddValue(lir.OpLoad, e.ifaceHdrT, e.tm.WordAlign, "", curPtr).ID
		tab := cur.AddValue(lir.OpSelectN, e.ptrT, 0, "", ifc).ID
		data := cur.AddValue(lir.OpSelectN, e.ptrT, int64(e.tm.IfaceDataFieldIdx), "", ifc).ID
		emitNilGuard(tab)
		funOff := alignUp(2*e.wordSize+4, e.wordSize) + int64(spec.ifaceMethodIdx)*e.wordSize
		fnPtr := cur.AddValue(lir.OpLoad, e.ptrT, e.tm.PtrAlign, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, funOff, "itab.fun", tab).ID).ID

		calleeParams := make([]lir.ParamSpec, 0, 2+len(explicitSpecs))
		if rl.HasSRet {
			calleeParams = append(calleeParams, rl.SRetSpec)
		}
		calleeParams = append(calleeParams, lir.ParamSpec{TypeID: e.ptrT})
		calleeParams = append(calleeParams, explicitSpecs...)
		calleeSig := lir.FuncSig{CallConv: cc, Params: calleeParams, Results: rl.Results}

		callArgs := make([]lir.ValueID, 0, 1+len(calleeParams))
		callArgs = append(callArgs, fnPtr)
		if rl.HasSRet {
			callArgs = append(callArgs, sretArg)
		}
		callArgs = append(callArgs, data)
		callArgs = append(callArgs, explicitArgs...)
		emitForwardRet(calleeSig, lir.OpCallIndirect, "", callArgs)
		return
	}

	calleeParams := make([]lir.ParamSpec, 0, 2+len(explicitSpecs))
	if rl.HasSRet {
		calleeParams = append(calleeParams, rl.SRetSpec)
	}
	var targetRecvSpec lir.ParamSpec
	if spec.targetWantPtr {
		targetRecvSpec = lir.ParamSpec{TypeID: e.ptrT}
	} else {
		rs, _, rerr := e.tm.ParamSpecFor(spec.targetRecvT)
		if rerr != nil {
			rs = lir.ParamSpec{TypeID: e.lowerSSAType(spec.targetRecvT)}
		}
		targetRecvSpec = rs
	}
	calleeParams = append(calleeParams, targetRecvSpec)
	calleeParams = append(calleeParams, explicitSpecs...)
	calleeSig := lir.FuncSig{CallConv: cc, Params: calleeParams, Results: rl.Results}

	if !e.seenFuncs[spec.targetSym] && !e.pkg.Func(spec.targetSym).Valid() {
		e.seenFuncs[spec.targetSym] = true
		e.cgu.AddFunc(lir.FuncSpec{
			Sym:     spec.targetSym,
			Sig:     calleeSig,
			Linkage: lir.LinkExternal,
			Vis:     e.symVis(),
		})
	}

	callArgs := make([]lir.ValueID, 0, len(calleeParams))
	if rl.HasSRet {
		callArgs = append(callArgs, sretArg)
	}
	switch {
	case spec.targetWantPtr || isLargeAggregate(spec.targetRecvT):
		callArgs = append(callArgs, curPtr)
	case spec.targetRecvT.Size() == 0:
		callArgs = append(callArgs, cur.AddValue(lir.OpConstZero, e.lowerSSAType(spec.targetRecvT), 0, "").ID)
	default:
		callArgs = append(callArgs, cur.AddValue(lir.OpLoad, e.lowerSSAType(spec.targetRecvT), max(spec.targetRecvT.Align(), 1), "", curPtr).ID)
	}
	callArgs = append(callArgs, explicitArgs...)
	emitForwardRet(calleeSig, lir.OpCall, spec.targetSym, callArgs)
}

func (e *emitter) ehWrapAttr(needEHWrap bool) lir.FuncAttr {
	if needEHWrap {
		return lir.AttrWrapper | lir.AttrPreserveFP | lir.AttrNoInline | lir.AttrNoTailCalls
	}
	if e.opts.Target == nil || (!e.opts.Target.IsWasm() && !e.opts.Target.IsBareMetal() && !e.opts.Target.IsEmbedded()) {
		return lir.AttrWrapper | lir.AttrPreserveFPNonLeaf
	}
	return lir.AttrWrapper
}

func (e *emitter) emitEHWrapEnter(b *lir.Block, needEHWrap bool) lir.ValueID {
	if !needEHWrap {
		return 0
	}
	kVal := b.AddValue(lir.OpConstInt, e.i32T, 4, "").ID
	tv := b.AddValue(lir.OpCall, e.i32T, int64(lir.CCGo), "runtime.ehEnterWrap", kVal)
	tv.AddFlags(lir.FlagNoUnwind)
	return tv.ID
}

func (e *emitter) emitEHWrapLeave(b *lir.Block, needEHWrap bool, tok lir.ValueID) {
	if !needEHWrap {
		return
	}
	lv := b.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.ehLeaveWrap", tok)
	lv.AddFlags(lir.FlagNoUnwind)
}
