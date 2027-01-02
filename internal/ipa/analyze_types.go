package ipa

import (
	"go/token"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type deferredUnexpEdge struct {
	ownerPkg string
	types    []string
}

func (a *analyzeState) isOpenIfaceWorld() bool {
	return a.opts.PluginHostOpenWorld || a.pf.caps.UsesDynamicIfaceMethod
}

func (a *analyzeState) markConservativeMissingReach(dynamicIfaceMethod bool) {
	wasMissing := a.anyMissingReach
	a.anyMissingReach = true
	a.pf.caps.UsesReflect = true
	a.pf.caps.UsesDynamicIfaceAssert = true
	a.pf.caps.UnboundedDynamicIfaceAssert = true
	if dynamicIfaceMethod {
		a.pf.caps.UsesDynamicIfaceMethod = true
	}
	a.pf.caps.RuntimeInitFlags |= goir.AllRuntimeInit
	a.activateAllMethodTables()
	a.maybeEscalateOpenAllMT()
	a.wakeDeferredMakeMethodVal()
	if !wasMissing {
		a.markAllReachableInitStmtsLive()
	}
}

func (a *analyzeState) isClosedLiveMT() bool {
	return !a.isOpenIfaceWorld() &&
		!a.anyMissingReach &&
		!a.pf.caps.UsesDirectTypeLinks
}

func (a *analyzeState) isClosedReflectMT() bool {
	return a.allMTActivated && a.isClosedLiveMT()
}

func (a *analyzeState) ensureReflectTypeGraph() {
	if a.visTypeGraphBuilt {
		return
	}
	a.visTypeGraphBuilt = true
	a.typeChildren = make(map[string][]string)
	a.unexpOnlyField = make(map[string]map[string]bool)
	a.methodEdgesByRecv = make(map[string][]goir.MethodTypeEdge)
	a.methodRecvPkg = make(map[string]string)
	a.methodsByNamedRecv = make(map[string][]string)
	a.visConcreteUnexpEdges = make(map[string][]deferredUnexpEdge)
	a.visConcreteLiveEdges = make(map[string][]deferredUnexpEdge)
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for parent, children := range s.TypeChildren {
			if len(children) > 0 {
				a.typeChildren[parent] = append(a.typeChildren[parent], children...)
			}
		}
		for _, edge := range s.MethodTypeChildren {
			if edge.MethodKey == "unexpfield:" {
				if edge.Receiver != "" && len(edge.Types) > 0 {
					m := a.unexpOnlyField[edge.Receiver]
					if m == nil {
						m = make(map[string]bool, len(edge.Types))
						a.unexpOnlyField[edge.Receiver] = m
					}
					for _, ct := range edge.Types {
						m[ct] = true
					}
				}
				continue
			}
			if edge.Receiver != "" && (len(edge.Types) > 0 || edge.MethodKey != "") {
				a.methodEdgesByRecv[edge.Receiver] = append(a.methodEdgesByRecv[edge.Receiver], edge)
				if _, exists := a.methodRecvPkg[edge.Receiver]; !exists {
					a.methodRecvPkg[edge.Receiver] = pkgPath
				}
			}
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.IsDecl || fs.NoInterface || !isMethodFuncSym(fs.Sym) {
				continue
			}
			if nk, ok := methodRecvNamedKey(fs.Sym); ok {
				a.methodsByNamedRecv[nk] = append(a.methodsByNamedRecv[nk], fs.Sym)
			}
		}
	}
}

func (a *analyzeState) enqueueVisType(tk string) {
	if tk == "" || tk == "invalid" || a.visTypeReachable[tk] {
		return
	}
	a.visTypeReachable[tk] = true
	a.visTypeQueue = append(a.visTypeQueue, tk)
}

func (a *analyzeState) shouldKeepPkgMethodOnReach(pkgPath string, fs *goir.FuncSummary) bool {
	if !a.allMTActivated || fs.IsDecl || fs.NoInterface || !isMethodFuncSym(fs.Sym) {
		return false
	}
	if pkgPath == "runtime" && !a.retainAllRuntime() && !isRuntimeReflectMethod(fs.Sym) {
		return false
	}
	if a.openMTActivated {
		return true
	}
	// In closed-world reflect-MT mode, named receiver methods are retained on
	// demand through visTypeQueue; only rare anonymous-struct/interface methods
	// stay seeded on package reach.
	_, named := methodRecvNamedKey(fs.Sym)
	return !named
}

