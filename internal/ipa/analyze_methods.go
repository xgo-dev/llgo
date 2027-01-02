package ipa

import (
	"crypto/sha256"
	"encoding/binary"
	"go/token"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// parseMethodSym parses a Go/LLGo method symbol without allocating:
//   - "(*pkg.T).M" -> (recv="*pkg.T", name="M", isPtr=true, paren=true, ok=true)
//   - "(pkg.T).M"  -> (recv="pkg.T", name="M", isPtr=false, paren=true, ok=true)
//   - "pkg.T.M"    -> (recv="pkg.T", name="M", isPtr=false, paren=false, ok=true)
func parseMethodSym(sym string) (recv, name string, isPtr, paren, ok bool) {
	if sym == "" {
		return "", "", false, false, false
	}
	if sym[0] == '(' {
		end := strings.LastIndex(sym, ").")
		if end <= 1 || end+2 >= len(sym) {
			return "", "", false, false, false
		}
		name = sym[end+2:]
		if name == "" || strings.ContainsAny(name, "./()") {
			return "", "", false, false, false
		}
		recv = sym[1:end]
		return recv, name, strings.HasPrefix(recv, "*"), true, true
	}
	lastDot := strings.LastIndexByte(sym, '.')
	if lastDot <= 0 || lastDot+1 >= len(sym) {
		return "", "", false, false, false
	}
	name = sym[lastDot+1:]
	if strings.ContainsAny(name, "./()") {
		return "", "", false, false, false
	}
	return sym[:lastDot], name, false, false, true
}

// parseDefinedMethodSym parses a defined Go method symbol `(<recv>).<Method>`,
// excluding closures and synthetic thunks containing '$'.
func parseDefinedMethodSym(sym string) (recv, name string, ok bool) {
	recv, name, _, paren, ok := parseMethodSym(sym)
	if !ok || !paren || strings.ContainsRune(name, '$') {
		return "", "", false
	}
	return recv, name, true
}

func recvPkgPath(recv, fallback string) string {
	base := strings.TrimPrefix(recv, "*")
	if strings.HasPrefix(base, "struct{") || strings.HasPrefix(base, "interface{") {
		return fallback
	}
	if br := strings.IndexByte(base, '['); br >= 0 {
		base = base[:br]
	}
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		return base[:dot]
	}
	return fallback
}

// methodKeyForSym returns the canonical method-table key matching
// reflectdata.methodKey (`Name` for exported, `pkgPath.Name` for unexported)
// when sym is a defined Go method symbol `(<recv>).<Method>`.
func methodKeyForSym(sym, fallbackPkg string) (string, bool) {
	recv, mname, ok := parseDefinedMethodSym(sym)
	if !ok {
		return "", false
	}
	if token.IsExported(mname) {
		return mname, true
	}
	pkg := recvPkgPath(recv, fallbackPkg)
	if pkg == "" {
		return mname, true
	}
	return pkg + "." + mname, true
}

func bareSlotKeyOf(qualSlot string) string {
	if i := strings.LastIndexByte(qualSlot, '#'); i > 0 {
		return qualSlot[:i]
	}
	return qualSlot
}

func (a *analyzeState) indexPkgMethodKeys(pkgPath string, s *goir.RawSummary) {
	var byKey map[string][]string
	for i := range s.Funcs {
		fs := &s.Funcs[i]
		if fs.IsDecl || fs.NoInterface || fs.Sym == "" {
			continue
		}
		mk, ok := methodKeyForSym(fs.Sym, pkgPath)
		if !ok {
			continue
		}
		if byKey == nil {
			byKey = make(map[string][]string)
		}
		byKey[mk] = append(byKey[mk], fs.Sym)
		if fs.MethodSlotKey != "" && fs.MethodSlotKey != mk {
			byKey[fs.MethodSlotKey] = append(byKey[fs.MethodSlotKey], fs.Sym)
		}
	}
	if len(byKey) > 0 {
		a.pkgMethodsByKey[pkgPath] = byKey
	}

	for qualSlot, reqSlots := range s.IfaceMethodSets {
		if qualSlot == "" || len(reqSlots) <= 1 {
			continue
		}
		if _, exists := a.ifaceMethodSets[qualSlot]; exists {
			continue
		}
		cp := slices.Clone(reqSlots)
		slices.Sort(cp)
		cp = slices.Compact(cp)
		a.ifaceMethodSets[qualSlot] = cp
		if !strings.HasPrefix(qualSlot, "#") {
			for _, req := range cp {
				a.qualSlotsByBare[req] = append(a.qualSlotsByBare[req], qualSlot)
			}
		}
	}
}

