package ipa

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type funcRecord struct {
	pkgPath string
	fs      *goir.FuncSummary
}

type initStmtKey struct {
	pkgPath string
	idx     int
}

type analyzeState struct {
	opts                   PlanOptions
	pf                     *ProgramFacts
	pkgByPath              map[string]*goir.RawSummary
	sortedPkgPaths         []string
	pkgSeedAll             map[string]bool
	pkgSkipCrossInline     map[string]bool
	pkgSuppressLoopPreempt map[string]bool
	requestedSharedStd     map[string]bool
	effectiveSharedStd     map[string]bool

	funcBySym       map[string]funcRecord
	defToInitStmt   map[string][]initStmtKey
	pureInitHelpers map[string]bool
	symRefsPkg      map[string][]string
	importersOf     map[string][]string

	// Monotone reachability sets and iterative worklist queues.
	inImportGraph        map[string]bool
	pkgReachable         map[string]bool
	pkgInitReachable     map[string]bool
	initStmtLive         map[string][]bool
	symReachable         map[string]bool
	funcReachable        map[string]bool
	slotCalled           map[string]bool
	liveBoxedBySlot      map[string]map[string]struct{}
	liveBoxedByMethodKey map[string]map[string]struct{}
	boxedNodesVisited    map[string][]bool
	pkgMethodsByKey      map[string]map[string][]string
	liveMethodNames      map[string]bool
	ifaceMethodSets      map[string][]string
	qualSlotsByBare      map[string][]string
	liveRecvSlots        map[string]map[string]recvSlotTarget
	slotNoDevirt         map[string]bool
	slotHasEmbeddedDeleg map[string]bool
	slotDelegations      map[string]map[string]struct{}
	slotMaySusp          map[string]bool
	slotSPBits           map[string]uint8

	allMTActivated        bool
	openMTActivated       bool
	openLiveMTActivated   bool
	visLiveTypesSeeded    bool
	methodMetaActivated   bool
	hasMethodValProd      bool
	deferredMakeMethodVal bool
	anyMissingReach       bool
	rtSeeded              map[string]bool

	importPkgQueue []string
	importPkgHead  int
	reachPkgQueue  []string
	reachPkgHead   int
	initPkgQueue   []string
	initPkgHead    int
	initStmtQueue  []initStmtKey
	initStmtHead   int
	symQueue       []string
	symHead        int
	funcQueue      []string
	funcHead       int
	slotQueue      []string
	slotHead       int
	visTypeQueue   []string
	visTypeHead    int

	sortedSlotTargets        map[string][]string
	visTypeGraphBuilt        bool
	typeChildren             map[string][]string
	unexpOnlyField           map[string]map[string]bool
	methodEdgesByRecv        map[string][]goir.MethodTypeEdge
	methodRecvPkg            map[string]string
	methodsByNamedRecv       map[string][]string
	visTypeReachable         map[string]bool
	visUnexpMethodKeys       map[string]bool
	visConcreteUnexpMethods  map[string][]string
	visConcreteUnexpEdges    map[string][]deferredUnexpEdge
	visConcreteLiveMethods   map[string][]string
	visConcreteNoSlotMethods map[string][]string
	visConcreteLiveEdges     map[string][]deferredUnexpEdge
	actualDirectTypeLinks    bool
	reachableVisibleTypes    map[string]bool
	reflectObtainableTypes   map[string]bool
	sealedIfaceSlots         map[string]bool
	resolvedFactoryType      map[string]string
	validImmutableGlobals    map[string]goir.ImmutableGlobalBinding
	trace                    *maySuspendTrace
	attrTrace                *attrTraceSet
	diag                     *diagTrace
}

func runAnalyze(summaries []*goir.RawSummary, opts PlanOptions) *ProgramFacts {
	return runAnalyzeState(summaries, opts, nil, nil, nil).pf
}

