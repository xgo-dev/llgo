package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower/reflectdata"
	targetlower "github.com/xgo-dev/llgo/internal/lower/target"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) targetEmitter() targetlower.Emitter {
	return targetlower.Emitter{
		Target:         fl.pl.opts.Target,
		PkgPath:        fl.pl.pkg.PkgPath(),
		WordSize:       fl.tl.wordSize,
		AddrSize:       fl.tl.addrSize,
		GoFnSym:        fl.goFn.Sym(),
		CGU:            fl.pl.cgu,
		SeenFuncs:      fl.pl.seenFuncs,
		LIRFn:          fl.lirFn,
		CurBlk:         fl.curBlk,
		VoidT:          fl.tl.voidT,
		I1T:            fl.tl.i1T,
		I8T:            fl.tl.i8T,
		I16T:           fl.tl.i16T,
		I32T:           fl.tl.i32T,
		I64T:           fl.tl.i64T,
		WordT:          fl.tl.wordT,
		PtrT:           fl.tl.ptrT,
		F32T:           fl.tl.f32T,
		F64T:           fl.tl.f64T,
		GetVal:         fl.getVal,
		Bind:           fl.bindSingleOrTuple,
		BindTuple:      func(v goir.Value, vals []ssa.ValueID) { fl.tupleResults[v.ID()] = vals },
		CoerceToWord:   fl.coerceToWord,
		DataResultType: fl.dataResultTypes,
		LowerSSAType:   fl.tl.lowerSSAType,
		V16I8:          fl.tl.v16i8,
		V8I16:          fl.tl.v8i16,
		V4I32:          fl.tl.v4i32,
		V2I64:          fl.tl.v2i64,
		U64Pair:        fl.tl.u64Pair,
		RegisterGCRoot: fl.registerGCRoot,
	}
}

func (fl *funcLowerer) isCalleeMaySafepoint(sym string) bool {
	if rtcontract.HasAttr(sym, rtcontract.AttrNoSafepoint) {
		return false
	}
	if fl.pl.facts != nil {
		if cf := fl.pl.facts.Func(sym); cf.Reachable() && !cf.MaySafepoint() {
			return false
		}
	}
	return true
}

func (fl *funcLowerer) collectCallKeepAlives(v goir.Value, lirArgs []ssa.ValueID) []ssa.ValueID {
	_ = lirArgs
	return fl.collectCallKeepAlivesFrom(v, 0)
}

func (fl *funcLowerer) collectCallKeepAlivesFrom(v goir.Value, argStart int) []ssa.ValueID {
	var ka []ssa.ValueID
	for i := argStart; i < v.NumArgs(); i++ {
		ga := v.Arg(i)
		la := fl.getVal(v.ArgID(i))
		if fl.meta.rootInput.GCRoots[la] {
			ka = append(ka, la)
		} else if _, hasBase := fl.meta.rootInput.BaseOf[la]; hasBase {
			ka = append(ka, la)
		} else if basePtr, ok := fl.uintptrBaseOf[la]; ok {
			ka = append(ka, basePtr)
		} else if ga.Type().HasPointers() && !isLargeAggregate(ga.Type()) {
			ka = append(ka, la)
		}
	}
	return ka
}

func (fl *funcLowerer) prepareCallArgsAndSRet(v goir.Value, ls loweredSig) (args []ssa.ValueID, sretSlot ssa.ValueID) {
	args = make([]ssa.ValueID, 0, v.NumArgs()+ls.paramOffset)
	if ls.hasSRet {
		sretSlot = fl.resolveSRetSlot(v, ls)
		args = append(args, sretSlot)
	}
	for i := range v.NumArgs() {
		args = append(args, fl.getVal(v.ArgID(i)))
	}
	return args, sretSlot
}

func (fl *funcLowerer) callResultType(ls loweredSig) lir.TypeID {
	switch len(ls.sig.Results) {
	case 0:
		return fl.tl.voidT
	case 1:
		return ls.sig.Results[0]
	default:
		return ls.multiRetStruct
	}
}

