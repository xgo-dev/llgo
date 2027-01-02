package goir

import (
	"cmp"
	"go/token"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// resolveLocalFuncVal resolves a local SSA value to a static function/closure
// symbol, a function parameter (0..63), or a literal nil function value.
func resolveLocalFuncVal(v Value) (sym string, isParam bool, paramIdx int, isNil bool) {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && v.Arg(0).Op() == OpMakeClosure {
				v = v.Arg(0)
				continue
			}
		case OpFuncAddr, OpMakeClosure:
			return v.SymName(), false, -1, false
		case OpParam:
			idx := int(v.AuxInt())
			if idx >= 0 && idx < 64 {
				return "", true, idx, false
			}
			return "", false, -1, false
		case OpConstNil, OpConstZero:
			return "", false, -1, true
		}
		return "", false, -1, false
	}
	return "", false, -1, false
}

// funcValClassification partitions OpFuncAddr/OpMakeClosure values inside f
// into non-escaping spawn/defer/direct-call targets, scoped single-callee
// direct-call arguments (recorded in FuncSummary.ScopedFuncValSigs), and
// globally escaping function values (kept in FuncSummary.FuncValSigs).
type funcValClassification struct {
	skipGlobal map[ssa.ValueID]bool
	scoped     []ScopedFuncSigTarget
}

