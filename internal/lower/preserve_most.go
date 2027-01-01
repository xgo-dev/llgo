package lower

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func runtimeDeclAttrs(sym string, spec *target.Spec) (lir.FuncAttr, bool) {
	a := rtcontract.Lookup(sym)
	var attr lir.FuncAttr
	switch {
	case a.Has(rtcontract.AttrNoReturn):
		attr = lir.AttrCold
		if targetHasNoReturnTrap(spec) && isFatalAbortSym(sym) {
			attr |= lir.AttrNoReturn
		}
	case a.Has(rtcontract.AttrCold):
		attr = lir.AttrCold
		if a.Has(rtcontract.AttrNoPanic) {
			attr |= lir.AttrNoUnwind
		}
	case a.Has(rtcontract.AttrReadOnly):
		attr = lir.AttrReadOnly | lir.AttrNoUnwind
	}
	if a.Has(rtcontract.AttrRetNonNull) {
		attr |= lir.AttrRetNonNull
		if a.Has(rtcontract.AttrNoPanic) {
			attr |= lir.AttrNoUnwind
		}
	}
	return attr, attr != 0
}

// TargetSupportsPreserveMostCC reports whether spec supports LLVM's
// preserve_mostcc calling convention alongside swiftself TLS.
func TargetSupportsPreserveMostCC(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	if spec.GOARCH != "arm64" && spec.GOARCH != "amd64" {
		return false
	}
	switch spec.GOOS {
	case "darwin", "linux", "freebsd":
		return true
	}
	return false
}

type preserveMostTarget struct {
	targetSym    string
	thunkSym     string
	noUnwind     bool
	checkGCPhase bool
	preserveFP   bool
}

func preserveMostTargetForInlineHook(inlineSym string) (preserveMostTarget, bool) {
	switch inlineSym {
	case "__llgo.inline.gcWriteBarrier", "__llgo.inline.gcWriteBarrierCond":
		return preserveMostTarget{
			targetSym: "runtime.gcWriteBarrier",
			thunkSym:  "__llgo.pm.gcWriteBarrier",
			noUnwind:  true,
		}, true
	case "__llgo.inline.gcWriteBarrierRange", "__llgo.inline.gcWriteBarrierRangeCond":
		return preserveMostTarget{
			targetSym: "runtime.gcWriteBarrierRange",
			thunkSym:  "__llgo.pm.gcWriteBarrierRange",
			noUnwind:  true,
		}, true
	default:
		return preserveMostTarget{}, false
	}
}

func preserveMostTargetForColdCall(v *lir.Value) (preserveMostTarget, bool) {
	switch v.AuxSym {
	case "runtime.preemptPoll":
		return preserveMostTarget{
			targetSym: "runtime.preemptPoll",
			thunkSym:  "__llgo.pm.preemptPoll",
			noUnwind:  true,
		}, true
	case "runtime.coroAllocFrame":
		return preserveMostTarget{
			targetSym: "runtime.coroAllocFrame",
			thunkSym:  "__llgo.pm.coroAllocFrame",
			noUnwind:  true,
		}, true
	case "runtime.coroAllocFrameDesc":
		return preserveMostTarget{
			targetSym: "runtime.coroAllocFrameDesc",
			thunkSym:  "__llgo.pm.coroAllocFrameDesc",
			noUnwind:  true,
		}, true
	case "runtime.assertI2TCheck":
		return preserveMostTarget{
			targetSym: "runtime.assertI2TCheck",
			thunkSym:  "__llgo.pm.assertI2TCheck",
			noUnwind:  true,
		}, true
	case "runtime.growslice":
		return preserveMostTarget{
			targetSym: "runtime.growslice",
			thunkSym:  "__llgo.pm.growslice",
			noUnwind:  false,
		}, true
	case "runtime.growsliceNoScan":
		return preserveMostTarget{
			targetSym: "runtime.growsliceNoScan",
			thunkSym:  "__llgo.pm.growsliceNoScan",
			noUnwind:  false,
		}, true
	case "runtime.gcAlloc":
		if v.HasFlag(lir.FlagCold) {
			return preserveMostTarget{
				targetSym:  "runtime.gcAllocFromPM",
				thunkSym:   "__llgo.pm.gcAlloc",
				noUnwind:   true,
				preserveFP: true,
			}, true
		}
		return preserveMostTarget{}, false
	case "runtime.gcAllocNoScan":
		if v.HasFlag(lir.FlagCold) {
			return preserveMostTarget{
				targetSym:  "runtime.gcAllocNoScanFromPM",
				thunkSym:   "__llgo.pm.gcAllocNoScan",
				noUnwind:   true,
				preserveFP: true,
			}, true
		}
		return preserveMostTarget{}, false
	case "runtime.gcWriteBarrier":
		if v.HasFlag(lir.FlagCold) {
			return preserveMostTarget{
				targetSym: "runtime.gcWriteBarrier",
				thunkSym:  "__llgo.pm.gcWriteBarrier",
				noUnwind:  true,
			}, true
		}
		return preserveMostTarget{
			targetSym:    "runtime.gcWriteBarrier",
			thunkSym:     "__llgo.pm.gcWriteBarrierCheck",
			noUnwind:     true,
			checkGCPhase: true,
		}, true
	case "runtime.gcWriteBarrierRange":
		if v.HasFlag(lir.FlagCold) {
			return preserveMostTarget{
				targetSym: "runtime.gcWriteBarrierRange",
				thunkSym:  "__llgo.pm.gcWriteBarrierRange",
				noUnwind:  true,
			}, true
		}
		return preserveMostTarget{
			targetSym:    "runtime.gcWriteBarrierRange",
			thunkSym:     "__llgo.pm.gcWriteBarrierRangeCheck",
			noUnwind:     true,
			checkGCPhase: true,
		}, true
	default:
		return preserveMostTarget{}, false
	}
}