func (fl *funcLowerer) bindCallResults(v goir.Value, ls loweredSig, callVal ssa.ValueID, sretSlot ssa.ValueID) error {
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) == 0 {
		return nil
	}
	out := make([]ssa.ValueID, len(resTypes))
	if ls.hasSRet {
		for i, rt := range resTypes {
			fieldPtr := sretSlot
			if off := ls.sretResultOffset[i]; off > 0 {
				fieldPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, off, "", sretSlot)
				if fl.stackAllocSet[sretSlot] {
					fl.stackAllocSet[fieldPtr] = true
				}
				if fl.noWBSet[sretSlot] {
					fl.noWBSet[fieldPtr] = true
				}
			}
			if isLargeAggregate(rt) {
				out[i] = fieldPtr
				continue
			}
			physT, err := fl.tl.lowerSSAType(rt.ID())
			if err != nil {
				return err
			}
			var lid ssa.ValueID
			if rt.Size() == 0 {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpConstZero, physT, 0, "")
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, physT, max(rt.Align(), 1), "", fieldPtr)
			}
			if rt.HasPointers() && v.Op() != goir.OpForeignCall {
				fl.registerGCRoot(lid, rt.ID())
			}
			out[i] = lid
		}
	} else {
		for i, rt := range resTypes {
			var lid ssa.ValueID
			if len(ls.sig.Results) == 1 {
				lid = callVal
			} else {
				lid = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, ls.sig.Results[i], int64(i), "", callVal)
			}
			if rt.HasPointers() && !isLargeAggregate(rt) && v.Op() != goir.OpForeignCall {
				fl.registerGCRoot(lid, rt.ID())
			}
			out[i] = lid
		}
	}
	if v.Type().IsTuple() {
		fl.tupleResults[v.ID()] = out
	} else {
		fl.valMap[v.ID()] = out[0]
	}
	return nil
}

// NoUnwindRuntimeCalls returns a copy of the authoritative AttrNoPanic runtime
// and compiler-lowered stdlib helper symbols (rtcontract.NoPanicRuntimeSyms)
// verified never to unwind via DWARF exception handling.
func NoUnwindRuntimeCalls() []string {
	return rtcontract.NoPanicRuntimeSyms()
}

func isNoUnwindRuntimeCall(sym string) bool {
	return rtcontract.HasAttr(sym, rtcontract.AttrNoPanic)
}

