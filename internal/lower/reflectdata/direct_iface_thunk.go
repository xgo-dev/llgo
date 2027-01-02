package reflectdata

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/typelayout"
)

// DirectThunkSymbol returns the canonical direct-interface aggregate value-receiver
// wrapper thunk symbol adapting a 1-word PhysPtr interface data value into a
// single-pointer struct/array value receiver (e.g. struct{ p *T } or [1]*T).
// It uses the standard rtti.thunk.<methodSym> prefix so runtime recover() frame
// walkers and .llgo_pcln wrapper classification treat it transparently.
func DirectThunkSymbol(methodSym string) string { return ThunkSymbol(methodSym) }

// PtrDirectThunkSymbol returns the distinct wrapper thunk symbol used when a
// pointer *T to a direct-interface aggregate T invokes a promoted value-receiver
// method (pkg.T).M. It uses the rtti.promoted.* prefix so runtime recover()
// frame walkers and .llgo_pcln wrapper classification treat it transparently
// without requiring backend musttail support.
func PtrDirectThunkSymbol(methodSym string) string { return "rtti.promoted.ptr." + methodSym }

func (e *emitter) resolveDirectIfaceMethodSym(concreteT goir.Type, m concreteMethod, fnSig goir.Type, sigHasRecv bool) string {
	if !e.isDirectIfaceAggregate(concreteT) {
		return m.sym
	}
	recvT := concreteT
	if m.promoted != nil && m.promoted.recvT.Valid() {
		recvT = m.promoted.recvT
	} else if sigHasRecv {
		recvT = fnSig.Param(0)
	}
	if !recvT.Valid() {
		return m.sym
	}
	return e.ensureDirectIfaceValueRecvThunk(m.sym, recvT, fnSig, sigHasRecv)
}

func (e *emitter) isDirectIfaceAggregate(t goir.Type) bool {
	return goir.IsDirectIface(t) && !goir.IsSingleGoPtrKind(t)
}

// ensurePromotedPtrValueRecvThunk selects the right *T -> T value-receiver
// wrapper thunk for concrete pointer type *T calling value-receiver methodSym:
// when T is a direct-interface aggregate, emit PtrDirectThunkSymbol (nil-check
// + load leaf + wrap + call methodSym) so T and *T never collide on
// rtti.thunk.<methodSym> while keeping defer i.M() recover() transparent.
func (e *emitter) ensurePromotedPtrValueRecvThunk(methodSym, methName string, recvT, sig goir.Type, sigIncludesRecv bool) string {
	if e.isDirectIfaceAggregate(recvT) {
		return e.ensurePtrToDirectIfaceValueRecvThunk(methodSym, methName, recvT, sig, sigIncludesRecv)
	}
	return e.ensureValueRecvThunk(methodSym, methName, recvT, sig, sigIncludesRecv)
}