// applyPreserveMostSlowPaths routes cold runtime slow-path call sites through
// LinkWeakODR preserve_mostcc thunks (__llgo.pm.*) so LLVM can keep caller
// registers live across cold branches and shrink-wrap hot fast paths:
//   - Guarded write-barrier slow calls inside __llgo.inline.gcWriteBarrier[Range]
//     and FlagCold range-WB slow blocks route to __llgo.pm.gcWriteBarrier[Range].
//   - In non-runtime CGUs, cold helpers (runtime.preemptPoll, runtime.coroAllocFrame,
//     runtime.assertI2TCheck, runtime.growslice, runtime.growsliceNoScan) route
//     to direct __llgo.pm.* thunks, and unguarded out-of-line write barriers
//     (-Os/-Oz/cold/$resume/defer) route to __llgo.pm.gcWriteBarrier[Range]Check
//     thunks that check runtime.gcPhase == 1 before saving preserve_mostcc
//     registers so gcPhase == 0 returns with zero spills.
func applyPreserveMostSlowPaths(cgu *lir.CGU, spec *target.Spec, hasPanicOnFault bool) {
	if cgu == nil || !TargetSupportsPreserveMostCC(spec) {
		return
	}
	existing := make(map[string]*lir.Func, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn != nil {
			existing[fn.Spec.Sym] = fn
		}
	}
	isRuntimeCGU := cgu.ID == "runtime"

	type pendingThunk struct {
		target preserveMostTarget
		goSig  lir.FuncSig
		pmSig  lir.FuncSig
	}
	var toEmit []pendingThunk
	scheduled := make(map[string]lir.FuncSig, 8)

	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || strings.HasPrefix(fn.Spec.Sym, "__llgo.pm.") {
			continue
		}
		hookTarget, isInlineHook := preserveMostTargetForInlineHook(fn.Spec.Sym)
		if isRuntimeCGU && !isInlineHook {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall {
					continue
				}
				var tgt preserveMostTarget
				if isInlineHook {
					if v.AuxSym != hookTarget.targetSym {
						continue
					}
					tgt = hookTarget
				} else {
					var ok bool
					tgt, ok = preserveMostTargetForColdCall(v)
					if !ok {
						continue
					}
				}
				goSig := callSigForValue(cgu, fn, v, existing[v.AuxSym])
				if len(goSig.Results) > 1 {
					continue
				}
				if prevSig, exists := scheduled[tgt.thunkSym]; exists {
					if !lirFuncSigsEqual(cgu, prevSig, goSig) {
						continue
					}
				} else if exFn := existing[tgt.thunkSym]; exFn != nil {
					if !lirFuncSigsEqual(cgu, exFn.Spec.Sig, goSig) {
						continue
					}
				} else {
					pmSig := lir.FuncSig{
						CallConv: lir.CCPreserveMost,
						Params:   slices.Clone(goSig.Params),
						Results:  slices.Clone(goSig.Results),
						Variadic: goSig.Variadic,
					}
					scheduled[tgt.thunkSym] = goSig
					toEmit = append(toEmit, pendingThunk{
						target: tgt,
						goSig:  goSig,
						pmSig:  pmSig,
					})
				}
				pmSig := lir.FuncSig{
					CallConv: lir.CCPreserveMost,
					Params:   slices.Clone(goSig.Params),
					Results:  slices.Clone(goSig.Results),
					Variadic: goSig.Variadic,
				}
				v.SetAuxSym(tgt.thunkSym)
				fn.SetCallSig(v.ID, pmSig)
				v.AddFlags(lir.FlagCold)
				v.ClearFlags(lir.FlagTail)
			}
		}
	}

	if len(toEmit) == 0 {
		return
	}

	voidT := findOrAddScalarType(cgu, lir.PhysVoid, 0, 1)
	var ptrT, i1T, i32T lir.TypeID

	for _, pt := range toEmit {
		attr := lir.AttrCold | lir.AttrNoInline
		if pt.target.noUnwind || !hasPanicOnFault {
			attr |= lir.AttrNoUnwind
		}
		if len(pt.pmSig.Results) == 1 && cgu.Type(pt.pmSig.Results[0]).Kind() == lir.PhysPtr &&
			rtcontract.Lookup(pt.target.targetSym).Has(rtcontract.AttrRetNonNull) {
			attr |= lir.AttrRetNonNull
		}
		if pt.target.preserveFP {
			attr |= lir.AttrPreserveFPNonLeaf
		}
		thunk := cgu.AddFunc(lir.FuncSpec{
			Sym:     pt.target.thunkSym,
			Linkage: lir.LinkWeakODR,
			Vis:     lir.VisHidden,
			Attr:    attr,
			Sig:     pt.pmSig,
		})
		b0 := thunk.AddBlock()
		args := make([]ssa.ValueID, len(pt.pmSig.Params))
		for i, ps := range pt.pmSig.Params {
			args[i] = thunk.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), "")
		}
		if pt.target.checkGCPhase {
			if ptrT == 0 {
				ptrT = findOrAddScalarType(cgu, lir.PhysPtr, cgu.AddrSize, cgu.AddrSize)
				i1T = findOrAddScalarType(cgu, lir.PhysI1, 1, 1)
				i32T = findOrAddScalarType(cgu, lir.PhysI32, 4, 4)
			}
			bSlow := thunk.AddBlock()
			bDone := thunk.AddBlock()
			gcStateAddr := thunk.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gcPhase")
			gcState := thunk.AddValue(b0, lir.OpLoad, i32T, 4, "", gcStateAddr)
			on := thunk.AddValue(b0, lir.OpTrunc, i1T, 0, "", gcState)
			cFalse := thunk.AddValue(b0, lir.OpConstInt, i1T, 0, "")
			unlikelyOn := thunk.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", on, cFalse)
			thunk.SetBlock(b0, lir.BlockIf, []ssa.ValueID{unlikelyOn}, []ssa.BlockID{bSlow, bDone})

			call := thunk.AddValue(bSlow, lir.OpCall, voidT, 0, pt.target.targetSym, args...)
			thunk.Value(call).AddFlags(lir.FlagNoUnwind)
			thunk.SetCallSig(call, pt.goSig)
			thunk.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bDone})
			thunk.SetBlock(bDone, lir.BlockRet, nil, nil)
			continue
		}

		retT := voidT
		if len(pt.pmSig.Results) == 1 {
			retT = pt.pmSig.Results[0]
		}
		call := thunk.AddValue(b0, lir.OpCall, retT, 0, pt.target.targetSym, args...)
		if pt.target.noUnwind || !hasPanicOnFault {
			thunk.Value(call).AddFlags(lir.FlagNoUnwind)
		}
		thunk.SetCallSig(call, pt.goSig)
		if len(pt.pmSig.Results) == 1 {
			thunk.SetBlock(b0, lir.BlockRet, []ssa.ValueID{call}, nil)
		} else {
			thunk.SetBlock(b0, lir.BlockRet, nil, nil)
		}
	}
}