func (fl *funcLowerer) emitGoCall(v goir.Value, sym string, op lir.Op, calleeVal ssa.ValueID, rawArgs []ssa.ValueID, ls loweredSig, sretSlot ssa.ValueID, keepAlives []ssa.ValueID, safepoint bool) error {
	args := rawArgs
	if op == lir.OpCallIndirect {
		args = make([]ssa.ValueID, 0, 1+len(rawArgs))
		args = append(args, calleeVal)
		args = append(args, rawArgs...)
	}
	callRetType := fl.callResultType(ls)
	callID := fl.lirFn.AddValue(fl.curBlk, op, callRetType, int64(ls.sig.CallConv), sym, args...)
	fl.setValDebug(callID, v)
	if ls.needsCallSig() {
		fl.lirFn.SetCallSig(callID, ls.sig)
	}
	if op == lir.OpCall {
		if isNoUnwindRuntimeCall(sym) || (fl.pl.facts != nil && fl.pl.facts.Func(sym).Reachable() && !fl.pl.facts.Func(sym).MayPanic()) {
			fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		}
		if fl.isResumeFn {
			if origSym, _, ok := resolveCoroOwnerMeta(fl.pl.pkg, fl.goFn.Sym()); ok && sym == origSym {
				fl.lirFn.Value(callID).AddFlags(lir.FlagNoInline)
			}
		}
	} else if op == lir.OpCallIndirect && fl.pl.facts != nil {
		pkgPath := fl.pl.pkg.PkgPath()
		switch v.Op() {
		case goir.OpIfaceCall:
			if !fl.pl.facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MayPanic() {
				fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
			}
		case goir.OpCallIndirect:
			if !v.HasFlag(goir.FlagDirectCall) && v.NumArgs() > 0 {
				if pkgPath != "runtime" && !fl.pl.facts.FuncSigMayPanicForPkg(pkgPath, goir.CanonicalFuncSigKey(v.Arg(0).Type())) {
					fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
				}
			} else if v.HasFlag(goir.FlagDirectCall) {
				if fl.isResumeFn {
					baseSym, _, _ := resolveCoroOwnerMeta(fl.pl.pkg, fl.goFn.Sym())
					if cf := fl.pl.facts.Func(baseSym); cf.Reachable() && !cf.MayPanic() {
						fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
					}
				} else if _, hasMeta := fl.pl.pkg.CoroFrameMeta(fl.goFn.Sym()); hasMeta {
					if cf := fl.pl.facts.Func(fl.goFn.Sym()); cf.Reachable() && !cf.MayPanic() {
						fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
					}
				}
			}
		}
	}
	if safepoint {
		fl.markSafepoint(callID, keepAlives)
	}

	// When the function has active defers and the call may unwind, emit BlockInvoke
	// with a dedicated landingpad block routing to the shared defer-drain block.
	// Callees without normal GC safepoints can still panic (e.g. bounds/nil checks,
	// divide-by-zero, or closechan), so unwinding protection depends strictly on
	// FlagNoUnwind. We also register the invoke as a safepoint because runtime.gopanic
	// and deferred functions can allocate and trigger GC before recover() returns;
	// if no GC roots are live across the invoke, Stage 6.4's liveness planner allocates
	// zero shadow slots and elides the shadow frame.
	if (fl.hasDefer || fl.ownsDStackFrame) && !fl.lirFn.Value(callID).HasFlag(lir.FlagNoUnwind) {
		if !safepoint {
			fl.markSafepoint(callID, keepAlives)
		}
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.getUnwindLPad()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bLPad})
		fl.curBlk = bNorm
	}

	return fl.bindCallResults(v, ls, callID, sretSlot)
}