func (a *analyzeState) escalateOpenAllMethodTables() {
	if a.openMTActivated {
		return
	}
	a.openMTActivated = true
	for _, pkgPath := range a.sortedPkgPaths {
		if a.pkgReachable[pkgPath] {
			a.markPkgMethodsReachable(pkgPath)
		}
	}
}

func (a *analyzeState) escalateOpenLiveMethods() {
	if a.openLiveMTActivated {
		return
	}
	a.openLiveMTActivated = true
	if a.allMTActivated || len(a.liveMethodNames) == 0 {
		return
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if a.pkgReachable[pkgPath] {
			a.markPkgLiveMethodNames(pkgPath)
		}
	}
}

func (a *analyzeState) maybeEscalateOpenAllMT() {
	if a.allMTActivated && !a.openMTActivated && !a.isClosedReflectMT() {
		a.escalateOpenAllMethodTables()
	}
	if !a.allMTActivated && len(a.liveMethodNames) > 0 && !a.openLiveMTActivated && !a.isClosedLiveMT() {
		a.escalateOpenLiveMethods()
	}
}

func (a *analyzeState) trackClosedVisTypes() bool {
	return (a.allMTActivated && !a.openMTActivated) ||
		(len(a.liveMethodNames) > 0 && a.isClosedLiveMT() && !a.openLiveMTActivated)
}

func (a *analyzeState) ensureClosedVisTypeTracking() {
	a.ensureReflectTypeGraph()
	if a.visLiveTypesSeeded {
		return
	}
	a.visLiveTypesSeeded = true
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym != "" && a.funcReachable[fs.Sym] {
				for _, tk := range fs.BoxedTypes {
					a.enqueueVisType(tk)
				}
			}
		}
		a.forEachReachableGlobalBoxedType(pkgPath, s, nil, a.enqueueVisType)
	}
}

func (a *analyzeState) replayDeferredLiveMethodKey(key string) {
	for _, mSym := range a.visConcreteLiveMethods[key] {
		a.markFuncReachable(mSym)
	}
	delete(a.visConcreteLiveMethods, key)
	for _, de := range a.visConcreteLiveEdges[key] {
		if de.ownerPkg != "" {
			a.markPkgReachable(de.ownerPkg)
		}
		for _, mt := range de.types {
			a.enqueueVisType(mt)
		}
	}
	delete(a.visConcreteLiveEdges, key)
}

func (a *analyzeState) replayDeferredNoSlotMethodKey(bare string) {
	for _, mSym := range a.visConcreteNoSlotMethods[bare] {
		a.markFuncReachable(mSym)
	}
	delete(a.visConcreteNoSlotMethods, bare)
}

func (a *analyzeState) activateAllMethodTables() {
	if a.allMTActivated {
		return
	}
	a.allMTActivated = true
	for _, methods := range a.liveBoxedBySlot {
		for m := range methods {
			a.markSymReachable(m)
		}
	}
	if !a.isClosedReflectMT() {
		a.escalateOpenAllMethodTables()
		return
	}
	a.ensureReflectTypeGraph()
	a.visLiveTypesSeeded = true
	// Upgrade any types already discovered under closed-world liveMethodNames
	// mode so all their exported methods and method-signature edges wake up.
	if len(a.visTypeReachable) > 0 {
		prevVis := make([]string, 0, len(a.visTypeReachable))
		for tk := range a.visTypeReachable {
			prevVis = append(prevVis, tk)
		}
		slices.Sort(prevVis)
		for _, tk := range prevVis {
			a.processVisType(tk)
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym == "" {
				continue
			}
			if a.funcReachable[fs.Sym] {
				for _, tk := range fs.BoxedTypes {
					a.enqueueVisType(tk)
				}
			}
			if !fs.IsDecl && !fs.NoInterface && isMethodFuncSym(fs.Sym) {
				if _, named := methodRecvNamedKey(fs.Sym); !named {
					a.markFuncReachable(fs.Sym)
				}
			}
		}
		a.forEachReachableGlobalBoxedType(pkgPath, s, nil, a.enqueueVisType)
	}
}

func isExportedMethodKey(mk string) bool {
	if mk == "" {
		return false
	}
	if strings.ContainsRune(mk, '(') {
		return token.IsExported(mk[:strings.IndexByte(mk, '(')])
	}
	if strings.ContainsRune(mk, '.') {
		return false
	}
	return token.IsExported(mk)
}