// ensurePtrToDirectIfaceValueRecvThunk synthesizes
// `rtti.promoted.ptr.<methodSym>` for a boxed *T (where T is a direct-interface
// aggregate) invoking promoted value-receiver methodSym. It checks *T != nil
// (calling runtime.rtPanicWrap on nil), loads the sole pointer leaf at offset 0,
// wraps it into T's physical aggregate type, and calls methodSym directly.
func (e *emitter) ensurePtrToDirectIfaceValueRecvThunk(methodSym, methName string, recvT, sig goir.Type, sigIncludesRecv bool) string {
	thunkSym := PtrDirectThunkSymbol(methodSym)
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

	needEHWrap := e.opts.EmitEHWrap && (e.opts.MayRecover == nil || e.opts.MayRecover(methodSym))
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     lir.FuncSig{CallConv: cc, Params: thunkParams, Results: results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    e.ehWrapAttr(needEHWrap),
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

	nullPtr := b0.AddValue(lir.OpConstNull, e.ptrT, 0, "").ID
	isNil := b0.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", recvPtr, nullPtr).ID
	bTrap := fn.NewBlock()
	bOK := fn.NewBlock()
	b0.Set(lir.BlockIf, []lir.ValueID{isNil}, []lir.BlockID{bTrap.BlockID(), bOK.BlockID()})

	if methName == "" {
		if _, parsed, ok := parseMethodSym(methodSym); ok {
			methName = parsed
		} else {
			methName = methodSym
		}
	}
	methSym := e.emitMethodNameGlobal(methName)
	recvRTTI := bTrap.AddValue(lir.OpSymAddr, e.ptrT, 0, e.typeSym(recvT)).ID
	methPtr := bTrap.AddValue(lir.OpSymAddr, e.ptrT, 0, methSym).ID
	methLen := bTrap.AddValue(lir.OpConstInt, e.wordT, int64(len(methName)), "").ID
	bTrap.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.rtPanicWrap", recvRTTI, methPtr, methLen)
	bTrap.Set(lir.BlockUnreachable, nil, nil)

	// Load the sole pointer leaf at byte offset 0 of *T, wrap it into T's
	// physical aggregate representation, and call methodSym directly.
	leafPtr := bOK.AddValue(lir.OpLoad, e.ptrT, e.tm.PtrAlign, "", recvPtr).ID
	recvPhys := e.lowerSSAType(recvT)
	wrappedRecv := e.wrapDirectIfaceLeaf(bOK, recvT, recvPhys, leafPtr)

	callArgs := make([]lir.ValueID, 0, len(calleeParams))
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

	wrapTok := e.emitEHWrapEnter(bOK, needEHWrap)

	callFlags := lir.FlagNoInline
	if !needEHWrap {
		callFlags |= lir.FlagTail
	}
	switch len(results) {
	case 0:
		cv := bOK.AddValue(lir.OpCall, e.voidT, int64(cc), methodSym, callArgs...)
		cv.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(cv.ID, calleeSig)
		}
		e.emitEHWrapLeave(bOK, needEHWrap, wrapTok)
		bOK.Set(lir.BlockRet, nil, nil)
	case 1:
		rv := bOK.AddValue(lir.OpCall, results[0], int64(cc), methodSym, callArgs...)
		rv.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(rv.ID, calleeSig)
		}
		e.emitEHWrapLeave(bOK, needEHWrap, wrapTok)
		bOK.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
	default:
		tup := bOK.AddValue(lir.OpCall, multiRetStruct, int64(cc), methodSym, callArgs...)
		tup.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(tup.ID, calleeSig)
		}
		rets := make([]lir.ValueID, len(results))
		for ri, rt := range results {
			rets[ri] = bOK.AddValue(lir.OpSelectN, rt, int64(rl.ResultFieldIndex(ri)), "", tup.ID).ID
		}
		e.emitEHWrapLeave(bOK, needEHWrap, wrapTok)
		bOK.Set(lir.BlockRet, rets, nil)
	}
	return thunkSym
}

// ensureDirectIfaceValueRecvThunk synthesizes `rtti.thunk.<methodSym>` taking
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

	needEHWrap := e.opts.EmitEHWrap && (e.opts.MayRecover == nil || e.opts.MayRecover(methodSym))
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     lir.FuncSig{CallConv: cc, Params: thunkParams, Results: results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    e.ehWrapAttr(needEHWrap),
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

	wrapTok := e.emitEHWrapEnter(b0, needEHWrap)

	callFlags := lir.FlagNoInline
	if !needEHWrap {
		callFlags |= lir.FlagTail
	}
	switch len(results) {
	case 0:
		cv := b0.AddValue(lir.OpCall, e.voidT, int64(cc), methodSym, callArgs...)
		cv.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(cv.ID, calleeSig)
		}
		e.emitEHWrapLeave(b0, needEHWrap, wrapTok)
		b0.Set(lir.BlockRet, nil, nil)
	case 1:
		rv := b0.AddValue(lir.OpCall, results[0], int64(cc), methodSym, callArgs...)
		rv.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(rv.ID, calleeSig)
		}
		e.emitEHWrapLeave(b0, needEHWrap, wrapTok)
		b0.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
	default:
		tup := b0.AddValue(lir.OpCall, multiRetStruct, int64(cc), methodSym, callArgs...)
		tup.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(tup.ID, calleeSig)
		}
		rets := make([]lir.ValueID, len(results))
		for ri, rt := range results {
			rets[ri] = b0.AddValue(lir.OpSelectN, rt, int64(rl.ResultFieldIndex(ri)), "", tup.ID).ID
		}
		e.emitEHWrapLeave(b0, needEHWrap, wrapTok)
		b0.Set(lir.BlockRet, rets, nil)
	}
	return thunkSym
}