func (fl *funcLowerer) lowerCall(v goir.Value) error {
	sym := v.SymName()
	if sym == "internal/abi.NoEscape" && v.NumArgs() == 1 {
		fl.bindSingleOrTuple(v, fl.getVal(v.ArgID(0)))
		return nil
	}
	if sym == "runtime.tlsPtr" && v.NumArgs() == 0 {
		tls := fl.emitTLSLoad(fl.curBlk)
		fl.bindSingleOrTuple(v, tls)
		return nil
	}
	if handled, err := fl.tryLowerDStackCall(v); handled || err != nil {
		return err
	}
	if sym == "runtime.memclrNoHeapPointers" && v.NumArgs() == 2 && fl.goFn.Sym() != "runtime.memclrNoHeapPointers" {
		ptr := fl.getVal(v.ArgID(0))
		n := fl.getVal(v.ArgID(1))
		zeroB := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.i8T, 0, "")
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemset, fl.tl.voidT, 1, "", ptr, zeroB, n)
		return nil
	}
	if sym == "runtime.memmove" && v.NumArgs() == 3 && fl.goFn.Sym() != "runtime.memmove" {
		dst := fl.getVal(v.ArgID(0))
		src := fl.getVal(v.ArgID(1))
		n := fl.getVal(v.ArgID(2))
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, 1, "", dst, src, n)
		return nil
	}
	if (sym == "internal/bytealg.IndexByteString" || sym == "internal/bytealg.IndexByte") && v.NumArgs() == 2 {
		seq := fl.getVal(v.ArgID(0))
		p := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", seq)
		n := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", seq)
		c := fl.getVal(v.ArgID(1))
		res := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.wordT, 0, "runtime.indexByte", p, n, c)
		fl.lirFn.Value(res).AddFlags(lir.FlagNoUnwind)
		fl.bindSingleOrTuple(v, res)
		return nil
	}
	if sym == "runtime.cmpstring" && v.NumArgs() == 2 &&
		v.Arg(0).Type().Kind() == goir.TypeString && v.Arg(1).Type().Kind() == goir.TypeString {
		x := fl.getVal(v.ArgID(0))
		y := fl.getVal(v.ArgID(1))
		xPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", x)
		xLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", x)
		yPtr := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", y)
		yLen := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.wordT, int64(fl.tl.strLenFieldIdx), "", y)
		res := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.wordT, 0, "runtime.cmpstring", xPtr, xLen, yPtr, yLen)
		fl.lirFn.Value(res).AddFlags(lir.FlagNoUnwind)
		fl.bindSingleOrTuple(v, res)
		return nil
	}
	if fl.pl.pkg.PkgPath() == "runtime" &&
		(sym == "runtime.gcCallFinalizerSRetPtr" || sym == "runtime.gcCallFinalizerSRetIface") &&
		v.NumArgs() == 3 {
		fnVal := fl.getVal(v.ArgID(0))
		sretBuf := fl.getVal(v.ArgID(1))
		argVal := fl.getVal(v.ArgID(2))
		argPhysT, err := fl.tl.lowerSSAType(v.Arg(2).TypeID())
		if err != nil {
			return err
		}
		setCtx := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
		fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
		codePtr := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
		ls := loweredSig{
			sig: lir.FuncSig{
				CallConv: lir.CCGo,
				Params: []lir.ParamSpec{
					{TypeID: fl.tl.ptrT, Attr: lir.ParamSRet, ByValSize: MaxScalarAggregateBytes + 8},
					{TypeID: argPhysT},
				},
			},
			hasSRet:     true,
			paramOffset: 1,
		}
		return fl.emitGoCall(v, "", lir.OpCallIndirect, codePtr, []ssa.ValueID{sretBuf, argVal}, ls, ssa.NoValue, []ssa.ValueID{sretBuf}, true)
	}
	if sym == "__llgo.coro.ensureFrame" && v.NumArgs() == 2 {
		inFrame := fl.getVal(v.ArgID(0))
		szVal := fl.getVal(v.ArgID(1))
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "__llgo.coro.ensureFrame", inFrame, szVal)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind | lir.FlagCold)
		fl.noWBSet[callID] = true
		fl.pl.needEnsureCoroFrame = true
		fl.bindSingleOrTuple(v, callID)
		return nil
	}
	if sym == "crypto/internal/constanttime.boolToUint8" && v.NumArgs() == 1 {
		b := fl.getVal(v.ArgID(0))
		z := fl.lirFn.AddValue(fl.curBlk, lir.OpZExt, fl.tl.i8T, 0, "", b)
		fl.bindSingleOrTuple(v, z)
		return nil
	}
	e := fl.targetEmitter()
	if e.TryLowerStdIntrinsic(v, sym) {
		fl.curBlk = e.CurBlk
		return nil
	}
	se := fl.simdEmitter(v)
	se.BindTuple = func(tv goir.Value, vals []ssa.ValueID) { fl.tupleResults[tv.ID()] = vals }
	if se.TryLowerCall(v, sym) {
		fl.curBlk = se.CurBlk
		return nil
	}
	if fl.tryLowerRuntimeCEnvCall(v, sym) {
		return nil
	}
	if handled, err := fl.tryLowerVolatileStdCall(v, sym); handled || err != nil {
		return err
	}
	origSym := sym
	if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().IsNativeFunc() {
		if callee.IsDefined() && !callee.IsWeak() {
			sym = sym + "$go"
		} else {
			return fl.lowerCCall(v, sym, callee.Sig().CallConv())
		}
	}
	resTypes := fl.dataResultTypes(v)
	argTypes := make([]goir.Type, v.NumArgs())
	for i := range argTypes {
		argTypes[i] = v.Arg(i).Type()
	}
	ls, err := fl.tl.lowerCallSig(argTypes, resTypes, directive.CallConvGo, false)
	if err != nil {
		return err
	}
	callArgs, sretSlot := fl.prepareCallArgsAndSRet(v, ls)
	var ka []ssa.ValueID
	if callee := fl.pl.pkg.Func(origSym); callee.Valid() && callee.HasUintptrEscapes() {
		ka = fl.collectCallKeepAlives(v, callArgs[ls.paramOffset:])
	}
	return fl.emitGoCall(v, sym, lir.OpCall, ssa.NoValue, callArgs, ls, sretSlot, ka, fl.isCalleeMaySafepoint(origSym))
}

