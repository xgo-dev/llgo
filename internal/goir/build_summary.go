package goir

import (
	"cmp"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir/summary"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func finalizeRawSummary(
	p *Package,
	raw *RawSummary,
	maxInlineCost int32,
	imports []string,
	funcBoxed func(sym string) []IfaceImpl,
	funcBoxedRoots func(sym string) []uint32,
	embIfaceSets map[string][]string,
) {
	boxedMethods := boxedMethodSet(raw.BoxedImpls)
	internalGlobals := buildInternalGlobalSet(p)
	bodyHasher := newFuncBodyHasher(p)
	var ifaceMethodSets map[string][]string
	for k, v := range embIfaceSets {
		if ifaceMethodSets == nil {
			ifaceMethodSets = make(map[string][]string, len(embIfaceSets))
		}
		ifaceMethodSets[k] = v
	}
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if f.IsExported() {
			raw.HasCCallback = true
		}
		fs := summarizeFunc(p, f, maxInlineCost, boxedMethods, internalGlobals, &ifaceMethodSets, bodyHasher)
		if funcBoxed != nil {
			fs.BoxedImpls = funcBoxed(fs.Sym)
		}
		if funcBoxedRoots != nil {
			fs.BoxedTypeRoots = funcBoxedRoots(fs.Sym)
		}
		raw.Funcs = append(raw.Funcs, fs)
	}
	raw.IfaceMethodSets = ifaceMethodSets
	tg := collectPkgTypeGraph(p, imports)
	raw.TypeChildren = tg.typeChildren
	raw.EmbeddedFields = tg.embeddedFields
	raw.MethodTypeChildren = tg.methodEdges
	raw.FuncTypes = tg.funcTypes
	raw.ExportedMethodSigs = tg.exportedMethodSigs
	raw.StructTypes = tg.structTypes
	raw.TypelinkLeafTypes = tg.typelinkLeafTypes
	raw.HasTypelinks = tg.hasTypelinks
	refinePkgLocalEscapes(p, raw.Funcs)
	refinePkgParamAndFactories(p, raw)
	raw.Hash = raw.Digest()
}

func (b *pkgBuilder) buildRawSummary() *RawSummary {
	imports := make([]string, 0, len(b.rawPkg.Imports()))
	for _, imp := range b.rawPkg.Imports() {
		if imp == nil {
			continue
		}
		imports = append(imports, imp.Path())
	}
	slices.Sort(imports)
	imports = slices.Compact(imports)

	reach := &ReachSummary{
		Imports:    imports,
		SymbolRefs: make(map[string][]string, len(b.globalInitRefs)),
		InitPure:   true,
		InitStmts:  slices.Clone(b.initStmts),
	}
	for sym, refs := range b.globalInitRefs {
		sorted := slices.Clone(refs)
		slices.Sort(sorted)
		sorted = slices.Compact(sorted)
		if len(sorted) > 0 {
			reach.SymbolRefs[sym] = sorted
		}
	}
	for _, st := range reach.InitStmts {
		if !st.Pure {
			reach.InitPure = false
		}
	}
	if len(b.staticFuncValSigs) > 0 {
		gfvs := make(map[string][]FuncSigTarget)
		for _, item := range b.staticFuncValSigs {
			if item.ownerSym == "" || item.targetSym == "" || !b.pkg.validTypeID(item.sigTypeID) {
				continue
			}
			if sk := CanonicalFuncSigKey(b.pkg.Type(item.sigTypeID)); sk != "" {
				gfvs[item.ownerSym] = append(gfvs[item.ownerSym], FuncSigTarget{
					SigKey:    sk,
					TargetSym: item.targetSym,
				})
			}
		}
		for ownerSym, list := range gfvs {
			slices.SortFunc(list, func(a, c FuncSigTarget) int {
				return cmp.Or(cmp.Compare(a.SigKey, c.SigKey), cmp.Compare(a.TargetSym, c.TargetSym))
			})
			list = slices.Compact(list)
			gfvs[ownerSym] = list
		}
		if len(gfvs) > 0 {
			reach.GlobalFuncValSigs = gfvs
		}
	}
	if len(reach.SymbolRefs) == 0 {
		reach.SymbolRefs = nil
	}

	embIfaceSets := make(map[string][]string)
	boxedGraph := newBoxedImplGraphBuilder(b, embIfaceSets)
	boxedNodes, funcBoxedRoots, globalBoxedRoots := boxedGraph.buildForPackage(b.pkg)
	if len(globalBoxedRoots) > 0 {
		reach.GlobalBoxedTypeRoots = globalBoxedRoots
	}
	if globalBoxedTypes := collectGlobalBoxedTypes(b); len(globalBoxedTypes) > 0 {
		reach.GlobalBoxedTypes = globalBoxedTypes
	}
	raw := &RawSummary{
		PkgPath:           b.pkg.PkgPath(),
		Reach:             reach,
		Funcs:             make([]FuncSummary, 0, b.pkg.NumFuncs()),
		BoxedImpls:        boxedGraph.collectPkgBoxedImpls(),
		BoxedTypeNodes:    boxedNodes,
		HasFuncBoxedImpls: true,
		HasCCallback:      b.hasCCallback,
	}

	var rootsFn func(sym string) []uint32
	if len(funcBoxedRoots) > 0 {
		rootsFn = func(sym string) []uint32 { return funcBoxedRoots[sym] }
	}
	finalizeRawSummary(b.pkg, raw, b.maxInlineCost, imports, nil, rootsFn, embIfaceSets)
	if b.augmentDeclaredTypeChildren(raw) {
		raw.Hash = raw.Digest()
	}
	return raw
}