func runAnalyzeState(summaries []*goir.RawSummary, opts PlanOptions, trace *maySuspendTrace, attrTrace *attrTraceSet, diag *diagTrace) *analyzeState {
	totalFuncs := 0
	for _, s := range summaries {
		if s != nil {
			totalFuncs += len(s.Funcs)
		}
	}

	a := &analyzeState{
		opts: opts,
		pf: &ProgramFacts{
			packages:        make(map[string]PkgFacts, len(summaries)),
			caps:            ProgramCaps{PluginHostOpenWorld: opts.PluginHostOpenWorld},
			funcs:           make(map[string]FuncFacts, totalFuncs),
			ifaceSlots:      make(map[string]IfaceSlotFacts),
			inlineSummaries: make(map[string]goir.FuncSummary),
			pkgSliceHash:    make(map[string][32]byte, len(summaries)),
		},
		pkgByPath:                make(map[string]*goir.RawSummary, len(summaries)),
		pkgSeedAll:               make(map[string]bool),
		pkgSkipCrossInline:       make(map[string]bool),
		pkgSuppressLoopPreempt:   make(map[string]bool),
		requestedSharedStd:       make(map[string]bool, len(opts.KeepAllSafeStd)),
		effectiveSharedStd:       make(map[string]bool, len(opts.KeepAllSafeStd)),
		funcBySym:                make(map[string]funcRecord, totalFuncs),
		defToInitStmt:            make(map[string][]initStmtKey),
		symRefsPkg:               make(map[string][]string),
		importersOf:              make(map[string][]string),
		inImportGraph:            make(map[string]bool, len(summaries)),
		pkgReachable:             make(map[string]bool, len(summaries)),
		pkgInitReachable:         make(map[string]bool, len(summaries)),
		initStmtLive:             make(map[string][]bool, len(summaries)),
		symReachable:             make(map[string]bool, totalFuncs),
		funcReachable:            make(map[string]bool, totalFuncs),
		slotCalled:               make(map[string]bool),
		liveBoxedBySlot:          make(map[string]map[string]struct{}),
		liveBoxedByMethodKey:     make(map[string]map[string]struct{}),
		pkgMethodsByKey:          make(map[string]map[string][]string, len(summaries)),
		liveMethodNames:          make(map[string]bool),
		ifaceMethodSets:          make(map[string][]string),
		qualSlotsByBare:          make(map[string][]string),
		liveRecvSlots:            make(map[string]map[string]recvSlotTarget),
		slotNoDevirt:             make(map[string]bool),
		slotHasEmbeddedDeleg:     make(map[string]bool),
		slotDelegations:          make(map[string]map[string]struct{}),
		slotMaySusp:              make(map[string]bool),
		slotSPBits:               make(map[string]uint8),
		allMTActivated:           opts.PluginHostOpenWorld,
		openMTActivated:          opts.PluginHostOpenWorld,
		openLiveMTActivated:      opts.PluginHostOpenWorld,
		methodMetaActivated:      opts.PluginHostOpenWorld,
		visTypeReachable:         make(map[string]bool),
		visUnexpMethodKeys:       make(map[string]bool),
		visConcreteUnexpMethods:  make(map[string][]string),
		visConcreteLiveMethods:   make(map[string][]string),
		visConcreteNoSlotMethods: make(map[string][]string),
		rtSeeded:                 make(map[string]bool, 16),
		trace:                    trace,
		attrTrace:                attrTrace,
		diag:                     diag,
	}

	a.indexSummaries(summaries)
	if len(a.sortedPkgPaths) == 0 {
		return a
	}

	a.seedRoots()
	a.drainWorklists()
	a.ensureRuntimePkgSeeded()
	a.seedDemandRuntimeRoots()
	a.drainWorklists()
	a.finalizeSortedSlotTargets()
	a.analyzeTypeDomain()
	var activeGoSpawn bool
	a.pf.loopPreemptActive, activeGoSpawn = a.computeLoopPreemptActive()
	if !activeGoSpawn && !a.anyMissingReach && !a.opts.PluginHostOpenWorld {
		a.pf.caps.RuntimeInitFlags &^= goir.UsesGoSpawn
	}
	if a.seedPostAnalysisRuntimeRoots() {
		a.drainWorklists()
		a.finalizeSortedSlotTargets()
	}
	a.resolveFactoryReturnTypes()
	a.propagateCallFacts()
	if a.seedSuspendRuntimeRootsIfNeeded() {
		a.drainWorklists()
		a.finalizeSortedSlotTargets()
		a.resolveFactoryReturnTypes()
		a.propagateCallFacts()
	}
	a.buildIfaceSlots()
	a.buildFactoryMethods()
	a.publishInlineCandidates()
	a.finalizePackagesAndCaps()
	return a
}