func (pl *pkgLowerer) emitCoroEnsureFrameHelper() {
	if !pl.needEnsureCoroFrame || pl.seenFuncs["__llgo.coro.ensureFrame"] {
		return
	}
	pl.seenFuncs["__llgo.coro.ensureFrame"] = true
	fn := pl.cgu.AddFunc(lir.FuncSpec{
		Sym:     "__llgo.coro.ensureFrame",
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    lir.AttrNoInline | lir.AttrNoUnwind | lir.AttrCold,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   []lir.ParamSpec{{TypeID: pl.tl.ptrT}, {TypeID: pl.tl.wordT}},
			Results:  []lir.TypeID{pl.tl.ptrT},
		},
	})
	b0 := fn.AddBlock()
	bAlloc := fn.AddBlock()
	bRet := fn.AddBlock()
	inFrame := fn.AddValue(b0, lir.OpParam, pl.tl.ptrT, 0, "inFrame")
	sz := fn.AddValue(b0, lir.OpParam, pl.tl.wordT, 1, "sz")
	nullP := fn.AddValue(b0, lir.OpConstNull, pl.tl.ptrT, 0, "")
	nonNil := fn.AddValue(b0, lir.OpICmp, pl.tl.i1T, lir.ICmpNE, "", inFrame, nullP)
	fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{nonNil}, []ssa.BlockID{bRet, bAlloc})

	allocCall := fn.AddValue(bAlloc, lir.OpCall, pl.tl.ptrT, 0, "runtime.coroAllocFrame", sz)
	fn.Value(allocCall).AddFlags(lir.FlagTail | lir.FlagNoUnwind)
	fn.SetBlock(bAlloc, lir.BlockRet, []ssa.ValueID{allocCall}, nil)

	fn.SetBlock(bRet, lir.BlockRet, []ssa.ValueID{inFrame}, nil)
}

func (fl *funcLowerer) lowerCallIndirect(v goir.Value) error {
	fnVal := fl.getVal(v.ArgID(0))
	fnType := v.Arg(0).Type()
	resTypes := fl.dataResultTypes(v)
	argTypes := make([]goir.Type, max(v.NumArgs()-1, 0))
	for i := 1; i < v.NumArgs(); i++ {
		argTypes[i-1] = v.Arg(i).Type()
	}
	cc := directive.CallConvGo
	isNative := false
	variadic := false
	if fnType.Kind() == goir.TypeFunc {
		cc = fnType.CallConv()
		isNative = fnType.IsNativeFunc()
		variadic = fnType.IsVariadic()
	}
	if isNative {
		return fl.lowerCCall(v, "", cc)
	}
	ls, err := fl.tl.lowerCallSig(argTypes, resTypes, cc, variadic)
	if err != nil {
		return err
	}
	rawArgs := make([]ssa.ValueID, 0, len(argTypes)+ls.paramOffset)
	var sretSlot ssa.ValueID
	if ls.hasSRet {
		sretSlot = fl.resolveSRetSlot(v, ls)
		rawArgs = append(rawArgs, sretSlot)
	}
	for i := 1; i < v.NumArgs(); i++ {
		rawArgs = append(rawArgs, fl.getVal(v.ArgID(i)))
	}
	// Raw code pointers (FlagDirectCall such as coroutine $resume, or native C/stdcall
	// function pointers) invoke fnVal directly without closure context or *funcval load.
	codePtr := fnVal
	if !v.HasFlag(goir.FlagDirectCall) && !isNative && !cc.IsNative() {
		if !v.HasFlag(goir.FlagNonNil) && !fl.elidedNilCheck[v.ID()] {
			fl.emitNilCheckPtr(fnVal, v)
		}
		setCtx := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
		fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
		codePtr = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
	}
	return fl.emitGoCall(v, "", lir.OpCallIndirect, codePtr, rawArgs, ls, sretSlot, nil, true)
}