func (a *analyzeState) markSlotCalled(slot string) {
	if slot == "" || a.slotCalled[slot] {
		return
	}
	a.slotCalled[slot] = true
	a.slotQueue = append(a.slotQueue, slot)
	if !isExportedMethodKey(slot) {
		bare := bareSlotKeyOf(slot)
		if idx := strings.IndexByte(bare, '('); idx > 0 {
			a.markVisUnexpMethodKey(bare[:idx])
		} else {
			a.markVisUnexpMethodKey(bare)
		}
	}
}

func (a *analyzeState) isVisReceiverForMethod(mSym string) bool {
	nk, named := methodRecvNamedKey(mSym)
	if !named {
		return true
	}
	_, _, isPtr, _, ok := parseMethodSym(mSym)
	if ok && isPtr {
		return a.visTypeReachable["*"+nk] ||
			(a.visTypeReachable[nk] && (a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks))
	}
	return a.visTypeReachable[nk] || a.visTypeReachable["*"+nk]
}

func (a *analyzeState) isMethodMatchedByLiveNames(mSym, pkgPath string, fs *goir.FuncSummary) bool {
	if len(a.liveMethodNames) == 0 {
		return false
	}
	if mk, ok := methodKeyForSym(mSym, pkgPath); ok && a.liveMethodNames[mk] {
		return true
	}
	if fs != nil && fs.MethodSlotKey != "" && a.liveMethodNames[fs.MethodSlotKey] {
		return true
	}
	return false
}

func (a *analyzeState) addLiveMethodName(mk string) {
	if mk == "" || a.liveMethodNames[mk] {
		return
	}
	a.liveMethodNames[mk] = true
	if !isExportedMethodKey(mk) {
		if idx := strings.IndexByte(mk, '('); idx > 0 {
			a.markVisUnexpMethodKey(mk[:idx])
		} else {
			a.markVisUnexpMethodKey(mk)
		}
	}
	if a.allMTActivated {
		return
	}
	// A concrete type from an otherwise unreached dependency package may be
	// boxed into a live interface in a reachable package (e.g. interface/embed1
	// boxing p.T into main.PI). Retain matching boxed concrete methods so
	// itab/thunk references always link against a defined symbol.
	for sym := range a.liveBoxedByMethodKey[mk] {
		a.markSymReachable(sym)
	}
	if a.isClosedLiveMT() && !a.openLiveMTActivated {
		a.ensureClosedVisTypeTracking()
		a.replayDeferredLiveMethodKey(mk)
		if bare := bareMethodKey(mk); bare != "" && bare != mk {
			a.replayDeferredNoSlotMethodKey(bare)
		}
		for _, pkgPath := range a.sortedPkgPaths {
			if !a.pkgReachable[pkgPath] {
				continue
			}
			for _, sym := range a.pkgMethodsByKey[pkgPath][mk] {
				if a.isVisReceiverForMethod(sym) {
					a.markFuncReachable(sym)
				}
			}
		}
		return
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		if syms := a.pkgMethodsByKey[pkgPath][mk]; len(syms) > 0 {
			for _, sym := range syms {
				a.markFuncReachable(sym)
			}
		}
	}
}

func (a *analyzeState) markPkgLiveMethodNames(pkgPath string) {
	if a.allMTActivated || len(a.liveMethodNames) == 0 {
		return
	}
	byKey := a.pkgMethodsByKey[pkgPath]
	if len(byKey) == 0 {
		return
	}
	closed := a.isClosedLiveMT() && !a.openLiveMTActivated
	if len(byKey) <= len(a.liveMethodNames) {
		for mk, syms := range byKey {
			if a.liveMethodNames[mk] {
				for _, sym := range syms {
					if !closed || a.isVisReceiverForMethod(sym) {
						a.markFuncReachable(sym)
					}
				}
			}
		}
		return
	}
	for mk := range a.liveMethodNames {
		for _, sym := range byKey[mk] {
			if !closed || a.isVisReceiverForMethod(sym) {
				a.markFuncReachable(sym)
			}
		}
	}
}

