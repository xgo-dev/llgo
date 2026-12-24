package goir

import (
	"cmp"
	"go/ast"
	"go/token"
	gotypes "go/types"
	"slices"
	"strings"
)

// ComputeSummary computes a fresh canonical Stage 2 *RawSummary directly from p's
// functions, types, globals, and existing Reach metadata (if any).
func ComputeSummary(p *Package) *RawSummary {
	if p == nil {
		return nil
	}
	var existingReach *ReachSummary
	var existingBoxed []IfaceImpl
	if prev := p.summary; prev != nil {
		existingReach = prev.Reach.clone()
		existingBoxed = slices.Clone(prev.BoxedImpls)
	}
	if existingReach == nil {
		existingReach = &ReachSummary{InitPure: true}
	}

	raw := &RawSummary{
		PkgPath:    p.PkgPath(),
		Reach:      existingReach,
		Funcs:      make([]FuncSummary, 0, p.NumFuncs()),
		BoxedImpls: existingBoxed,
	}

	importsReflect := slices.Contains(existingReach.Imports, "reflect")
	boxedMethods := boxedMethodSet(existingBoxed)
	for i := range p.NumFuncs() {
		f := p.FuncAt(i)
		if f.IsExported() {
			raw.HasCCallback = true
		}
		fs := summarizeFunc(p, f, defaultInlineCostLimit, importsReflect, boxedMethods)
		raw.Funcs = append(raw.Funcs, fs)
		raw.Reach.ReachUses = mergeReachUses(raw.Reach.ReachUses, fs.ReachUses)
	}
	refinePkgLocalEscapes(p, raw.Funcs)

	raw.Hash = raw.Digest()
	return raw
}

func (b *pkgBuilder) buildRawSummary() *RawSummary {
	imports := make([]string, 0, len(b.rawPkg.Imports()))
	importsReflect := false
	for _, imp := range b.rawPkg.Imports() {
		if imp == nil {
			continue
		}
		imports = append(imports, imp.Path())
		if imp.Path() == "reflect" {
			importsReflect = true
		}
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
		reach.ReachUses = mergeReachUses(reach.ReachUses, st.ReachUses)
	}
	if len(reach.SymbolRefs) == 0 {
		reach.SymbolRefs = nil
	}

	raw := &RawSummary{
		PkgPath:      b.pkg.PkgPath(),
		Reach:        reach,
		Funcs:        make([]FuncSummary, 0, b.pkg.NumFuncs()),
		BoxedImpls:   b.collectBoxedImpls(),
		HasCCallback: b.hasCCallback,
	}

	boxedMethods := boxedMethodSet(raw.BoxedImpls)
	for i := range b.pkg.NumFuncs() {
		f := b.pkg.FuncAt(i)
		if f.IsExported() {
			raw.HasCCallback = true
		}
		fs := summarizeFunc(b.pkg, f, b.maxInlineCost, importsReflect, boxedMethods)
		raw.Funcs = append(raw.Funcs, fs)
		reach.ReachUses = mergeReachUses(reach.ReachUses, fs.ReachUses)
	}
	refinePkgLocalEscapes(b.pkg, raw.Funcs)

	raw.Hash = raw.Digest()
	return raw
}