func (fl *funcLowerer) lowerMakeClosure(v goir.Value) error {
	if goir.IsZeroAllocClosure(v) {
		fvalSym := fl.pl.internFuncVal(v.SymName())
		clo := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, fvalSym)
		fl.bindSingleOrTuple(v, clo)
		return nil
	}
	fnAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, v.SymName())
	fl.lirFn.Value(fnAddr).AddFlags(lir.FlagFuncSym)
	nCaps := v.NumArgs()
	dstackSlot := ssa.NoValue
	if v.HasFlag(goir.FlagDStackSlot) {
		if nCaps < 2 {
			return fmt.Errorf("lower: FlagDStackSlot OpMakeClosure %s has %d args, want >= 2", v.ID(), nCaps)
		}
		dstackSlot = fl.getVal(v.ArgID(nCaps - 1))
		if fl.lirFn.Value(dstackSlot).Type().Kind() != lir.PhysPtr {
			return fmt.Errorf("lower: FlagDStackSlot OpMakeClosure %s slot arg has non-ptr type %s", v.ID(), fl.lirFn.Value(dstackSlot).Type())
		}
		nCaps--
	}
	// Compute exact closure funcval layout: { codePtr @ 0, env fields @ alignUp(wordSize, envAlign)... }.
	envAlign := int64(1)
	hasPtrs := false
	for i := range nCaps {
		ft := v.Arg(i).Type()
		if ft.HasPointers() {
			hasPtrs = true
		}
		if a := max(ft.Align(), 1); a > envAlign {
			envAlign = a
		}
	}
	off := alignUp(fl.tl.wordSize, envAlign)
	fieldOffs := make([]int64, nCaps)
	for i := range nCaps {
		ft := v.Arg(i).Type()
		off = alignUp(off, max(ft.Align(), 1))
		fieldOffs[i] = off
		off += ft.Size()
	}
	totalSz := alignUp(off, max(fl.tl.wordSize, envAlign))
	var clo ssa.ValueID
	if dstackSlot != ssa.NoValue {
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", dstackSlot, fnAddr)
		fl.noWBSet[dstackSlot] = true
		clo = dstackSlot
	} else if slot, ok := fl.preAllocSlot[v.ID()]; ok {
		// Non-escaping closure: allocate funcval directly on the stack.
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", slot, fnAddr)
		clo = slot
	} else if !hasPtrs {
		// Escaping scalar-only closure: allocate from a NoScan span (zero false
		// pointer retention and faster bump allocation) and write fnAddr at offset 0.
		szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, totalSz, "")
		clo = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.gcAllocNoScan", szVal)
		fl.lirFn.Value(clo).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(clo, nil)
		_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, fl.tl.addrSize, "", clo, fnAddr)
	} else {
		szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, totalSz, "")
		clo = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.makeClosure", fnAddr, szVal)
		fl.lirFn.Value(clo).AddFlags(lir.FlagNoUnwind)
		fl.markSafepoint(clo, nil)
	}
	freshHeapClo := fl.pl.opts.GCCaps.NeedsWriteBarrier && !fl.suppressWriteBarrier() &&
		!fl.stackAllocSet[clo] && !fl.noWBSet[clo] && hasPtrs
	var (
		heapCapCount  int
		heapCapSingle bool
		minPtrOff     int64
		maxPtrEnd     int64
	)
	if freshHeapClo {
		for i := range nCaps {
			argGo := v.Arg(i)
			ft := argGo.Type()
			if ft.Size() == 0 || !ft.HasPointers() || fl.isStaticNonHeapGoIRValue(argGo, nil) {
				continue
			}
			pLo, pHi := fieldOffs[i], fieldOffs[i]+ft.Size()
			single := isSingleGoPtrKind(ft)
			if !single && !isLargeAggregate(ft) {
				if leafOff, _, ok := fl.tl.singlePtrLeaf(ft); ok {
					single = true
					pLo = fieldOffs[i] + leafOff
					pHi = pLo + fl.tl.wordSize
				}
			}
			if heapCapCount == 0 {
				minPtrOff, maxPtrEnd = pLo, pHi
				heapCapSingle = single
			} else {
				if pLo < minPtrOff {
					minPtrOff = pLo
				}
				if pHi > maxPtrEnd {
					maxPtrEnd = pHi
				}
				heapCapSingle = false
			}
			heapCapCount++
		}
	}
	coalesceRange := freshHeapClo && (heapCapCount >= 2 || (heapCapCount == 1 && !heapCapSingle))
	for i := range nCaps {
		argGo := v.Arg(i)
		argVal := fl.getVal(v.ArgID(i))
		ft := argGo.Type()
		if ft.Size() == 0 {
			continue
		}
		fp := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fieldOffs[i], "", clo)
		fl.registerBaseOf(fp, clo)
		if fl.stackAllocSet[clo] {
			fl.stackAllocSet[fp] = true
		}
		if fl.noWBSet[clo] {
			fl.noWBSet[fp] = true
		}
		if freshHeapClo && (coalesceRange || !ft.HasPointers() || fl.isStaticNonHeapGoIRValue(argGo, nil)) {
			if isLargeAggregate(ft) {
				sz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, ft.Size(), "")
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(ft.Align(), 1), "", fp, argVal, sz)
			} else {
				_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(ft.Align(), 1), "", fp, argVal)
			}
			continue
		}
		fl.emitHeapStoreWithBarrier(fp, argVal, ft, max(ft.Align(), 1))
	}
	if coalesceRange {
		fl.emitFreshRangeWB(clo, minPtrOff, maxPtrEnd-minPtrOff)
	}
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 0 {
		fl.registerGCRoot(clo, resTypes[0].ID())
	}
	fl.bindSingleOrTuple(v, clo)
	return nil
}