func (a *analyzeState) indexLiveBoxedMethodKey(key, concreteMethod string) {
	if key == "" || concreteMethod == "" {
		return
	}
	set := a.liveBoxedByMethodKey[key]
	if set == nil {
		set = make(map[string]struct{})
		a.liveBoxedByMethodKey[key] = set
	}
	set[concreteMethod] = struct{}{}
}

type recvSlotTarget struct {
	method       string
	embeddedSlot string
	delegated    bool
}

// isDelegatedPromotedImpl reports whether bi records an embedded concrete
// method whose receiver differs from bi.Receiver (e.g. a foreign unexported
// promoted method whose forwarding thunk is synthesized lazily during
// reflectdata lowering). IPA keeps bi.ConcreteMethod reachable for linking
// while suppressing direct devirtualization to bi.ConcreteMethod.
func isDelegatedPromotedImpl(bi goir.IfaceImpl) bool {
	if bi.Receiver == "" || bi.ConcreteMethod == "" {
		return false
	}
	methRecv, _, _, _, ok := parseMethodSym(bi.ConcreteMethod)
	if !ok || methRecv == "" {
		return false
	}
	return methRecv != bi.Receiver && "*"+methRecv != bi.Receiver
}

func (a *analyzeState) addBoxedSlotTarget(slotKey, concreteMethod string, delegated bool) {
	if delegated {
		a.slotNoDevirt[slotKey] = true
	}
	mset := a.liveBoxedBySlot[slotKey]
	if mset == nil {
		mset = make(map[string]struct{})
		a.liveBoxedBySlot[slotKey] = mset
	}
	if _, exists := mset[concreteMethod]; !exists {
		mset[concreteMethod] = struct{}{}
		a.indexLiveBoxedMethodKey(slotKey, concreteMethod)
		var fallbackPkg string
		if rec, ok := a.funcBySym[concreteMethod]; ok {
			fallbackPkg = rec.pkgPath
		}
		mk, hasMK := methodKeyForSym(concreteMethod, fallbackPkg)
		if hasMK {
			a.indexLiveBoxedMethodKey(mk, concreteMethod)
		}
		if a.slotCalled[slotKey] || a.allMTActivated ||
			a.liveMethodNames[slotKey] || (hasMK && a.liveMethodNames[mk]) {
			a.markSymReachable(concreteMethod)
		} else if a.methodMetaActivated {
			if rec, ok := a.funcBySym[concreteMethod]; ok {
				a.markPkgReachable(rec.pkgPath)
			}
		}
	}
}

func (a *analyzeState) addBoxedSlotDelegation(dstSlot, embSlot string) {
	if dstSlot == "" || embSlot == "" {
		return
	}
	a.slotNoDevirt[dstSlot] = true
	a.slotHasEmbeddedDeleg[dstSlot] = true
	if embSlot == dstSlot {
		return
	}
	dset := a.slotDelegations[dstSlot]
	if dset == nil {
		dset = make(map[string]struct{})
		a.slotDelegations[dstSlot] = dset
	}
	if _, exists := dset[embSlot]; !exists {
		dset[embSlot] = struct{}{}
		if a.slotCalled[dstSlot] {
			a.markSlotCalled(embSlot)
		}
	}
}

func (a *analyzeState) recordFuncBoxedImpls(pkgPath string, s *goir.RawSummary, fs *goir.FuncSummary) {
	if s == nil || fs == nil {
		return
	}
	var visited []bool
	if len(fs.BoxedTypeRoots) > 0 && len(s.BoxedTypeNodes) > 0 {
		if a.boxedNodesVisited == nil {
			a.boxedNodesVisited = make(map[string][]bool, len(a.pkgByPath))
		}
		visited = a.boxedNodesVisited[pkgPath]
		if len(visited) < len(s.BoxedTypeNodes) {
			visited = make([]bool, len(s.BoxedTypeNodes))
			a.boxedNodesVisited[pkgPath] = visited
		}
	}
	s.ForEachFuncBoxedImpl(fs, visited, a.recordBoxedImpl)
}