func classifyLocalFuncVals(f Func) funcValClassification {
	originOf := make(map[ssa.ValueID]ssa.ValueID)
	candSym := make(map[ssa.ValueID]string)
	candSig := make(map[ssa.ValueID]string)
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			switch v.Op() {
			case OpFuncAddr:
				if sym := v.SymName(); sym != "" {
					candSym[v.ID()] = sym
					candSig[v.ID()] = CanonicalFuncSigKey(v.Type())
				}
			case OpMakeClosure:
				if sym := v.SymName(); sym != "" {
					candSym[v.ID()] = sym
					ft := v.Type()
					if ft.IsTuple() && ft.NumTupleElems() > 0 {
						ft = ft.TupleElem(0)
					}
					candSig[v.ID()] = CanonicalFuncSigKey(ft)
				}
			case OpSelectN:
				if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
					src := v.Arg(0)
					if src.Op() == OpMakeClosure {
						originOf[v.ID()] = src.ID()
					}
				}
			case OpConvert:
				if v.NumArgs() == 1 && v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc {
					srcID := v.ArgID(0)
					if o, ok := originOf[srcID]; ok {
						srcID = o
					}
					if _, isCand := candSym[srcID]; isCand {
						originOf[v.ID()] = srcID
					}
				}
			}
		}
	}
	if len(candSym) == 0 {
		return funcValClassification{}
	}
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			if v.Op() == OpConvert && v.NumArgs() == 1 && v.Type().Kind() == TypeFunc && v.Arg(0).Type().Kind() == TypeFunc {
				cur := v.ArgID(0)
				for range 4 {
					if o, ok := originOf[cur]; ok {
						cur = o
					} else {
						break
					}
				}
				if _, isCand := candSym[cur]; isCand {
					originOf[v.ID()] = cur
				}
			}
		}
	}

	type scopedTarget struct {
		callee        string
		paramIdx      uint8
		viaFactoryRet bool
		sigOverride   string
	}
	escaped := make(map[ssa.ValueID]bool)
	usedStatic := make(map[ssa.ValueID]bool)
	usedIndirectTarget := make(map[ssa.ValueID]bool)
	scopedUses := make(map[ssa.ValueID][]scopedTarget)

	markUse := func(uid ssa.ValueID, consumer Value, argIdx int) {
		orig := uid
		if o, ok := originOf[uid]; ok {
			orig = o
		}
		sym, ok := candSym[orig]
		if !ok {
			return
		}
		switch consumer.Op() {
		case OpConvert:
			if consumer.NumArgs() == 1 && consumer.Type().Kind() == TypeFunc && consumer.Arg(0).Type().Kind() == TypeFunc {
				return
			}
		case OpSelectN:
			if consumer.ArgID(0) == orig {
				if consumer.IsMemory() || consumer.AuxInt() == 0 {
					return
				}
				escaped[orig] = true
				return
			}
		case OpGoSpawn:
			if argIdx == 0 && (consumer.SymName() == sym || consumer.SymName() == "") {
				usedStatic[orig] = true
				return
			}
		case OpDeferPush:
			if argIdx == 0 && (consumer.SymName() == sym || consumer.SymName() == "") {
				usedStatic[orig] = true
				usedIndirectTarget[orig] = true
				return
			}
		case OpCallIndirect:
			if argIdx == 0 {
				usedStatic[orig] = true
				usedIndirectTarget[orig] = true
				return
			}
			if argIdx >= 1 && argIdx <= 64 && consumer.NumArgs() > 0 && !consumer.HasFlag(FlagDirectCall) {
				if callee, _, _, _ := resolveLocalFuncVal(consumer.Arg(0)); callee != "" {
					scopedUses[orig] = append(scopedUses[orig], scopedTarget{
						callee:   callee,
						paramIdx: uint8(argIdx - 1),
					})
					return
				}
				if fCall := unwrapSimpleCopy(consumer.Arg(0)); fCall.Valid() && fCall.Op() == OpCall && fCall.SymName() != "" {
					scopedUses[orig] = append(scopedUses[orig], scopedTarget{
						callee:        fCall.SymName(),
						paramIdx:      uint8(argIdx - 1),
						viaFactoryRet: true,
					})
					return
				}
			}
		case OpCall:
			if callee := consumer.SymName(); callee != "" && argIdx >= 0 && argIdx < 64 {
				argSig := ""
				if consumer.Arg(argIdx).Op() == OpConvert {
					argSig = CanonicalFuncSigKey(consumer.Arg(argIdx).Type())
				}
				scopedUses[orig] = append(scopedUses[orig], scopedTarget{callee: callee, paramIdx: uint8(argIdx), sigOverride: argSig})
				return
			}
		}
		escaped[orig] = true
	}

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			for ai := range v.NumArgs() {
				markUse(v.ArgID(ai), v, ai)
			}
		}
		for ci := range blk.NumControls() {
			cid := blk.Control(ci)
			if o, ok := originOf[cid]; ok {
				cid = o
			}
			if _, ok := candSym[cid]; ok {
				escaped[cid] = true
			}
		}
	}

	var out funcValClassification
	var scopedSet map[ScopedFuncSigTarget]struct{}
	for id, sym := range candSym {
		if escaped[id] {
			continue
		}
		suses := scopedUses[id]
		if !usedStatic[id] && len(suses) == 0 {
			continue
		}
		if out.skipGlobal == nil {
			out.skipGlobal = make(map[ssa.ValueID]bool)
		}
		out.skipGlobal[id] = true
		sk := candSig[id]
		if sk == "" {
			continue
		}
		for _, su := range suses {
			if scopedSet == nil {
				scopedSet = make(map[ScopedFuncSigTarget]struct{})
			}
			useSig := sk
			if su.sigOverride != "" {
				useSig = su.sigOverride
			}
			scopedSet[ScopedFuncSigTarget{
				SigKey:        useSig,
				TargetSym:     sym,
				Callee:        su.callee,
				ParamIdx:      su.paramIdx,
				ViaFactoryRet: su.viaFactoryRet,
			}] = struct{}{}
		}
		if len(suses) == 0 && usedIndirectTarget[id] {
			if scopedSet == nil {
				scopedSet = make(map[ScopedFuncSigTarget]struct{})
			}
			scopedSet[ScopedFuncSigTarget{
				SigKey:    sk,
				TargetSym: sym,
			}] = struct{}{}
		}
	}
	if len(scopedSet) > 0 {
		out.scoped = make([]ScopedFuncSigTarget, 0, len(scopedSet))
		for item := range scopedSet {
			out.scoped = append(out.scoped, item)
		}
		slices.SortFunc(out.scoped, func(a, b ScopedFuncSigTarget) int {
			if c := cmp.Or(
				cmp.Compare(a.SigKey, b.SigKey),
				cmp.Compare(a.TargetSym, b.TargetSym),
				cmp.Compare(a.Callee, b.Callee),
				cmp.Compare(a.ParamIdx, b.ParamIdx),
			); c != 0 {
				return c
			}
			if a.ViaFactoryRet == b.ViaFactoryRet {
				return 0
			}
			if !a.ViaFactoryRet {
				return -1
			}
			return 1
		})
	}
	return out
}