func bareMethodKey(mk string) string {
	if idx := strings.IndexByte(mk, '('); idx > 0 {
		return mk[:idx]
	}
	return mk
}

func (a *analyzeState) markVisUnexpMethodKey(mk string) {
	mk = bareMethodKey(mk)
	if mk == "" || a.visUnexpMethodKeys[mk] {
		return
	}
	a.visUnexpMethodKeys[mk] = true
	for _, mSym := range a.visConcreteUnexpMethods[mk] {
		a.markFuncReachable(mSym)
	}
	delete(a.visConcreteUnexpMethods, mk)
	for _, de := range a.visConcreteUnexpEdges[mk] {
		if de.ownerPkg != "" {
			a.markPkgReachable(de.ownerPkg)
		}
		for _, mt := range de.types {
			a.enqueueVisType(mt)
		}
	}
	delete(a.visConcreteUnexpEdges, mk)
}

func (a *analyzeState) isUnexpMethodLive(mk, slotKey string) bool {
	if mk != "" {
		bare := bareMethodKey(mk)
		if a.visUnexpMethodKeys[mk] || a.visUnexpMethodKeys[bare] ||
			a.liveMethodNames[mk] || a.liveMethodNames[bare] ||
			a.slotCalled[mk] {
			return true
		}
	}
	if slotKey != "" && (a.liveMethodNames[slotKey] || a.slotCalled[slotKey]) {
		return true
	}
	return false
}

func (a *analyzeState) isMethodEdgeObservable(edgeKey string, allMethodMeta bool) bool {
	if edgeKey == "" {
		return allMethodMeta
	}
	if isExportedMethodKey(edgeKey) {
		return allMethodMeta || a.liveMethodNames[edgeKey] || a.liveMethodNames[bareMethodKey(edgeKey)]
	}
	return a.isUnexpMethodLive(edgeKey, edgeKey)
}