// PtrIndirectThunkSymbol returns the wrapper thunk symbol used when an
// indirect pointer type *T (T is NotInHeap, so iface.data holds **T) invokes a
// promoted value-receiver method (pkg.T).M.
func PtrIndirectThunkSymbol(methodSym string) string { return "rtti.promoted.nih." + methodSym }

func (e *emitter) synthIndirectPtrMethodIfn(elem goir.Type, m concreteMethod) string {
	if m.sig == 0 || uint64(m.sig) >= uint64(e.pkg.NumTypes()) {
		return m.sym
	}
	fnSig := e.pkg.Type(m.sig)
	sigHasRecv := !m.sigNoRecv
	if !fnSig.Valid() || fnSig.Kind() != goir.TypeFunc || (sigHasRecv && fnSig.NumParams() < 1) {
		return m.sym
	}
	if !m.isValRecv {
		return e.ensureIndirectPtrRecvThunk(m.sym, fnSig, sigHasRecv)
	}
	recvT := elem
	if m.promoted != nil && m.promoted.recvT.Valid() {
		recvT = m.promoted.recvT
	} else if sigHasRecv {
		recvT = fnSig.Param(0)
	}
	if !recvT.Valid() {
		return m.sym
	}
	return e.ensureIndirectPtrValueRecvThunk(m.sym, m.name, recvT, fnSig, sigHasRecv)
}

func (e *emitter) indirectPtrMethodTfn(concreteT, synthPtrElem goir.Type, m concreteMethod, fallback string) string {
	if m.sig == 0 || uint64(m.sig) >= uint64(e.pkg.NumTypes()) {
		return fallback
	}
	fnSig := e.pkg.Type(m.sig)
	sigHasRecv := !m.sigNoRecv
	if !fnSig.Valid() || fnSig.Kind() != goir.TypeFunc || (sigHasRecv && fnSig.NumParams() < 1) {
		return fallback
	}
	recvT := synthPtrElem
	if concreteT.Valid() && concreteT.Kind() == goir.TypePointer && concreteT.Elem().Valid() {
		recvT = concreteT.Elem()
	}
	if m.promoted != nil && m.promoted.recvT.Valid() {
		recvT = m.promoted.recvT
	} else if sigHasRecv {
		recvT = fnSig.Param(0)
	}
	if !recvT.Valid() {
		return fallback
	}
	return e.ensurePromotedPtrValueRecvThunk(m.sym, m.name, recvT, fnSig, sigHasRecv)
}

// ensureIndirectPtrRecvThunk synthesizes `rtti.thunk.<methodSym>` for a
// pointer-receiver method `(*T).M` on an indirect pointer type `*T` (where T is
// NotInHeap, so iface.data points to a 1-word box `**T` holding `*T`). It loads
// `*T` from the box without a nil-check (nil `*T` is valid for pointer-receiver
// methods) and forwards to methodSym.
func (e *emitter) ensureIndirectPtrRecvThunk(methodSym string, sig goir.Type, sigIncludesRecv bool) string {
	thunkSym := ThunkSymbol(methodSym)
	if e.seenFuncs[thunkSym] {
		return thunkSym
	}
	e.seenFuncs[thunkSym] = true
	e.ensureTypes()

	fn, b0, sretArg, recvBoxPtr, explicitArgs, calleeSig, results, multiRetStruct, cc, hasSRet, needEHWrap :=
		e.beginThunkFunc(thunkSym, methodSym, lir.ParamSpec{TypeID: e.ptrT}, sig, sigIncludesRecv)

	recvPtr := b0.AddValue(lir.OpLoad, e.ptrT, e.tm.PtrAlign, "", recvBoxPtr).ID
	e.finishThunkCall(fn, b0, methodSym, sretArg, recvPtr, explicitArgs, calleeSig, results, multiRetStruct, cc, hasSRet, needEHWrap)
	return thunkSym
}