func (fl *funcLowerer) lowerClosureEnv(v goir.Value) error {
	var clo ssa.ValueID
	if v.NumArgs() > 0 {
		clo = fl.getVal(v.ArgID(0))
	} else {
		clo = fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.getClosureCtx")
		fl.lirFn.Value(clo).AddFlags(lir.FlagNoUnwind)
		fl.registerGCRoot(clo, v.TypeID())
	}
	envAlign := int64(1)
	if vt := v.Type(); vt.Valid() && vt.Kind() == goir.TypePointer && vt.Elem().Valid() {
		envAlign = max(vt.Elem().Align(), 1)
	}
	envOff := alignUp(fl.tl.wordSize, envAlign)
	env := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, envOff, "closure.env", clo)
	fl.registerBaseOf(env, clo)
	fl.valMap[v.ID()] = env
	return nil
}

func (fl *funcLowerer) lowerRuntimeHelperOp(v goir.Value) error {
	switch v.Op() {
	case goir.OpChanSend:
		return fl.lowerChanSend(v)
	case goir.OpChanRecv:
		return fl.lowerChanRecv(v)
	case goir.OpGoSpawn:
		return fl.lowerGoSpawn(v)
	}
	var sym string
	safepoint := true
	switch v.Op() {
	case goir.OpChanMake:
		sym = "runtime.makechan"
	case goir.OpChanClose:
		sym = "runtime.closechan"
		safepoint = false
	case goir.OpChanLen:
		sym = "runtime.chanlen"
		safepoint = false
	case goir.OpChanCap:
		sym = "runtime.chancap"
		safepoint = false
	case goir.OpChanSelect:
		sym = "runtime.selectgo"
	case goir.OpPreemptCheck:
		if v.HasFlag(goir.FlagNonBlock) {
			sym = "runtime.preemptPoll"
		} else {
			sym = "runtime.preemptCheck"
		}
	default:
		return fmt.Errorf("unexpected runtime helper op %s", v.Op())
	}

	resTypes := fl.dataResultTypes(v)
	ls, err := fl.tl.lowerCallSig(nil, resTypes, directive.CallConvGo, false)
	if err != nil {
		return err
	}
	args := make([]ssa.ValueID, 0, v.NumArgs()+2+ls.paramOffset)
	var sretSlot ssa.ValueID
	if ls.hasSRet {
		sretSlot = fl.resolveSRetSlot(v, ls)
		args = append(args, sretSlot)
	}
	if v.AuxType() != 0 {
		t := fl.pl.pkg.Type(v.AuxType())
		rttiSym := reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), t)
		if v.Op() == goir.OpChanMake {
			rttiSym = fl.pl.chanMakeRTTISym(t)
		}
		args = append(args, fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, rttiSym))
	}
	if v.Op() == goir.OpGoSpawn {
		fnAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, v.SymName())
		fl.lirFn.Value(fnAddr).AddFlags(lir.FlagFuncSym)
		args = append(args, fnAddr)
	}
	if v.Op() == goir.OpChanMake && v.NumArgs() >= 1 {
		args = append(args, fl.coerceMakeSizeToWord(v.Arg(0), fl.getVal(v.ArgID(0)), -1))
	} else {
		args = append(args, fl.resolveArgs(v)...)
	}

	return fl.emitGoCall(v, sym, lir.OpCall, ssa.NoValue, args, ls, sretSlot, nil, safepoint)
}

