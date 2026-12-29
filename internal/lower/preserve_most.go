package lower

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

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

func preserveMostThunkForInlineHook(inlineSym string) (targetSym, thunkSym string, ok bool) {
	switch inlineSym {
	case "__llgo.inline.gcWriteBarrier":
		return "runtime.gcWriteBarrier", "__llgo.pm.gcWriteBarrier", true
	case "__llgo.inline.gcWriteBarrierRange":
		return "runtime.gcWriteBarrierRange", "__llgo.pm.gcWriteBarrierRange", true
	default:
		return "", "", false
	}
}

// applyPreserveMostSlowPaths routes guarded write-barrier slow calls inside
// __llgo.inline.gcWriteBarrier and __llgo.inline.gcWriteBarrierRange through
// LinkWeakODR preserve_mostcc thunks (__llgo.pm.gcWriteBarrier[Range]).
//
// Because those inline hooks already gate the slow call behind
// runtime.gcPhase == 1, the preserve_mostcc prologue only runs during active
// concurrent GC marking while allowing LLVM to keep caller-saved GPRs live
// across the fast path with zero extra prologue spills. Direct unguarded
// callers of runtime.gcWriteBarrier[Range] (under -Os/-Oz or in cold functions)
// retain standard CCGo so the gcPhase == 0 early return never pays
// preserve_mostcc register saves.
func applyPreserveMostSlowPaths(cgu *lir.CGU, spec *target.Spec) {
	if cgu == nil || !TargetSupportsPreserveMostCC(spec) {
		return
	}
	existing := make(map[string]*lir.Func, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn != nil {
			existing[fn.Spec.Sym] = fn
		}
	}

	type pendingThunk struct {
		targetSym string
		thunkSym  string
		goSig     lir.FuncSig
		pmSig     lir.FuncSig
	}
	var toEmit []pendingThunk
	scheduled := make(map[string]bool, 2)

	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		targetSym, thunkSym, ok := preserveMostThunkForInlineHook(fn.Spec.Sym)
		if !ok {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op != lir.OpCall || v.AuxSym != targetSym {
					continue
				}
				goSig := callSigForValue(cgu, fn, v, existing[targetSym])
				pmSig := lir.FuncSig{
					CallConv: lir.CCPreserveMost,
					Params:   slices.Clone(goSig.Params),
					Results:  slices.Clone(goSig.Results),
					Variadic: goSig.Variadic,
				}
				v.AuxSym = thunkSym
				fn.SetCallSig(v.ID, pmSig)
				v.AddFlags(lir.FlagCold)
				v.Flags &^= lir.FlagTail
				if !scheduled[thunkSym] && existing[thunkSym] == nil {
					scheduled[thunkSym] = true
					toEmit = append(toEmit, pendingThunk{
						targetSym: targetSym,
						thunkSym:  thunkSym,
						goSig:     goSig,
						pmSig:     pmSig,
					})
				}
			}
		}
	}

	for _, pt := range toEmit {
		thunk := cgu.AddFunc(lir.FuncSpec{
			Sym:     pt.thunkSym,
			Linkage: lir.LinkWeakODR,
			Vis:     lir.VisHidden,
			Attr:    lir.AttrCold | lir.AttrNoInline | lir.AttrNoUnwind,
			Sig:     pt.pmSig,
		})
		b0 := thunk.AddBlock()
		args := make([]ssa.ValueID, len(pt.pmSig.Params))
		for i, ps := range pt.pmSig.Params {
			args[i] = thunk.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), "")
		}
		retT := cgu.AddType(lir.PhysVoid, 0, 1)
		call := thunk.AddValue(b0, lir.OpCall, retT, 0, pt.targetSym, args...)
		thunk.Value(call).AddFlags(lir.FlagNoUnwind)
		thunk.SetCallSig(call, pt.goSig)
		thunk.SetBlock(b0, lir.BlockRet, nil, nil)
	}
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