func (a *analyzeState) indexSummaries(summaries []*goir.RawSummary) {
	for _, sp := range a.opts.KeepAllSafeStd {
		if sp != "" {
			a.requestedSharedStd[sp] = true
		}
	}

	for _, s := range summaries {
		if s == nil {
			continue
		}
		if _, dup := a.pkgByPath[s.PkgPath]; !dup {
			a.sortedPkgPaths = append(a.sortedPkgPaths, s.PkgPath)
		}
		a.pkgByPath[s.PkgPath] = s
	}
	slices.Sort(a.sortedPkgPaths)

	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		pol := goir.NewPackage(pkgPath, 8, 8).Policy()
		if pol.SeedAllFuncsInReach() {
			a.pkgSeedAll[pkgPath] = true
		}
		if pol.SkipCrossPkgInline() {
			a.pkgSkipCrossInline[pkgPath] = true
		}
		if pol.SuppressLoopPreempt() {
			a.pkgSuppressLoopPreempt[pkgPath] = true
		}

		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym == "" {
				continue
			}
			// A concrete definition (!IsDecl) must always win over a bodyless
			// //go:linkname declaration (IsDecl) regardless of alphabetical
			// package ordering (e.g. runtime defining sync.runtime_notifyListWait
			// or time.Sleep while sync/time declare bodyless stubs). When two
			// concrete definitions of the same linkonce generic instantiation
			// exist across a shared stdlib package and a non-shared package,
			// prefer the shared stdlib definition so shared stdlib SliceHash
			// stays invariant across entry packages.
			prev, exists := a.funcBySym[fs.Sym]
			preferCur := !exists ||
				(prev.fs.IsDecl && !fs.IsDecl) ||
				(!prev.fs.IsDecl && !fs.IsDecl && !a.requestedSharedStd[prev.pkgPath] && a.requestedSharedStd[pkgPath])
			if preferCur {
				a.funcBySym[fs.Sym] = funcRecord{pkgPath: pkgPath, fs: fs}
			}
		}

		a.indexPkgMethodKeys(pkgPath, s)
		if r := s.Reach; r != nil {
			if len(r.InitStmts) > 0 {
				a.initStmtLive[pkgPath] = make([]bool, len(r.InitStmts))
			}
			seenImp := make(map[string]bool, len(r.Imports))
			for _, imp := range r.Imports {
				if imp == "" || imp == pkgPath || seenImp[imp] {
					continue
				}
				seenImp[imp] = true
				a.importersOf[imp] = append(a.importersOf[imp], pkgPath)
			}
			a.indexPkgSymOwners(pkgPath, r)
			for idx, stmt := range r.InitStmts {
				a.indexPureInitHelper(stmt)
				for _, def := range stmt.Defines {
					if def == "" {
						continue
					}
					a.defToInitStmt[def] = append(a.defToInitStmt[def], initStmtKey{pkgPath: pkgPath, idx: idx})
				}
			}
		}
	}
}