func (b *pkgBuilder) analyzeInitStmt(initItem *gotypes.Initializer) InitStmtSummary {
	stmt := InitStmtSummary{Pure: true}
	for _, v := range initItem.Lhs {
		if v.Name() != "_" {
			stmt.Defines = append(stmt.Defines, b.globalSym(v))
		}
	}
	if len(initItem.Lhs) == 1 && b.staticInitVars[initItem.Lhs[0]] {
		if len(stmt.Defines) == 1 {
			refs := slices.Clone(b.globalInitRefs[stmt.Defines[0]])
			slices.Sort(refs)
			stmt.Refs = slices.Compact(refs)
		}
		return stmt
	}

	var refs []string
	ast.Inspect(initItem.Rhs, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch x := n.(type) {
		case *ast.Ident:
			switch obj := b.info.Uses[x].(type) {
			case *gotypes.Var:
				if isPackageVar(obj) && b.varBuiltin(obj) == 0 {
					refs = append(refs, b.globalSym(obj))
					if obj.Pkg() != nil && obj.Pkg().Path() == "os" && obj.Name() == "Args" {
						stmt.RuntimeInit |= UsesArgs
					}
				}
			case *gotypes.Func:
				fSym := b.funcSym(obj)
				refs = append(refs, fSym)
				if b.pkg.PkgPath() != "runtime" && summary.IsDynamicIfaceMethodSym(fSym) {
					stmt.UsesDynamicIfaceMethod = true
					stmt.RuntimeInit |= UsesPanic | UsesAlloc
				}
			}
		case *ast.CallExpr:
			funExpr := ast.Unparen(x.Fun)
			if ftv, ok := b.info.Types[funExpr]; ok && ftv.IsType() {
				return true // Pure type conversion
			}
			if id, ok := funExpr.(*ast.Ident); ok {
				if bi, ok := b.info.Uses[id].(*gotypes.Builtin); ok && bi != nil {
					switch bi.Name() {
					case "len", "cap", "complex", "real", "imag", "min", "max":
						return true
					case "make", "new", "append":
						stmt.RuntimeInit |= UsesAlloc
						return true
					case "panic":
						stmt.Pure = false
						stmt.RuntimeInit |= UsesPanic
						return true
					}
				}
			}
			stmt.Pure = false
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				stmt.Pure = false
				stmt.RuntimeInit |= UsesConcurrency
			}
		}
		return true
	})

	slices.Sort(refs)
	refs = slices.Compact(refs)
	stmt.Refs = refs
	for _, defSym := range stmt.Defines {
		b.globalInitRefs[defSym] = append(b.globalInitRefs[defSym], refs...)
	}
	return stmt
}

