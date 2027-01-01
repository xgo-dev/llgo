package ipa

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

// ComputeSliceHash deterministically hashes ALL closed-world assumptions in p
// consumed when compiling pkg's Stage 4-7 artifacts. Two builds (such as a.test
// and b.test sharing package p) may reuse p's .o/.bc if and only if their
// ComputeSliceHash values match.
func (p *ProgramFacts) ComputeSliceHash(pkg *goir.RawSummary, buildConfigSalt [32]byte) [32]byte {
	p.ensureDetails()
	h := sha256.New()
	h.Write(buildConfigSalt[:])
	writeStr := func(s string) {
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	writeBool := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	writeU64 := func(v uint64) {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], v)
		h.Write(b[:])
	}
	writeEscape := func(es EscapeSummary) {
		writeBool(es.known)
		var buf [44]byte
		binary.LittleEndian.PutUint64(buf[0:8], es.noEscapeParamMask)
		binary.LittleEndian.PutUint64(buf[8:16], es.readOnlyParamMask)
		binary.LittleEndian.PutUint64(buf[16:24], es.retAliasParamMask)
		binary.LittleEndian.PutUint64(buf[24:32], es.envFieldNoEscapeMask)
		binary.LittleEndian.PutUint64(buf[32:40], es.contentEscapeParamMask)
		end := len(es.retSlotParamMasks)
		for end > 0 && es.retSlotParamMasks[end-1] == 0 {
			end--
		}
		binary.LittleEndian.PutUint32(buf[40:44], uint32(end))
		h.Write(buf[:])
		var slotBuf [8]byte
		for i := range end {
			binary.LittleEndian.PutUint64(slotBuf[:], es.retSlotParamMasks[i])
			h.Write(slotBuf[:])
		}
	}
	writeFuncFacts := func(sym string, ff FuncFacts) {
		writeStr(sym)
		writeBool(ff.reachable)
		writeBool(ff.maySuspend)
		writeBool(ff.maySafepoint)
		writeBool(ff.mayPanic)
		writeBool(ff.mayRecover)
		writeBool(ff.noNormalSafepoint)
		writeBool(ff.baseMaySuspend)
		writeBool(ff.pkgInternal)
		writeU64(ff.paramSuspendMask)
		writeEscape(ff.escape)
	}

	writeStr(pkg.PkgPath)
	writeBool(p.hasCCallback)
	writeBool(p.hasPanicOnFault)
	writeBool(p.loopPreemptActive)
	if p.UsesDynamicIfaceMethodForPkg(pkg.PkgPath) {
		writeStr("llgo-dyn-iface-method-v1")
	}
	if pkg.PkgPath == "runtime" {
		writeBool(p.usesMemProfile)
	}
	facts, present := p.packages[pkg.PkgPath]
	writeBool(present)
	writeBool(facts.Reachable)
	writeBool(facts.ReachableInit)
	writeBool(facts.InitPure)
	writeBool(facts.KeepAllSafeStd)
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(len(facts.PrunedInitStmts)))
	h.Write(n[:])
	for _, stmt := range facts.PrunedInitStmts {
		binary.LittleEndian.PutUint32(n[:], stmt)
		h.Write(n[:])
	}
	binary.LittleEndian.PutUint32(n[:], uint32(len(facts.InitCalls)))
	h.Write(n[:])
	for _, sym := range facts.InitCalls {
		writeStr(sym)
	}
	needsAllMT := p.NeedsAllMethodTablesForPkg(pkg.PkgPath)
	writeBool(needsAllMT)
	if !needsAllMT {
		writeBool(p.MethodMetadataObservableForPkg(pkg.PkgPath))
		h.Write(p.liveMethodNamesHash[:])
	}
	sharedStd := facts.KeepAllSafeStd
	if !sharedStd {
		writeBool(p.usesNumCgoCall)
	}
	hasTypelinks := pkg.HasTypelinks || len(pkg.TypeChildren) > 0 || len(pkg.StructTypes) > 0 || len(pkg.TypelinkLeafTypes) > 0
	needsTypeLinks := p.NeedsTypeLinksForPkg(pkg.PkgPath)
	openWorldTypelinks := sharedStd || p.caps.PluginHostOpenWorld || p.caps.UsesDirectTypeLinks || !p.closedTypeDomain
	writeBool(hasTypelinks)
	if hasTypelinks {
		writeBool(needsTypeLinks)
		if needsTypeLinks {
			writeBool(openWorldTypelinks)
		}
	}

	ownSyms := make([]string, 0, len(pkg.Funcs))
	calleeSet := make(map[string]struct{})
	slotSet := make(map[string]struct{})
	indirectSigSet := make(map[string]struct{})
	typeAssertSet := make(map[string]struct{})
	expandedInline := make(map[string]bool)

	var calleeQueue []string
	var slotQueue []string
	addCallee := func(sym string) {
		if sym == "" {
			return
		}
		if _, exists := calleeSet[sym]; !exists {
			calleeSet[sym] = struct{}{}
			calleeQueue = append(calleeQueue, sym)
		}
	}
	addSlot := func(sl string) {
		if sl == "" || sharedStd {
			// Shared stdlib packages intentionally do not consume entry-specific
			// IfaceSlotFacts or FactoryMethod edges (see IfaceSlotForPkg /
			// FactoryMethodForPkg), so slotSet remains empty for them.
			return
		}
		if _, exists := slotSet[sl]; !exists {
			slotSet[sl] = struct{}{}
			slotQueue = append(slotQueue, sl)
		}
	}
	addIndirectSig := func(sk string) {
		if sk == "" || sharedStd {
			return
		}
		indirectSigSet[sk] = struct{}{}
	}
	addTypeAssert := func(tk string) {
		if tk == "" || sharedStd {
			return
		}
		typeAssertSet[tk] = struct{}{}
	}

	addSummaryDeps := func(fs *goir.FuncSummary) {
		for _, c := range fs.DirectCalls {
			addCallee(c)
		}
		for _, sl := range fs.IfaceCallSlots {
			addSlot(sl)
		}
		for _, pic := range fs.ParamIfaceCalls {
			addSlot(pic.SlotKey)
		}
		for _, sk := range fs.IndirectCallSigs {
			addIndirectSig(sk)
		}
		for _, ps := range fs.ParamCallSigs {
			addIndirectSig(ps.SigKey)
		}
		for _, sv := range fs.ScopedFuncValSigs {
			addCallee(sv.TargetSym)
			addIndirectSig(sv.SigKey)
		}
		for _, e := range fs.ParamCallEdges {
			addCallee(e.Callee)
			for _, sa := range e.StaticArgs {
				addCallee(sa.TargetSym)
			}
		}
		addCallee(fs.FactoryClosureSym)
		addCallee(fs.FactoryOwnerSym)
		for _, fc := range fs.FactoryClosureCalls {
			addCallee(fc.FactoryEdge.Callee)
			for _, sa := range fc.FactoryEdge.StaticArgs {
				addCallee(sa.TargetSym)
			}
			addIndirectSig(fc.CallArgs.Callee)
			for _, sa := range fc.CallArgs.StaticArgs {
				addCallee(sa.TargetSym)
			}
		}
		for _, gc := range fs.GlobalFuncCalls {
			addIndirectSig(gc.SigKey)
			for _, sa := range gc.CallArgs.StaticArgs {
				addCallee(sa.TargetSym)
			}
		}
		for _, gi := range fs.GlobalIfaceCalls {
			addSlot(gi.SlotKey)
		}
		for _, c := range fs.LoopExitDirectCalls {
			addCallee(c)
		}
		for _, tk := range fs.TypeAssertTypes {
			addTypeAssert(tk)
		}
	}

	for i := range pkg.Funcs {
		fs := &pkg.Funcs[i]
		ownSyms = append(ownSyms, fs.Sym)
		addSummaryDeps(fs)
	}
	var pkgBoxedBySlot map[string][]string
	if !sharedStd && len(pkg.BoxedImpls) > 0 {
		pkgBoxedBySlot = make(map[string][]string)
		for _, bi := range pkg.BoxedImpls {
			if bi.SlotKey != "" && bi.ConcreteMethod != "" {
				pkgBoxedBySlot[bi.SlotKey] = append(pkgBoxedBySlot[bi.SlotKey], bi.ConcreteMethod)
			}
			if bi.EmbeddedSlot != "" {
				addSlot(bi.EmbeddedSlot)
			}
		}
	}

	// Transitively close over cross-package inline candidates, devirtualized
	// targets (e.g. p.Run -> inlined q.Wrap -> r.Step), and factory edges using
	// adaptive smaller-side intersection against the pre-indexed adjacency maps:
	//   - Callee side scans min(deg(c), |S|);
	//   - Slot side scans min(deg(s), |C|).
	// Total factory-edge inspection work is bounded by:
	//   O(sum_{c in C} min(deg(c), |S|) + sum_{s in S} min(deg(s), |C|))
	// avoiding both the |C| x |S| Cartesian product on sparse graphs AND full global
	// fan-in scans when a single popular slot has many unrelated factories.
	var byCall map[string][]factorySlotEdge
	var bySlot map[string][]factoryCallEdge
	if !sharedStd {
		byCall, bySlot = p.ensureFactoryIndex()
	}
	for len(calleeQueue) > 0 || len(slotQueue) > 0 {
		for len(calleeQueue) > 0 {
			c := calleeQueue[0]
			calleeQueue = calleeQueue[1:]
			if !expandedInline[c] {
				if inl, ok := p.inlineSummaries[c]; ok && inl.InlineCandidate {
					expandedInline[c] = true
					addSummaryDeps(&inl)
				}
			}
			if edges := byCall[c]; len(edges) > 0 && len(slotSet) > 0 {
				if len(edges) <= len(slotSet) {
					for _, edge := range edges {
						if _, ok := slotSet[edge.slot]; ok {
							addCallee(edge.target)
						}
					}
				} else {
					for sl := range slotSet {
						if tgt, ok := p.factoryMethods[FactoryKey{CallSym: c, SlotKey: sl}]; ok {
							addCallee(tgt)
						}
					}
				}
			}
		}
		for len(slotQueue) > 0 {
			sl := slotQueue[0]
			slotQueue = slotQueue[1:]
			sf := p.IfaceSlot(sl)
			if sf.monoTarget != "" {
				addCallee(sf.monoTarget)
			}
			if sf.hasBi {
				addCallee(sf.biTargets[0])
				addCallee(sf.biTargets[1])
			}
			bareSlot := sl
			if hashIdx := strings.IndexByte(bareSlot, '#'); hashIdx >= 0 {
				bareSlot = bareSlot[:hashIdx]
			}
			for _, m := range pkgBoxedBySlot[bareSlot] {
				addCallee(m)
			}
			if edges := bySlot[sl]; len(edges) > 0 && len(calleeSet) > 0 {
				if len(edges) <= len(calleeSet) {
					for _, edge := range edges {
						if _, ok := calleeSet[edge.call]; ok {
							addCallee(edge.target)
						}
					}
				} else {
					for c := range calleeSet {
						if tgt, ok := p.factoryMethods[FactoryKey{CallSym: c, SlotKey: sl}]; ok {
							addCallee(tgt)
						}
					}
				}
			}
		}
	}

	slices.Sort(ownSyms)
	for _, sym := range ownSyms {
		writeFuncFacts(sym, p.Func(sym))
	}

	callees := make([]string, 0, len(calleeSet))
	for c := range calleeSet {
		callees = append(callees, c)
	}
	slices.Sort(callees)
	for _, c := range callees {
		writeFuncFacts(c, p.Func(c))
		if inl, ok := p.inlineSummaries[c]; ok && inl.InlineCandidate {
			writeBool(true)
			h.Write(inl.InlineBodyHash[:])
		} else {
			writeBool(false)
		}
	}
	p.writeParametricSliceHash(h, sharedStd, callees)

	slots := make([]string, 0, len(slotSet))
	for sl := range slotSet {
		slots = append(slots, sl)
	}
	slices.Sort(slots)
	for _, sl := range slots {
		writeStr(sl)
		sf := p.IfaceSlot(sl)
		writeStr(sf.monoTarget)
		if sf.monoTarget != "" {
			writeFuncFacts(sf.monoTarget, p.Func(sf.monoTarget))
		}
		writeBool(sf.hasBi)
		if sf.hasBi {
			writeStr(sf.biTargets[0])
			writeFuncFacts(sf.biTargets[0], p.Func(sf.biTargets[0]))
			writeStr(sf.biTargets[1])
			writeFuncFacts(sf.biTargets[1], p.Func(sf.biTargets[1]))
		}
		writeBool(sf.noSuspend)
		writeBool(sf.noSafepoint)
		writeBool(sf.noPanic)
		writeBool(sf.noRecover)
		writeEscape(sf.escape)
		// Both branches iterate matching factory edges in identical ascending CallSym
		// order (bySlot[sl] is pre-sorted by call; callees is already sorted), while
		// scanning only min(deg(sl), |C|) entries.
		if edges := bySlot[sl]; len(edges) > 0 && len(callees) > 0 {
			if len(edges) <= len(callees) {
				for _, edge := range edges {
					if _, ok := calleeSet[edge.call]; ok {
						writeStr(edge.call)
						writeStr(edge.target)
						writeFuncFacts(edge.target, p.Func(edge.target))
					}
				}
			} else {
				for _, c := range callees {
					if tgt, ok := p.factoryMethods[FactoryKey{CallSym: c, SlotKey: sl}]; ok {
						writeStr(c)
						writeStr(tgt)
						writeFuncFacts(tgt, p.Func(tgt))
					}
				}
			}
		}
	}

	writeU64(uint64(len(indirectSigSet)))
	if len(indirectSigSet) > 0 {
		sigs := make([]string, 0, len(indirectSigSet))
		for sk := range indirectSigSet {
			sigs = append(sigs, sk)
		}
		slices.Sort(sigs)
		for _, sk := range sigs {
			writeStr(sk)
			writeBool(p.FuncSigMaySuspendForPkg(pkg.PkgPath, sk))
			writeBool(p.FuncSigMayPanicForPkg(pkg.PkgPath, sk))
		}
	}

	writeU64(uint64(len(typeAssertSet)))
	if len(typeAssertSet) > 0 {
		tks := make([]string, 0, len(typeAssertSet))
		for tk := range typeAssertSet {
			tks = append(tks, tk)
		}
		slices.Sort(tks)
		for _, tk := range tks {
			writeStr(tk)
			writeBool(p.CanRejectInterfaceTypeForPkg(pkg.PkgPath, tk))
		}
	}

	var sts []string
	if !sharedStd && len(pkg.StructTypes) > 0 {
		sts = slices.Clone(pkg.StructTypes)
		slices.Sort(sts)
		sts = slices.Compact(sts)
	}
	writeU64(uint64(len(sts)))
	for _, sk := range sts {
		writeStr(sk)
		writeBool(p.CanDropStructFieldsForPkg(pkg.PkgPath, sk))
	}

	var tlKeys []string
	if hasTypelinks && !openWorldTypelinks {
		tlSet := make(map[string]struct{}, len(goir.BasicTypeKeys)+1+len(pkg.TypelinkLeafTypes)+len(pkg.StructTypes)+len(pkg.TypeChildren))
		for _, bk := range goir.BasicTypeKeys {
			tlSet[bk] = struct{}{}
		}
		tlSet["interface{}"] = struct{}{}
		for _, lk := range pkg.TypelinkLeafTypes {
			tlSet[lk] = struct{}{}
		}
		for _, sk := range pkg.StructTypes {
			tlSet[sk] = struct{}{}
		}
		for parent, children := range pkg.TypeChildren {
			tlSet[parent] = struct{}{}
			for _, ch := range children {
				tlSet[ch] = struct{}{}
			}
		}
		tlKeys = make([]string, 0, len(tlSet))
		for tk := range tlSet {
			tlKeys = append(tlKeys, tk)
		}
		slices.Sort(tlKeys)
	}
	writeU64(uint64(len(tlKeys)))
	for _, tk := range tlKeys {
		writeStr(tk)
		writeBool(p.IsReflectVisibleTypeForPkg(pkg.PkgPath, tk))
	}

	var boxedUnexpSyms []string
	if !sharedStd && !openWorldTypelinks && len(pkg.BoxedImpls) > 0 {
		seenBoxedUnexp := make(map[string]struct{})
		for _, bi := range pkg.BoxedImpls {
			sym := bi.ConcreteMethod
			if sym == "" {
				continue
			}
			recv, mname, ok := parseDefinedMethodSym(sym)
			if !ok || isExportedMethodKey(mname) {
				continue
			}
			if mPkg := recvPkgPath(recv, pkg.PkgPath); mPkg == "" || mPkg == pkg.PkgPath {
				continue
			}
			if _, dup := seenBoxedUnexp[sym]; !dup {
				seenBoxedUnexp[sym] = struct{}{}
				boxedUnexpSyms = append(boxedUnexpSyms, sym)
			}
		}
		slices.Sort(boxedUnexpSyms)
	}
	writeU64(uint64(len(boxedUnexpSyms)))
	for _, sym := range boxedUnexpSyms {
		writeStr(sym)
		writeBool(!p.HasFunc(sym) || p.Func(sym).Reachable())
	}

	var out [32]byte
	h.Sum(out[:0])
	return out
}