func isInitFuncSym(pkgPath, sym string) bool {
	if sym == pkgPath+".init" {
		return true
	}
	if rest, ok := strings.CutPrefix(sym, pkgPath+".init"); ok && len(rest) > 0 {
		return rest[0] == '#' || rest[0] == '.' || strings.HasPrefix(rest, "$p")
	}
	return false
}

func isEntryRootFunc(pkgPath string, fs *goir.FuncSummary) bool {
	if fs.IsRoot {
		return true
	}
	sym := fs.Sym
	if sym == "main.main" || sym == pkgPath+".main" || sym == pkgPath+".TestMain" {
		return true
	}
	if strings.HasSuffix(pkgPath, "_test") || strings.HasSuffix(pkgPath, ".test") {
		if name, ok := strings.CutPrefix(sym, pkgPath+"."); ok && !strings.ContainsAny(name, "./()") {
			if strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Benchmark") ||
				strings.HasPrefix(name, "Fuzz") || strings.HasPrefix(name, "Example") {
				return true
			}
		}
	}
	return false
}

func (a *analyzeState) forEachEntryRoot(onPkg func(string), onFunc func(string)) (missingEntry bool) {
	entryPath := a.opts.EntryID
	if entryPath == "" {
		if _, ok := a.pkgByPath["main"]; ok {
			entryPath = "main"
		}
	}
	visitEntry := func(entry *goir.RawSummary) {
		if onPkg != nil {
			onPkg(entry.PkgPath)
		}
		explicit := 0
		for i := range entry.Funcs {
			fs := &entry.Funcs[i]
			if fs.Sym != "" && isEntryRootFunc(entry.PkgPath, fs) {
				onFunc(fs.Sym)
				explicit++
			}
		}
		if explicit == 0 {
			// Synthetic/minimal entry summaries without explicit IsRoot or main
			// symbols seed all non-init entry functions.
			for i := range entry.Funcs {
				fs := &entry.Funcs[i]
				if fs.Sym != "" && !isInitFuncSym(entry.PkgPath, fs.Sym) && !a.pureInitHelpers[fs.Sym] {
					onFunc(fs.Sym)
				}
			}
		}
	}
	if entryPath != "" {
		if entry := a.pkgByPath[entryPath]; entry != nil {
			visitEntry(entry)
			return false
		}
		return true
	}
	// No EntryID and no "main" package: seed explicit IsRoot functions (and
	// their owning packages) if any exist; otherwise seed all packages.
	anyRoot := false
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		for i := range s.Funcs {
			if s.Funcs[i].IsRoot && s.Funcs[i].Sym != "" {
				if onPkg != nil {
					onPkg(pkgPath)
				}
				onFunc(s.Funcs[i].Sym)
				anyRoot = true
			}
		}
	}
	if !anyRoot {
		for _, pkgPath := range a.sortedPkgPaths {
			visitEntry(a.pkgByPath[pkgPath])
		}
	}
	return false
}

func (a *analyzeState) seedRoots() {
	if a.forEachEntryRoot(a.markPkgReachable, a.markFuncReachable) {
		// The requested entry summary is missing (e.g. variant mismatch or
		// incomplete input): fall back conservatively by retaining all packages,
		// functions, initializers, and runtime capabilities so nothing is
		// unsoundly pruned.
		a.markConservativeMissingReach(true)
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			a.markPkgInitReachable(pkgPath)
			for i := range s.Funcs {
				if s.Funcs[i].Sym != "" {
					a.markFuncReachable(s.Funcs[i].Sym)
				}
			}
		}
	}

	// Package runtime (and any SeedAllFuncsInReach package) is implicitly
	// required whenever any package or root function is reachable.
	a.ensureRuntimePkgSeeded()
}

func (a *analyzeState) markInImportGraph(pkgPath string) {
	if pkgPath == "" || a.inImportGraph[pkgPath] {
		return
	}
	a.inImportGraph[pkgPath] = true
	a.importPkgQueue = append(a.importPkgQueue, pkgPath)
}