func (a *analyzeState) processVisType(tk string) {
	baseKey := strings.TrimPrefix(tk, "*")
	isPtrTK := strings.HasPrefix(tk, "*")
	canSynthPtr := a.allMTActivated || a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
	for _, mSym := range a.methodsByNamedRecv[baseKey] {
		rec, ok := a.funcBySym[mSym]
		if !ok {
			continue
		}
		if rec.pkgPath == "runtime" && !a.retainAllRuntime() && !isRuntimeReflectMethod(mSym) {
			continue
		}
		_, mName, isPtrRecv, _, mok := parseMethodSym(mSym)
		if !a.allMTActivated {
			if mok && isPtrRecv && !isPtrTK && !canSynthPtr && !a.visTypeReachable["*"+baseKey] {
				continue
			}
			if a.isMethodMatchedByLiveNames(mSym, rec.pkgPath, rec.fs) {
				a.markFuncReachable(mSym)
				continue
			}
			if rec.fs.MethodSlotKey != "" {
				a.visConcreteLiveMethods[rec.fs.MethodSlotKey] = append(a.visConcreteLiveMethods[rec.fs.MethodSlotKey], mSym)
				if mk, hasMK := methodKeyForSym(mSym, rec.pkgPath); hasMK && mk != "" && mk != rec.fs.MethodSlotKey {
					a.visConcreteLiveMethods[mk] = append(a.visConcreteLiveMethods[mk], mSym)
				}
			} else if mk, hasMK := methodKeyForSym(mSym, rec.pkgPath); hasMK && mk != "" {
				a.visConcreteLiveMethods[mk] = append(a.visConcreteLiveMethods[mk], mSym)
				a.visConcreteNoSlotMethods[mk] = append(a.visConcreteNoSlotMethods[mk], mSym)
			}
			continue
		}
		_, defName, defOK := parseDefinedMethodSym(mSym)
		if !defOK || token.IsExported(defName) {
			a.markFuncReachable(mSym)
			continue
		}
		_ = mName
		mk, _ := methodKeyForSym(mSym, rec.pkgPath)
		if a.isUnexpMethodLive(mk, rec.fs.MethodSlotKey) {
			a.markFuncReachable(mSym)
		} else if mk != "" {
			a.visConcreteUnexpMethods[mk] = append(a.visConcreteUnexpMethods[mk], mSym)
		}
	}
	unexpOnly := a.unexpOnlyField[tk]
	for _, ch := range a.typeChildren[tk] {
		if !a.allMTActivated && !canSynthPtr && unexpOnly[ch] {
			continue
		}
		a.enqueueVisType(ch)
	}
	if isPtrTK {
		a.enqueueVisType(baseKey)
	} else if baseKey != "" && canSynthPtr {
		a.enqueueVisType("*" + baseKey)
	}
	allMethodMeta := a.pf.caps.MethodMetadataObservable()
	processEdges := func(recvKey string) {
		for _, edge := range a.methodEdgesByRecv[recvKey] {
			if unexpMK, isIfaceUnexp := strings.CutPrefix(edge.MethodKey, "iface:"); isIfaceUnexp {
				a.markVisUnexpMethodKey(unexpMK)
				continue
			}
			if !a.allMTActivated {
				// Level 1 method-metadata observability (NumMethod/Implements)
				// requires ownerPkg descriptors (handled by analyzeTypeDomain),
				// NOT boxing uncalled method param/result types into liveMethodNames
				// unless type synthesis is active or the method itself is live.
				liveForValues := a.isMethodEdgeObservable(edge.MethodKey, canSynthPtr && allMethodMeta)
				if !liveForValues {
					if allMethodMeta && isExportedMethodKey(edge.MethodKey) {
						if ownerPkg := a.methodRecvPkg[recvKey]; ownerPkg != "" {
							a.markPkgReachable(ownerPkg)
						}
					}
					if edge.MethodKey != "" && (len(edge.Types) > 0 || a.methodRecvPkg[recvKey] != "") {
						de := deferredUnexpEdge{
							ownerPkg: a.methodRecvPkg[recvKey],
							types:    edge.Types,
						}
						a.visConcreteLiveEdges[edge.MethodKey] = append(a.visConcreteLiveEdges[edge.MethodKey], de)
						if bare := bareMethodKey(edge.MethodKey); bare != "" && bare != edge.MethodKey {
							a.visConcreteLiveEdges[bare] = append(a.visConcreteLiveEdges[bare], de)
						}
					}
					continue
				}
			} else if edge.MethodKey != "" && !isExportedMethodKey(edge.MethodKey) && !a.isUnexpMethodLive(edge.MethodKey, edge.MethodKey) {
				// Go reflect.Type.Method / MethodByName / NumMethod only expose
				// exported methods on concrete types; unexported concrete methods
				// are only observable when matched by an unexported interface method.
				if bare := bareMethodKey(edge.MethodKey); bare != "" && (len(edge.Types) > 0 || a.methodRecvPkg[recvKey] != "") {
					a.visConcreteUnexpEdges[bare] = append(a.visConcreteUnexpEdges[bare], deferredUnexpEdge{
						ownerPkg: a.methodRecvPkg[recvKey],
						types:    edge.Types,
					})
				}
				continue
			}
			if ownerPkg := a.methodRecvPkg[recvKey]; ownerPkg != "" {
				a.markPkgReachable(ownerPkg)
			}
			for _, mt := range edge.Types {
				a.enqueueVisType(mt)
			}
		}
	}
	processEdges(baseKey)
	if ptrKey := "*" + baseKey; ptrKey != "*" && (isPtrTK || canSynthPtr || a.visTypeReachable[ptrKey]) {
		processEdges(ptrKey)
	}
}