// ensureIndirectPtrValueRecvThunk synthesizes `rtti.promoted.nih.<methodSym>`
// for a promoted value-receiver method `(T).M` invoked through an indirect `*T`
// interface value (T is NotInHeap, so iface.data holds `**T`). It loads `*T`
// from `**T`, guards `*T == nil` via runtime.rtPanicWrap, unboxes `T`, and
// forwards to methodSym.
func (e *emitter) ensureIndirectPtrValueRecvThunk(methodSym, methName string, recvT, sig goir.Type, sigIncludesRecv bool) string {
	thunkSym := PtrIndirectThunkSymbol(methodSym)
	if e.seenFuncs[thunkSym] {
		return thunkSym
	}
	e.seenFuncs[thunkSym] = true
	e.ensureTypes()

	recvSpec, _, err := e.tm.ParamSpecFor(recvT)
	if err != nil {
		recvSpec = lir.ParamSpec{TypeID: e.lowerSSAType(recvT)}
	}
	fn, b0, sretArg, recvBoxPtr, explicitArgs, calleeSig, results, multiRetStruct, cc, hasSRet, needEHWrap :=
		e.beginThunkFunc(thunkSym, methodSym, recvSpec, sig, sigIncludesRecv)

	recvPtr := b0.AddValue(lir.OpLoad, e.ptrT, e.tm.PtrAlign, "", recvBoxPtr).ID
	nullPtr := b0.AddValue(lir.OpConstNull, e.ptrT, 0, "").ID
	isNil := b0.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", recvPtr, nullPtr).ID
	bTrap := fn.NewBlock()
	bOK := fn.NewBlock()
	b0.Set(lir.BlockIf, []lir.ValueID{isNil}, []lir.BlockID{bTrap.BlockID(), bOK.BlockID()})

	if methName == "" {
		if _, parsed, ok := parseMethodSym(methodSym); ok {
			methName = parsed
		} else {
			methName = methodSym
		}
	}
	methSym := e.emitMethodNameGlobal(methName)
	recvRTTI := bTrap.AddValue(lir.OpSymAddr, e.ptrT, 0, e.typeSym(recvT)).ID
	methPtr := bTrap.AddValue(lir.OpSymAddr, e.ptrT, 0, methSym).ID
	methLen := bTrap.AddValue(lir.OpConstInt, e.wordT, int64(len(methName)), "").ID
	bTrap.AddValue(lir.OpCall, e.voidT, int64(lir.CCGo), "runtime.rtPanicWrap", recvRTTI, methPtr, methLen)
	bTrap.Set(lir.BlockUnreachable, nil, nil)

	var recvVal lir.ValueID
	switch {
	case isLargeAggregate(recvT):
		recvVal = recvPtr
	case recvT.Size() == 0:
		recvVal = bOK.AddValue(lir.OpConstZero, e.lowerSSAType(recvT), 0, "").ID
	default:
		recvVal = bOK.AddValue(lir.OpLoad, e.lowerSSAType(recvT), max(recvT.Align(), 1), "", recvPtr).ID
	}
	e.finishThunkCall(fn, bOK, methodSym, sretArg, recvVal, explicitArgs, calleeSig, results, multiRetStruct, cc, hasSRet, needEHWrap)
	return thunkSym
}