func lirFuncSigsEqual(cgu *lir.CGU, a, b lir.FuncSig) bool {
	if a.Variadic != b.Variadic || len(a.Results) != len(b.Results) {
		return false
	}
	if !lirParamSpecsEqual(cgu, a.Params, b.Params) {
		return false
	}
	for i := range a.Results {
		if !lirTypesEqual(cgu, a.Results[i], b.Results[i]) {
			return false
		}
	}
	return true
}

func callSigForValue(cgu *lir.CGU, fn *lir.Func, v *lir.Value, callee *lir.Func) lir.FuncSig {
	if cs, ok := fn.CallSig(v.ID); ok {
		return lir.FuncSig{
			CallConv: cs.CallConv,
			Params:   slices.Clone(cs.Params),
			Results:  slices.Clone(cs.Results),
			Variadic: cs.Variadic,
		}
	}
	if callee != nil {
		return lir.FuncSig{
			CallConv: callee.Spec.Sig.CallConv,
			Params:   slices.Clone(callee.Spec.Sig.Params),
			Results:  slices.Clone(callee.Spec.Sig.Results),
			Variadic: callee.Spec.Sig.Variadic,
		}
	}
	params := make([]lir.ParamSpec, v.NumArgs())
	for ai := range v.NumArgs() {
		params[ai] = lir.ParamSpec{TypeID: v.Arg(ai).TypeID}
	}
	var results []lir.TypeID
	if cgu.Type(v.TypeID).Kind() != lir.PhysVoid {
		results = []lir.TypeID{v.TypeID}
	}
	return lir.FuncSig{
		CallConv: lir.CCGo,
		Params:   params,
		Results:  results,
	}
}
