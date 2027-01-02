package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type cCallbackCCallPlan struct {
	goFn           goir.Func
	rootLIR        *lir.Func
	hasOpaqueCCall bool
	opaqueCallSyms map[string]bool
	cCallValIDs    []ssa.ValueID
}

func goirTypeOrTupleHasPointers(t goir.Type) bool {
	if !t.Valid() {
		return false
	}
	if t.IsTuple() {
		for i := range t.NumTupleElems() {
			if goirTypeOrTupleHasPointers(t.TupleElem(i)) {
				return true
			}
		}
		return false
	}
	return t.HasPointers()
}

func isRootedCCallArg(v goir.Value) bool {
	if !v.Valid() || !v.Type().HasPointers() {
		return true
	}
	for depth := 0; depth < 8 && v.Valid(); depth++ {
		switch v.Op() {
		case goir.OpParam, goir.OpConstNil, goir.OpConstZero:
			return true
		case goir.OpAlloc:
			return !v.Type().HasPointers() || (v.AuxType() != 0 && !v.Type().Elem().HasPointers())
		case goir.OpSelectN:
			if v.AuxInt() == 0 && v.NumArgs() > 0 {
				v = v.Arg(0)
				continue
			}
			return false
		case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd, goir.OpConvert:
			if v.NumArgs() > 0 {
				v = v.Arg(0)
				continue
			}
			return false
		default:
			return false
		}
	}
	return false
}

func (pl *pkgLowerer) isPureLeafGoCallee(
	start *lir.Func,
	cguBySym map[string]*lir.Func,
	tlsGlobals map[string]bool,
) bool {
	if start == nil || start.NumBlocks() == 0 || start.Spec.Sig.CallConv != lir.CCGo || start.Spec.Sig.Variadic {
		return false
	}
	visited := map[string]bool{start.Spec.Sym: true}
	queue := []*lir.Func{start}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		sym := cur.Spec.Sym

		ff := pl.facts.Func(sym)
		if !ff.Reachable() || ff.MaySuspend() || ff.MaySafepoint() || ff.MayPanic() {
			return false
		}
		goFn := pl.pkg.Func(sym)
		if !goFn.Valid() || !goFn.IsDefined() || !goFuncHasNoHeapPtrWrite(pl.pkg, goFn) {
			return false
		}
		if !cur.Spec.IsNoUnwind() {
			return false
		}
		for bi := range cur.NumBlocks() {
			b := cur.BlockAt(bi)
			if b.Kind() == lir.BlockInvoke {
				return false
			}
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op {
				case lir.OpCallIndirect, lir.OpInlineAsm, lir.OpLandingPad, lir.OpResume:
					return false
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.gTLS" ||
						strings.HasPrefix(v.AuxSym, "runtime.") ||
						strings.HasPrefix(v.AuxSym, "__llgo_") ||
						tlsGlobals[v.AuxSym] {
						return false
					}
				case lir.OpAtomicLoad, lir.OpAtomicStore, lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
					if pl.cgu.Type(v.TypeID).Kind() == lir.PhysPtr {
						return false
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						if pl.cgu.Type(v.Arg(ai).TypeID).Kind() == lir.PhysPtr {
							return false
						}
					}
				case lir.OpCall:
					if v.AuxSym == "" ||
						strings.HasPrefix(v.AuxSym, "runtime.") ||
						strings.HasPrefix(v.AuxSym, "__llgo") ||
						strings.HasPrefix(v.AuxSym, "llvm.") {
						return false
					}
					callCC := lir.CallConv(v.AuxInt)
					if cs, ok := cur.CallSig(v.ID); ok && cs.CallConv != lir.CCGo {
						callCC = cs.CallConv
					}
					if callCC != lir.CCGo {
						return false
					}
					callee := cguBySym[v.AuxSym]
					if callee == nil || callee.NumBlocks() == 0 {
						return false
					}
					if !visited[callee.Spec.Sym] {
						visited[callee.Spec.Sym] = true
						queue = append(queue, callee)
					}
				}
			}
		}
	}
	return true
}