func appendCallParamArgs(p *Package, f Func, v Value, startArg int, edge *ParamCallEdge, ifaceMethodSets *map[string][]string) bool {
	hasTrackedArg := false
	n := min(v.NumArgs(), startArg+64)
	for ai := startArg; ai < n; ai++ {
		arg := v.Arg(ai)
		if arg.IsMemory() {
			continue
		}
		ak := arg.Type().Kind()
		pOut := uint8(ai - startArg)
		if ak == TypeFunc {
			hasTrackedArg = true
			sym, isParam, pIdx, isNil := resolveLocalFuncVal(arg)
			switch {
			case sym != "":
				edge.StaticArgs = append(edge.StaticArgs, ParamStaticArg{ParamIdx: pOut, TargetSym: sym})
			case isNil:
				edge.StaticArgs = append(edge.StaticArgs, ParamStaticArg{ParamIdx: pOut, TargetSym: ""})
			case isParam:
				edge.ForwardParams = append(edge.ForwardParams, ParamForward{CallerParam: uint8(pIdx), CalleeParam: pOut})
			default:
				if _, fSym, _ := ResolveCallFuncArg(arg); fSym != "" {
					edge.StaticArgs = append(edge.StaticArgs, ParamStaticArg{
						ParamIdx:     pOut,
						TargetSym:    fSym,
						IsFactoryRet: true,
					})
				}
			}
			continue
		}
		if ak == TypeInterface {
			hasTrackedArg = true
			if ia, ok := resolveSingleIfaceArgVal(p, arg, ifaceMethodSets); ok {
				ia.ParamIdx = pOut
				edge.IfaceArgs = append(edge.IfaceArgs, ia)
			} else if isP, pIdx, viaTA, viaSl, srcFP1 := resolveLocalIfaceParam(f, arg); isP && !viaTA {
				edge.ForwardParams = append(edge.ForwardParams, ParamForward{
					CallerParam:   uint8(pIdx),
					CalleeParam:   pOut,
					ViaSliceElem:  viaSl,
					FieldIdxPlus1: srcFP1,
				})
			}
			continue
		}
		if ak == TypeSlice && arg.Type().Elem().Kind() == TypeInterface {
			hasTrackedArg = true
			if ia, ok := resolveFreshIfaceSliceArg(p, f, v, arg, ifaceMethodSets); ok {
				ia.ParamIdx = pOut
				edge.IfaceArgs = append(edge.IfaceArgs, ia)
			} else if pIdx, okP := resolveIfaceSliceParam(f, arg); okP {
				edge.ForwardParams = append(edge.ForwardParams, ParamForward{
					CallerParam: uint8(pIdx),
					CalleeParam: pOut,
				})
			}
			continue
		}
		if ak == TypePointer {
			et := arg.Type().Elem()
			hasIface := structHasIfaceField(et)
			hasFunc := structHasFuncField(et)
			if hasIface || hasFunc {
				hasTrackedArg = true
				forwardedParam := false
				if hasIface {
					if fArgs, fFwds := ResolveLocalStructFieldIfaceArgs(p, f, v, arg, pOut, ifaceMethodSets); len(fArgs) > 0 || len(fFwds) > 0 {
						edge.IfaceArgs = append(edge.IfaceArgs, fArgs...)
						edge.ForwardParams = append(edge.ForwardParams, fFwds...)
					} else if arg.Op() == OpParam {
						if idx := int(arg.AuxInt()); idx >= 0 && idx < 64 {
							edge.ForwardParams = append(edge.ForwardParams, ParamForward{
								CallerParam: uint8(idx),
								CalleeParam: pOut,
							})
							forwardedParam = true
						}
					}
				}
				if hasFunc {
					if ga := unwrapSimpleCopy(arg); ga.Valid() && ga.Op() == OpGlobalAddr && isTrackableGlobalSym(ga.SymName()) {
						edge.StaticArgs = append(edge.StaticArgs, globalStructFuncArgs(ga.SymName(), et, pOut)...)
					} else if sArgs, sFwds := ResolveLocalStructFieldFuncArgs(f, v, arg, pOut); len(sArgs) > 0 || len(sFwds) > 0 {
						edge.StaticArgs = append(edge.StaticArgs, sArgs...)
						edge.ForwardParams = append(edge.ForwardParams, sFwds...)
					} else if !forwardedParam && arg.Op() == OpParam {
						if idx := int(arg.AuxInt()); idx >= 0 && idx < 64 {
							edge.ForwardParams = append(edge.ForwardParams, ParamForward{
								CallerParam: uint8(idx),
								CalleeParam: pOut,
							})
						}
					}
				}
			}
			continue
		}
		if ak == TypeStruct && structHasFuncField(arg.Type()) {
			hasTrackedArg = true
			if arg.Op() == OpLoad && arg.NumArgs() >= 1 {
				ptr := unwrapSimpleCopy(arg.Arg(0))
				if ptr.Valid() && ptr.Op() == OpGlobalAddr && isTrackableGlobalSym(ptr.SymName()) {
					edge.StaticArgs = append(edge.StaticArgs, globalStructFuncArgs(ptr.SymName(), arg.Type(), pOut)...)
				} else if sArgs, sFwds := ResolveLocalStructFieldFuncArgs(f, v, ptr, pOut); len(sArgs) > 0 || len(sFwds) > 0 {
					edge.StaticArgs = append(edge.StaticArgs, sArgs...)
					edge.ForwardParams = append(edge.ForwardParams, sFwds...)
				}
			} else if arg.Op() == OpParam {
				if idx := int(arg.AuxInt()); idx >= 0 && idx < 64 {
					edge.ForwardParams = append(edge.ForwardParams, ParamForward{
						CallerParam: uint8(idx),
						CalleeParam: pOut,
					})
				}
			}
		}
	}
	return hasTrackedArg
}

