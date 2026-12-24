package lower

import (
	"fmt"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/reflectdata"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func (fl *funcLowerer) isCalleeMaySafepoint(sym string) bool {
	if sym == "runtime.tlsPtr" || sym == "runtime.keepAlive" || sym == "runtime.ehPayloadData" {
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
	var ka []ssa.ValueID
	for i := range v.NumArgs() {
		ga := v.Arg(i)
		la := lirArgs[i]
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

func (fl *funcLowerer) prepareCallArgsAndSRet(v goir.Value, ls loweredSig) (args []ssa.ValueID, sretSlots map[int]ssa.ValueID) {
	args = make([]ssa.ValueID, 0, v.NumArgs()+len(ls.sretResultIdx))
	for i := range v.NumArgs() {
		args = append(args, fl.getVal(v.ArgID(i)))
	}
	sretSlots = fl.preSRetSlots[v.ID()]
	for _, rIdx := range ls.sretResultIdx {
		args = append(args, sretSlots[rIdx])
	}
	return args, sretSlots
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

func (fl *funcLowerer) bindCallResults(v goir.Value, ls loweredSig, callVal ssa.ValueID, sretSlots map[int]ssa.ValueID) {
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) == 0 {
		return
	}
	out := make([]ssa.ValueID, len(resTypes))
	for i, rt := range resTypes {
		if ls.resultIsSRet[i] {
			out[i] = sretSlots[i]
			continue
		}
		var lid ssa.ValueID
		if len(ls.sig.Results) == 1 {
			lid = callVal
		} else {
			lid = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, ls.sig.Results[ls.resultScalarPos[i]], int64(ls.resultScalarPos[i]), "", callVal)
		}
		if rt.HasPointers() && !isLargeAggregate(rt) && v.Op() != goir.OpForeignCall {
			fl.registerGCRoot(lid, rt.ID())
		}
		out[i] = lid
	}
	if v.Type().IsTuple() {
		fl.tupleResults[v.ID()] = out
	} else {
		fl.valMap[v.ID()] = out[0]
	}
}

func (fl *funcLowerer) emitGoCall(v goir.Value, sym string, op lir.Op, calleeVal ssa.ValueID, rawArgs []ssa.ValueID, ls loweredSig, sretSlots map[int]ssa.ValueID, keepAlives []ssa.ValueID, safepoint bool) error {
	args := rawArgs
	if op == lir.OpCallIndirect {
		args = make([]ssa.ValueID, 0, 1+len(rawArgs))
		args = append(args, calleeVal)
		args = append(args, rawArgs...)
	}
	callRetType := fl.callResultType(ls)
	callID := fl.lirFn.AddValue(fl.curBlk, op, callRetType, 0, sym, args...)
	fl.lirFn.Value(callID).SetPos(v.Pos())
	if safepoint {
		fl.markSafepoint(callID, keepAlives)
	}

	// When the function has active defers and the call may unwind, emit BlockInvoke
	// with a dedicated landingpad block routing to the shared defer-drain block.
	if fl.hasDefer && safepoint {
		bNorm := fl.lirFn.AddBlock()
		bLPad := fl.lirFn.AddBlock()
		fl.lirFn.SetBlock(fl.curBlk, lir.BlockInvoke, []ssa.ValueID{callID}, []ssa.BlockID{bNorm, bLPad})

		ex := fl.lirFn.AddValue(bLPad, lir.OpLandingPad, fl.tl.ptrT, 0, "__llgo_eh_personality")
		ent := fl.lirFn.AddValue(bLPad, lir.OpCall, fl.tl.voidT, 0, "__llgo_eh_enter_lpad", fl.ehSlot, ex)
		fl.lirFn.Value(ent).AddFlags(lir.FlagNoUnwind)
		fl.routeUnwindToDeferDrain(bLPad, ex)

		fl.curBlk = bNorm
	}

	fl.bindCallResults(v, ls, callID, sretSlots)
	return nil
}

func (fl *funcLowerer) lowerCall(v goir.Value) error {
	sym := v.SymName()
	if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.Sig().IsNativeFunc() {
		return fl.lowerCCall(v, sym, callee.Sig().CallConv())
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
	callArgs, sretSlots := fl.prepareCallArgsAndSRet(v, ls)
	var ka []ssa.ValueID
	if callee := fl.pl.pkg.Func(sym); callee.Valid() && callee.HasUintptrEscapes() {
		ka = fl.collectCallKeepAlives(v, callArgs)
	}
	return fl.emitGoCall(v, sym, lir.OpCall, ssa.NoValue, callArgs, ls, sretSlots, ka, fl.isCalleeMaySafepoint(sym))
}

func (fl *funcLowerer) lowerCallIndirect(v goir.Value) error {
	fnVal := fl.getVal(v.ArgID(0))
	fnType := v.Arg(0).Type()
	resTypes := fl.dataResultTypes(v)
	argTypes := make([]goir.Type, max(v.NumArgs()-1, 0))
	rawArgs := make([]ssa.ValueID, 0, len(argTypes))
	for i := 1; i < v.NumArgs(); i++ {
		argTypes[i-1] = v.Arg(i).Type()
		rawArgs = append(rawArgs, fl.getVal(v.ArgID(i)))
	}
	cc := directive.CallConvGo
	if fnType.Kind() == goir.TypeFunc {
		cc = fnType.CallConv()
	}
	ls, err := fl.tl.lowerCallSig(argTypes, resTypes, cc, false)
	if err != nil {
		return err
	}
	sretSlots := fl.preSRetSlots[v.ID()]
	for _, rIdx := range ls.sretResultIdx {
		rawArgs = append(rawArgs, sretSlots[rIdx])
	}
	// For Go closure *funcval, set thread-local closure context and load code pointer from offset 0.
	codePtr := fnVal
	if cc == directive.CallConvGo {
		setCtx := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.setClosureCtx", fnVal)
		fl.lirFn.Value(setCtx).AddFlags(lir.FlagNoUnwind)
		codePtr = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", fnVal)
	}
	return fl.emitGoCall(v, "", lir.OpCallIndirect, codePtr, rawArgs, ls, sretSlots, nil, true)
}

func (fl *funcLowerer) lowerMakeClosure(v goir.Value) error {
	fnAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, v.SymName())
	// Compute exact closure funcval layout: { codePtr @ 0, env fields @ wordSize... }.
	off := fl.tl.wordSize
	fieldOffs := make([]int64, v.NumArgs())
	for i := range v.NumArgs() {
		ft := v.Arg(i).Type()
		off = alignUp(off, max(ft.Align(), 1))
		fieldOffs[i] = off
		off += ft.Size()
	}
	totalSz := alignUp(off, fl.tl.wordSize)
	szVal := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, totalSz, "")
	clo := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.ptrT, 0, "runtime.makeClosure", fnAddr, szVal)
	fl.markSafepoint(clo, nil)
	for i := range v.NumArgs() {
		argGo := v.Arg(i)
		argVal := fl.getVal(v.ArgID(i))
		ft := argGo.Type()
		if ft.Size() == 0 {
			continue
		}
		fp := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fieldOffs[i], "", clo)
		if isLargeAggregate(ft) {
			fsz := fl.lirFn.AddValue(fl.curBlk, lir.OpConstInt, fl.tl.wordT, ft.Size(), "")
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpMemmove, fl.tl.voidT, max(ft.Align(), 1), "", fp, argVal, fsz)
		} else {
			_ = fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(ft.Align(), 1), "", fp, argVal)
		}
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
	}
	env := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "closure.env", clo)
	fl.registerBaseOf(env, clo)
	fl.valMap[v.ID()] = env
	return nil
}