// classifyCCallbackCCall proves whether Scenario-2 callback targetSym is a pure
// leaf Go function except for direct C calls (OpForeignCall or external native
// CallConv OpCall). Because the outer blocking C call has already transitioned
// the current M to mCStateInC and rooted its arguments on the OS stack,
// invoking a direct C call from the trampoline requires neither
// cgocallbackEnter/Exit nor a nested $cfence barrier.
func (pl *pkgLowerer) classifyCCallbackCCall(
	targetSym string,
	goSigType goir.Type,
	cc directive.CallConv,
	cguBySym map[string]*lir.Func,
	tlsGlobals map[string]bool,
) (*cCallbackCCallPlan, bool) {
	if pl.facts == nil || pl.facts.ProgramCaps().PluginHostOpenWorld || pl.facts.HasPanicOnFault() {
		return nil, false
	}
	rootLIR := cguBySym[targetSym]
	if rootLIR == nil || rootLIR.NumBlocks() == 0 {
		return nil, false
	}
	if rootLIR.Spec.Sig.CallConv != lir.CCGo || rootLIR.Spec.Sig.Variadic {
		return nil, false
	}
	if !pl.lirSigMatchesCWrapper(rootLIR, goSigType, cc) {
		return nil, false
	}
	ff := pl.facts.Func(targetSym)
	if !ff.Reachable() || ff.MaySuspend() {
		return nil, false
	}
	goFn := pl.pkg.Func(targetSym)
	if !goFn.Valid() || !goFn.IsDefined() || goFn.Sig().IsVariadic() {
		return nil, false
	}

	var plan cCallbackCCallPlan
	plan.goFn = goFn
	plan.rootLIR = rootLIR

	hasPtrLoadOrAlloc := false
	hasPtrGlobal := false

	checkCCall := func(v goir.Value, rawSym string) bool {
		if rawSym == "" {
			return false
		}
		cSym := stripCPrefix(rawSym)
		if cSym == "" || strings.HasPrefix(cSym, "runtime.") || strings.HasPrefix(cSym, "__llgo") {
			return false
		}
		nonBlock := v.HasFlag(goir.FlagNonBlock) || directive.IsAllowlistedNonBlockingC(cSym)
		if !nonBlock {
			if callee := pl.pkg.Func(cSym); callee.Valid() && callee.Policy()&goir.PolicyNonBlocking != 0 {
				nonBlock = true
			}
		}
		if !nonBlock {
			for ai := range v.NumArgs() {
				if !isRootedCCallArg(v.Arg(ai)) {
					return false
				}
			}
			plan.hasOpaqueCCall = true
			if plan.opaqueCallSyms == nil {
				plan.opaqueCallSyms = make(map[string]bool, 2)
			}
			plan.opaqueCallSyms[cSym] = true
		}
		plan.cCallValIDs = append(plan.cCallValIDs, v.ID())
		return true
	}

	for bi := range goFn.NumBlocks() {
		gb := goFn.BlockAt(bi)
		if gb.Kind() == goir.BlockExit {
			return nil, false
		}
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpHeapAlloc, goir.OpMakeClosure, goir.OpClosureEnv,
				goir.OpCallIndirect, goir.OpIfaceCall, goir.OpFuncAddr,
				goir.OpMakeIface, goir.OpTypeAssert,
				goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete,
				goir.OpMapClear, goir.OpMapIterInit, goir.OpMapIterNext,
				goir.OpChanMake, goir.OpChanSend, goir.OpChanRecv, goir.OpChanClose, goir.OpChanSelect,
				goir.OpGoSpawn, goir.OpPreemptCheck,
				goir.OpDeferPush, goir.OpDeferRun, goir.OpPanic, goir.OpRecover,
				goir.OpSliceAppend, goir.OpStringConcat,
				goir.OpCoroAllocFrame, goir.OpCoroSuspend:
				return nil, false

			case goir.OpGlobalAddr:
				sym := v.SymName()
				if tlsGlobals[sym] || strings.HasPrefix(sym, "runtime.") || strings.HasPrefix(sym, "__llgo_") {
					return nil, false
				}
				if v.Type().Kind() == goir.TypePointer && v.Type().Elem().HasPointers() {
					hasPtrGlobal = true
				}

			case goir.OpAlloc:
				if v.AuxType() == 0 || pl.pkg.Type(v.AuxType()).HasPointers() {
					hasPtrLoadOrAlloc = true
				}

			case goir.OpLoad:
				if goirTypeOrTupleHasPointers(v.Type()) {
					hasPtrLoadOrAlloc = true
				}

			case goir.OpStore:
				if v.NumArgs() >= 2 && v.Arg(1).Type().HasPointers() && !isPureLocalGoIRStackAddr(v.Arg(0)) {
					return nil, false
				}

			case goir.OpMemCopy, goir.OpMemZero:
				if v.NumArgs() < 1 {
					return nil, false
				}
				if !isPureLocalGoIRStackAddr(v.Arg(0)) {
					if v.AuxType() == 0 || pl.pkg.Type(v.AuxType()).HasPointers() {
						return nil, false
					}
				}

			case goir.OpSliceCopy:
				if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == goir.TypeSlice && v.Arg(0).Type().Elem().HasPointers() {
					return nil, false
				}

			case goir.OpAtomic:
				if goirTypeOrTupleHasPointers(v.Type()) {
					return nil, false
				}
				for ai := range v.NumArgs() {
					if goirTypeOrTupleHasPointers(v.Arg(ai).Type()) {
						return nil, false
					}
				}

			case goir.OpForeignCall:
				if !checkCCall(v, v.SymName()) {
					return nil, false
				}

			case goir.OpCall:
				sym := v.SymName()
				if sym == "" || strings.HasPrefix(sym, "runtime.") || strings.HasPrefix(sym, "__llgo") || strings.HasPrefix(sym, "llvm.") {
					return nil, false
				}
				if callee := pl.pkg.Func(sym); callee.Valid() && !callee.IsDefined() && callee.Sig().IsNativeFunc() {
					if !checkCCall(v, sym) {
						return nil, false
					}
					continue
				}
				if !pl.isPureLeafGoCallee(cguBySym[sym], cguBySym, tlsGlobals) {
					return nil, false
				}
				if goirTypeOrTupleHasPointers(v.Type()) {
					hasPtrLoadOrAlloc = true
				}
			}
		}
	}

	if len(plan.cCallValIDs) == 0 {
		return nil, false
	}
	// Soundness guard: if any C call is opaque (may re-enter Go and trigger GC),
	// reject any locally loaded/allocated Go heap pointer that is not rooted by
	// the outer blocking C call's keepAlives.
	if plan.hasOpaqueCCall && (hasPtrLoadOrAlloc || hasPtrGlobal) {
		return nil, false
	}
	return &plan, true
}

