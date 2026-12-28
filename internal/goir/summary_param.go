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
			}
		}
	}
	if len(candSym) == 0 {
		return funcValClassification{}
	}

	type scopedTarget struct {
		callee        string
		paramIdx      uint8
		viaFactoryRet bool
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
				scopedUses[orig] = append(scopedUses[orig], scopedTarget{callee: callee, paramIdx: uint8(argIdx)})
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
			scopedSet[ScopedFuncSigTarget{
				SigKey:        sk,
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

func resolveLocalIfaceParam(v Value) (isParam bool, paramIdx int, viaTypeAssert bool) {
	for v.Valid() {
		switch v.Op() {
		case OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == TypeInterface && v.Arg(0).Type().Kind() == TypeInterface {
				v = v.Arg(0)
				continue
			}
		case OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 {
				src := v.Arg(0)
				if src.Op() == OpMakeIface {
					v = src
					continue
				}
				if src.Op() == OpTypeAssert && src.NumArgs() >= 1 {
					viaTypeAssert = true
					v = src.Arg(0)
					continue
				}
			}
		case OpTypeAssert:
			if v.NumArgs() >= 1 {
				viaTypeAssert = true
				v = v.Arg(0)
				continue
			}
		case OpParam:
			idx := int(v.AuxInt())
			if idx >= 0 && idx < 64 && v.Type().Kind() == TypeInterface {
				return true, idx, viaTypeAssert
			}
			return false, -1, false
		}
		return false, -1, false
	}
	return false, -1, false
}

func appendCallParamArgs(p *Package, v Value, startArg int, edge *ParamCallEdge, ifaceMethodSets *map[string][]string) bool {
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
				// Zero-func-param closure factory return value (e.g. slices.Sorted(maps.Keys(m))).
				if src := unwrapSimpleCopy(arg); src.Valid() && src.Op() == OpCall && src.SymName() != "" {
					hasSubFuncArg := false
					for sai := range src.NumArgs() {
						sa := src.Arg(sai)
						if !sa.IsMemory() && sa.Type().Kind() == TypeFunc {
							hasSubFuncArg = true
							break
						}
					}
					if !hasSubFuncArg {
						edge.StaticArgs = append(edge.StaticArgs, ParamStaticArg{
							ParamIdx:     pOut,
							TargetSym:    src.SymName(),
							IsFactoryRet: true,
						})
					}
				}
			}
			continue
		}
		if ak == TypeInterface && arg.Type().NumMethods() > 0 {
			hasTrackedArg = true
			iv := arg
			for iv.Valid() {
				if iv.Op() == OpSelectN && !iv.IsMemory() && iv.AuxInt() == 0 && iv.NumArgs() == 1 && iv.Arg(0).Op() == OpMakeIface {
					iv = iv.Arg(0)
					continue
				}
				if iv.Op() == OpConvert && iv.NumArgs() == 1 && iv.Arg(0).Type().Kind() == TypeInterface {
					iv = iv.Arg(0)
					continue
				}
				break
			}
			if !iv.Valid() {
				continue
			}
			switch iv.Op() {
			case OpConstNil, OpConstZero:
				edge.IfaceArgs = append(edge.IfaceArgs, ParamIfaceArg{ParamIdx: pOut})
			case OpParam:
				if idx := int(iv.AuxInt()); idx >= 0 && idx < 64 {
					edge.ForwardParams = append(edge.ForwardParams, ParamForward{CallerParam: uint8(idx), CalleeParam: pOut})
				}
			case OpMakeIface:
				if p != nil && p.validTypeID(iv.AuxType()) {
					srcT := p.Type(iv.AuxType())
					if srcT.Kind() != TypeInterface {
						if recv := srcT.String(); recv != "" {
							edge.IfaceArgs = append(edge.IfaceArgs, ParamIfaceArg{ParamIdx: pOut, ConcreteRecv: recv})
						}
					} else {
						if h, reqSlots := ifaceMethodSetHash(srcT); h != "" {
							if ifaceMethodSets != nil {
								if *ifaceMethodSets == nil {
									*ifaceMethodSets = make(map[string][]string)
								}
								if _, exists := (*ifaceMethodSets)["#"+h]; !exists {
									(*ifaceMethodSets)["#"+h] = reqSlots
								}
							}
							edge.IfaceArgs = append(edge.IfaceArgs, ParamIfaceArg{ParamIdx: pOut, IfaceSetHash: h})
						} else if iv.NumArgs() >= 1 {
							if isP, pIdx, viaTA := resolveLocalIfaceParam(iv.Arg(0)); isP && !viaTA {
								edge.ForwardParams = append(edge.ForwardParams, ParamForward{CallerParam: uint8(pIdx), CalleeParam: pOut})
							}
						}
					}
				}
			}
		}
	}
	return hasTrackedArg
}