func (a *analyzeState) recordBoxedImpl(bi goir.IfaceImpl) {
	if bi.SlotKey == "" || (bi.ConcreteMethod == "" && bi.EmbeddedSlot == "") {
		return
	}
	var target recvSlotTarget
	if bi.ConcreteMethod != "" {
		delegated := isDelegatedPromotedImpl(bi)
		a.addBoxedSlotTarget(bi.SlotKey, bi.ConcreteMethod, delegated)
		target = recvSlotTarget{method: bi.ConcreteMethod, delegated: delegated}
	} else {
		a.addBoxedSlotDelegation(bi.SlotKey, bi.EmbeddedSlot)
		target = recvSlotTarget{embeddedSlot: bi.EmbeddedSlot, delegated: true}
	}

	recv := bi.Receiver
	if recv == "" && bi.ConcreteMethod != "" {
		recv, _, _, _, _ = parseMethodSym(bi.ConcreteMethod)
	}
	if recv == "" {
		return
	}
	rmap := a.liveRecvSlots[recv]
	if rmap == nil {
		rmap = make(map[string]recvSlotTarget)
		a.liveRecvSlots[recv] = rmap
	}
	if _, dup := rmap[bi.SlotKey]; dup {
		return
	}
	rmap[bi.SlotKey] = target

	if len(a.qualSlotsByBare) == 0 {
		return
	}

	for _, qualSlot := range a.qualSlotsByBare[bi.SlotKey] {
		reqSlots := a.ifaceMethodSets[qualSlot]
		if len(rmap) < len(reqSlots) {
			continue
		}
		allMatch := true
		for _, req := range reqSlots {
			if _, ok := rmap[req]; !ok {
				allMatch = false
				break
			}
		}
		if !allMatch {
			continue
		}
		bare := bareSlotKeyOf(qualSlot)
		if t := rmap[bare]; t.method != "" {
			a.addBoxedSlotTarget(qualSlot, t.method, t.delegated)
		} else if t.embeddedSlot != "" {
			a.addBoxedSlotDelegation(qualSlot, t.embeddedSlot)
		}
	}
}

