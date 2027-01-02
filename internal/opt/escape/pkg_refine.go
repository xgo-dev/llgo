package escape

import (
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

type pkgEscapeOverlay struct {
	pkg        *goir.Package
	facts      *ipa.ProgramFacts
	specFacts  map[string]ipa.FuncFacts
	refined    map[string]ipa.EscapeSummary
	envContent map[string]uint64 // sym -> bitmask of env fields whose dereferenced content escapes
	envCells   map[string]*envCellState
}

func (o *pkgEscapeOverlay) lookupEscape(sym string) ipa.EscapeSummary {
	if o == nil {
		return ipa.EscapeSummary{}
	}
	if o.refined != nil {
		if es, ok := o.refined[sym]; ok {
			return es
		}
	}
	return lookupFuncFacts(o.pkg, o.facts, o.specFacts, sym).Escape()
}

func (o *pkgEscapeOverlay) isEnvCellNoEscape(sym string, fieldIdx int) bool {
	if o == nil || fieldIdx < 0 || fieldIdx >= 64 {
		return false
	}
	st := o.envCellInfo(sym)
	return st != nil && (st.cellNoEsc&(uint64(1)<<uint(fieldIdx))) != 0
}

func (o *pkgEscapeOverlay) envFieldContentEscapes(sym string, fieldIdx int) bool {
	if o == nil || fieldIdx < 0 || fieldIdx >= 64 {
		return true
	}
	if o.envContent != nil {
		if mask, ok := o.envContent[sym]; ok {
			return (mask & (uint64(1) << uint(fieldIdx))) != 0
		}
	}
	return true
}

func (o *pkgEscapeOverlay) envCellInfo(sym string) *envCellState {
	if o == nil || o.pkg == nil || sym == "" {
		return nil
	}
	if st, ok := o.envCells[sym]; ok {
		return st
	}
	fn := o.pkg.Func(sym)
	if !fn.Valid() || !fn.IsDefined() || fn.HasUintptrEscapes() {
		o.envCells[sym] = nil
		return nil
	}
	st := computeClosureEnvCellNoEscape(o.pkg, fn)
	o.envCells[sym] = st
	return st
}

type refineFuncState struct {
	fn         goir.Func
	sym        string
	rpo        []ssa.BlockID
	allParams  uint64
	allEnv     uint64
	baseLocal  goir.LocalEscape
	hasBase    bool
	noEsc      uint64
	contentEsc uint64
	envNoEsc   uint64
	envContent uint64
}

// refinePkgEscape computes a sound intra-package greatest-fixed-point escape
// overlay over defined functions in pkg, resolving non-escaping closures passed
// to same-package higher-order helpers (including mutual recursion between a
// method and its closure) and separating capture-cell pointer escape from
// dereferenced content escape.
func refinePkgEscape(pkg *goir.Package, facts *ipa.ProgramFacts, specFacts map[string]ipa.FuncFacts) *pkgEscapeOverlay {
	if pkg == nil || pkg.NumFuncs() == 0 {
		return &pkgEscapeOverlay{pkg: pkg, facts: facts, specFacts: specFacts}
	}
	ov := &pkgEscapeOverlay{
		pkg:       pkg,
		facts:     facts,
		specFacts: specFacts,
		envCells:  make(map[string]*envCellState),
	}
	if pkg.PkgPath() == "runtime" || facts == nil {
		return ov
	}

	// Only run the intra-package GFP when at least one function in pkg creates
	// a closure or makes an intra-package call (zero cost for leaf packages).
	var states []*refineFuncState
	bySym := make(map[string]*refineFuncState, pkg.NumFuncs())
	hasClosure := false
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() || fn.HasUintptrEscapes() {
			continue
		}
		rpo := goir.ConstReachableRPO(fn, fn.DomTree().RPO())
		if len(rpo) == 0 {
			continue
		}
		nParams := min(fn.Sig().NumParams(), 64)
		var allP uint64
		if nParams == 64 {
			allP = ^uint64(0)
		} else if nParams > 0 {
			allP = (uint64(1) << uint(nParams)) - 1
		}
		var allE uint64
		if st := ov.envCellInfo(fn.Sym()); st != nil && st.fieldCount > 0 {
			hasClosure = true
			if st.fieldCount == 64 {
				allE = ^uint64(0)
			} else {
				allE = (uint64(1) << uint(st.fieldCount)) - 1
			}
		}
		baseES := lookupFuncFacts(pkg, facts, specFacts, fn.Sym()).Escape()
		baseLocal := baseES.ToLocalEscape()
		st := &refineFuncState{
			fn:        fn,
			sym:       fn.Sym(),
			rpo:       rpo,
			allParams: allP,
			allEnv:    allE,
			baseLocal: baseLocal,
			hasBase:   baseES.Known(),
			noEsc:     allP,
			envNoEsc:  allE,
		}
		states = append(states, st)
		bySym[st.sym] = st
	}
	if !hasClosure || len(states) == 0 {
		return ov
	}

	const maxIters = 16
	converged := false
	for range maxIters {
		changed := false
		for _, st := range states {
			noEsc, contentEsc, envNoEsc, envContent := evalRefineFunc(pkg, st, bySym, ov)
			nextNoEsc := st.noEsc & noEsc
			nextContent := st.contentEsc | (contentEsc & nextNoEsc)
			nextEnvNoEsc := st.envNoEsc & envNoEsc
			nextEnvContent := st.envContent | envContent
			if nextNoEsc != st.noEsc || nextContent != st.contentEsc ||
				nextEnvNoEsc != st.envNoEsc || nextEnvContent != st.envContent {
				st.noEsc = nextNoEsc
				st.contentEsc = nextContent
				st.envNoEsc = nextEnvNoEsc
				st.envContent = nextEnvContent
				changed = true
			}
		}
		if !changed {
			converged = true
			break
		}
	}
	if !converged {
		return ov
	}

	ov.refined = make(map[string]ipa.EscapeSummary, len(states))
	ov.envContent = make(map[string]uint64, len(states))
	for _, st := range states {
		loc := st.baseLocal
		baseNoEsc := loc.NoEscapeParamMask
		mergedNoEsc := baseNoEsc | st.noEsc
		// Preserve base ContentEscapeParamMask for base-known non-escaping params,
		// and use GFP contentEsc for newly proven non-escaping params.
		newlyNoEsc := st.noEsc &^ baseNoEsc
		loc.NoEscapeParamMask = mergedNoEsc
		loc.ContentEscapeParamMask = (loc.ContentEscapeParamMask & baseNoEsc) | (st.contentEsc & newlyNoEsc)
		loc.EnvFieldNoEscapeMask = loc.EnvFieldNoEscapeMask | st.envNoEsc
		ov.refined[st.sym] = ipa.NewEscapeSummary(loc)
		ov.envContent[st.sym] = st.envContent
	}
	return ov
}