// analyzeTypeDomain solves the closed-world reflect-visibility and interface
// type-domain fixed point after reachability and method-liveness drain.
//
// Soundness contract:
//   - Under PluginHostOpenWorld or missing Reach metadata, closedTypeDomain is
//     false and NeedsTypeLinks / UsesDirectTypeLinks / UsesReflectTypeSynth
//     stay conservatively enabled.
//   - In a closed world, visibleTypes is the monotone transitive closure of all
//     concrete types boxed by OpMakeIface / OpPanic in reachable functions,
//     propagated across structural TypeChildren (fields, elements, keys,
//     params, results, interface method signatures), observable concrete
//     MethodTypeChildren (methods retained in UncommonType), and T -> *T when
//     dynamic pointer synthesis (PointerTo / New / Addr) is reachable.
func (a *analyzeState) analyzeTypeDomain() {
	a.actualDirectTypeLinks = a.pf.caps.UsesDirectTypeLinks
	openWorld := a.isOpenIfaceWorld() || a.anyMissingReach
	if openWorld {
		a.pf.closedTypeDomain = false
		a.pf.caps.NeedsTypeLinks = true
		a.pf.caps.UsesDirectTypeLinks = true
		a.pf.caps.UsesReflectTypeSynth = true
	} else {
		// Belt-and-suspenders scan over reachable non-runtime-seeded function symbols
		// so indirect reachability of reflect type constructors / typelinks never
		// escapes per-callsite flag recording, while uncalled runtime linkname defs
		// (such as runtime's reflect.compiledTypelinks/reflect.typelinks) do not
		// falsely enable typelinks when nothing calls them.
		for sym := range a.funcReachable {
			if rec, ok := a.funcBySym[sym]; ok && (a.pkgSeedAll[rec.pkgPath] || rec.pkgPath == "runtime") {
				continue
			}
			if goir.IsReflectTypeLinksSym(sym) {
				a.pf.caps.NeedsTypeLinks = true
			}
			if goir.IsReflectStructOfSym(sym) {
				a.pf.caps.UsesStructOf = true
				a.pf.caps.NeedsTypeLinks = true
			}
			if goir.IsReflectTypeSynthSym(sym) {
				a.pf.caps.UsesReflectTypeSynth = true
			}
		}
		if a.pf.caps.UsesStructOf || a.pf.caps.UsesDirectTypeLinks {
			a.pf.caps.NeedsTypeLinks = true
		}
		if a.pf.caps.NeedsTypeLinks {
			a.pf.caps.UsesReflectTypeSynth = true
		}

		a.pf.closedTypeDomain = true
	}

	// Reuse structural TypeChildren and concrete MethodTypeChildren indexed
	// across all summaries.
	a.ensureReflectTypeGraph()
	methodRecvPkg := a.methodRecvPkg

	visible := make(map[string]bool)
	var queue []string
	enqueue := func(tk string) {
		if tk == "" || tk == "invalid" || visible[tk] {
			return
		}
		visible[tk] = true
		queue = append(queue, tk)
	}
	scannedFuncs := make(map[string]bool)
	scannedGlobals := make(map[string]bool)
	seedReachableBoxed := func() {
		for _, pkgPath := range a.sortedPkgPaths {
			s := a.pkgByPath[pkgPath]
			if s == nil || !a.pkgReachable[pkgPath] {
				continue
			}
			for i := range s.Funcs {
				fs := &s.Funcs[i]
				if fs.Sym == "" || !a.funcReachable[fs.Sym] || scannedFuncs[fs.Sym] {
					continue
				}
				scannedFuncs[fs.Sym] = true
				for _, tk := range fs.BoxedTypes {
					enqueue(tk)
				}
			}
			a.forEachReachableGlobalBoxedType(pkgPath, s, scannedGlobals, enqueue)
		}
	}

	allMethodMeta := a.pf.caps.MethodMetadataObservable()
	canSynthesizePtr := a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
	discoveredNewPkg := false
	markMethodOwner := func(recvKey string) {
		if ownerPkg := methodRecvPkg[recvKey]; ownerPkg != "" && !a.pkgReachable[ownerPkg] {
			a.markPkgReachable(ownerPkg)
			discoveredNewPkg = true
		}
	}
	seedReachableBoxed()
	for head := 0; ; {
		for ; head < len(queue); head++ {
			tk := queue[head]
			a.expandVisibleType(tk, allMethodMeta, canSynthesizePtr, enqueue, markMethodOwner)
			if (a.allMTActivated && !a.openMTActivated) ||
				(len(a.liveMethodNames) > 0 && a.isClosedLiveMT() && !a.openLiveMTActivated && canSynthesizePtr) {
				if !a.visTypeReachable[tk] {
					a.enqueueVisType(tk)
					discoveredNewPkg = true
				}
				if canSynthesizePtr && !strings.HasPrefix(tk, "*") &&
					!a.visTypeReachable["*"+tk] && len(a.methodsByNamedRecv[tk]) > 0 {
					a.enqueueVisType("*" + tk)
					discoveredNewPkg = true
				}
			}
		}
		if !discoveredNewPkg {
			break
		}
		discoveredNewPkg = false
		a.drainWorklists()
		a.finalizeSortedSlotTargets()
		allMethodMeta = a.pf.caps.MethodMetadataObservable()
		canSynthesizePtr = a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
		if (a.allMTActivated && !a.openMTActivated) ||
			(len(a.liveMethodNames) > 0 && a.isClosedLiveMT() && !a.openLiveMTActivated && canSynthesizePtr) {
			for tk := range visible {
				if !a.visTypeReachable[tk] {
					a.enqueueVisType(tk)
					discoveredNewPkg = true
				}
				if canSynthesizePtr && !strings.HasPrefix(tk, "*") &&
					!a.visTypeReachable["*"+tk] && len(a.methodsByNamedRecv[tk]) > 0 {
					a.enqueueVisType("*" + tk)
					discoveredNewPkg = true
				}
			}
		}
		seedReachableBoxed()
	}

	openWorld = a.isOpenIfaceWorld() || a.anyMissingReach
	if len(visible) > 0 && !a.opts.PluginHostOpenWorld && !a.anyMissingReach {
		a.reachableVisibleTypes = visible
		a.reflectObtainableTypes = a.computeReflectObtainableTypes(canSynthesizePtr)
	}
	if openWorld {
		a.pf.closedTypeDomain = false
		a.pf.caps.NeedsTypeLinks = true
		a.pf.caps.UsesDirectTypeLinks = true
		a.pf.caps.UsesReflectTypeSynth = true
		a.pf.visibleTypes = nil
	} else if len(visible) > 0 {
		a.pf.visibleTypes = visible
	}
}

