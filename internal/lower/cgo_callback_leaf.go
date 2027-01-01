package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// cCallbackGuardMode selects the entry/exit guard strategy for a Scenario-2
// internal Go->C callback trampoline ($ctram.cdecl / $ctram.stdcall).
//
// Unlike Scenario 1 (exported C-ABI //export functions, which external C code
// may invoke before Go main or directly from Go), Scenario 2 trampolines are
// only created after Go process and package initialization are active and are
// invoked from C with pointer arguments kept live by the outer blocking C
// call's keepAlives (and LLGo's GC is non-moving).
type cCallbackGuardMode uint8

const (
	// cbGuardFull emits full runtime.cgocallbackEnter(1) / Exit / Unwind,
	// balanced shadow GC frames, and DWARF EH landingpads.
	cbGuardFull cCallbackGuardMode = iota

	// cbGuardZeroDirect calls goTargetSym directly with zero runtime guards,
	// zero shadow frames, zero EH landingpads, and zero OS TLS reload (for
	// intra-CGU leaves). Sound only when goTargetSym and all transitive
	// callees are proven !MaySuspend, !MaySafepoint, !MayPanic,
	// !MayWriteBarrier, and !UsesTLS.
	cbGuardZeroDirect

	// cbGuardZeroColdTrap clones an intra-CGU goTargetSym directly into the
	// C trampoline with zero entry/exit guards on all normal paths, routing
	// cold zero-heap-pointer runtime traps (e.g. runtime.checkNil on
	// *(*int32)(a)) to out-of-line CCC thunks (__llgo.ctrap.<trapSym>) that
	// execute full cgocallbackEnter(1) / cgocallbackUnwind before resuming.
	cbGuardZeroColdTrap
)