// propagateDirectCalls propagates MaySuspend and MaySafepoint transitively
// backward along DirectCalls in O(V + E) time using a reverse-edge worklist,
// independent of summary or function order. Any direct call to an unknown
// symbol missing from p.funcs conservatively marks its caller as
// (MaySuspend=true, MaySafepoint=true) so unresolved external callees can
// never silently produce false negatives. Shared by both
// NewFactsFromSummariesWithOptions and whole-program RTA solvers.
func (p *ProgramFacts) propagateDirectCalls(summaries []*goir.RawSummary) bool {
	callersOf := make(map[string][]string, len(p.funcs))
	leafLocal := make(map[string]bool, len(p.funcs))
	queue := make([]string, 0, len(p.funcs))
	inQueue := make(map[string]bool, len(p.funcs))
	enqueue := func(sym string) {
		if !inQueue[sym] {
			inQueue[sym] = true
			queue = append(queue, sym)
		}
	}

	anyChanged := false
	for _, s := range summaries {
		if s == nil {
			continue
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.IsDecl {
				continue
			}
			leafLocal[fs.Sym] = fs.IsLocallyPureLeaf()
			for _, callee := range fs.DirectCalls {
				if callee == "" {
					continue
				}
				cf, known := p.funcs[callee]
				if !known {
					cf = p.Func(callee)
					ff := p.funcs[fs.Sym]
					origSusp, origSP, origPan, origRec := ff.maySuspend, ff.maySafepoint, ff.mayPanic, ff.mayRecover
					ff.maySuspend = ff.maySuspend || cf.maySuspend
					ff.maySafepoint = ff.maySafepoint || cf.maySafepoint || cf.maySuspend
					ff.mayPanic = ff.mayPanic || cf.mayPanic
					ff.mayRecover = ff.mayRecover || cf.mayRecover
					if ff.maySuspend != origSusp || ff.maySafepoint != origSP || ff.mayPanic != origPan || ff.mayRecover != origRec || ff.noNormalSafepoint {
						ff.noNormalSafepoint = !ff.maySafepoint && leafLocal[fs.Sym]
						p.funcs[fs.Sym] = ff
						anyChanged = true
					}
					continue
				}
				callersOf[callee] = append(callersOf[callee], fs.Sym)
				if cf.maySuspend || cf.maySafepoint || cf.mayPanic || cf.mayRecover {
					enqueue(callee)
				}
			}
			if ff := p.funcs[fs.Sym]; ff.maySuspend || ff.maySafepoint || ff.mayPanic || ff.mayRecover {
				enqueue(fs.Sym)
			}
		}
	}

	// Each function has three monotone boolean facts (maySuspend, maySafepoint,
	// mayPanic) that only transition false -> true, so each node is dequeued at
	// most 3 times and total edge visits are bounded by 3 * E.
	for head := 0; head < len(queue); head++ {
		callee := queue[head]
		inQueue[callee] = false
		cf := p.funcs[callee]
		for _, caller := range callersOf[callee] {
			ff := p.funcs[caller]
			origSusp, origSP, origPan, origRec := ff.maySuspend, ff.maySafepoint, ff.mayPanic, ff.mayRecover
			ff.maySuspend = ff.maySuspend || cf.maySuspend
			ff.maySafepoint = ff.maySafepoint || cf.maySafepoint || cf.maySuspend
			ff.mayPanic = ff.mayPanic || cf.mayPanic
			ff.mayRecover = ff.mayRecover || cf.mayRecover
			if ff.maySuspend != origSusp || ff.maySafepoint != origSP || ff.mayPanic != origPan || ff.mayRecover != origRec {
				ff.noNormalSafepoint = !ff.maySafepoint && leafLocal[caller]
				p.funcs[caller] = ff
				anyChanged = true
				enqueue(caller)
			}
		}
	}
	return anyChanged
}