func buildParamCallEdge(p *Package, v Value, ifaceMethodSets *map[string][]string) (ParamCallEdge, bool) {
	callee := v.SymName()
	if callee == "" {
		return ParamCallEdge{}, false
	}
	edge := ParamCallEdge{Callee: callee}
	hasArg := appendCallParamArgs(p, v, 0, &edge, ifaceMethodSets)
	return edge, hasArg
}

func buildIndirectParamCallEdge(p *Package, v Value, callee string, ifaceMethodSets *map[string][]string) (ParamCallEdge, bool) {
	if callee == "" || v.NumArgs() <= 1 {
		return ParamCallEdge{}, false
	}
	edge := ParamCallEdge{Callee: callee}
	hasArg := appendCallParamArgs(p, v, 1, &edge, ifaceMethodSets)
	return edge, hasArg
}

func buildCallEdgeAlways(p *Package, v Value, ifaceMethodSets *map[string][]string) ParamCallEdge {
	edge := ParamCallEdge{Callee: v.SymName()}
	appendCallParamArgs(p, v, 0, &edge, ifaceMethodSets)
	return edge
}

func buildIndirectCallArgsEdge(p *Package, v Value, sigKey string, ifaceMethodSets *map[string][]string) ParamCallEdge {
	edge := ParamCallEdge{Callee: sigKey}
	if v.NumArgs() > 1 {
		appendCallParamArgs(p, v, 1, &edge, ifaceMethodSets)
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
	return sym == pkgPath+".init" || strings.HasPrefix(sym, pkgPath+".init#")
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
	analyzePkgImmutableFuncGlobals(p, raw, fnBySym, fsIdx, resolvedIndirect)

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

// analyzePkgClosureFactories structurally detects single-closure factory
// functions F(f func(...)) func(...) returning OpMakeClosure(C1) where F's
// function-typed parameters flow directly or through a non-escaping local
// struct/cell into C1 (and its intra-package sub-closures, such as
// sync.OnceFunc / sync.OnceValue / sync.OnceValues or user wrappers).
func analyzePkgImmutableFuncGlobals(
	p *Package,
	raw *RawSummary,
	fnBySym map[string]Func,
	fsIdx map[string]int,
	resolvedIndirect map[string]map[ssa.ValueID]bool,
) {
	pkgPath := p.PkgPath()
	if pkgPath == "" {
		return
	}
	type globalInfo struct {
		storeCount   int
		disqualified bool
		staticTarget string
		staticNil    bool
		hasFactory   bool
		factoryEdge  ParamCallEdge
	}
	globals := make(map[string]*globalInfo)
	getInfo := func(g string) *globalInfo {
		gi := globals[g]
		if gi == nil {
			gi = &globalInfo{}
			globals[g] = gi
		}
		return gi
	}

	// Pass 1: inspect all uses of unexported package-global addresses across p.
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if !f.Valid() || !f.IsDefined() {
			continue
		}
		isInit := isPkgInitSym(pkgPath, f.Sym())
		gAddr := make(map[ssa.ValueID]string)
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() == OpGlobalAddr {
					g := v.SymName()
					if isUnexportedPkgGlobal(pkgPath, g) {
						t := v.Type()
						if t.Kind() == TypePointer && t.Elem().Kind() == TypeFunc {
							gAddr[v.ID()] = g
							_ = getInfo(g)
						}
					}
				}
			}
		}
		if len(gAddr) == 0 {
			continue
		}
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				for ai := range v.NumArgs() {
					g, ok := gAddr[v.ArgID(ai)]
					if !ok {
						continue
					}
					gi := getInfo(g)
					switch v.Op() {
					case OpLoad:
						if ai != 0 {
							gi.disqualified = true
						}
					case OpStore:
						if !isInit || ai != 0 || v.NumArgs() < 2 {
							gi.disqualified = true
							continue
						}
						gi.storeCount++
						if gi.storeCount > 1 {
							gi.disqualified = true
							continue
						}
						sv := unwrapSimpleCopy(v.Arg(1))
						sym, _, _, isNil := resolveLocalFuncVal(sv)
						if sym != "" {
							gi.staticTarget = sym
						} else if isNil {
							gi.staticNil = true
						} else if sv.Valid() && sv.Op() == OpCall && sv.SymName() != "" {
							gi.hasFactory = true
							gi.factoryEdge = buildCallEdgeAlways(p, sv, &raw.IfaceMethodSets)
						} else {
							gi.disqualified = true
						}
					default:
						gi.disqualified = true
					}
				}
			}
			for ci := range blk.NumControls() {
				if g, ok := gAddr[blk.Control(ci)]; ok {
					getInfo(g).disqualified = true
				}
			}
		}
	}

	globalBySym := make(map[string]Global, p.NumGlobals())
	for gi := range p.NumGlobals() {
		g := p.Global(gi)
		if g.Sym != "" {
			globalBySym[g.Sym] = g
		}
	}
	asmRefs := make(map[string]bool)
	if raw.Reach != nil {
		for _, sym := range raw.Reach.AsmRefs {
			asmRefs[sym] = true
		}
	}

	// Keep only qualified globals with zero stores (static zero-init -> always nil)
	// or exactly one init store.
	validGlobals := make(map[string]*globalInfo)
	for g, gi := range globals {
		if gi.disqualified || asmRefs[g] {
			continue
		}
		glob, hasGlob := globalBySym[g]
		if !hasGlob || glob.External || glob.Weak || glob.IsTLS() || glob.IsGLS() {
			continue
		}
		if gi.storeCount == 0 {
			if glob.RelocsLen() != 0 {
				continue
			}
			allZero := true
			for bi := range glob.DataLen() {
				if glob.DataByte(bi) != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				gi.staticNil = true
				validGlobals[g] = gi
			}
		} else if gi.storeCount == 1 && (gi.staticTarget != "" || gi.staticNil || gi.hasFactory) {
			validGlobals[g] = gi
		}
	}
	if len(validGlobals) == 0 {
		return
	}

	// Pass 2: resolve OpCallIndirect(OpLoad(OpGlobalAddr(g))) in every function of p.
	for sym, f := range fnBySym {
		idx, ok := fsIdx[sym]
		if !ok {
			continue
		}
		gAddr := make(map[ssa.ValueID]string)
		loadedFrom := make(map[ssa.ValueID]*globalInfo)
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				switch v.Op() {
				case OpGlobalAddr:
					if _, okG := validGlobals[v.SymName()]; okG {
						gAddr[v.ID()] = v.SymName()
					}
				case OpLoad:
					if v.NumArgs() >= 1 {
						if g, okG := gAddr[v.ArgID(0)]; okG {
							loadedFrom[v.ID()] = validGlobals[g]
						}
					}
				}
			}
		}
		if len(loadedFrom) == 0 {
			continue
		}
		var addedDirect []string
		var addedParamEdges []ParamCallEdge
		var addedFactory []FactoryCallSite
		for bi := range f.NumBlocks() {
			blk := f.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := f.Value(blk.ValueID(vi))
				if v.Op() != OpCallIndirect || v.HasFlag(FlagDirectCall) || v.NumArgs() == 0 {
					continue
				}
				gi := loadedFrom[v.ArgID(0)]
				if gi == nil {
					continue
				}
				if resolvedIndirect[sym] == nil {
					resolvedIndirect[sym] = make(map[ssa.ValueID]bool)
				}
				resolvedIndirect[sym][v.ID()] = true
				if gi.staticTarget != "" {
					addedDirect = append(addedDirect, gi.staticTarget)
					if pe, okPE := buildIndirectParamCallEdge(p, v, gi.staticTarget, &raw.IfaceMethodSets); okPE {
						addedParamEdges = append(addedParamEdges, pe)
					}
				} else if gi.hasFactory {
					sk := CanonicalFuncSigKey(v.Arg(0).Type())
					addedFactory = append(addedFactory, FactoryCallSite{
						FactoryEdge: gi.factoryEdge,
						CallArgs:    buildIndirectCallArgsEdge(p, v, sk, &raw.IfaceMethodSets),
					})
				}
			}
		}
		if len(addedDirect) > 0 {
			dc := append(raw.Funcs[idx].DirectCalls, addedDirect...)
			slices.Sort(dc)
			raw.Funcs[idx].DirectCalls = slices.Compact(dc)
		}
		if len(addedParamEdges) > 0 {
			raw.Funcs[idx].ParamCallEdges = sortAndCompactParamCallEdges(
				append(raw.Funcs[idx].ParamCallEdges, addedParamEdges...),
			)
		}
		if len(addedFactory) > 0 {
			raw.Funcs[idx].FactoryClosureCalls = sortAndCompactFactoryCallSites(
				append(raw.Funcs[idx].FactoryClosureCalls, addedFactory...),
			)
		}
	}
}