func evalRefineFunc(
	pkg *goir.Package,
	st *refineFuncState,
	bySym map[string]*refineFuncState,
	ov *pkgEscapeOverlay,
) (noEscMask, contentEscMask, envNoEscMask, envContentMask uint64) {
	fn := st.fn
	rpo := st.rpo
	nVals := fn.NumValues()
	escapes := make([]bool, nVals)
	flowsFrom := make([][]ssa.ValueID, nVals)
	aliasFrom := make([][]ssa.ValueID, nVals)
	storedIntoRoot := make(map[ssa.ValueID][]ssa.ValueID)
	var loadSites []loadSite
	var contentEscArgs []ssa.ValueID
	var lazyUsers [][]ssa.ValueID

	addFlow := func(src, dst ssa.ValueID) {
		if src == ssa.NoValue || dst == ssa.NoValue || src == dst {
			return
		}
		flowsFrom[dst] = append(flowsFrom[dst], src)
	}
	addAlias := func(src, dst ssa.ValueID) {
		if src == ssa.NoValue || dst == ssa.NoValue || src == dst {
			return
		}
		flowsFrom[dst] = append(flowsFrom[dst], src)
		aliasFrom[dst] = append(aliasFrom[dst], src)
	}
	recordStore := func(dst, val ssa.ValueID) {
		addFlow(val, dst)
		roots, sinkEsc := resolveStoreRoots(fn, dst)
		if sinkEsc {
			escapes[val] = true
		}
		for _, r := range roots {
			addFlow(val, r)
			storedIntoRoot[r] = append(storedIntoRoot[r], val)
		}
	}
	recordLoadFrom := func(ptr, loadedVal ssa.ValueID) {
		if ptr == ssa.NoValue || !fn.Value(loadedVal).Type().HasAnyPointer() {
			return
		}
		loadSites = append(loadSites, loadSite{ptr: ptr, loadedVal: loadedVal})
	}

	callProjs := make(map[ssa.ValueID][]slotProj)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			if v.Op() == goir.OpSelectN && v.NumArgs() == 1 && !v.IsMemory() {
				callProjs[v.ArgID(0)] = append(callProjs[v.ArgID(0)], slotProj{slot: int(v.AuxInt()), vid: vid})
			}
		}
	}

	// Track param ValueIDs and closure-env field load ValueIDs (for deref-depth attribution).
	paramVals := make([]ssa.ValueID, 0, 8)
	type envFieldLoad struct {
		fieldIdx int
		valID    ssa.ValueID
	}
	var envLoads []envFieldLoad

	applyCallee := func(callVal goir.Value, argOff int, sym string) {
		if rst, ok := bySym[sym]; ok {
			for ai := argOff; ai < callVal.NumArgs(); ai++ {
				pIdx := ai - argOff
				arg := callVal.ArgID(ai)
				if pIdx >= 64 || (rst.noEsc&(uint64(1)<<uint(pIdx))) == 0 {
					escapes[arg] = true
				} else if (rst.contentEsc & (uint64(1) << uint(pIdx))) != 0 {
					contentEscArgs = append(contentEscArgs, arg)
				}
				if rst.hasBase && rst.baseLocal.RetAliasParamMask&(uint64(1)<<uint(pIdx)) != 0 {
					for _, p := range callProjs[callVal.ID()] {
						addAlias(arg, p.vid)
					}
				}
			}
			return
		}
		es := lookupFuncFacts(pkg, ov.facts, ov.specFacts, sym).Escape()
		dummyMut := make([]bool, nVals)
		applyShiftedCallEscapeSummary(callVal, argOff, es, callProjs[callVal.ID()], escapes, dummyMut, &contentEscArgs, addAlias)
	}

	for _, bid := range rpo {
		b := fn.Block(bid)
		for vi := range b.NumValues() {
			vid := b.ValueID(vi)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpParam:
				if idx := int(v.AuxInt()); idx >= 0 && idx < 64 {
					paramVals = append(paramVals, vid)
				}
			case goir.OpGlobalAddr:
				escapes[vid] = true
			case goir.OpSelectN:
				if v.IsMemory() || v.NumArgs() != 1 {
					continue
				}
				src := v.Arg(0)
				switch src.Op() {
				case goir.OpCall, goir.OpIfaceCall, goir.OpCallIndirect, goir.OpForeignCall, goir.OpChanRecv:
				case goir.OpLoad, goir.OpMapLookup, goir.OpMapIterNext, goir.OpAtomic:
					if src.NumArgs() > 0 {
						recordLoadFrom(src.ArgID(0), vid)
						if src.Op() == goir.OpLoad && v.AuxInt() == 0 {
							if fa := src.Arg(0); fa.Op() == goir.OpFieldAddr && fa.NumArgs() == 1 && fa.Arg(0).Op() == goir.OpClosureEnv {
								if fi := int(fa.AuxInt()); fi >= 0 && fi < 64 {
									envLoads = append(envLoads, envFieldLoad{fieldIdx: fi, valID: vid})
								}
							}
						}
					}
				case goir.OpMakeTuple:
					if idx := int(v.AuxInt()); idx >= 0 && idx < src.NumArgs() {
						addAlias(src.ArgID(idx), vid)
					} else {
						addAlias(src.ID(), vid)
					}
				default:
					addAlias(src.ID(), vid)
				}
			case goir.OpLoad:
				if !v.Type().IsTuple() && !v.IsMemory() && v.NumArgs() > 0 {
					recordLoadFrom(v.ArgID(0), vid)
					if fa := v.Arg(0); fa.Op() == goir.OpFieldAddr && fa.NumArgs() == 1 && fa.Arg(0).Op() == goir.OpClosureEnv {
						if fi := int(fa.AuxInt()); fi >= 0 && fi < 64 {
							envLoads = append(envLoads, envFieldLoad{fieldIdx: fi, valID: vid})
						}
					}
				}
			case goir.OpMapLookup:
				if !v.Type().IsTuple() && !v.IsMemory() && v.NumArgs() > 0 {
					recordLoadFrom(v.ArgID(0), vid)
				}
			case goir.OpFieldAddr, goir.OpIndexAddr, goir.OpPtrAdd,
				goir.OpSliceSub, goir.OpSlicePtr, goir.OpStringPtr,
				goir.OpIfaceData, goir.OpTypeAssert:
				if v.NumArgs() > 0 {
					addAlias(v.ArgID(0), vid)
				}
			case goir.OpConvert:
				if v.NumArgs() > 0 {
					src := v.Arg(0)
					dstT := resultDataType(v)
					if dstT.Valid() && dstT.Kind() == goir.TypeUintptr && src.Type().HasAnyPointer() {
						if lazyUsers == nil {
							lazyUsers = goir.BuildValueUsers(fn)
						}
						if !goir.IsPureAddressCompareUintptr(fn, vid, lazyUsers) {
							if recons, ok := goir.IsPointerArithUintptr(fn, vid, lazyUsers); ok {
								for _, rid := range recons {
									addAlias(src.ID(), rid)
								}
							} else if !goir.IsNoEscapeCallOnlyUintptr(pkg, fn, vid, lazyUsers) {
								escapes[src.ID()] = true
							}
						}
					} else if !isStringToBytes(v) {
						addAlias(src.ID(), vid)
					}
				}
			case goir.OpPhi:
				if !v.IsMemory() {
					for ai := range v.NumArgs() {
						addAlias(v.ArgID(ai), vid)
					}
				}
			case goir.OpMakeTuple:
				for ai := range v.NumArgs() {
					addAlias(v.ArgID(ai), vid)
				}
			case goir.OpMakeIface:
				for ai := range v.NumArgs() {
					argID := v.ArgID(ai)
					addAlias(argID, vid)
					argT := v.Arg(ai).Type()
					if argT.HasAnyPointer() && !isDirectIfaceWordType(argT) {
						storedIntoRoot[vid] = append(storedIntoRoot[vid], argID)
					}
				}
			case goir.OpMakeClosure:
				cSym := v.SymName()
				rst := bySym[cSym]
				var extES ipa.EscapeSummary
				if rst == nil {
					extES = lookupFuncFacts(pkg, ov.facts, ov.specFacts, cSym).Escape()
				}
				for ai := range v.NumArgs() {
					capArg := v.ArgID(ai)
					addFlow(capArg, vid)
					if rst != nil {
						if ai >= 64 || (rst.envNoEsc&(uint64(1)<<uint(ai))) == 0 {
							escapes[capArg] = true
						} else if (rst.envContent & (uint64(1) << uint(ai))) != 0 {
							contentEscArgs = append(contentEscArgs, capArg)
						}
					} else if extES.EnvFieldEscapes(ai) {
						escapes[capArg] = true
					}
				}
			case goir.OpSliceMake:
				if v.NumArgs() >= 2 {
					k := v.Arg(0).Type().Kind()
					if k == goir.TypePointer || k == goir.TypeUnsafePtr {
						addAlias(v.ArgID(0), vid)
					}
				}
			case goir.OpSliceAppend:
				if v.NumArgs() > 0 {
					addAlias(v.ArgID(0), vid)
					elemHasPtrs := true
					if stT := v.Arg(0).Type(); stT.Kind() == goir.TypeSlice {
						elemHasPtrs = stT.Elem().HasAnyPointer()
					}
					if elemHasPtrs {
						baseOp := v.Arg(0).Op()
						baseIsNil := baseOp == goir.OpConstNil || baseOp == goir.OpConstZero
						for ai := 1; ai < v.NumArgs(); ai++ {
							elemID := v.ArgID(ai)
							addFlow(elemID, vid)
							storedIntoRoot[vid] = append(storedIntoRoot[vid], elemID)
							if !baseIsNil {
								recordStore(v.ArgID(0), elemID)
							}
						}
					}
				}
			case goir.OpStore:
				if v.NumArgs() >= 2 {
					recordStore(v.ArgID(0), v.ArgID(1))
				}
			case goir.OpMemCopy:
				if v.NumArgs() >= 2 {
					srcT := v.Arg(1).Type()
					if srcT.Kind() != goir.TypePointer || srcT.Elem().HasAnyPointer() {
						recordStore(v.ArgID(0), v.ArgID(1))
					}
				}
			case goir.OpSliceCopy:
				if v.NumArgs() >= 2 {
					srcT := v.Arg(1).Type()
					if srcT.Kind() != goir.TypeString && (srcT.Kind() != goir.TypeSlice || srcT.Elem().HasAnyPointer()) {
						recordStore(v.ArgID(0), v.ArgID(1))
					}
				}
			case goir.OpMapAssign:
				if v.NumArgs() >= 3 {
					recordStore(v.ArgID(0), v.ArgID(1))
					recordStore(v.ArgID(0), v.ArgID(2))
				}
			case goir.OpMapIterInit:
				if v.NumArgs() >= 2 {
					addAlias(v.ArgID(1), vid)
					recordStore(v.ArgID(1), v.ArgID(0))
				} else if v.NumArgs() == 1 {
					addAlias(v.ArgID(0), vid)
				}
			case goir.OpChanSend:
				if v.NumArgs() >= 2 {
					escapes[v.ArgID(1)] = true
				}
			case goir.OpChanSelect:
				for ai := range v.NumArgs() {
					contentEscArgs = append(contentEscArgs, v.ArgID(ai))
				}
			case goir.OpAtomic:
				if v.NumArgs() >= 1 {
					if !v.Type().IsTuple() && !v.IsMemory() {
						recordLoadFrom(v.ArgID(0), vid)
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						if v.Arg(ai).Type().HasAnyPointer() {
							recordStore(v.ArgID(0), v.ArgID(ai))
						}
					}
				}
			case goir.OpGoSpawn, goir.OpDeferPush, goir.OpPanic, goir.OpLLVMIntrinsic:
				for ai := range v.NumArgs() {
					escapes[v.ArgID(ai)] = true
				}
			case goir.OpCall:
				calleeSym := v.SymName()
				if calleeSym == "internal/abi.NoEscape" {
					continue
				}
				callee := pkg.Func(calleeSym)
				if callee.Valid() && callee.HasUintptrEscapes() {
					for ai := range v.NumArgs() {
						escapes[v.ArgID(ai)] = true
					}
					continue
				}
				if isNoEscapeCall(callee, v) {
					continue
				}
				applyCallee(v, 0, calleeSym)
			case goir.OpIfaceCall:
				sf := ov.facts.IfaceSlotForPkg(pkg.PkgPath(), goir.IfaceCallSlotKey(v))
				dummyMut := make([]bool, nVals)
				applyCallEscapeSummary(v, sf.Escape(), callProjs[vid], escapes, dummyMut, &contentEscArgs, addAlias)
			case goir.OpIntrinsic:
				name := v.SymName()
				if name == "runtime.decoderune" || name == "complex" || name == "real" || name == "imag" {
					continue
				}
				if (name == "unsafe.String" || name == "unsafe.Slice") && v.NumArgs() > 0 {
					addAlias(v.ArgID(0), vid)
					continue
				}
				if !v.HasFlag(goir.FlagNoEscape) {
					for ai := range v.NumArgs() {
						escapes[v.ArgID(ai)] = true
					}
				}
			case goir.OpForeignCall:
				if !v.HasFlag(goir.FlagNoEscape) {
					for ai := range v.NumArgs() {
						escapes[v.ArgID(ai)] = true
					}
				}
			case goir.OpCallIndirect:
				if v.NumArgs() >= 1 {
					if cSym, cloID, ok := resolveStaticFuncVal(fn, v.ArgID(0)); ok {
						callee := pkg.Func(cSym)
						if !callee.Valid() || !callee.HasUintptrEscapes() {
							applyCallee(v, 1, cSym)
							if cloID != ssa.NoValue {
								cloV := fn.Value(cloID)
								rst := bySym[cSym]
								for ci := range cloV.NumArgs() {
									capArg := cloV.ArgID(ci)
									if rst != nil {
										if ci >= 64 || (rst.envNoEsc&(uint64(1)<<uint(ci))) == 0 {
											escapes[capArg] = true
										} else if (rst.envContent & (uint64(1) << uint(ci))) != 0 {
											contentEscArgs = append(contentEscArgs, capArg)
										}
									} else if lookupFuncFacts(pkg, ov.facts, ov.specFacts, cSym).Escape().EnvFieldEscapes(ci) {
										escapes[capArg] = true
									}
								}
							}
							continue
						}
					}
					for _, p := range callProjs[vid] {
						if fn.Value(p.vid).Type().HasAnyPointer() {
							addAlias(v.ArgID(0), p.vid)
						}
					}
				}
				for ai := 1; ai < v.NumArgs(); ai++ {
					escapes[v.ArgID(ai)] = true
				}
			}
		}
		if b.Kind() == goir.BlockRet || b.Kind() == goir.BlockExit {
			for ci := range b.NumControls() {
				escapes[b.Control(ci)] = true
			}
		}
	}

	connectAliasedLoads(nVals, loadSites, storedIntoRoot, aliasFrom, addAlias)
	if len(contentEscArgs) > 0 {
		applyContentEscapeArgs(fn, contentEscArgs, storedIntoRoot, aliasFrom, escapes)
	}
	propagateBackward(escapes, flowsFrom)

	// Mark loaded values (arbitrary deref depth >= 1) that escaped back to their
	// base param / env field.
	loadBaseEsc := make([]bool, nVals)
	if len(loadSites) > 0 {
		for {
			changed := false
			for _, ls := range loadSites {
				if (escapes[ls.loadedVal] || loadBaseEsc[ls.loadedVal]) && !loadBaseEsc[ls.ptr] {
					loadBaseEsc[ls.ptr] = true
					changed = true
				}
			}
			if !changed {
				break
			}
			propagateBackward(loadBaseEsc, aliasFrom)
		}
	}

	noEscMask = st.allParams
	for _, pvid := range paramVals {
		bit := uint64(1) << uint(fn.Value(pvid).AuxInt())
		if escapes[pvid] {
			noEscMask &^= bit
		} else if loadBaseEsc[pvid] {
			contentEscMask |= bit
		}
	}

	envNoEscMask = st.allEnv
	cellState := ov.envCellInfo(st.sym)
	for _, el := range envLoads {
		bit := uint64(1) << uint(el.fieldIdx)
		cellOnly := cellState != nil && (cellState.cellNoEsc&bit) != 0
		if escapes[el.valID] {
			envNoEscMask &^= bit
			envContentMask |= bit
		} else if loadBaseEsc[el.valID] {
			envContentMask |= bit
			if !cellOnly {
				envNoEscMask &^= bit
			}
		}
	}
	return noEscMask, contentEscMask, envNoEscMask, envContentMask
}