func (fl *funcLowerer) lowerRuntimeHelperOp(v goir.Value) error {
	var sym string
	safepoint := true
	switch v.Op() {
	case goir.OpMapMake:
		sym = "runtime.makemap"
	case goir.OpMapLookup:
		sym = "runtime.mapaccess"
		safepoint = false
	case goir.OpMapAssign:
		sym = "runtime.mapassign"
	case goir.OpMapDelete:
		sym = "runtime.mapdelete"
		safepoint = false
	case goir.OpMapLen:
		sym = "runtime.maplen"
		safepoint = false
	case goir.OpMapClear:
		sym = "runtime.mapclear"
		safepoint = false
	case goir.OpMapIterInit:
		sym = "runtime.mapiterinit"
		safepoint = false
	case goir.OpMapIterNext:
		sym = "runtime.mapiternext"
		safepoint = false
	case goir.OpChanMake:
		sym = "runtime.makechan"
	case goir.OpChanSend:
		sym = "runtime.chansend"
	case goir.OpChanRecv:
		sym = "runtime.chanrecv"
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
	case goir.OpGoSpawn:
		sym = "runtime.newproc"
	case goir.OpPreemptCheck:
		sym = "runtime.preemptCheck"
	default:
		return fmt.Errorf("unexpected runtime helper op %s", v.Op())
	}

	args := make([]ssa.ValueID, 0, v.NumArgs()+2)
	if v.AuxType() != 0 {
		t := fl.pl.pkg.Type(v.AuxType())
		args = append(args, fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, reflectdata.TypeSymbol(fl.pl.pkg.PkgPath(), t)))
	}
	if v.Op() == goir.OpGoSpawn {
		args = append(args, fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, v.SymName()))
	}
	args = append(args, fl.resolveArgs(v)...)

	resTypes := fl.dataResultTypes(v)
	ls, err := fl.tl.lowerCallSig(nil, resTypes, directive.CallConvGo, false)
	if err != nil {
		return err
	}
	sretSlots := fl.preSRetSlots[v.ID()]
	for _, rIdx := range ls.sretResultIdx {
		args = append(args, sretSlots[rIdx])
	}
	return fl.emitGoCall(v, sym, lir.OpCall, ssa.NoValue, args, ls, sretSlots, nil, safepoint)
}