func (b *pkgBuilder) analyzeInitStmt(initItem *gotypes.Initializer) InitStmtSummary {
	stmt := InitStmtSummary{Pure: true}
	for _, v := range initItem.Lhs {
		if v.Name() != "_" {
			stmt.Defines = append(stmt.Defines, b.globalSym(v))
		}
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
				if isPackageVar(obj) {
					refs = append(refs, b.globalSym(obj))
					if obj.Pkg() != nil && obj.Pkg().Path() == "os" && obj.Name() == "Args" {
						stmt.RuntimeInit |= UsesArgs
					}
				}
			case *gotypes.Func:
				refs = append(refs, b.funcSym(obj))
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

func (b *pkgBuilder) collectBoxedImpls() []IfaceImpl {
	if len(b.boxedTargets) == 0 {
		return nil
	}
	var out []IfaceImpl
	for pair := range b.boxedTargets {
		concreteGoT, ok := b.boxedConcrete[pair.concrete]
		if !ok || concreteGoT == nil {
			continue
		}
		ifaceT := b.pkg.Type(pair.iface)
		mset := gotypes.NewMethodSet(concreteGoT)
		if mset == nil || mset.Len() == 0 {
			continue
		}

		// When boxing into a non-empty interface, record every interface method;
		// when boxing into an empty interface (`any`), record the concrete type's
		// entire method set so downstream dynamic assertions remain sound.
		wantAll := ifaceT.IsEmptyInterface()
		var wantMethods map[string]bool
		if !wantAll {
			wantMethods = make(map[string]bool, ifaceT.NumMethods())
			for i := range ifaceT.NumMethods() {
				m := ifaceT.Method(i)
				wantMethods[m.Name+"|"+m.PkgPath] = true
			}
		}

		for i := range mset.Len() {
			sel := mset.At(i)
			fn, ok := sel.Obj().(*gotypes.Func)
			if !ok || fn == nil {
				continue
			}
			if !wantAll {
				pkgPath := ""
				if fn.Pkg() != nil {
					pkgPath = fn.Pkg().Path()
				}
				key := fn.Name() + "|" + normalizeIdentPkg(fn.Name(), pkgPath, b.pkg.PkgPath())
				if !wantMethods[key] {
					continue
				}
			}
			slotKey := canonicalIfaceSlotKey(fn, b.localNamedScope)
			concreteSym := b.boxedMethodSym(concreteGoT, sel, fn)
			out = append(out, IfaceImpl{
				SlotKey:        slotKey,
				ConcreteMethod: concreteSym,
			})
		}
	}
	slices.SortFunc(out, func(a, c IfaceImpl) int {
		return cmp.Or(cmp.Compare(a.SlotKey, c.SlotKey), cmp.Compare(a.ConcreteMethod, c.ConcreteMethod))
	})
	return slices.Compact(out)
}

func mergeReachUses(a, b ReachUses) ReachUses {
	return ReachUses{
		UsesReflect:            a.UsesReflect || b.UsesReflect,
		UsesDynamicIfaceAssert: a.UsesDynamicIfaceAssert || b.UsesDynamicIfaceAssert,
		RuntimeInit:            a.RuntimeInit | b.RuntimeInit,
	}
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

func summarizeFunc(p *Package, f Func, maxInlineCost int32, pkgImportsReflect bool, boxedMethods map[string]bool) FuncSummary {
	sym := f.Sym()
	pkgPath := p.PkgPath()
	isInit := sym == pkgPath+".init" || strings.HasPrefix(sym, pkgPath+".init#")
	isMain := pkgPath == "main" && sym == "main.main"
	// Entry package `main` cannot be imported by any other package, so only its
	// boxed interface methods (eligible for closed-world devirtualization in
	// callees) can ever be cross-package inlined. Omitting InlineCandidate for
	// non-boxed main functions (like main.main$func1 handlers) keeps main's
	// RawSummary.Digest() and Stage 3 PlanKey stable across body/constant edits.
	// Intra-package inlining resolves local pkg.Func(sym) directly.
	unimportableMain := pkgPath == "main" && !boxedMethods[sym] && !f.IsExported()

	fs := FuncSummary{
		Sym:    sym,
		IsRoot: isMain || f.IsExported() || p.Policy().SeedAllFuncsInReach(),
	}
	if pkgImportsReflect {
		fs.UsesReflect = true
	}

	if f.IsDecl() {
		fs.IsDecl = true
		fs.Escape = summarizeDeclEscape(f)
		// Blocking external C declarations without //llgo:nonblocking act as safepoints.
		if f.Sig().IsNativeFunc() && f.Policy()&PolicyNonBlocking == 0 {
			fs.LocalSafepoint = true
		}
		return fs
	}

	if p.PkgPath() == "runtime" && f.Sym() == "runtime.rtPublishLeafFrame" {
		fs.LocalSuspend = true
	}

	directCalls := make(map[string]struct{})
	ifaceSlots := make(map[string]struct{})
	dataRefs := make(map[string]struct{})

	var inlineCost int32
	disallowInline := false

	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := f.Value(blk.ValueID(vi))
			op := v.Op()
			inlineCost += opInlineCost(op)

			if IsLocalSafepointValue(v) {
				fs.LocalSafepoint = true
			}
			switch op {
			case OpCall:
				if name := v.SymName(); name != "" {
					directCalls[name] = struct{}{}
					if name == "runtime.rtPublishLeafFrame" {
						fs.LocalSuspend = true
					}
					if strings.HasPrefix(name, "reflect.") || strings.Contains(name, "reflect.") {
						fs.UsesReflect = true
					}
				}
			case OpCallIndirect:
				if !isNonSuspendingRuntimeIndirect(pkgPath, sym) {
					fs.HasIndirectCall = true
				}
			case OpIfaceCall:
				if slot := v.SymName(); slot != "" {
					ifaceSlots[slot] = struct{}{}
				}
			case OpGlobalAddr:
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
					if name == "os.Args" {
						fs.RuntimeInit |= UsesArgs
					}
				}
			case OpFuncAddr:
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
				}
			case OpMakeClosure:
				fs.RuntimeInit |= UsesAlloc
				if name := v.SymName(); name != "" {
					dataRefs[name] = struct{}{}
				}
			case OpHeapAlloc, OpSliceMake, OpSliceAppend, OpStringConcat, OpMapMake:
				fs.RuntimeInit |= UsesAlloc
			case OpMapAssign:
				fs.RuntimeInit |= UsesAlloc
			case OpMakeIface:
				fs.RuntimeInit |= UsesAlloc
			case OpConvert:
				if isTupleWithTrailingMem(v.Type()) {
					fs.RuntimeInit |= UsesAlloc
				}
			case OpChanMake:
				fs.RuntimeInit |= UsesAlloc | UsesConcurrency
			case OpChanSend, OpChanRecv, OpChanSelect:
				if !v.HasFlag(FlagNonBlock) {
					fs.LocalSuspend = true
				}
				fs.RuntimeInit |= UsesConcurrency
			case OpChanClose:
				fs.RuntimeInit |= UsesConcurrency
			case OpGoSpawn:
				fs.RuntimeInit |= UsesConcurrency
				disallowInline = true
				if name := v.SymName(); name != "" {
					directCalls[name] = struct{}{}
				} else {
					fs.HasIndirectCall = true
				}
			case OpDeferPush:
				fs.RuntimeInit |= UsesPanic
				disallowInline = true
				if name := v.SymName(); name != "" {
					directCalls[name] = struct{}{}
				} else {
					fs.HasIndirectCall = true
				}
			case OpDeferRun:
				fs.RuntimeInit |= UsesPanic
				disallowInline = true
			case OpPanic:
				fs.RuntimeInit |= UsesPanic
				disallowInline = true
			case OpRecover:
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
					}
				}
			case OpCoroSuspend:
				fs.LocalSuspend = true
			case OpForeignCall:
				if v.SymName() == "" {
					fs.HasIndirectCall = true
				}
			}
		}
	}

	fs.HasLoop = f.HasLoops()
	if fs.HasLoop {
		inlineCost += 20
	}

	fs.DirectCalls = sortedKeys(directCalls)
	fs.IfaceCallSlots = sortedKeys(ifaceSlots)
	fs.DataRefs = sortedKeys(dataRefs)
	fs.Escape = analyzeLocalEscape(p, f, nil)
	fs.FactoryReturnType = detectFactoryReturnType(p, f)
	fs.InlineCost = inlineCost

	if !isInit && !isMain && !unimportableMain && !disallowInline &&
		!f.IsNoInline() && !f.HasUintptrEscapes() && !f.SkipCrossPkgInline() &&
		inlineCost <= maxInlineCost {
		fs.InlineCandidate = true
		fs.InlineBodyHash = FuncBodyHash(f)
	}

	return fs
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func opInlineCost(op Op) int32 {
	switch op {
	case OpInvalid, OpInitMem, OpParam, OpPhi, OpSelectN, OpConstInt, OpConstFloat, OpConstString, OpConstNil, OpConstZero, OpUndef:
		return 0
	case OpCall, OpCallIndirect, OpIfaceCall, OpForeignCall, OpPyCall:
		return 10
	case OpHeapAlloc, OpSliceMake, OpSliceAppend, OpMapMake, OpChanMake, OpMakeClosure, OpMakeIface:
		return 5
	case OpDeferPush, OpDeferRun, OpGoSpawn, OpChanSelect:
		return 50
	default:
		return 1
	}
}