// seedFactsFromSummaries populates initial per-package, capability, inline
// candidate, and local function facts from summaries without running
// propagateDirectCalls or ComputeSliceHash. When unresolvedIfaceConservative is
// true (used by NewFactsFromSummariesWithOptions before full RTA), every
// function containing an unresolved IfaceCallSlots entry conservatively seeds
// MaySuspend=true and MaySafepoint=true.
func seedFactsFromSummaries(summaries []*goir.RawSummary, opts PlanOptions, unresolvedIfaceConservative bool) *ProgramFacts {
	sharedStd := make(map[string]bool, len(opts.KeepAllSafeStd))
	for _, sp := range opts.KeepAllSafeStd {
		sharedStd[sp] = true
	}
	pf := &ProgramFacts{
		packages:        make(map[string]PkgFacts, len(summaries)),
		caps:            ProgramCaps{PluginHostOpenWorld: opts.PluginHostOpenWorld},
		funcs:           make(map[string]FuncFacts),
		ifaceSlots:      make(map[string]IfaceSlotFacts),
		inlineSummaries: make(map[string]goir.FuncSummary),
		pkgSliceHash:    make(map[string][32]byte, len(summaries)),
		hasPanicOnFault: opts.PluginHostOpenWorld,
		usesMemProfile:  opts.PluginHostOpenWorld || opts.EntryID == "runtime",
		usesNumCgoCall:  opts.PluginHostOpenWorld,
	}
	liveMethodSet := make(map[string]bool)
	definedFuncs := make(map[string]bool)
	for _, s := range summaries {
		if s == nil {
			continue
		}
		isShared := sharedStd[s.PkgPath]
		// Until the reachability pass proves pruning safe, retain every package
		// and initializer. Missing local metadata enables every runtime service.
		pkg := PkgFacts{Reachable: true, ReachableInit: true, KeepAllSafeStd: isShared}
		if r := s.Reach; r != nil {
			pkg.InitPure = r.InitPure
			pf.caps.include(r.ReachUses)
			for _, stmt := range r.InitStmts {
				pf.caps.include(stmt.ReachUses)
			}
		} else {
			pf.caps = ProgramCaps{
				UsesReflect:                 true,
				UsesDynamicIfaceAssert:      true,
				UnboundedDynamicIfaceAssert: true,
				PluginHostOpenWorld:         opts.PluginHostOpenWorld,
				RuntimeInitFlags:            goir.AllRuntimeInit,
			}
		}
		pf.packages[s.PkgPath] = pkg
		if s.HasCCallback {
			pf.hasCCallback = true
		}
		if summaryRefsMatchingSym(s, isMemProfileSym) {
			pf.usesMemProfile = true
		}
		if summaryRefsMatchingSym(s, isNumCgoCallSym) {
			pf.usesNumCgoCall = true
		}
		for i := range s.Funcs {
			fs := s.Funcs[i]
			if s.PkgPath != "runtime" && (fs.Sym == "runtime/debug.SetPanicOnFault" || fs.Sym == "runtime/debug.setPanicOnFault" ||
				slices.Contains(fs.DirectCalls, "runtime/debug.SetPanicOnFault") ||
				slices.Contains(fs.DirectCalls, "runtime/debug.setPanicOnFault") ||
				slices.Contains(fs.DataRefs, "runtime/debug.SetPanicOnFault") ||
				slices.Contains(fs.DataRefs, "runtime/debug.setPanicOnFault")) {
				pf.hasPanicOnFault = true
			}
			pf.caps.includeFunc(fs.ReachUses, len(fs.IfaceMethodNames) > 0)
			for _, mk := range fs.IfaceMethodNames {
				if mk != "" {
					liveMethodSet[mk] = true
				}
			}
			unresolvedIface := (len(fs.IfaceCallSlots) > 0 || len(fs.ParamIfaceCalls) > 0 || len(fs.GlobalIfaceCalls) > 0) &&
				(unresolvedIfaceConservative || opts.PluginHostOpenWorld || isShared)
			hasUnknownIndirectSusp := len(fs.GlobalFuncCalls) > 0
			for _, sk := range fs.IndirectCallSigs {
				if sk != "" && !isNonSuspendingRuntimeSig(fs.Sym, s.PkgPath, sk) {
					hasUnknownIndirectSusp = true
					break
				}
			}
			unresolvedIndirect := hasUnknownIndirectSusp &&
				(unresolvedIfaceConservative || opts.PluginHostOpenWorld || isShared || s.PkgPath == "runtime")
			unresolvedIndirectAny := (len(fs.IndirectCallSigs) > 0 || len(fs.GlobalFuncCalls) > 0) &&
				(unresolvedIfaceConservative || opts.PluginHostOpenWorld || isShared || s.PkgPath == "runtime")
			dynIndirect := fs.HasIndirectCall || fs.ParamCallMask != 0 ||
				len(fs.ParamIfaceCalls) > 0 || len(fs.FactoryClosureCalls) > 0 ||
				fs.FactoryOwnerParamMask != 0 || len(fs.GlobalFuncCalls) > 0
			maySusp := fs.LocalSuspend || fs.HasIndirectCall || unresolvedIface || unresolvedIndirect
			maySP := fs.LocalSafepoint || maySusp || unresolvedIndirectAny
			mayPan := fs.LocalMayPanic || fs.HasIndirectCall || unresolvedIface || unresolvedIndirectAny || s.Reach == nil
			mayRec := fs.LocalRecover || dynIndirect || unresolvedIface || unresolvedIndirectAny
			pureIntrinsic := isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym))
			if pureIntrinsic {
				maySusp = false
				maySP = false
				mayPan = isStdIntrinsicMayPanic(fs.Sym) || (fs.IsDecl && isArchSIMDMayPanic(fs.Sym))
				mayRec = false
			}
			if !fs.IsDecl || !definedFuncs[fs.Sym] {
				if !fs.IsDecl {
					definedFuncs[fs.Sym] = true
				}
				pf.funcs[fs.Sym] = FuncFacts{
					reachable:         true,
					maySuspend:        maySusp,
					maySafepoint:      maySP,
					mayPanic:          mayPan,
					mayRecover:        mayRec,
					noNormalSafepoint: !maySP && (fs.IsLocallyPureLeaf() || pureIntrinsic),
					baseMaySuspend:    maySusp,
					escape:            escapeSummaryFromLocal(fs.Escape),
				}
			}
			if fs.InlineCandidate {
				pf.inlineSummaries[fs.Sym] = fs.Clone()
			}
		}
	}
	if !pf.caps.NeedsAllMethodTables() && len(liveMethodSet) > 0 {
		names := make([]string, 0, len(liveMethodSet))
		for mk := range liveMethodSet {
			names = append(names, mk)
		}
		slices.Sort(names)
		pf.liveMethodNames = names
		pf.liveMethodNamesHash = computeLiveMethodNamesHash(names)
	}
	// Retained initializers can allocate. Concurrency and reflection also
	// require panic setup (and the allocator) even without an explicit panic.
	if len(pf.packages) != 0 || pf.caps.RuntimeInitFlags&goir.UsesPanic != 0 {
		pf.caps.RuntimeInitFlags |= goir.UsesAlloc
	}
	if pf.caps.UsesReflect || pf.caps.UsesMethodMetadata || pf.caps.RuntimeInitFlags&goir.UsesConcurrency != 0 {
		pf.caps.RuntimeInitFlags |= goir.UsesPanic | goir.UsesAlloc
	}
	return pf
}