func boxedMethodSet(impls []IfaceImpl) map[string]bool {
	if len(impls) == 0 {
		return nil
	}
	out := make(map[string]bool, len(impls))
	for _, bi := range impls {
		if bi.ConcreteMethod != "" {
			out[bi.ConcreteMethod] = true
		}
	}
	return out
}

func summarizeFunc(p *Package, f Func, maxInlineCost int32, boxedMethods, internalGlobals map[string]bool, ifaceMethodSets *map[string][]string, bodyHasher *funcBodyHasher) FuncSummary {
	sym := f.Sym()
	pkgPath := p.PkgPath()
	isInit := isPkgInitSym(pkgPath, sym)
	isMain := pkgPath == "main" && sym == "main.main"
	// Entry package `main` cannot be imported by any other package, so only its
	// boxed interface methods (eligible for closed-world devirtualization in
	// callees) can ever be cross-package inlined. Omitting InlineCandidate for
	// non-boxed main functions (like main.main$func1 handlers) keeps main's
	// RawSummary.Digest() and IPA PlanKey stable across body/constant edits.
	// Intra-package inlining resolves local pkg.Func(sym) directly.
	unimportableMain := pkgPath == "main" && !boxedMethods[sym] && !f.IsExported()

	paramCount := uint8(min(f.Sig().NumParams(), 255))
	fs := FuncSummary{
		Sym:         sym,
		IsRoot:      isMain || f.IsExported() || f.IsWeak() || p.Policy().SeedAllFuncsInReach(),
		NoInterface: f.IsNoInterface(),
		IsNoSplit:   f.IsNoSplit(),
		IsNoRace:    f.IsNoRace(),
		ParamCount:  paramCount,
	}
	if !f.IsDecl() && !f.IsNoInterface() {
		fs.MethodSlotKey = methodSlotKeyForFunc(p, f)
	}
	symAttrs := rtcontract.Lookup(sym)
	if symAttrs.Has(rtcontract.AttrLocalSafepoint) {
		fs.LocalSafepoint = true
	}
	if symAttrs.Has(rtcontract.AttrDirectPanic) {
		fs.LocalMayPanic = true
	}
	if symAttrs.Has(rtcontract.AttrAlloc) {
		fs.LocalAlloc = true
	}
	isReflectImpl := summary.IsReflectInternalMethodImpl(sym)
	isReflectMetaImpl := summary.IsReflectInternalMethodMetaImpl(sym)
	if summary.IsAnyReflectPkgSym(sym) {
		fs.RuntimeInit |= UsesPanic | UsesAlloc
	}

	if f.IsDecl() {
		fs.IsDecl = true
		fs.Escape = summarizeDeclEscape(f)
		// Blocking external C declarations without //llgo:nonblocking act as safepoints.
		if f.Sig().IsNativeFunc() && f.Policy()&PolicyNonBlocking == 0 {
			fs.LocalSafepoint = true
			fs.LocalMayPanic = true
		} else if !f.Sig().IsNativeFunc() && !rtcontract.IsNoPanicDecl(sym, p.WordSize()) {
			fs.LocalMayPanic = true
		}
		return fs
	}

	if p.PkgPath() == "runtime" && f.Sym() == "runtime.rtPublishLeafFrame" {
		fs.LocalSuspend = true
	}

	directCalls := make(map[string]struct{})
	ifaceSlots := make(map[string]struct{})
	plainIfaceSlots := make(map[string]bool)
	ifaceMethodNames := make(map[string]struct{})
	boxedTypes := make(map[string]struct{})
	typeAssertTypes := make(map[string]struct{})
	dataRefs := make(map[string]struct{})
	funcValSigs := make(map[FuncSigTarget]struct{})
	indirectCallSigs := make(map[string]struct{})
	var paramCallSigs []ParamSig
	var paramIfaceCalls []ParamIfaceCall
	var globalIfaceCalls []GlobalIfaceCall
	var paramCallEdges []ParamCallEdge
	var paramInvokeEdges []ParamInvokeEdge
	var factoryClosureCalls []FactoryCallSite
	fvClass := classifyLocalFuncVals(f)

	disallowInline := false
	var dom *ssa.DomTree
	var predCount []int

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		if blk.Kind() == BlockExit {
			fs.LocalMayPanic = true
			fs.RuntimeInit |= UsesPanic
		}
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			op := v.Op()
			if OpInlineCost(op) < 0 {
				disallowInline = true
			}

			if IsLocalSafepointValue(v) {
				fs.LocalSafepoint = true
			}
			if IsLocalPanicValue(v) {
				fs.RuntimeInit |= UsesPanic
			}
			if !fs.LocalMayPanic && valueLocalMayPanic(p, f, v) {
				fs.LocalMayPanic = true
			}
			if !fs.LocalMayNilFault && pkgPath != "runtime" && !f.Sig().IsNativeFunc() && !f.HasFeature(FeatHasDefer) && valueLocalMayNilFault(v) {
				fs.LocalMayNilFault = true
			}
			switch op {
			case OpAtomic:
				fs.HasAtomicOp = true
			case OpCall:
				if name := v.SymName(); name != "" {
					directCalls[name] = struct{}{}
					if IsAtomicCall(name) {
						fs.HasAtomicOp = true
					}
					if edge, okEdge := buildParamCallEdge(p, f, v, ifaceMethodSets); okEdge {
						paramCallEdges = append(paramCallEdges, edge)
					}
					summary.RecordReflectTypeCapRef(sym, name, &fs)
					if name == "runtime.rtPublishLeafFrame" {
						fs.LocalSuspend = true
					}
					if name == "runtime.gorecover" || name == "runtime.gorecoverDefer" {
						fs.LocalRecover = true
					}
					// Exclude package runtime (always seeded via SeedAllFuncsInReach) so internal
					// runtime helpers never trigger UsesGoSpawn for single-goroutine programs.
					// time.AfterFunc, runtime.SetFinalizer, and runtime.AddCleanup can schedule
					// asynchronous runtime goroutines without a syntactic `go` statement.
					if pkgPath != "runtime" && (name == "runtime.newproc" || name == "runtime.newprocFunc" ||
						name == "time.AfterFunc" || name == "runtime.SetFinalizer" ||
						name == "runtime.gcAddCleanup" || strings.HasPrefix(name, "runtime.AddCleanup[")) {
						fs.RuntimeInit |= UsesConcurrency | UsesGoSpawn
					}
					if pkgPath != "runtime" && summary.IsDynamicIfaceMethodSym(name) {
						fs.UsesDynamicIfaceMethod = true
						fs.RuntimeInit |= UsesPanic | UsesAlloc
					}
					summary.RecordReflectMethodRef(name, isReflectImpl, isReflectMetaImpl, true, &fs)
					if !v.HasFlag(FlagNonBlock) {
						if callee := p.Func(name); callee.Valid() && callee.Sig().IsNativeFunc() && (!callee.IsDefined() || callee.IsWeak()) && isBlockingNativeCallSym(p, name) {
							dataRefs["runtime.exitsyscall"] = struct{}{}
						}
					}
				}
			case OpCallIndirect:
				if !v.HasFlag(FlagNonBlock) && v.NumArgs() > 0 && v.Arg(0).Type().Valid() && v.Arg(0).Type().IsNativeFunc() {
					dataRefs["runtime.exitsyscall"] = struct{}{}
				}
				if !v.HasFlag(FlagDirectCall) && !v.HasFlag(FlagNonNil) && !(pkgPath == "runtime" && f.IsNoSplit()) {
					fs.RuntimeInit |= UsesPanic
					if v.NumArgs() == 0 || !isLocalNonNilCallTarget(p, f, blk, v.Arg(0), &dom, &predCount) {
						fs.LocalMayPanic = true
					}
				}
				if !rtcontract.IsNonSuspendingRuntimeIndirect(pkgPath, sym) {
					if v.NumArgs() > 0 {
						calleeSym, isParam, pIdx, isNil := resolveLocalFuncVal(v.Arg(0))
						if calleeSym != "" {
							directCalls[calleeSym] = struct{}{}
							if edge, okEdge := buildIndirectParamCallEdge(p, f, v, calleeSym, ifaceMethodSets); okEdge {
								paramCallEdges = append(paramCallEdges, edge)
							}
						} else if isNil {
							// Calling a literal nil function panics without suspending.
						} else if !v.HasFlag(FlagDirectCall) {
							if sk := CanonicalFuncSigKey(v.Arg(0).Type()); sk != "" {
								if isParam {
									fs.ParamCallMask |= 1 << uint(pIdx)
									paramCallSigs = append(paramCallSigs, ParamSig{ParamIdx: uint8(pIdx), SigKey: sk})
									paramInvokeEdges = append(paramInvokeEdges, ParamInvokeEdge{
										ParamIdx: uint8(pIdx),
										CallArgs: buildIndirectCallArgsEdge(p, f, v, sk, ifaceMethodSets),
									})
								} else if fCall := unwrapSimpleCopy(v.Arg(0)); fCall.Valid() && fCall.Op() == OpCall && fCall.SymName() != "" {
									factoryClosureCalls = append(factoryClosureCalls, FactoryCallSite{
										FactoryEdge: buildCallEdgeAlways(p, f, fCall, ifaceMethodSets),
										CallArgs:    buildIndirectCallArgsEdge(p, f, v, sk, ifaceMethodSets),
									})
								} else {
									indirectCallSigs[sk] = struct{}{}
								}
							} else {
								fs.HasIndirectCall = true
							}
						} else {
							fs.HasIndirectCall = true
						}
					} else {
						fs.HasIndirectCall = true
					}
				}
			case OpIfaceCall:
				if !v.HasFlag(FlagNonNil) && !(pkgPath == "runtime" && f.IsNoSplit()) {
					fs.RuntimeInit |= UsesPanic
					if v.NumArgs() == 0 || !isLocalNonNilCallTarget(p, f, blk, v.Arg(0), &dom, &predCount) {
						fs.LocalMayPanic = true
					}
				}
				slot, reqSlots := ifaceCallSlotInfo(v)
				if slot != "" {
					ifaceSlots[slot] = struct{}{}
					if v.NumArgs() > 0 {
						if isP, pIdx, viaTA, viaSl, fldP1 := resolveLocalIfaceParam(f, v.Arg(0)); isP {
							paramIfaceCalls = append(paramIfaceCalls, ParamIfaceCall{
								ParamIdx:      uint8(pIdx),
								SlotKey:       slot,
								ViaTypeAssert: viaTA,
								ViaSliceElem:  viaSl,
								FieldIdxPlus1: fldP1,
							})
						} else if gSym := resolveLocalIfaceGlobalOrFactory(p, f, v.Arg(0)); gSym != "" {
							globalIfaceCalls = append(globalIfaceCalls, GlobalIfaceCall{
								GlobalSym: gSym,
								SlotKey:   slot,
							})
						} else {
							plainIfaceSlots[slot] = true
						}
					} else {
						plainIfaceSlots[slot] = true
					}
					if len(reqSlots) > 1 {
						if *ifaceMethodSets == nil {
							*ifaceMethodSets = make(map[string][]string)
						}
						if _, ok := (*ifaceMethodSets)[slot]; !ok {
							(*ifaceMethodSets)[slot] = reqSlots
						}
					}
				}
				if mk := ifaceCallMethodKey(v); mk != "" {
					ifaceMethodNames[mk] = struct{}{}
				}
				if !isReflectImpl && summary.IsReflectMethodLookupSlot(v.SymName()) {
					fs.UsesReflect = true
					fs.RuntimeInit |= UsesPanic | UsesAlloc
				} else if !isReflectMetaImpl && summary.IsReflectMethodMetadataSlot(v.SymName()) {
					fs.UsesMethodMetadata = true
					fs.RuntimeInit |= UsesPanic | UsesAlloc
				}
			case OpGlobalAddr:
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
					if internalGlobals[name] {
						disallowInline = true
					}
					if name == "os.Args" {
						fs.RuntimeInit |= UsesArgs
					}
				}
			case OpFuncAddr:
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
					if callee := p.Func(name); callee.Valid() && callee.IsDecl() && callee.Sig().IsNativeFunc() && isBlockingNativeCallSym(p, name) {
						dataRefs["runtime.exitsyscall"] = struct{}{}
					}
					summary.RecordReflectTypeCapRef(sym, name, &fs)
					summary.RecordReflectMethodRef(name, isReflectImpl, isReflectMetaImpl, false, &fs)
					if pkgPath != "runtime" && summary.IsDynamicIfaceMethodSym(name) {
						fs.UsesDynamicIfaceMethod = true
						fs.RuntimeInit |= UsesPanic | UsesAlloc
					}
					if !fvClass.skipGlobal[v.ID()] {
						if sk := CanonicalFuncSigKey(v.Type()); sk != "" {
							funcValSigs[FuncSigTarget{SigKey: sk, TargetSym: name}] = struct{}{}
						}
					}
				}
			case OpMakeClosure:
				if !IsZeroAllocClosure(v) {
					fs.RuntimeInit |= UsesAlloc
					fs.LocalAlloc = true
				}
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
					summary.RecordReflectTypeCapRef(sym, name, &fs)
					summary.RecordReflectMethodRef(name, isReflectImpl, isReflectMetaImpl, false, &fs)
					if pkgPath != "runtime" && summary.IsDynamicIfaceMethodSym(name) {
						fs.UsesDynamicIfaceMethod = true
						fs.RuntimeInit |= UsesPanic | UsesAlloc
					}
					if !fvClass.skipGlobal[v.ID()] {
						ft := v.Type()
						if ft.IsTuple() && ft.NumTupleElems() > 0 {
							ft = ft.TupleElem(0)
						}
						if sk := CanonicalFuncSigKey(ft); sk != "" {
							funcValSigs[FuncSigTarget{SigKey: sk, TargetSym: name}] = struct{}{}
						}
					}
				}
			case OpHeapAlloc, OpSliceMake, OpSliceAppend, OpStringConcat, OpMapMake:
				fs.RuntimeInit |= UsesAlloc
				fs.LocalAlloc = true
			case OpMapAssign:
				fs.RuntimeInit |= UsesAlloc
				fs.LocalAlloc = true
			case OpMakeIface:
				if !IsStaticBoxedConcreteMakeIface(v) {
					fs.RuntimeInit |= UsesAlloc
					fs.LocalAlloc = true
				}
				var srcT Type
				if v.AuxType() != 0 && p.validTypeID(v.AuxType()) {
					srcT = p.Type(v.AuxType())
				} else if v.NumArgs() >= 1 {
					srcT = v.Arg(0).Type()
				}
				if srcT.Valid() && srcT.Kind() != TypeInterface && !isNonDataKind(srcT.Kind()) {
					if tk := CanonicalTypeKey(srcT); tk != "" && tk != "invalid" {
						boxedTypes[tk] = struct{}{}
					}
				}
				if v.NumArgs() >= 1 {
					dstT := v.Type()
					if dstT.IsTuple() && dstT.NumTupleElems() > 0 {
						dstT = dstT.TupleElem(0)
					}
					if srcT.Kind() == TypeInterface && dstT.Kind() == TypeInterface &&
						!dstT.IsEmptyInterface() && !srcT.Identical(dstT) {
						fs.UsesDynamicIfaceAssert = true
						collectDirectIfaceMethodNames(dstT, ifaceMethodNames)
					} else if dstT.Kind() == TypeInterface && dstT.IsEmptyInterface() &&
						srcT.Kind() == TypePointer && srcT.Elem().Kind() == TypeInterface && !srcT.Elem().IsEmptyInterface() {
						// reflect.TypeFor[I]() / reflect.TypeOf((*I)(nil)) for Type.Implements(I).
						collectDirectIfaceMethodNames(srcT.Elem(), ifaceMethodNames)
					}
				}
			case OpConvert:
				if IsTupleWithTrailingMem(v.Type()) {
					fs.RuntimeInit |= UsesAlloc
					if !v.HasFlag(FlagStackBuf) {
						fs.LocalAlloc = true
					}
				}
			case OpChanMake:
				fs.RuntimeInit |= UsesAlloc | UsesConcurrency
				fs.LocalAlloc = true
			case OpChanSend, OpChanRecv, OpChanSelect:
				if !v.HasFlag(FlagNonBlock) {
					fs.LocalSuspend = true
				}
				fs.RuntimeInit |= UsesConcurrency
			case OpChanClose:
				fs.RuntimeInit |= UsesConcurrency
			case OpGoSpawn:
				fs.RuntimeInit |= UsesConcurrency | UsesGoSpawn
				disallowInline = true
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
					summary.RecordReflectTypeCapRef(sym, name, &fs)
					if pkgPath != "runtime" && summary.IsDynamicIfaceMethodSym(name) {
						fs.UsesDynamicIfaceMethod = true
						fs.RuntimeInit |= UsesPanic | UsesAlloc
					}
				}
			case OpDeferPush:
				fs.RuntimeInit |= UsesPanic
				disallowInline = true
				if name := v.SymName(); name != "" {
					directCalls[name] = struct{}{}
					summary.RecordReflectTypeCapRef(sym, name, &fs)
					if pkgPath != "runtime" && summary.IsDynamicIfaceMethodSym(name) {
						fs.UsesDynamicIfaceMethod = true
						fs.RuntimeInit |= UsesPanic | UsesAlloc
					}
					for ai := 1; ai < v.NumArgs(); ai++ {
						if !v.Arg(ai).IsMemory() {
							at := v.Arg(ai).Type()
							ak := at.Kind()
							if ak == TypeFunc || ak == TypeInterface || (ak == TypeSlice && at.Elem().Kind() == TypeInterface) {
								paramCallEdges = append(paramCallEdges, ParamCallEdge{Callee: name})
								break
							}
						}
					}
				} else if v.NumArgs() > 0 {
					calleeSym, isParam, pIdx, isNil := resolveLocalFuncVal(v.Arg(0))
					if calleeSym != "" {
						directCalls[calleeSym] = struct{}{}
					} else if isNil {
						// Deferring literal nil panics without suspending.
					} else if sk := CanonicalFuncSigKey(v.Arg(0).Type()); sk != "" {
						if isParam {
							fs.ParamCallMask |= 1 << uint(pIdx)
							fs.ParamInvokeIncompleteMask |= 1 << uint(pIdx)
							paramCallSigs = append(paramCallSigs, ParamSig{ParamIdx: uint8(pIdx), SigKey: sk})
						} else {
							indirectCallSigs[sk] = struct{}{}
						}
					} else {
						fs.HasIndirectCall = true
					}
				} else {
					fs.HasIndirectCall = true
				}
			case OpDeferRun:
				fs.RuntimeInit |= UsesPanic
				disallowInline = true
			case OpPanic:
				fs.RuntimeInit |= UsesPanic
				if v.NumArgs() >= 1 {
					argT := v.Arg(0).Type()
					if argT.Valid() && argT.Kind() != TypeInterface && !isNonDataKind(argT.Kind()) {
						if tk := CanonicalTypeKey(argT); tk != "" && tk != "invalid" {
							boxedTypes[tk] = struct{}{}
						}
					}
				}
			case OpRecover:
				fs.LocalRecover = true
				fs.RuntimeInit |= UsesPanic
				disallowInline = true
			case OpBoundsCheck, OpSliceBoundsCheck, OpNilCheck:
				fs.RuntimeInit |= UsesPanic
			case OpTypeAssert:
				fs.RuntimeInit |= UsesPanic
				if p.validTypeID(v.AuxType()) {
					at := p.Type(v.AuxType())
					if at.Kind() == TypeInterface && !at.IsEmptyInterface() {
						fs.UsesDynamicIfaceAssert = true
						collectDirectIfaceMethodNames(at, ifaceMethodNames)
					} else if at.Valid() && at.Kind() != TypeInterface && !isNonDataKind(at.Kind()) &&
						v.Type().IsTuple() && v.Type().NumTupleElems() == 3 {
						if tk := CanonicalTypeKey(at); tk != "" && tk != "invalid" {
							typeAssertTypes[tk] = struct{}{}
						}
					}
				}
			case OpPreemptCheck:
				if !f.SuppressLoopPreempt() && !v.HasFlag(FlagNonBlock) {
					fs.LocalSuspend = true
				}
			case OpCoroSuspend:
				fs.LocalSuspend = true
			case OpForeignCall:
				if v.SymName() == "" && !rtcontract.IsNonSuspendingRuntimeIndirect(pkgPath, sym) {
					fs.HasIndirectCall = true
				}
				if !v.HasFlag(FlagNonBlock) && isBlockingNativeCallSym(p, v.SymName()) {
					dataRefs["runtime.exitsyscall"] = struct{}{}
				}
			}
		}
	}

	fs.HasLoop = f.HasLoops()
	fs.SuppressLoopPreempt = f.SuppressLoopPreempt() || f.IsNoSplit() || p.Policy().SuppressLoopPreempt()
	inlineCost := ComputeInlineCost(f)
	if inlineCost < 0 {
		disallowInline = true
	}

	fs.DirectCalls = sortedKeys(directCalls)
	fs.IfaceCallSlots = sortedKeys(ifaceSlots)
	fs.IfaceMethodNames = sortedKeys(ifaceMethodNames)
	fs.BoxedTypes = sortedKeys(boxedTypes)
	fs.TypeAssertTypes = sortedKeys(typeAssertTypes)
	fs.DataRefs = sortedKeys(dataRefs)
	fs.FuncValSigs = sortedFuncSigTargets(funcValSigs)
	fs.ScopedFuncValSigs = fvClass.scoped
	fs.IndirectCallSigs = sortedKeys(indirectCallSigs)
	fs.ParamCallSigs = sortAndCompactParamSigs(paramCallSigs)
	if len(paramIfaceCalls) > 0 && len(plainIfaceSlots) > 0 {
		filtered := paramIfaceCalls[:0]
		for _, pic := range paramIfaceCalls {
			if !plainIfaceSlots[pic.SlotKey] {
				filtered = append(filtered, pic)
			}
		}
		paramIfaceCalls = filtered
	}
	if len(globalIfaceCalls) > 0 && len(plainIfaceSlots) > 0 {
		filtered := globalIfaceCalls[:0]
		for _, gic := range globalIfaceCalls {
			if !plainIfaceSlots[gic.SlotKey] {
				filtered = append(filtered, gic)
			}
		}
		globalIfaceCalls = filtered
	}
	fs.ParamIfaceCalls = sortAndCompactParamIfaceCalls(paramIfaceCalls)
	fs.GlobalIfaceCalls = sortAndCompactGlobalIfaceCalls(globalIfaceCalls)
	fs.ParamCallEdges = sortAndCompactParamCallEdges(paramCallEdges)
	fs.ParamInvokeEdges = sortAndCompactParamInvokeEdges(paramInvokeEdges)
	fs.FactoryClosureCalls = sortAndCompactFactoryCallSites(factoryClosureCalls)
	if _, callsMF := directCalls["reflect.MakeFunc"]; callsMF {
		fs.MakeFuncInParamMask = classifyMakeFuncCalls(f)
	}
	fs.Escape = analyzeLocalEscape(p, f, nil)
	if fs.HasLoop && !fs.SuppressLoopPreempt {
		fs.LoopsNoSuspend, fs.LoopsNoSuspendIfNoAtomicCall, fs.LoopExitDynamic, fs.LoopExitDirectCalls, fs.LoopExitParamMask = AnalyzeFuncLoops(f, nil)
	}
	fs.FactoryReturnType = detectFactoryReturnType(p, f)

	if !isInit && !isMain && !unimportableMain && !disallowInline &&
		!f.IsNoInline() && !f.HasUintptrEscapes() && !f.SkipCrossPkgInline() &&
		!f.IsWeak() && !callsWasmImport(p, f) &&
		inlineCost <= maxInlineCost {
		fs.InlineCandidate = true
		if bodyHasher != nil {
			fs.InlineBodyHash = bodyHasher.hashFunc(f)
		} else {
			fs.InlineBodyHash = FuncBodyHash(f)
		}
	}

	return fs
}