// detectFactoryReturnType checks whether every BlockRet of f returns a single
// concrete type boxed via OpMakeIface into return slot 0 (e.g. `New() Reader` -> `*pkg.Impl`).
func detectFactoryReturnType(p *Package, f Func) string {
	sig := f.Sig()
	if sig.NumResults() == 0 || sig.Result(0).Kind() != TypeInterface {
		return ""
	}
	var common string
	foundRet := false
	for bi := range f.NumBlocks() {
		blk := f.BlockAt(bi)
		if blk.Kind() != BlockRet || blk.NumControls() == 0 {
			continue
		}
		foundRet = true
		rv := f.Value(blk.Control(0))
		if rv.Op() == OpSelectN && rv.AuxInt() == 0 {
			rv = rv.Arg(0)
		}
		if rv.Op() != OpMakeIface || !p.validTypeID(rv.AuxType()) {
			return ""
		}
		ct := p.Type(rv.AuxType())
		if ct.Kind() == TypeInterface {
			return ""
		}
		name := ct.String()
		if name == "" {
			return ""
		}
		if common == "" {
			common = name
		} else if common != name {
			return ""
		}
	}
	if !foundRet {
		return ""
	}
	return common
}

// isNonSuspendingRuntimeIndirect identifies runtime-internal functions whose
// OpCallIndirect sites only invoke non-suspending compiler/runtime hooks
// (synthesized map hash/equal helpers, sync.poolCleanup, or OS syscall trampolines).
// Their OpCallIndirect instructions still mark LocalSafepoint=true via
// IsLocalSafepointValue, while avoiding false MaySuspend propagation across
// every allocator, map access, and interface comparison in the program.
func isNonSuspendingRuntimeIndirect(pkgPath, sym string) bool {
	if pkgPath == "internal/runtime/maps" {
		return true
	}
	switch sym {
	case "runtime.gcCollect",
		"runtime.ifaceEq",
		"runtime.darwinRawCall9",
		"runtime.mapaccess1",
		"runtime.mapaccess2",
		"runtime.mapassign",
		"runtime.mapdelete",
		"runtime.mapclear",
		"runtime.mapaccess1_faststr",
		"runtime.mapaccess2_faststr",
		"runtime.mapassign_faststr",
		"runtime.mapdelete_faststr",
		"runtime.mapaccess1_fast64",
		"runtime.mapaccess2_fast64",
		"runtime.mapassign_fast64",
		"runtime.mapdelete_fast64",
		"runtime.mapaccess1_fast32",
		"runtime.mapaccess2_fast32",
		"runtime.mapassign_fast32",
		"runtime.mapdelete_fast32",
		"crypto/x509/internal/macos.syscall":
		return true
	}
	return false
}