func (fl *funcLowerer) lowerLLVMIntrinsic(v goir.Value) error {
	resTypes := fl.dataResultTypes(v)
	var physT lir.TypeID
	var multiRes []lir.TypeID
	switch len(resTypes) {
	case 0:
		physT = fl.tl.voidT
	case 1:
		var err error
		physT, err = fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
	default:
		multiRes = make([]lir.TypeID, len(resTypes))
		var off int64
		var maxAlign int64 = 1
		for i, rt := range resTypes {
			t, err := fl.tl.lowerSSAType(rt.ID())
			if err != nil {
				return err
			}
			multiRes[i] = t
			pt := fl.tl.cgu.Type(t)
			fa := max(pt.Align(), 1)
			maxAlign = max(maxAlign, fa)
			off = alignUp(off, fa) + pt.Size()
		}
		physT = fl.tl.cgu.AddStructType(alignUp(off, maxAlign), maxAlign, false, multiRes...)
	}

	lid := fl.lirFn.AddValue(fl.curBlk, lir.OpLLVMIntrinsic, physT, 0, v.SymName(), fl.resolveArgs(v)...)
	fl.setValDebug(lid, v)
	switch len(resTypes) {
	case 0:
		if !v.Type().IsTuple() && v.Type().Kind() != goir.TypeMem {
			fl.valMap[v.ID()] = lid
		}
	case 1:
		if resTypes[0].HasPointers() && !isLargeAggregate(resTypes[0]) {
			fl.registerGCRoot(lid, resTypes[0].ID())
		}
		fl.bindSingleOrTuple(v, lid)
	default:
		out := make([]ssa.ValueID, len(resTypes))
		for i, rt := range resTypes {
			elem := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, multiRes[i], int64(i), "", lid)
			if rt.HasPointers() && !isLargeAggregate(rt) {
				fl.registerGCRoot(elem, rt.ID())
			}
			out[i] = elem
		}
		fl.tupleResults[v.ID()] = out
	}
	return nil
}