func (e *emitter) beginThunkFunc(
	thunkSym, methodSym string,
	calleeRecvSpec lir.ParamSpec,
	sig goir.Type,
	sigIncludesRecv bool,
) (
	fn *lir.Func,
	b0 *lir.Block,
	sretArg, recvPtr lir.ValueID,
	explicitArgs []lir.ValueID,
	calleeSig lir.FuncSig,
	results []lir.TypeID,
	multiRetStruct lir.TypeID,
	cc lir.CallConv,
	hasSRet, needEHWrap bool,
) {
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
	cc = typelayout.LowerCallConv(sig.CallConv())
	if cc == lir.CCGo && e.callConv != lir.CCGo {
		cc = e.callConv
	}
	thunkParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))
	calleeParams := make([]lir.ParamSpec, 0, 1+len(explicitTypes)+len(resTypes))
	thunkParams = append(thunkParams, lir.ParamSpec{TypeID: e.ptrT})
	calleeParams = append(calleeParams, calleeRecvSpec)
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
	hasSRet = rl.HasSRet
	results = rl.Results
	multiRetStruct = rl.MultiRetStruct
	paramOffset := 0
	if hasSRet {
		thunkParams = append([]lir.ParamSpec{rl.SRetSpec}, thunkParams...)
		calleeParams = append([]lir.ParamSpec{rl.SRetSpec}, calleeParams...)
		paramOffset = 1
	}
	calleeSig = lir.FuncSig{CallConv: cc, Params: calleeParams, Results: results}
	if !e.seenFuncs[methodSym] && !e.pkg.Func(methodSym).Valid() {
		e.seenFuncs[methodSym] = true
		e.cgu.AddFunc(lir.FuncSpec{Sym: methodSym, Sig: calleeSig, Linkage: lir.LinkExternal, Vis: e.symVis()})
	}
	needEHWrap = e.opts.EmitEHWrap && (e.opts.MayRecover == nil || e.opts.MayRecover(methodSym))
	fn = e.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     lir.FuncSig{CallConv: cc, Params: thunkParams, Results: results},
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    e.ehWrapAttr(needEHWrap),
	})
	b0 = fn.NewBlock()
	if hasSRet {
		sretArg = b0.AddValue(lir.OpParam, e.ptrT, 0, "sret").ID
	}
	recvPtr = b0.AddValue(lir.OpParam, e.ptrT, int64(paramOffset), "recv").ID
	explicitArgs = make([]lir.ValueID, 0, len(thunkParams)-(paramOffset+1))
	for i := paramOffset + 1; i < len(thunkParams); i++ {
		explicitArgs = append(explicitArgs, b0.AddValue(lir.OpParam, thunkParams[i].TypeID, int64(i), "").ID)
	}
	return
}

func (e *emitter) finishThunkCall(
	fn *lir.Func,
	blk *lir.Block,
	methodSym string,
	sretArg, recvArg lir.ValueID,
	explicitArgs []lir.ValueID,
	calleeSig lir.FuncSig,
	results []lir.TypeID,
	multiRetStruct lir.TypeID,
	cc lir.CallConv,
	hasSRet, needEHWrap bool,
) {
	callArgs := make([]lir.ValueID, 0, len(calleeSig.Params))
	if hasSRet {
		callArgs = append(callArgs, sretArg)
	}
	callArgs = append(callArgs, recvArg)
	callArgs = append(callArgs, explicitArgs...)
	needCallSig := hasSRet || cc.Spec().RequiresExplicitCallSig
	for _, p := range calleeSig.Params {
		if p.Attr != 0 {
			needCallSig = true
			break
		}
	}
	wrapTok := e.emitEHWrapEnter(blk, needEHWrap)
	callFlags := lir.FlagNoInline
	if !needEHWrap {
		callFlags |= lir.FlagTail
	}
	switch len(results) {
	case 0:
		cv := blk.AddValue(lir.OpCall, e.voidT, int64(cc), methodSym, callArgs...)
		cv.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(cv.ID, calleeSig)
		}
		e.emitEHWrapLeave(blk, needEHWrap, wrapTok)
		blk.Set(lir.BlockRet, nil, nil)
	case 1:
		rv := blk.AddValue(lir.OpCall, results[0], int64(cc), methodSym, callArgs...)
		rv.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(rv.ID, calleeSig)
		}
		e.emitEHWrapLeave(blk, needEHWrap, wrapTok)
		blk.Set(lir.BlockRet, []lir.ValueID{rv.ID}, nil)
	default:
		tup := blk.AddValue(lir.OpCall, multiRetStruct, int64(cc), methodSym, callArgs...)
		tup.AddFlags(callFlags)
		if needCallSig {
			fn.SetCallSig(tup.ID, calleeSig)
		}
		rets := make([]lir.ValueID, len(results))
		for ri, rt := range results {
			rets[ri] = blk.AddValue(lir.OpSelectN, rt, int64(ri), "", tup.ID).ID
		}
		e.emitEHWrapLeave(blk, needEHWrap, wrapTok)
		blk.Set(lir.BlockRet, rets, nil)
	}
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