func computeLiveMethodNamesHash(names []string) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-ipa-live-methods-v1\x00"))
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(len(names)))
	h.Write(n[:])
	for _, s := range names {
		binary.LittleEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func isMethodFuncSym(sym string) bool {
	_, _, ok := parseDefinedMethodSym(sym)
	return ok
}

func (a *analyzeState) markPkgMethodsReachable(pkgPath string) {
	s := a.pkgByPath[pkgPath]
	if s == nil {
		return
	}
	isDemandRT := pkgPath == "runtime" && !a.retainAllRuntime()
	for i := range s.Funcs {
		fs := &s.Funcs[i]
		if !fs.IsDecl && !fs.NoInterface && isMethodFuncSym(fs.Sym) {
			if isDemandRT && !isRuntimeReflectMethod(fs.Sym) {
				continue
			}
			a.markFuncReachable(fs.Sym)
		}
	}
}

func isReflectMethodValProducer(sym string) bool {
	switch sym {
	case "(reflect.Value).Method", "(*reflect.Value).Method",
		"(reflect.Value).MethodByName", "(*reflect.Value).MethodByName",
		"(reflect.Value).Methods", "(*reflect.Value).Methods":
		return true
	}
	return false
}

func (a *analyzeState) wakeDeferredMakeMethodVal() {
	if a.deferredMakeMethodVal {
		a.deferredMakeMethodVal = false
		a.markSymReachable("reflect.makeMethodValue")
	}
}

func (a *analyzeState) shouldDeferMakeMethodVal(pkgPath, callerSym, callee string) bool {
	if callee != "reflect.makeMethodValue" {
		return false
	}
	if pkgPath != "reflect" && !strings.HasPrefix(callerSym, "reflect.") {
		return false
	}
	if a.hasMethodValProd || a.opts.PluginHostOpenWorld || a.anyMissingReach ||
		a.pkgSeedAll["reflect"] || a.effectiveSharedStd["reflect"] {
		return false
	}
	a.deferredMakeMethodVal = true
	return true
}

func (a *analyzeState) finalizeSortedSlotTargets() {
	a.sortedSlotTargets = make(map[string][]string, len(a.liveBoxedBySlot))
	for sl, mset := range a.liveBoxedBySlot {
		tgts := make([]string, 0, len(mset))
		for m := range mset {
			tgts = append(tgts, m)
		}
		slices.Sort(tgts)
		a.sortedSlotTargets[sl] = tgts
	}
}

// activateMethodMetadata records Level 1 method-metadata observability:
// owning packages of boxed concrete types are marked pkgReachable so their
// authoritative LinkOnceODR RTTI descriptors (with accurate UncommonType
// Mcount/Xcount) are emitted and linked before dependents, WITHOUT marking
// uncalled method bodies funcReachable.
func (a *analyzeState) activateMethodMetadata() {
	if a.methodMetaActivated {
		return
	}
	a.methodMetaActivated = true
	for _, methods := range a.liveBoxedBySlot {
		for m := range methods {
			if rec, ok := a.funcBySym[m]; ok {
				a.markPkgReachable(rec.pkgPath)
			}
		}
	}
	if !a.allMTActivated && len(a.visConcreteLiveEdges) > 0 {
		canSynth := a.pf.caps.UsesReflectTypeSynth || a.pf.caps.NeedsTypeLinks
		for mk, edges := range a.visConcreteLiveEdges {
			if !isExportedMethodKey(mk) {
				continue
			}
			for _, de := range edges {
				if de.ownerPkg != "" {
					a.markPkgReachable(de.ownerPkg)
				}
				if canSynth {
					for _, mt := range de.types {
						a.enqueueVisType(mt)
					}
				}
			}
			if canSynth {
				delete(a.visConcreteLiveEdges, mk)
			}
		}
	}
}

// LiveDefinedFuncsForPkg computes the shared intra-package live defined
// function set for Stage 5 (coro) and Stage 6 (lower) from Level 2 callable
// IPA reachability plus stage-local additions (newly synthesized functions
// absent from Stage 2 IPA, extraLive relocation targets, exported/Wasm entry
// points, init functions, and all defined methods under NeedsAllMethodTables).
// Metadata-only uncalled methods (Level 1 only) are NOT retained. Returns nil
// when conservative full-package lowering is required.
func (p *ProgramFacts) LiveDefinedFuncsForPkg(pkg *goir.Package, extraLive map[string]bool) map[string]bool {
	if pkg == nil || p == nil || p.caps.PluginHostOpenWorld {
		return nil
	}
	pkgPath := pkg.PkgPath()
	if pkgPath == "" || pkg.Policy().SeedAllFuncsInReach() || p.IsSharedStdPkg(pkgPath) {
		return nil
	}
	pf, ok := p.PkgFacts(pkgPath)
	if !ok || !pf.Reachable {
		return nil
	}
	needsAllMT := p.NeedsAllMethodTablesForPkg(pkgPath)
	openAllMT := needsAllMT && (!p.closedTypeDomain || p.caps.UsesDirectTypeLinks || p.caps.PluginHostOpenWorld)
	defined := make(map[string]goir.Func, pkg.NumFuncs())
	live := make(map[string]bool, pkg.NumFuncs())
	var queue []string
	enqueue := func(sym string) {
		if live[sym] {
			return
		}
		live[sym] = true
		queue = append(queue, sym)
	}
	for fi := range pkg.NumFuncs() {
		fn := pkg.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		sym := fn.Sym()
		defined[sym] = fn
		keepMT := openAllMT && !fn.IsNoInterface() && isMethodFuncSym(sym) &&
			(pkgPath != "runtime" || isRuntimeReflectMethod(sym))
		if !p.HasFunc(sym) || p.Func(sym).Reachable() ||
			extraLive[sym] ||
			fn.IsExported() || fn.WasmExportName() != "" ||
			fn.IsWeak() ||
			(pf.ReachableInit && isInitFuncSym(pkgPath, sym)) ||
			sym == "main.main" ||
			keepMT {
			enqueue(sym)
		}
	}
	if len(live) == len(defined) {
		return nil
	}
	for head := 0; head < len(queue); head++ {
		fn := defined[queue[head]]
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				switch v.Op() {
				case goir.OpCall, goir.OpFuncAddr, goir.OpMakeClosure, goir.OpGoSpawn, goir.OpDeferPush:
					if sym := v.SymName(); sym != "" {
						if v.Op() == goir.OpCall && (p.IsPrunedInitHelperCall(pkgPath, sym) ||
							((pkgPath == "reflect" || strings.HasPrefix(fn.Sym(), "reflect.")) && sym == "reflect.makeMethodValue" &&
								p.HasFunc(sym) && !p.Func(sym).Reachable())) {
							continue
						}
						if _, isDef := defined[sym]; isDef {
							enqueue(sym)
						}
					}
				}
			}
		}
	}
	return live
}
