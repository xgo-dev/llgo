package reflectdata

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

// DirectThunkSymbol returns the canonical direct-interface aggregate value-receiver
// wrapper thunk symbol adapting a 1-word PhysPtr interface data value into a
// single-pointer struct/array value receiver (e.g. struct{ p *T } or [1]*T).
func DirectThunkSymbol(methodSym string) string { return "rtti.dthunk." + methodSym }

func (e *emitter) isDirectIfaceAggregate(t goir.Type) bool {
	return goir.IsDirectIface(t) && !goir.IsSingleGoPtrKind(t)
}

// ensureDirectIfaceValueRecvThunk synthesizes `rtti.dthunk.<methodSym>` taking
// ([ParamSRet@0,] recv ptr, args...) without a nil check (value receivers on
// direct-iface aggregates like struct{ p *int }{nil} are valid values),
// wrapping recv into its physical aggregate receiver type, and forwarding to
// methodSym.
func (e *emitter) ensureDirectIfaceValueRecvThunk(methodSym string, recvT, sig goir.Type, sigIncludesRecv bool) string {
	thunkSym := DirectThunkSymbol(methodSym)
	if e.seenFuncs[thunkSym] {
		return thunkSym
	}
	e.seenFuncs[thunkSym] = true
	e.ensureTypes()

	paramStart := 0
	if sigIncludesRecv {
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

	thunkParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))
	calleeParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))

	thunkParams = append(thunkParams, lir.ParamSpec{TypeID: e.ptrT})
	recvSpec, _, err := e.tm.ParamSpecFor(recvT)
	if err != nil {
		recvSpec = lir.ParamSpec{TypeID: e.lowerSSAType(recvT)}
	}
	calleeParams = append(calleeParams, recvSpec)

	for _, pt := range explicitTypes {
		ps, _, err := e.tm.ParamSpecFor(pt)
		if err != nil {
			ps = lir.ParamSpec{TypeID: e.lowerSSAType(pt)}
		}
		thunkParams = append(thunkParams, ps)
		calleeParams = append(calleeParams, ps)
	}

	rl, err := e.tm.PlanResultLayout(resTypes)
	if err != nil {
		rl = typelayout.ResultLayout{}
	}
	hasSRet := rl.HasSRet
	results := rl.Results
	multiRetStruct := rl.MultiRetStruct
	paramOffset := 0
	if hasSRet {
		thunkParams = append([]lir.ParamSpec{rl.SRetSpec}, thunkParams...)
		calleeParams = append([]lir.ParamSpec{rl.SRetSpec}, calleeParams...)
		paramOffset = 1
	}

	calleeSig := lir.FuncSig{CallConv: cc, Params: calleeParams, Results: results}
	if !e.seenFuncs[methodSym] && !e.pkg.Func(methodSym).Valid() {
		e.seenFuncs[methodSym] = true
		e.cgu.AddFunc(lir.FuncSpec{
			Sym:     methodSym,
			Sig:     calleeSig,
			Linkage: lir.LinkExternal,
			Vis:     e.symVis(),
		})
	}

	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     lir.FuncSig{CallConv: cc, Params: thunkParams, Results: results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
	})
	b0 := fn.NewBlock()

	var sretArg lir.ValueID
	if hasSRet {
		sretArg = b0.AddValue(lir.OpParam, e.ptrT, 0, "sret").ID
	}
	recvPtr := b0.AddValue(lir.OpParam, e.ptrT, int64(paramOffset), "recv").ID
	explicitArgs := make([]lir.ValueID, 0, len(thunkParams)-(paramOffset+1))
	for i := paramOffset + 1; i < len(thunkParams); i++ {
		explicitArgs = append(explicitArgs, b0.AddValue(lir.OpParam, thunkParams[i].TypeID, int64(i), "").ID)
	}

	recvPhys := e.lowerSSAType(recvT)
	wrappedRecv := e.wrapDirectIfaceLeaf(b0, recvT, recvPhys, recvPtr)

	callArgs := make([]lir.ValueID, 0, len(thunkParams))
	if hasSRet {
		callArgs = append(callArgs, sretArg)
	}
	callArgs = append(callArgs, wrappedRecv)
	callArgs = append(callArgs, explicitArgs...)

	needCallSig := hasSRet || cc.Spec().RequiresExplicitCallSig
	for _, p := range calleeParams {
		if p.Attr != 0 {
			needCallSig = true
			break
		}
	}

	switch len(results) {
	case 0:
		cv := b0.AddValue(lir.OpCall, e.voidT, int64(cc), methodSym, callArgs...)
		cv.AddFlags(lir.FlagNoInline)
		if needCallSig {
			fn.SetCallSig(cv.ID, calleeSig)
		}
		b0.Set(lir.BlockRet, nil, nil)
	case 1:
		rv := b0.AddValue(lir.OpCall, results[0], int64(cc), methodSym, callArgs...)
		rv.AddFlags(lir.FlagNoInline)
		if needCallSig {
			fn.SetCallSig(rv.ID, calleeSig)
		}
		b0.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
	default:
		tup := b0.AddValue(lir.OpCall, multiRetStruct, int64(cc), methodSym, callArgs...)
		tup.AddFlags(lir.FlagNoInline)
		if needCallSig {
			fn.SetCallSig(tup.ID, calleeSig)
		}
		rets := make([]lir.ValueID, len(results))
		for ri, rt := range results {
			rets[ri] = b0.AddValue(lir.OpSelectN, rt, int64(ri), "", tup.ID).ID
		}
		b0.Set(lir.BlockRet, rets, nil)
	}
	return thunkSym
}

func (e *emitter) wrapDirectIfaceLeaf(b *lir.Block, recvT goir.Type, dstPhys lir.TypeID, leafPtr lir.ValueID) lir.ValueID {
	path, ok := e.tm.DirectIfaceLeafPath(recvT)
	if !ok || len(path) == 0 {
		return leafPtr
	}
	containerTypes := make([]lir.TypeID, len(path))
	curTID := dstPhys
	for i, idx := range path {
		containerTypes[i] = curTID
		ct := e.cgu.Type(curTID)
		switch ct.Kind() {
		case lir.PhysStruct:
			curTID = ct.FieldID(idx)
		case lir.PhysArray:
			curTID = ct.Elem().ID()
		default:
			return leafPtr
		}
	}
	cur := leafPtr
	for i := len(path) - 1; i >= 0; i-- {
		z := b.AddValue(lir.OpConstZero, containerTypes[i], 0, "").ID
		cur = b.AddValue(lir.OpInsertValue, containerTypes[i], int64(path[i]), "", z, cur).ID
	}
	return cur
}