func (pl *pkgLowerer) emitPendingCCallbackTrampolines() error {
	if len(pl.pendingTrampolines) == 0 {
		return nil
	}
	pending := pl.pendingTrampolines
	pl.pendingTrampolines = nil

	cguBySym := make(map[string]*lir.Func, len(pl.cgu.Funcs))
	for _, fn := range pl.cgu.Funcs {
		if fn != nil {
			cguBySym[fn.Spec.Sym] = fn
		}
	}
	tlsGlobals := make(map[string]bool)
	for i := range pl.cgu.Globals {
		if pl.cgu.Globals[i].TLSModel != lir.TLSNone {
			tlsGlobals[pl.cgu.Globals[i].Sym] = true
		}
	}

	for _, p := range pending {
		delete(pl.seenFuncs, p.wrapSym)
		var noRaceAttr lir.FuncAttr
		if srcLIR := cguBySym[p.targetSym]; srcLIR != nil && srcLIR.Spec.HasAttr(lir.AttrNoRace) {
			noRaceAttr = lir.AttrNoRace
		} else if goFn := pl.pkg.Func(p.targetSym); goFn.Valid() && goFn.IsNoRace() {
			noRaceAttr = lir.AttrNoRace
		}
		if pl.opts.Target.IsFreestanding() || !pl.opts.GCCaps.NeedsShadowRoots || pl.pkg.PkgPath() == "runtime" {
			if err := pl.emitCToGoWrapper(p.wrapSym, p.targetSym, nil, p.goSigType, p.cc, lir.LinkInternal, lir.VisHidden, noRaceAttr, true, false, false); err != nil {
				return err
			}
			continue
		}
		mode := pl.classifyCCallbackGuard(p.targetSym, p.goSigType, p.cc, cguBySym, tlsGlobals)
		switch mode {
		case cbGuardZeroDirect:
			if err := pl.emitCToGoWrapper(p.wrapSym, p.targetSym, nil, p.goSigType, p.cc, lir.LinkInternal, lir.VisHidden, noRaceAttr, true, false, true); err != nil {
				return err
			}
		case cbGuardZeroColdTrap:
			rootLIR := cguBySym[p.targetSym]
			if err := pl.emitZeroGuardColdTrapTrampoline(p.wrapSym, rootLIR, p.goSigType, p.cc); err != nil {
				return err
			}
		default:
			if err := pl.emitCToGoWrapper(p.wrapSym, p.targetSym, nil, p.goSigType, p.cc, lir.LinkInternal, lir.VisHidden, noRaceAttr, false, true, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// isAllowedPureLeafColdTrapSym reports whether sym is a cold, non-returning
// runtime check/panic trap taking zero Go-heap pointer arguments that can be
// safely redirected out-of-line through __llgo.ctrap.<sym>.
func isAllowedPureLeafColdTrapSym(sym string) bool {
	switch sym {
	case "runtime.checkNil",
		"runtime.checkBounds",
		"runtime.checkSliceBounds",
		"runtime.panicBoundsCode",
		"runtime.panicdivide",
		"runtime.panicoverflow",
		"runtime.panicshift",
		"runtime.panicSliceConvert",
		"runtime.panicunsafeslicelen",
		"runtime.panicunsafeslicenilptr",
		"runtime.panicunsafestringlen",
		"runtime.panicunsafestringnilptr":
		return true
	}
	return false
}

func (pl *pkgLowerer) isAllowedColdTrapCall(fn *lir.Func, b *lir.Block, v *lir.Value) bool {
	if b.Kind() != lir.BlockUnreachable || v.Op != lir.OpCall || v.TypeID != pl.tl.voidT {
		return false
	}
	if !isAllowedPureLeafColdTrapSym(v.AuxSym) {
		return false
	}
	if v.AuxSym == "runtime.checkNil" {
		if v.NumArgs() != 1 || v.Arg(0).Op != lir.OpConstNull {
			return false
		}
	} else {
		for ai := range v.NumArgs() {
			if pl.cgu.Type(v.Arg(ai).TypeID).Kind() == lir.PhysPtr {
				return false
			}
		}
	}
	// The trap block must perform only pure value preparation and this single
	// cold trap call (no other calls, stores, atomics, or side effects).
	for vi := range b.NumValues() {
		bv := b.Value(vi)
		if bv.ID == v.ID {
			continue
		}
		switch bv.Op {
		case lir.OpConstInt, lir.OpConstFloat, lir.OpConstNull, lir.OpConstZero,
			lir.OpZExt, lir.OpSExt, lir.OpTrunc, lir.OpBitCast, lir.OpSelect, lir.OpSelectN:
			continue
		default:
			return false
		}
	}
	return true
}

func isPureLocalGoIRStackAddr(v goir.Value) bool {
	for depth := 0; depth < 8 && v.Valid(); depth++ {
		switch v.Op() {
		case goir.OpAlloc:
			return true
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

// goFuncHasNoHeapPtrWrite verifies on GoIR that fn never writes a GC-traceable
// pointer to any heap or global location, never accesses closure/TLS/runtime
// concurrency state, and never performs an atomic pointer operation.
func goFuncHasNoHeapPtrWrite(pkg *goir.Package, fn goir.Func) bool {
	for bi := range fn.NumBlocks() {
		gb := fn.BlockAt(bi)
		if gb.Kind() == goir.BlockExit {
			return false
		}
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpHeapAlloc, goir.OpMakeClosure, goir.OpClosureEnv,
				goir.OpCallIndirect, goir.OpIfaceCall, goir.OpForeignCall,
				goir.OpMakeIface, goir.OpTypeAssert,
				goir.OpMapMake, goir.OpMapLookup, goir.OpMapAssign, goir.OpMapDelete,
				goir.OpMapClear, goir.OpMapIterInit, goir.OpMapIterNext,
				goir.OpChanMake, goir.OpChanSend, goir.OpChanRecv, goir.OpChanClose, goir.OpChanSelect,
				goir.OpGoSpawn, goir.OpPreemptCheck,
				goir.OpDeferPush, goir.OpDeferRun, goir.OpPanic, goir.OpRecover,
				goir.OpSliceAppend, goir.OpStringConcat,
				goir.OpCoroAllocFrame, goir.OpCoroSuspend:
				return false
			case goir.OpStore:
				if v.NumArgs() >= 2 && v.Arg(1).Type().HasPointers() && !isPureLocalGoIRStackAddr(v.Arg(0)) {
					return false
				}
			case goir.OpMemCopy, goir.OpMemZero:
				if v.NumArgs() < 1 {
					return false
				}
				if !isPureLocalGoIRStackAddr(v.Arg(0)) {
					if v.AuxType() == 0 {
						return false
					}
					if pkg.Type(v.AuxType()).HasPointers() {
						return false
					}
				}
			case goir.OpSliceCopy:
				if v.NumArgs() >= 1 && v.Arg(0).Type().Kind() == goir.TypeSlice && v.Arg(0).Type().Elem().HasPointers() {
					return false
				}
			case goir.OpAtomic:
				if v.Type().HasPointers() {
					return false
				}
				for ai := range v.NumArgs() {
					if v.Arg(ai).Type().HasPointers() {
						return false
					}
				}
			}
		}
	}
	return true
}

func (pl *pkgLowerer) lirSigMatchesCWrapper(rootLIR *lir.Func, goSigType goir.Type, cc directive.CallConv) bool {
	if rootLIR == nil || rootLIR.Spec.Sig.CallConv != lir.CCGo || rootLIR.Spec.Sig.Variadic {
		return false
	}
	paramTypes := make([]goir.Type, goSigType.NumParams())
	for i := range paramTypes {
		paramTypes[i] = goSigType.Param(i)
	}
	resTypes := make([]goir.Type, goSigType.NumResults())
	for i := range resTypes {
		resTypes[i] = goSigType.Result(i)
	}
	cSig, err := pl.tl.lowerCallSig(paramTypes, resTypes, cc, false)
	if err != nil {
		return false
	}
	rs := rootLIR.Spec.Sig
	if len(cSig.sig.Params) != len(rs.Params) || len(cSig.sig.Results) != len(rs.Results) {
		return false
	}
	for i := range cSig.sig.Params {
		cp, rp := cSig.sig.Params[i], rs.Params[i]
		if cp.TypeID != rp.TypeID || cp.IsSRet() != rp.IsSRet() || cp.IsByVal() != rp.IsByVal() || cp.ByValSize != rp.ByValSize {
			return false
		}
	}
	for i := range cSig.sig.Results {
		if cSig.sig.Results[i] != rs.Results[i] {
			return false
		}
	}
	return true
}

// classifyCCallbackGuard proves whether Scenario-2 callback targetSym can
// safely use cbGuardZeroDirect or cbGuardZeroColdTrap instead of cbGuardFull.
// Requires whole-program IPA facts (pl.facts != nil, closed world, no
// SetPanicOnFault) AND transitive GoIR + post-shadow LIR verification across
// every reachable callee in pl.cgu.
func (pl *pkgLowerer) classifyCCallbackGuard(
	targetSym string,
	goSigType goir.Type,
	cc directive.CallConv,
	cguBySym map[string]*lir.Func,
	tlsGlobals map[string]bool,
) cCallbackGuardMode {
	if pl.facts == nil || pl.facts.ProgramCaps().PluginHostOpenWorld || pl.facts.HasPanicOnFault() {
		return cbGuardFull
	}
	rootLIR := cguBySym[targetSym]
	if rootLIR == nil || rootLIR.NumBlocks() == 0 {
		return cbGuardFull
	}
	if rootLIR.Spec.Sig.CallConv != lir.CCGo || rootLIR.Spec.Sig.Variadic {
		return cbGuardFull
	}

	visited := map[string]bool{targetSym: true}
	queue := []*lir.Func{rootLIR}
	hasColdTrap := false

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		sym := cur.Spec.Sym

		ff := pl.facts.Func(sym)
		if !ff.Reachable() || ff.MaySuspend() || ff.MaySafepoint() {
			return cbGuardFull
		}
		if cur != rootLIR && ff.MayPanic() {
			return cbGuardFull
		}

		goFn := pl.pkg.Func(sym)
		if !goFn.Valid() || !goFn.IsDefined() || !goFuncHasNoHeapPtrWrite(pl.pkg, goFn) {
			return cbGuardFull
		}

		for bi := range cur.NumBlocks() {
			b := cur.BlockAt(bi)
			if b.Kind() == lir.BlockInvoke {
				return cbGuardFull
			}
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op {
				case lir.OpCallIndirect, lir.OpInlineAsm, lir.OpLandingPad, lir.OpResume:
					return cbGuardFull
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.gTLS" ||
						strings.HasPrefix(v.AuxSym, "runtime.") ||
						strings.HasPrefix(v.AuxSym, "__llgo_") ||
						tlsGlobals[v.AuxSym] {
						return cbGuardFull
					}
				case lir.OpAtomicLoad, lir.OpAtomicStore, lir.OpAtomicRMW, lir.OpAtomicCmpXchg:
					if pl.cgu.Type(v.TypeID).Kind() == lir.PhysPtr {
						return cbGuardFull
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						if pl.cgu.Type(v.Arg(ai).TypeID).Kind() == lir.PhysPtr {
							return cbGuardFull
						}
					}
				case lir.OpCall:
					if cur == rootLIR && pl.isAllowedColdTrapCall(cur, b, v) {
						hasColdTrap = true
						continue
					}
					if v.AuxSym == "" ||
						strings.HasPrefix(v.AuxSym, "runtime.") ||
						strings.HasPrefix(v.AuxSym, "__llgo") ||
						strings.HasPrefix(v.AuxSym, "llvm.") {
						return cbGuardFull
					}
					callCC := lir.CallConv(v.AuxInt)
					if cs, ok := cur.CallSig(v.ID); ok && cs.CallConv != lir.CCGo {
						callCC = cs.CallConv
					}
					if callCC != lir.CCGo {
						return cbGuardFull
					}
					callee := cguBySym[v.AuxSym]
					if callee == nil || callee.NumBlocks() == 0 {
						return cbGuardFull
					}
					if !visited[callee.Spec.Sym] {
						visited[callee.Spec.Sym] = true
						queue = append(queue, callee)
					}
				}
			}
		}
	}

	if hasColdTrap {
		if !pl.lirSigMatchesCWrapper(rootLIR, goSigType, cc) {
			return cbGuardFull
		}
		return cbGuardZeroColdTrap
	}
	if !rootLIR.Spec.IsNoUnwind() {
		return cbGuardFull
	}
	return cbGuardZeroDirect
}

// emitZeroGuardColdTrapTrampoline clones rootLIR directly into the C-callable
// trampoline wrapSym (omitting AttrPreserveFP so LLVM shrink-wraps the frame
// strictly into cold trap blocks) and redirects every cold zero-heap-arg trap
// call to a deduplicated out-of-line CCC thunk __llgo.ctrap.<trapSym>.
func (pl *pkgLowerer) emitZeroGuardColdTrapTrampoline(
	wrapSym string,
	rootLIR *lir.Func,
	sigType goir.Type,
	cc directive.CallConv,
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

	var wrapAttr lir.FuncAttr
	if rootLIR != nil && rootLIR.Spec.HasAttr(lir.AttrNoRace) {
		wrapAttr |= lir.AttrNoRace
	}
	if pl.opts.Target != nil && pl.opts.Target.IsBareMetal() {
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

	nBlocks := rootLIR.NumBlocks()
	dst.Reserve(nBlocks, rootLIR.NumValues()+4, rootLIR.NumValues()*2+8)
	for range nBlocks {
		dst.AddBlock()
	}

	rpo := rootLIR.DomTree().RPO()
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

	valMap := make([]ssa.ValueID, rootLIR.NumValues())
	type deferredVal struct {
		srcID ssa.ValueID
		dstID ssa.ValueID
	}
	var deferred []deferredVal
	var argBuf []ssa.ValueID

	for _, bid := range order {
		ob := rootLIR.Block(bid)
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
				valMap[v.ID] = nid
				continue
			}

			isColdTrap := pl.isAllowedColdTrapCall(rootLIR, ob, v)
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
				if v.AuxSym == "runtime.checkNil" {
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
					flags |= lir.FlagNoUnwind
				}
				dst.SetValueFlags(nid, flags)
				if cs, ok := rootLIR.CallSig(v.ID); ok {
					dst.SetCallSig(nid, cs)
				}
			}
			valMap[v.ID] = nid
		}
	}

	var ctrlBuf []ssa.ValueID
	var succBuf []ssa.BlockID
	var caseBuf []int64
	for bi := range nBlocks {
		bid := ssa.BlockID(bi)
		ob := rootLIR.Block(bid)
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
	}

	for _, d := range deferred {
		ov := rootLIR.Value(d.srcID)
		argBuf = argBuf[:0]
		if ov.Op == lir.OpPhi {
			ob := rootLIR.Block(ov.BlockID)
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

	if pl.opts.DebugInfo && !pl.opts.LineTablesOnly {
		dst.DebugMeta = &lir.FuncDebugMeta{
			Name:   wrapSym,
			IsGlue: true,
		}
	}
	return nil
}

// ensureColdTrapThunk synthesizes a deduplicated cold out-of-line CCC thunk
// `__llgo.ctrap.<trapSym>` that transitions back into Go via
// runtime.cgocallbackEnter(1), invokes trapSym with full DWARF EH unwind
// containment (runtime.cgocallbackUnwind + exRootSlot), and restores cState on
// unwind/resume. Calling it via CCC keeps the hot pure-leaf $ctram free of OS
// TLS reloads and swiftself dependencies.
func (pl *pkgLowerer) ensureColdTrapThunk(trapSym string, callVal *lir.Value) (string, lir.FuncSig) {
	thunkSym := "__llgo.ctrap." + trapSym
	var params []lir.ParamSpec
	if trapSym != "runtime.checkNil" {
		params = make([]lir.ParamSpec, callVal.NumArgs())
		for i := range params {
			params[i] = lir.ParamSpec{TypeID: callVal.Arg(i).TypeID}
		}
	}
	sig := lir.FuncSig{
		CallConv: lir.CCC,
		Params:   params,
	}
	if pl.seenFuncs[thunkSym] {
		return thunkSym, sig
	}

	attr := lir.AttrCold | lir.AttrNoInline | lir.AttrPreserveFP
	if pl.opts.Target != nil && pl.opts.Target.IsBareMetal() {
		attr &^= lir.AttrPreserveFP
		attr |= lir.AttrNoUnwind
	}
	fn := pl.cgu.AddFunc(lir.FuncSpec{
		Sym:     thunkSym,
		Sig:     sig,
		Linkage: lir.LinkOnceODR,
		Vis:     lir.VisHidden,
		Attr:    attr,
	})
	pl.seenFuncs[thunkSym] = true

	b0 := fn.AddBlock()
	var trapArgs []ssa.ValueID
	if trapSym == "runtime.checkNil" {
		trapArgs = []ssa.ValueID{fn.AddValue(b0, lir.OpConstNull, pl.tl.ptrT, 0, "")}
	} else {
		trapArgs = make([]ssa.ValueID, len(params))
		for i, ps := range params {
			trapArgs[i] = fn.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), fmt.Sprintf("p%d", i))
		}
	}

	useEH := pl.opts.Target == nil || pl.opts.Target.UsesDwarfEH()
	needShadow := pl.opts.GCCaps.NeedsShadowRoots

	var exRootSlot ssa.ValueID
	if needShadow && useEH {
		exRootSlot = fn.AddValue(b0, lir.OpStackAlloc, pl.tl.ptrT, pl.tl.shadowHeaderSize()+pl.tl.wordSize, "ctrap_ex_root")
		if pl.tl.wordSize > 1 {
			fn.Value(exRootSlot).AddFlags(lir.EncodeAlignFlag(pl.tl.wordSize))
		}
	}

	expectInCVal := fn.AddValue(b0, lir.OpConstInt, pl.tl.i32T, 1, "")
	savedTok := fn.AddValue(b0, lir.OpCall, pl.tl.i32T, 0, "runtime.cgocallbackEnter", expectInCVal)
	fn.Value(savedTok).AddFlags(lir.FlagNoUnwind)

	var tlsVal, savedGCFrame ssa.ValueID
	if exRootSlot != ssa.NoValue {
		tlsVal = fn.AddValue(b0, lir.OpCall, pl.tl.ptrT, 0, "runtime.tlsPtr")
		fn.Value(tlsVal).AddFlags(lir.FlagNoUnwind)
		savedGCFrame = fn.AddValue(b0, lir.OpLoad, pl.tl.ptrT, pl.tl.addrSize, "", tlsVal)
	}

	trapCall := fn.AddValue(b0, lir.OpCall, pl.tl.voidT, int64(lir.CCGo), trapSym, trapArgs...)
	fn.Value(trapCall).AddFlags(lir.FlagCold)

	if useEH {
		bNorm := fn.AddBlock()
		bUnw := fn.AddBlock()
		fn.SetBlock(b0, lir.BlockInvoke, []ssa.ValueID{trapCall}, []ssa.BlockID{bNorm, bUnw})

		ex := fn.AddValue(bUnw, lir.OpLandingPad, pl.tl.ptrT, 0, "__llgo_eh_personality")
		fn.Value(ex).AddFlags(lir.FlagCleanup)
		if savedGCFrame != ssa.NoValue {
			_ = fn.AddValue(bUnw, lir.OpStore, pl.tl.voidT, pl.tl.addrSize, "", tlsVal, savedGCFrame)
		}
		exData := fn.AddValue(bUnw, lir.OpCall, pl.tl.ptrT, 0, "runtime.ehPayloadData", ex)
		fn.Value(exData).AddFlags(lir.FlagNoUnwind)
		if exRootSlot != ssa.NoValue {
			sp := fn.AddValue(bUnw, lir.OpFieldPtr, pl.tl.ptrT, pl.tl.shadowSlotOffset(0), "", exRootSlot)
			_ = fn.AddValue(bUnw, lir.OpStore, pl.tl.voidT, pl.tl.wordSize, "", sp, exData)
			pushEx := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.gcPush1", tlsVal, exRootSlot)
			fn.Value(pushEx).AddFlags(lir.FlagNoUnwind)
			popEx := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.gcPop", tlsVal, exRootSlot)
			fn.Value(popEx).AddFlags(lir.FlagNoUnwind)
		}
		unwExit := fn.AddValue(bUnw, lir.OpCall, pl.tl.voidT, 0, "runtime.cgocallbackUnwind", savedTok, exData)
		fn.Value(unwExit).AddFlags(lir.FlagNoUnwind)
		_ = fn.AddValue(bUnw, lir.OpResume, pl.tl.voidT, 0, "", ex)
		fn.SetBlock(bUnw, lir.BlockUnreachable, nil, nil)

		exitCall := fn.AddValue(bNorm, lir.OpCall, pl.tl.voidT, 0, "runtime.cgocallbackExit", savedTok)
		fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(bNorm, lir.BlockRet, nil, nil)
	} else {
		exitCall := fn.AddValue(b0, lir.OpCall, pl.tl.voidT, 0, "runtime.cgocallbackExit", savedTok)
		fn.Value(exitCall).AddFlags(lir.FlagNoUnwind)
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
	}

	if pl.opts.DebugInfo && !pl.opts.LineTablesOnly {
		fn.DebugMeta = &lir.FuncDebugMeta{
			Name:   thunkSym,
			IsGlue: true,
		}
	}
	return thunkSym, sig
}