func (a *analyzeState) markPkgReachable(pkgPath string) {
	if pkgPath == "" {
		return
	}
	a.markInImportGraph(pkgPath)
	if a.pkgReachable[pkgPath] {
		return
	}
	a.pkgReachable[pkgPath] = true
	a.reachPkgQueue = append(a.reachPkgQueue, pkgPath)
}

func (a *analyzeState) markPkgInitReachable(pkgPath string) {
	if pkgPath == "" {
		return
	}
	a.markPkgReachable(pkgPath)
	if a.pkgInitReachable[pkgPath] {
		return
	}
	a.pkgInitReachable[pkgPath] = true
	a.initPkgQueue = append(a.initPkgQueue, pkgPath)
}

func (a *analyzeState) markInitStmtLive(pkgPath string, idx int) {
	live := a.initStmtLive[pkgPath]
	if idx < 0 || idx >= len(live) || live[idx] {
		return
	}
	live[idx] = true
	a.markPkgInitReachable(pkgPath)
	a.initStmtQueue = append(a.initStmtQueue, initStmtKey{pkgPath: pkgPath, idx: idx})
}

func (a *analyzeState) markSymReachable(sym string) {
	if sym == "" || a.symReachable[sym] {
		return
	}
	if sym == "runtime/debug.SetPanicOnFault" {
		a.pf.hasPanicOnFault = true
	}
	a.symReachable[sym] = true
	a.symQueue = append(a.symQueue, sym)
}

func (a *analyzeState) markFuncReachable(sym string) {
	if sym == "" || a.funcReachable[sym] {
		return
	}
	if sym == "runtime/debug.SetPanicOnFault" {
		a.pf.hasPanicOnFault = true
	}
	if _, ok := a.funcBySym[sym]; !ok {
		return
	}
	a.funcReachable[sym] = true
	a.funcQueue = append(a.funcQueue, sym)
	if isReflectMethodValProducer(sym) {
		a.hasMethodValProd = true
		a.wakeDeferredMakeMethodVal()
	}
}

func (a *analyzeState) syncCapActivations() {
	if !a.methodMetaActivated && a.pf.caps.MethodMetadataObservable() {
		a.activateMethodMetadata()
	}
	if !a.allMTActivated && a.pf.caps.NeedsAllMethodTables() {
		a.activateAllMethodTables()
	} else {
		a.maybeEscalateOpenAllMT()
	}
}

func (a *analyzeState) includeCaps(u goir.ReachUses) {
	a.pf.caps.include(u)
	a.syncCapActivations()
}

func (a *analyzeState) includeFuncCaps(u goir.ReachUses, hasBoundedMethodNames bool) {
	a.pf.caps.includeFunc(u, hasBoundedMethodNames)
	a.syncCapActivations()
}