// computeReflectObtainableTypes computes the exact monotone closure of Go types
// obtainable as reflect.Type values from statically boxed roots without direct
// typelinks scanning. Unlike visibleTypes (which also retains unexported
// concrete method types for live interface RTTI), Go's reflect.Type.Method and
// MethodByName only expose exported methods on concrete types; unexported
// interface method types are only obtainable when the interface type itself is
// boxed (covered by typeChildren[I]).
func (a *analyzeState) computeReflectObtainableTypes(canSynthesizePtr bool) map[string]bool {
	vis := make(map[string]bool)
	var queue []string
	enqueue := func(tk string) {
		if tk == "" || tk == "invalid" || vis[tk] {
			return
		}
		vis[tk] = true
		queue = append(queue, tk)
	}
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		if s == nil || !a.pkgReachable[pkgPath] {
			continue
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym == "" || !a.funcReachable[fs.Sym] {
				continue
			}
			for _, tk := range fs.BoxedTypes {
				enqueue(tk)
			}
		}
		a.forEachReachableGlobalBoxedType(pkgPath, s, nil, enqueue)
	}
	for head := 0; head < len(queue); head++ {
		tk := queue[head]
		for _, ch := range a.typeChildren[tk] {
			enqueue(ch)
		}
		for _, edge := range a.methodEdgesByRecv[tk] {
			if edge.MethodKey == "" || strings.HasPrefix(edge.MethodKey, "iface:") || !isExportedMethodKey(edge.MethodKey) {
				continue
			}
			for _, mt := range edge.Types {
				enqueue(mt)
			}
		}
		if canSynthesizePtr && !strings.HasPrefix(tk, "*") {
			ptrKey := "*" + tk
			for _, edge := range a.methodEdgesByRecv[ptrKey] {
				if edge.MethodKey == "" || strings.HasPrefix(edge.MethodKey, "iface:") || !isExportedMethodKey(edge.MethodKey) {
					continue
				}
				enqueue(ptrKey)
				break
			}
		}
	}
	return vis
}

func (a *analyzeState) expandVisibleType(tk string, allMethodMeta, canSynthesizePtr bool, enqueue func(string), markMethodOwner func(string)) {
	for _, ch := range a.typeChildren[tk] {
		enqueue(ch)
	}
	for _, edge := range a.methodEdgesByRecv[tk] {
		if strings.HasPrefix(edge.MethodKey, "iface:") {
			continue
		}
		if a.isMethodEdgeObservable(edge.MethodKey, allMethodMeta) {
			if markMethodOwner != nil {
				markMethodOwner(tk)
			}
			for _, mt := range edge.Types {
				enqueue(mt)
			}
		}
	}
	if canSynthesizePtr && !strings.HasPrefix(tk, "*") {
		ptrKey := "*" + tk
		for _, edge := range a.methodEdgesByRecv[ptrKey] {
			if strings.HasPrefix(edge.MethodKey, "iface:") {
				continue
			}
			if a.isMethodEdgeObservable(edge.MethodKey, allMethodMeta) {
				if markMethodOwner != nil {
					markMethodOwner(ptrKey)
				}
				enqueue(ptrKey)
				break
			}
		}
	}
}