func buildParamCallEdge(p *Package, f Func, v Value, ifaceMethodSets *map[string][]string) (ParamCallEdge, bool) {
	callee := v.SymName()
	if callee == "" {
		return ParamCallEdge{}, false
	}
	edge := ParamCallEdge{Callee: callee}
	hasArg := appendCallParamArgs(p, f, v, 0, &edge, ifaceMethodSets)
	return edge, hasArg
}

func buildIndirectParamCallEdge(p *Package, f Func, v Value, callee string, ifaceMethodSets *map[string][]string) (ParamCallEdge, bool) {
	if callee == "" || v.NumArgs() <= 1 {
		return ParamCallEdge{}, false
	}
	edge := ParamCallEdge{Callee: callee}
	hasArg := appendCallParamArgs(p, f, v, 1, &edge, ifaceMethodSets)
	return edge, hasArg
}

func buildCallEdgeAlways(p *Package, f Func, v Value, ifaceMethodSets *map[string][]string) ParamCallEdge {
	edge := ParamCallEdge{Callee: v.SymName()}
	appendCallParamArgs(p, f, v, 0, &edge, ifaceMethodSets)
	return edge
}

func buildIndirectCallArgsEdge(p *Package, f Func, v Value, sigKey string, ifaceMethodSets *map[string][]string) ParamCallEdge {
	edge := ParamCallEdge{Callee: sigKey}
	if v.NumArgs() > 1 {
		appendCallParamArgs(p, f, v, 1, &edge, ifaceMethodSets)
	}
	return edge
}