// NewFactsFromSummaries indexes L2 RawSummary metadata (including cross-package
// InlineCandidate entries and per-package SliceHash digests) into a frozen
// ProgramFacts snapshot suitable for wiring Stage 3 -> Stage 4 contracts prior
// to full RTA/escape fixed-point implementation in Analyze.
func NewFactsFromSummaries(summaries []*goir.RawSummary, buildConfigSalt [32]byte) *ProgramFacts {
	return NewFactsFromSummariesWithOptions(summaries, PlanOptions{BuildConfigSalt: buildConfigSalt})
}

// NewFactsFromSummariesWithOptions behaves like NewFactsFromSummaries while
// honoring PlanOptions.KeepAllSafeStd and PlanOptions.PluginHostOpenWorld.
// Because full closed-world RTA has not run yet, every unresolved interface
// call and every direct call whose target summary is missing is seeded
// conservatively as (MaySuspend=true, MaySafepoint=true) and propagated
// transitively backward across DirectCalls in O(V + E) time.
func NewFactsFromSummariesWithOptions(summaries []*goir.RawSummary, opts PlanOptions) *ProgramFacts {
	pf := seedFactsFromSummaries(summaries, opts, true)
	pf.propagateDirectCalls(summaries)
	for _, s := range summaries {
		if s == nil {
			continue
		}
		pf.pkgSliceHash[s.PkgPath] = pf.ComputeSliceHash(s, opts.BuildConfigSalt)
	}
	return pf
}

// Analyze runs the Stage 3 pure-metadata whole-program fixed-point over frozen
// L2 RawSummary slices (zero IR mutation), solving reachability, closed-world
// RTA and factory-return devirtualization, transitive MaySuspend/MaySafepoint
// and IsPureLeaf closures, closed-world interface-slot EscapeSummary lattice
// meets (publishing Stage 2 local summaries for reachable functions), inline
// candidate publication, initializer pruning, runtime capability aggregation,
// and per-package SliceHash assumption digests.
// Functions with HasIndirectCall == true (unknown function-value targets) conservatively
// propagate MaySafepoint = true and MaySuspend = true.
func Analyze(summaries []*goir.RawSummary, opts PlanOptions) *ProgramFacts {
	return runAnalyze(summaries, opts)
}