// emitZeroGuardCCallTrampoline lowers a verified pure-leaf + direct C-call
// Scenario-2 callback directly into wrapSym with zero cgocallbackEnter/Exit,
// zero shadow GC frame, and zero nested $cfence/m.cState transitions.
// Returns (true, nil) when emitted, or (false, nil) to fall back conservatively.
func (pl *pkgLowerer) emitZeroGuardCCallTrampoline(
	wrapSym string,
	plan *cCallbackCCallPlan,
	sigType goir.Type,
	cc directive.CallConv,
	cguBySym map[string]*lir.Func,
	tlsGlobals map[string]bool,
) (bool, error) {
	if pl.seenFuncs[wrapSym] {
		return true, nil
	}

	goFn := plan.goFn
	goSig, err := pl.tl.lowerGoFuncSig(goFn.Sig(), pl.funcEscape(goFn.Sym()))
	if err != nil {
		return false, nil
	}

	// Derive a copy-on-write GoIR view of goFn with FlagNonBlock on the verified
	// direct C calls so canonical funcLowerer lowers them directly in C state
	// (no $cfence, no m.cState enter/exit, no TLS lookup, exact C ABI CallSig).
	tmpPkg := pl.pkg.Derive()
	fb := goFn.CloneInto(tmpPkg)
	for _, vid := range plan.cCallValIDs {
		fb.Value(vid).AddFlags(goir.FlagNonBlock)
	}
	tmpPkg.ReplaceFunc(fb)
	tmpGoFn := tmpPkg.Func(goFn.Sym())

	tmpSpec := lir.FuncSpec{
		Sym:     wrapSym + "$inccall_tmp",
		Sig:     goSig.sig,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
	}
	tmpIdx := len(pl.cgu.Funcs)
	tmpLIR := pl.cgu.AddFunc(tmpSpec)
	meta := newFuncLowerMeta()
	fl := pl.newFuncLowerer(tmpGoFn, tmpLIR, goSig, meta)
	fl.forceGoBody = true
	runErr := fl.run()
	// Always remove the temporary helper function from pl.cgu before proceeding.
	pl.cgu.Funcs = pl.cgu.Funcs[:tmpIdx]
	if runErr != nil {
		return false, runErr
	}
	if len(meta.rootInput.Safepoints) != 0 || meta.hasDefer {
		return false, nil
	}

	// Post-lowering LIR verification: confirm zero TLS/runtime/invoke hazards,
	// and check whether any stack allocas or cold traps exist.
	hasColdTrap := false
	hasStackAlloc := false
	for bi := range tmpLIR.NumBlocks() {
		b := tmpLIR.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke {
			return false, nil
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op {
			case lir.OpStackAlloc:
				hasStackAlloc = true
			case lir.OpCallIndirect, lir.OpInlineAsm, lir.OpLandingPad, lir.OpResume:
				return false, nil
			case lir.OpSymAddr:
				if v.AuxSym == "runtime.gTLS" ||
					strings.HasPrefix(v.AuxSym, "runtime.") ||
					strings.HasPrefix(v.AuxSym, "__llgo_") ||
					tlsGlobals[v.AuxSym] {
					if v.AuxSym != "runtime.rtNumCgoCalls" {
						return false, nil
					}
				}
			case lir.OpCall:
				if pl.isAllowedColdTrapCall(tmpLIR, b, v) {
					hasColdTrap = true
					continue
				}
				if v.AuxSym == "" || strings.HasPrefix(v.AuxSym, "runtime.") || strings.HasPrefix(v.AuxSym, "__llgo") {
					return false, nil
				}
				callCC := lir.CallConv(v.AuxInt)
				if cs, ok := tmpLIR.CallSig(v.ID); ok && cs.CallConv != lir.CCGo {
					callCC = cs.CallConv
				}
				if callCC == lir.CCGo {
					if !pl.isPureLeafGoCallee(cguBySym[v.AuxSym], cguBySym, tlsGlobals) {
						return false, nil
					}
				}
			}
		}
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
		return false, err
	}
	hasByValParam := false
	for _, ps := range cSig.sig.Params {
		if ps.IsByVal() {
			hasByValParam = true
			break
		}
	}

	var wrapAttr lir.FuncAttr
	if plan.rootLIR.Spec.HasAttr(lir.AttrNoRace) {
		wrapAttr |= lir.AttrNoRace
	}
	if !plan.hasOpaqueCCall && !hasColdTrap {
		wrapAttr |= lir.AttrNoUnwind
	} else if pl.opts.Target != nil && (pl.opts.Target.IsBareMetal() || !targetUsesNativeEH(pl.opts.Target)) {
		wrapAttr |= lir.AttrNoUnwind
	}
	dst := pl.cgu.AddFunc(lir.FuncSpec{
		Sym:     wrapSym,
		Sig:     cSig.sig,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Attr:    wrapAttr,
	})
	pl.seenFuncs[wrapSym] = true
	// Register wrapSym so lowerReturnFlagEH preserves its native C unwind
	// pass-through semantics without injecting gTLS.ehPending or AttrNoUnwind.
	pl.cCallbackWrappers[wrapSym] = true

	nBlocks := tmpLIR.NumBlocks()
	dst.Reserve(nBlocks, tmpLIR.NumValues()+4, tmpLIR.NumValues()*2+8)
	for range nBlocks {
		dst.AddBlock()
	}

	rpo := tmpLIR.DomTree().RPO()
	visited := make([]bool, nBlocks)
	order := make([]ssa.BlockID, 0, nBlocks)
	for _, bid := range rpo {
		visited[bid] = true
		order = append(order, bid)
	}
	for bi := range nBlocks {
		if !visited[bi] {
			order = append(order, ssa.BlockID(bi))
		}
	}

	valMap := make([]ssa.ValueID, tmpLIR.NumValues())
	type deferredVal struct {
		srcID ssa.ValueID
		dstID ssa.ValueID
	}
	var deferred []deferredVal
	var argBuf []ssa.ValueID

	for _, bid := range order {
		ob := tmpLIR.Block(bid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)
			if v.Op == lir.OpParam {
				pIdx := int(v.AuxInt)
				name := fmt.Sprintf("p%d", pIdx-cSig.paramOffset)
				if pIdx >= 0 && pIdx < len(cSig.sig.Params) && cSig.sig.Params[pIdx].IsSRet() {
					name = "sret"
				}
				nid := dst.AddValue(bid, lir.OpParam, v.TypeID, v.AuxInt, name)
				dst.SetValueFlags(nid, v.Flags)
				copyLIRValDebug(dst, nid, v)
				valMap[v.ID] = nid
				continue
			}

			isColdTrap := pl.isAllowedColdTrapCall(tmpLIR, ob, v)
			needDefer := v.Op == lir.OpPhi
			argBuf = argBuf[:0]
			if !needDefer {
				for ai := range v.NumArgs() {
					ma := valMap[v.ArgID(ai)]
					if ma == ssa.NoValue {
						needDefer = true
						break
					}
					argBuf = append(argBuf, ma)
				}
			}

			var nid ssa.ValueID
			if isColdTrap {
				thunkSym, thunkSig := pl.ensureColdTrapThunk(v.AuxSym, v)
				if v.AuxSym == "runtime.checkNil" || v.AuxSym == "runtime.panicNil" {
					nid = dst.AddValue(bid, lir.OpCall, pl.tl.voidT, int64(lir.CCC), thunkSym)
				} else if needDefer {
					nid = dst.AddValue(bid, lir.OpCall, pl.tl.voidT, int64(lir.CCC), thunkSym)
					deferred = append(deferred, deferredVal{srcID: v.ID, dstID: nid})
				} else {
					nid = dst.AddValue(bid, lir.OpCall, pl.tl.voidT, int64(lir.CCC), thunkSym, argBuf...)
				}
				dst.AddValueFlags(nid, lir.FlagCold)
				dst.SetCallSig(nid, thunkSig)
			} else {
				if needDefer {
					nid = dst.AddValue(bid, v.Op, v.TypeID, v.AuxInt, v.AuxSym)
					deferred = append(deferred, deferredVal{srcID: v.ID, dstID: nid})
				} else {
					nid = dst.AddValue(bid, v.Op, v.TypeID, v.AuxInt, v.AuxSym, argBuf...)
				}
				flags := v.Flags
				if v.Op == lir.OpCall {
					isOpaque := plan.opaqueCallSyms[v.AuxSym]
					if isOpaque {
						flags &^= lir.FlagNoUnwind
						if !hasStackAlloc && !hasByValParam && isDirectTailRetCall(ob, v.ID) {
							flags |= lir.FlagTail
						}
					} else {
						flags |= lir.FlagNoUnwind
					}
				}
				dst.SetValueFlags(nid, flags)
				if cs, ok := tmpLIR.CallSig(v.ID); ok {
					dst.SetCallSig(nid, cs)
				}
			}
			copyLIRValDebug(dst, nid, v)
			valMap[v.ID] = nid
		}
	}

	var ctrlBuf []ssa.ValueID
	var succBuf []ssa.BlockID
	var caseBuf []int64
	for bi := range nBlocks {
		bid := ssa.BlockID(bi)
		ob := tmpLIR.Block(bid)
		ctrlBuf = ctrlBuf[:0]
		for ci := range ob.NumControls() {
			ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
		}
		succBuf = succBuf[:0]
		for si := range ob.NumSuccs() {
			succBuf = append(succBuf, ob.Succ(si))
		}
		caseBuf = caseBuf[:0]
		for ci := range ob.NumSwitchCases() {
			caseBuf = append(caseBuf, ob.SwitchCase(ci))
		}
		dst.SetBlock(bid, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
		db := dst.Block(bid)
		if loc := ob.TermLoc(); loc.IsValid() {
			db.SetTermLoc(loc)
		}
		if site := ob.TermInlSite(); site != 0 {
			db.SetTermInlSite(site)
		}
		if sc := ob.TermScope(); sc != 0 {
			db.SetTermScope(sc)
		}
	}

	for _, d := range deferred {
		ov := tmpLIR.Value(d.srcID)
		argBuf = argBuf[:0]
		if ov.Op == lir.OpPhi {
			ob := tmpLIR.Block(ov.BlockID)
			pb := dst.Block(ov.BlockID)
			usedPre := make([]bool, ob.NumPreds())
			for pi := range pb.NumPreds() {
				wantPred := pb.Pred(pi)
				matched := -1
				for oi := range ob.NumPreds() {
					if !usedPre[oi] && ob.Pred(oi) == wantPred {
						usedPre[oi] = true
						matched = oi
						break
					}
				}
				if matched >= 0 && matched < ov.NumArgs() {
					argBuf = append(argBuf, valMap[ov.ArgID(matched)])
				} else if pi < ov.NumArgs() {
					argBuf = append(argBuf, valMap[ov.ArgID(pi)])
				}
			}
		} else {
			for ai := range ov.NumArgs() {
				argBuf = append(argBuf, valMap[ov.ArgID(ai)])
			}
		}
		dst.SetValueArgs(d.dstID, argBuf...)
	}

	if tmpLIR.DebugMeta != nil {
		blkMap := make([]ssa.BlockID, nBlocks)
		for bi := range nBlocks {
			blkMap[bi] = ssa.BlockID(bi)
		}
		dm := remapRetFlagDebugMeta(tmpLIR.DebugMeta, valMap, blkMap)
		dm.Name = wrapSym
		dm.IsGlue = true
		dst.DebugMeta = dm
	} else if pl.opts.DebugInfo && !pl.opts.LineTablesOnly {
		dst.DebugMeta = &lir.FuncDebugMeta{
			Name:   wrapSym,
			IsGlue: true,
		}
	}
	return true, nil
}

func copyLIRValDebug(dst *lir.Func, nid ssa.ValueID, src *lir.Value) {
	if src.Loc.IsValid() {
		dst.SetValueLoc(nid, src.Loc)
	}
	if src.InlSite != 0 {
		dst.SetValueInlSite(nid, src.InlSite)
	}
	if src.Scope != 0 {
		dst.SetValueScope(nid, src.Scope)
	}
}

func isDirectTailRetCall(b *lir.Block, callID ssa.ValueID) bool {
	if b.Kind() != lir.BlockRet {
		return false
	}
	nVals := b.NumValues()
	if nVals == 0 || b.Value(nVals-1).ID != callID {
		return false
	}
	if b.NumControls() == 0 {
		return true
	}
	return b.NumControls() == 1 && b.Control(0) == callID
}