func (a *analyzeState) drainWorklists() {
	for a.importPkgHead < len(a.importPkgQueue) ||
		a.reachPkgHead < len(a.reachPkgQueue) ||
		a.initPkgHead < len(a.initPkgQueue) ||
		a.initStmtHead < len(a.initStmtQueue) ||
		a.symHead < len(a.symQueue) ||
		a.funcHead < len(a.funcQueue) ||
		a.slotHead < len(a.slotQueue) ||
		a.visTypeHead < len(a.visTypeQueue) {

		for a.importPkgHead < len(a.importPkgQueue) {
			pkgPath := a.importPkgQueue[a.importPkgHead]
			a.importPkgHead++
			s := a.pkgByPath[pkgPath]
			if s == nil {
				continue
			}
			if s.HasCCallback {
				a.pf.hasCCallback = true
				a.markPkgReachable(pkgPath)
			}
			if a.pkgSeedAll[pkgPath] {
				a.markPkgReachable(pkgPath)
			}
			r := s.Reach
			if r == nil {
				a.markConservativeMissingReach(false)
				a.markPkgInitReachable(pkgPath)
				continue
			}
			for _, imp := range r.Imports {
				if imp == "" || imp == pkgPath {
					continue
				}
				if a.pkgByPath[imp] == nil {
					// Unknown external import: conservatively retain init call.
					a.markPkgInitReachable(pkgPath)
					continue
				}
				a.markInImportGraph(imp)
				if a.pkgInitReachable[imp] {
					a.markPkgInitReachable(pkgPath)
				}
			}
			if !r.InitPure {
				a.markPkgInitReachable(pkgPath)
			}
			for idx, stmt := range r.InitStmts {
				if !stmt.Pure {
					a.markInitStmtLive(pkgPath, idx)
				}
			}
		}

		for a.reachPkgHead < len(a.reachPkgQueue) {
			pkgPath := a.reachPkgQueue[a.reachPkgHead]
			a.reachPkgHead++
			s := a.pkgByPath[pkgPath]
			if s == nil {
				continue
			}
			if s.HasCCallback {
				a.pf.hasCCallback = true
			}
			isShared := a.requestedSharedStd[pkgPath]
			if isShared {
				a.effectiveSharedStd[pkgPath] = true
			}
			a.indexPkgMethodKeys(pkgPath, s)
			if r := s.Reach; r != nil {
				a.includeCaps(r.ReachUses)
				for _, asmSym := range r.AsmRefs {
					a.markSymReachableFrom(pkgPath, asmSym)
				}
				if isShared || a.pkgSeedAll[pkgPath] {
					a.activateAllPkgGlobalBoxed(pkgPath, s)
				}
				if isShared || a.opts.PluginHostOpenWorld || a.anyMissingReach || a.pkgSeedAll[pkgPath] || (pkgPath == "runtime" && a.retainAllRuntime()) {
					// Keep all init statements live for shared stdlib, open-world,
					// conservative missing-reach, and retain-all packages.
					for idx := range r.InitStmts {
						a.markInitStmtLive(pkgPath, idx)
					}
				}
			} else {
				a.markConservativeMissingReach(false)
				a.markPkgInitReachable(pkgPath)
			}

			retainAll := a.pkgSeedAll[pkgPath] || isShared || (pkgPath == "runtime" && a.retainAllRuntime())
			for i := range s.Funcs {
				fs := &s.Funcs[i]
				if fs.Sym == "" {
					continue
				}
				keepMethod := a.shouldKeepPkgMethodOnReach(pkgPath, fs)
				if retainAll || fs.IsRoot || keepMethod {
					a.markFuncReachable(fs.Sym)
				}
			}
			if pkgPath == "runtime" {
				a.seedDemandRuntimeRoots()
			}
			if !a.allMTActivated {
				a.markPkgLiveMethodNames(pkgPath)
			}

			if !s.HasFuncBoxedImpls {
				for _, bi := range s.BoxedImpls {
					a.recordBoxedImpl(bi)
				}
			}
		}

		for a.initPkgHead < len(a.initPkgQueue) {
			pkgPath := a.initPkgQueue[a.initPkgHead]
			a.initPkgHead++
			if s := a.pkgByPath[pkgPath]; s != nil {
				for i := range s.Funcs {
					fs := &s.Funcs[i]
					if fs.Sym != "" && isInitFuncSym(pkgPath, fs.Sym) {
						a.markFuncReachable(fs.Sym)
					}
				}
			}
			for _, importer := range a.importersOf[pkgPath] {
				if a.inImportGraph[importer] {
					a.markPkgInitReachable(importer)
				}
			}
		}

		for a.initStmtHead < len(a.initStmtQueue) {
			key := a.initStmtQueue[a.initStmtHead]
			a.initStmtHead++
			s := a.pkgByPath[key.pkgPath]
			if s == nil || s.Reach == nil || key.idx >= len(s.Reach.InitStmts) {
				continue
			}
			stmt := &s.Reach.InitStmts[key.idx]
			a.includeCaps(stmt.ReachUses)
			for _, ref := range stmt.Refs {
				a.markSymReachableFrom(key.pkgPath, ref)
			}
		}

		for a.symHead < len(a.symQueue) {
			sym := a.symQueue[a.symHead]
			a.symHead++
			if _, ok := a.funcBySym[sym]; ok {
				a.markFuncReachable(sym)
			}
			for _, st := range a.defToInitStmt[sym] {
				a.markInitStmtLive(st.pkgPath, st.idx)
			}
			for _, ownerPkg := range a.symRefsPkg[sym] {
				a.markPkgReachable(ownerPkg)
				a.activateGlobalSym(ownerPkg, sym)
			}
			// Zero-initialized package globals (e.g. log/internal.DefaultOutput)
			// have no InitStmt or SymbolRefs, so mark their owning package reachable
			// whenever any reachable code references `<pkgPath>.<Var>`.
			if dot := strings.LastIndexByte(sym, '.'); dot > 0 && !strings.HasPrefix(sym, "(") {
				if ownerPkg := sym[:dot]; a.pkgByPath[ownerPkg] != nil {
					a.markPkgReachable(ownerPkg)
				}
			}
		}

		for a.funcHead < len(a.funcQueue) {
			sym := a.funcQueue[a.funcHead]
			a.funcHead++
			rec, ok := a.funcBySym[sym]
			if !ok {
				continue
			}
			a.markPkgReachable(rec.pkgPath)
			fs := rec.fs
			a.includeFuncCaps(fs.ReachUses, len(fs.IfaceMethodNames) > 0)
			if a.trackClosedVisTypes() {
				for _, tk := range fs.BoxedTypes {
					a.enqueueVisType(tk)
				}
			}
			for _, mk := range fs.IfaceMethodNames {
				a.addLiveMethodName(mk)
			}
			if s := a.pkgByPath[rec.pkgPath]; s != nil && s.HasFuncBoxedImpls {
				a.recordFuncBoxedImpls(rec.pkgPath, s, fs)
			}
			for _, callee := range fs.DirectCalls {
				if a.shouldDeferMakeMethodVal(rec.pkgPath, sym, callee) ||
					a.shouldDeferPureInitHelper(rec.pkgPath, sym, callee) {
					continue
				}
				a.checkBlockingNativeCallee(rec.pkgPath, callee)
				a.markSymReachableFrom(rec.pkgPath, callee)
			}
			for _, ref := range fs.DataRefs {
				a.markSymReachableFrom(rec.pkgPath, ref)
			}
			for _, sl := range fs.IfaceCallSlots {
				a.markSlotCalled(sl)
			}
			for _, pic := range fs.ParamIfaceCalls {
				a.markSlotCalled(pic.SlotKey)
			}
			for _, fc := range fs.FactoryClosureCalls {
				a.markSymReachableFrom(rec.pkgPath, fc.FactoryEdge.Callee)
				for _, sa := range fc.FactoryEdge.StaticArgs {
					if sa.TargetSym != "" {
						a.markSymReachableFrom(rec.pkgPath, sa.TargetSym)
					}
				}
				for _, sa := range fc.CallArgs.StaticArgs {
					if sa.TargetSym != "" {
						a.markSymReachableFrom(rec.pkgPath, sa.TargetSym)
					}
				}
			}
		}

		for a.slotHead < len(a.slotQueue) {
			sl := a.slotQueue[a.slotHead]
			a.slotHead++
			for m := range a.liveBoxedBySlot[sl] {
				a.markSymReachable(m)
			}
			for emb := range a.slotDelegations[sl] {
				a.markSlotCalled(emb)
			}
		}
		for a.visTypeHead < len(a.visTypeQueue) {
			tk := a.visTypeQueue[a.visTypeHead]
			a.visTypeHead++
			a.processVisType(tk)
		}
		a.seedDemandRuntimeRoots()
	}
}