func isUnexportedPkgGlobal(pkgPath, sym string) bool {
	if pkgPath == "" || !strings.HasPrefix(sym, pkgPath+".") {
		return false
	}
	rest := sym[len(pkgPath)+1:]
	if rest == "" || strings.ContainsAny(rest, "./()$[]") {
		return false
	}
	return !token.IsExported(rest)
}

func isPkgInitSym(pkgPath, sym string) bool {
	return sym == pkgPath+".init" ||
		strings.HasPrefix(sym, pkgPath+".init#") ||
		strings.HasPrefix(sym, pkgPath+".init$p") ||
		isPureInitHelperSym(pkgPath, sym)
}

// refinePkgParamAndFactories runs package-level structural closure-factory and
// immutable unexported package-global func-var refinement across p and raw.
func refinePkgParamAndFactories(p *Package, raw *RawSummary) {
	if p == nil || raw == nil || len(raw.Funcs) == 0 {
		return
	}
	fnBySym := make(map[string]Func, p.NumFuncs())
	fsIdx := make(map[string]int, len(raw.Funcs))
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if f.Valid() && f.IsDefined() {
			fnBySym[f.Sym()] = f
		}
	}
	for i := range raw.Funcs {
		fsIdx[raw.Funcs[i].Sym] = i
	}
	resolvedIndirect := make(map[string]map[ssa.ValueID]bool)
	analyzePkgClosureFactories(p, raw, fnBySym, fsIdx, resolvedIndirect)
	analyzePkgUnexportedGlobals(p, raw, fnBySym, fsIdx, resolvedIndirect)
	analyzePkgStructFieldFuncs(p, raw, fnBySym, fsIdx, resolvedIndirect)

	// Recompute IndirectCallSigs for any function whose indirect calls were
	// resolved by closure-factory capture or immutable package-global analysis.
	for sym, resIDs := range resolvedIndirect {
		f, okF := fnBySym[sym]
		idx, okI := fsIdx[sym]
		if !okF || !okI || len(resIDs) == 0 {
			continue
		}
		recomputeRemainingIndirectSigs(p, f, &raw.Funcs[idx], resIDs)
	}
}

func recomputeRemainingIndirectSigs(p *Package, f Func, fs *FuncSummary, resolved map[ssa.ValueID]bool) {
	if rtcontract.IsNonSuspendingRuntimeIndirect(p.PkgPath(), f.Sym()) {
		return
	}
	sigs := make(map[string]struct{})
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			if resolved[v.ID()] {
				continue
			}
			switch v.Op() {
			case OpCallIndirect:
				if v.HasFlag(FlagDirectCall) || v.NumArgs() == 0 {
					continue
				}
				sym, isParam, _, isNil := resolveLocalFuncVal(v.Arg(0))
				if sym != "" || isParam || isNil {
					continue
				}
				if fCall := unwrapSimpleCopy(v.Arg(0)); fCall.Valid() && fCall.Op() == OpCall && fCall.SymName() != "" {
					continue
				}
				if sk := CanonicalFuncSigKey(v.Arg(0).Type()); sk != "" {
					sigs[sk] = struct{}{}
				}
			case OpDeferPush:
				if v.SymName() != "" || v.NumArgs() == 0 {
					continue
				}
				sym, isParam, _, isNil := resolveLocalFuncVal(v.Arg(0))
				if sym != "" || isParam || isNil {
					continue
				}
				if sk := CanonicalFuncSigKey(v.Arg(0).Type()); sk != "" {
					sigs[sk] = struct{}{}
				}
			}
		}
	}
	fs.IndirectCallSigs = sortedKeys(sigs)
}
