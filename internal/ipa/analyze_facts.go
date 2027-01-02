package ipa

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
)

type escapeFactsResult struct {
	edgeSet    []bool
	noEsc      []uint64
	ro         []uint64
	retAlias   []uint64
	retSlots   [][]uint64
	contentEsc []uint64
}

// computeEscapeFacts solves cross-package parameter escape, content-escape,
// read-only, and return-slot aliasing facts to a monotone fixed point over
// EscapeCallEdge metadata recorded in package summaries (zero IR decoding).
// Running before propagateCallFacts lets closed-world function-signature
// partitioning exclude non-escaping ScopedFuncValSigs callbacks.
func (a *analyzeState) computeEscapeFacts(reachFuncs []funcRecord, funcID map[string]int) escapeFactsResult {
	numFuncs := len(reachFuncs)
	res := escapeFactsResult{
		edgeSet:    make([]bool, numFuncs),
		noEsc:      make([]uint64, numFuncs),
		ro:         make([]uint64, numFuncs),
		retAlias:   make([]uint64, numFuncs),
		retSlots:   make([][]uint64, numFuncs),
		contentEsc: make([]uint64, numFuncs),
	}
	if numFuncs == 0 {
		return res
	}
	var edgeFuncs []int
	for uid, rec := range reachFuncs {
		le := rec.fs.Escape
		if len(le.CallEdges) > 0 {
			res.edgeSet[uid] = true
			edgeFuncs = append(edgeFuncs, uid)
			res.noEsc[uid] = le.BaseNoEscapeMask
			res.ro[uid] = le.BaseReadOnlyMask
			res.retAlias[uid] = le.BaseRetAliasMask
			res.contentEsc[uid] = le.BaseContentEscapeMask & le.BaseNoEscapeMask
			if len(le.BaseRetSlotMasks) > 0 {
				res.retSlots[uid] = slices.Clone(le.BaseRetSlotMasks)
			}
		} else {
			res.noEsc[uid] = le.NoEscapeParamMask
			res.ro[uid] = le.ReadOnlyParamMask
			res.retAlias[uid] = le.RetAliasParamMask
			res.contentEsc[uid] = le.ContentEscapeParamMask & le.NoEscapeParamMask
			if len(le.RetSlotParamMasks) > 0 {
				res.retSlots[uid] = slices.Clone(le.RetSlotParamMasks)
			}
		}
	}
	if len(edgeFuncs) == 0 {
		return res
	}

	revCallers := make([][]int, numFuncs)
	inQueue := make([]bool, numFuncs)
	queue := make([]int, 0, len(edgeFuncs))
	for _, uid := range edgeFuncs {
		inQueue[uid] = true
		queue = append(queue, uid)
		seen := make(map[int]bool, len(reachFuncs[uid].fs.Escape.CallEdges))
		for _, ce := range reachFuncs[uid].fs.Escape.CallEdges {
			if cid, ok := funcID[ce.Callee]; ok && !seen[cid] {
				seen[cid] = true
				revCallers[cid] = append(revCallers[cid], uid)
			}
		}
	}

	for head := 0; head < len(queue); head++ {
		uid := queue[head]
		inQueue[uid] = false
		oldNoEsc, oldRO, oldRet, oldContent := res.noEsc[uid], res.ro[uid], res.retAlias[uid], res.contentEsc[uid]
		changed := false

		for _, ce := range reachFuncs[uid].fs.Escape.CallEdges {
			cid, ok := funcID[ce.Callee]
			if !ok {
				for _, pm := range ce.ArgParamMasks {
					if pm == 0 {
						continue
					}
					res.noEsc[uid] &^= pm
					res.ro[uid] &^= pm
				}
				for _, em := range ce.ArgElemParamMasks {
					if em != 0 {
						res.noEsc[uid] &^= em
						res.ro[uid] &^= em
					}
				}
				for _, dpm := range ce.ArgDerefParamMasks {
					if dpm != 0 {
						res.contentEsc[uid] |= dpm
						res.ro[uid] &^= dpm
					}
				}
				continue
			}
			cNoEsc, cRO, cRet, cContent := res.noEsc[cid], res.ro[cid], res.retAlias[cid], res.contentEsc[cid]
			for j, pm := range ce.ArgParamMasks {
				if pm == 0 {
					continue
				}
				if j >= 64 || cNoEsc&(1<<j) == 0 {
					res.noEsc[uid] &^= pm
					res.ro[uid] &^= pm
				} else if cContent&(1<<j) != 0 {
					res.contentEsc[uid] |= pm
					res.ro[uid] &^= pm
				}
				if j >= 64 || cRO&(1<<j) == 0 {
					res.ro[uid] &^= pm
				}
				if j < 64 && cRet&(1<<j) != 0 {
					if ce.RetEscapes {
						res.noEsc[uid] &^= pm
						res.ro[uid] &^= pm
					}
					if ce.RetMutated {
						res.ro[uid] &^= pm
					}
					if ce.RetSlotMask != 0 {
						res.retAlias[uid] |= pm
						m := ce.RetSlotMask
						for r := 0; m != 0 && r < 64; r++ {
							if m&(1<<r) != 0 {
								m &^= 1 << r
								if len(res.retSlots[uid]) <= r {
									grown := make([]uint64, r+1)
									copy(grown, res.retSlots[uid])
									res.retSlots[uid] = grown
								}
								if res.retSlots[uid][r]|pm != res.retSlots[uid][r] {
									res.retSlots[uid][r] |= pm
									changed = true
								}
							}
						}
					}
				}
			}
			for j, em := range ce.ArgElemParamMasks {
				if em == 0 {
					continue
				}
				if j >= 64 || cNoEsc&(1<<j) == 0 || cContent&(1<<j) != 0 {
					res.noEsc[uid] &^= em
					res.ro[uid] &^= em
				} else if cRet&(1<<j) != 0 && (ce.RetEscapes || ce.RetSlotMask != 0) {
					res.noEsc[uid] &^= em
				}
				if j >= 64 || cRO&(1<<j) == 0 || (cRet&(1<<j) != 0 && (ce.RetMutated || ce.RetEscapes || ce.RetSlotMask != 0)) {
					res.ro[uid] &^= em
				}
			}
			for j, dpm := range ce.ArgDerefParamMasks {
				if dpm == 0 {
					continue
				}
				if j >= 64 || cNoEsc&(1<<j) == 0 || cContent&(1<<j) != 0 {
					res.contentEsc[uid] |= dpm
					res.ro[uid] &^= dpm
				} else if cRet&(1<<j) != 0 && (ce.RetEscapes || ce.RetSlotMask != 0) {
					res.contentEsc[uid] |= dpm
				}
				if j >= 64 || cRO&(1<<j) == 0 || (cRet&(1<<j) != 0 && (ce.RetMutated || ce.RetEscapes || ce.RetSlotMask != 0)) {
					res.ro[uid] &^= dpm
				}
			}
		}
		res.contentEsc[uid] &= res.noEsc[uid]
		if res.noEsc[uid] != oldNoEsc || res.ro[uid] != oldRO || res.retAlias[uid] != oldRet || res.contentEsc[uid] != oldContent {
			changed = true
		}
		if changed {
			for _, caller := range revCallers[uid] {
				if !inQueue[caller] {
					inQueue[caller] = true
					queue = append(queue, caller)
				}
			}
		}
	}
	return res
}

func (r *escapeFactsResult) summaryFor(uid int, base goir.LocalEscape) EscapeSummary {
	if uid < len(r.edgeSet) && r.edgeSet[uid] {
		base.NoEscapeParamMask = r.noEsc[uid]
		base.ReadOnlyParamMask = r.ro[uid]
		base.RetAliasParamMask = r.retAlias[uid]
		base.RetSlotParamMasks = r.retSlots[uid]
		base.ContentEscapeParamMask = r.contentEsc[uid]
	}
	return escapeSummaryFromLocal(base)
}

// meetEscape computes the sound, associative, commutative, idempotent lattice
// meet of two EscapeSummary values across concrete implementations of one
// interface method slot. Coarse-only return aliasing on either side degrades
// that parameter to coarse-only in the result so HasExactReturnSlots and
// ParamAliasesReturnSlot never drop escaping return-slot aliases.
func meetEscape(a, b EscapeSummary) EscapeSummary {
	if !a.known || !b.known {
		return EscapeSummary{}
	}
	noEsc := a.noEscapeParamMask & b.noEscapeParamMask
	out := EscapeSummary{
		known:                  true,
		noEscapeParamMask:      noEsc,
		readOnlyParamMask:      a.readOnlyParamMask & b.readOnlyParamMask,
		envFieldNoEscapeMask:   a.envFieldNoEscapeMask & b.envFieldNoEscapeMask,
		contentEscapeParamMask: (a.contentEscapeParamMask | b.contentEscapeParamMask) & noEsc,
	}

	var aHasSlot, bHasSlot uint64
	for _, m := range a.retSlotParamMasks {
		aHasSlot |= m
	}
	for _, m := range b.retSlotParamMasks {
		bHasSlot |= m
	}
	coarseMask := (a.retAliasParamMask &^ aHasSlot) | (b.retAliasParamMask &^ bHasSlot)

	maxSlots := max(len(a.retSlotParamMasks), len(b.retSlotParamMasks))
	var slots []uint64
	if maxSlots > 0 {
		slots = make([]uint64, maxSlots)
		for i := range maxSlots {
			var m uint64
			if i < len(a.retSlotParamMasks) {
				m |= a.retSlotParamMasks[i]
			}
			if i < len(b.retSlotParamMasks) {
				m |= b.retSlotParamMasks[i]
			}
			slots[i] = m &^ coarseMask
		}
		end := len(slots)
		for end > 0 && slots[end-1] == 0 {
			end--
		}
		if end == 0 {
			slots = nil
		} else {
			slots = slots[:end]
		}
	}

	out.retAliasParamMask = a.retAliasParamMask | b.retAliasParamMask | coarseMask
	out.retSlotParamMasks = slots
	return out
}

func (a *analyzeState) buildIfaceSlots() {
	if a.opts.PluginHostOpenWorld {
		// Open-world plugin hosts forbid closed-world interface slot facts.
		return
	}
	dynIfaceOpen := a.pf.caps.UsesDynamicIfaceMethod
	slotSet := make(map[string]struct{}, len(a.sortedSlotTargets)+len(a.slotHasEmbeddedDeleg)+len(a.slotCalled))
	for sl := range a.sortedSlotTargets {
		slotSet[sl] = struct{}{}
	}
	for sl := range a.slotHasEmbeddedDeleg {
		slotSet[sl] = struct{}{}
	}
	for sl := range a.slotCalled {
		slotSet[sl] = struct{}{}
	}
	for sl := range slotSet {
		if dynIfaceOpen && !a.sealedIfaceSlots[sl] {
			continue
		}
		targets := a.sortedSlotTargets[sl]
		hasDeleg := a.slotHasEmbeddedDeleg[sl]
		if len(targets) == 0 && !hasDeleg {
			if !a.anyMissingReach {
				// Closed-world unimplemented slot traps on nil iface without suspending,
				// hitting a normal GC safepoint, or recovering.
				a.pf.ifaceSlots[sl] = IfaceSlotFacts{noSuspend: true, noSafepoint: true, noRecover: true, noBareRecover: true}
			}
			continue
		}
		var sf IfaceSlotFacts
		if !dynIfaceOpen && !a.slotNoDevirt[sl] {
			switch len(targets) {
			case 1:
				sf.monoTarget = targets[0]
			case 2:
				sf.hasBi = true
				sf.biTargets = [2]string{targets[0], targets[1]}
			}
		}
		sb := a.slotSPBits[sl]
		anySusp := a.slotMaySusp[sl]
		anySP := anySusp || sb&spBitSafepoint != 0
		anyPanic := a.slotNoDevirt[sl] || hasDeleg || sb&spBitPanic != 0
		anyRecover := sb&spBitRecover != 0
		anyBareRecover := sb&spBitBareRecover != 0
		for _, tgt := range targets {
			tf := a.pf.Func(tgt)
			if tf.MaySuspend() {
				anySusp = true
				anySP = true
			}
			if tf.MaySafepoint() {
				anySP = true
			}
			if tf.MayPanic() {
				anyPanic = true
			}
			if tf.MayRecover() {
				anyRecover = true
			}
			if tf.MayBareRecover() {
				anyBareRecover = true
			}
			if anySusp && anySP && anyPanic && anyRecover && anyBareRecover {
				break
			}
		}
		sf.noSuspend = !anySusp
		sf.noSafepoint = !anySP
		sf.noPanic = !anyPanic
		sf.noRecover = !anyRecover
		sf.noBareRecover = !anyBareRecover
		if !dynIfaceOpen && !hasDeleg && len(targets) > 0 {
			esc := a.pf.Func(targets[0]).Escape()
			for i := 1; i < len(targets) && esc.Known(); i++ {
				esc = meetEscape(esc, a.pf.Func(targets[i]).Escape())
			}
			sf.escape = esc
		}
		a.pf.ifaceSlots[sl] = sf
	}
}

func (a *analyzeState) publishInlineCandidates() {
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] || a.pkgSkipCrossInline[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		for i := range s.Funcs {
			fs := s.Funcs[i]
			if fs.Sym == "" || !fs.InlineCandidate || !a.funcReachable[fs.Sym] {
				continue
			}
			cp := fs.Clone()
			end := len(cp.Escape.RetSlotParamMasks)
			for end > 0 && cp.Escape.RetSlotParamMasks[end-1] == 0 {
				end--
			}
			if end > 0 {
				cp.Escape.RetSlotParamMasks = cp.Escape.RetSlotParamMasks[:end]
			} else {
				cp.Escape.RetSlotParamMasks = nil
			}
			a.pf.inlineSummaries[fs.Sym] = cp
		}
	}
}

func (a *analyzeState) finalizePackagesAndCaps() {
	anyReachableInit := false
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		reach := a.pkgReachable[pkgPath]
		reachInit := a.pkgInitReachable[pkgPath]
		isShared := a.effectiveSharedStd[pkgPath]

		var initPure bool
		var pruned []uint32
		var initCalls []string

		if r := s.Reach; r != nil {
			initPure = r.InitPure
			if initPure {
				for _, stmt := range r.InitStmts {
					if !stmt.Pure {
						initPure = false
						break
					}
				}
			}
			if reach {
				live := a.initStmtLive[pkgPath]
				for idx := range r.InitStmts {
					if !live[idx] {
						pruned = append(pruned, uint32(idx))
					}
				}
				if reachInit {
					seen := make(map[string]bool, len(r.Imports))
					for _, imp := range r.Imports {
						if imp == "" || imp == pkgPath || seen[imp] {
							continue
						}
						seen[imp] = true
						if a.pkgByPath[imp] == nil || a.pkgInitReachable[imp] {
							initCalls = append(initCalls, imp+".init")
						}
					}
					slices.Sort(initCalls)
				}
			}
		}

		if reachInit {
			anyReachableInit = true
		}

		a.pf.packages[pkgPath] = PkgFacts{
			Reachable:       reach,
			ReachableInit:   reachInit,
			InitPure:        initPure,
			KeepAllSafeStd:  isShared,
			PrunedInitStmts: pruned,
			InitCalls:       initCalls,
		}
	}

	// Retained initializers can allocate. Concurrency and reflection also
	// require panic setup (and the allocator) even without an explicit panic.
	if anyReachableInit || a.pf.caps.RuntimeInitFlags&goir.UsesPanic != 0 {
		a.pf.caps.RuntimeInitFlags |= goir.UsesAlloc
	}
	if a.pf.caps.UsesReflect || a.pf.caps.UsesMethodMetadata || a.pf.caps.RuntimeInitFlags&goir.UsesConcurrency != 0 {
		a.pf.caps.RuntimeInitFlags |= goir.UsesPanic | goir.UsesAlloc
	}

	nonRuntimeSetPanicOnFault := false
	if a.funcReachable["runtime/debug.setPanicOnFault"] {
		if rec, ok := a.funcBySym["runtime/debug.setPanicOnFault"]; ok && rec.pkgPath != "runtime" {
			nonRuntimeSetPanicOnFault = true
		}
	}
	a.pf.hasPanicOnFault = a.pf.hasPanicOnFault || a.pf.caps.PluginHostOpenWorld || a.anyMissingReach ||
		a.funcReachable["runtime/debug.SetPanicOnFault"] || nonRuntimeSetPanicOnFault
	a.finalizeMemProfileReach()

	if !a.pf.caps.NeedsAllMethodTables() && len(a.liveMethodNames) > 0 {
		names := make([]string, 0, len(a.liveMethodNames))
		for mk := range a.liveMethodNames {
			names = append(names, mk)
		}
		slices.Sort(names)
		a.pf.liveMethodNames = names
		a.pf.liveMethodNamesHash = computeLiveMethodNamesHash(names)
	}

	a.markPkgInternalFuncs()

	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		a.pf.pkgSliceHash[pkgPath] = a.pf.ComputeSliceHash(s, a.opts.BuildConfigSalt)
	}
}

// markPkgInternalFuncs marks reachable defined non-method, non-root,
// non-inline-candidate functions that have zero cross-package, assembly, or
// cross-package-inline-candidate references so lowering can emit LLVM internal
// linkage on unexported top-level helpers without breaking linkname, Plan 9
// assembly, or cross-package inlining.
func (a *analyzeState) markPkgInternalFuncs() {
	if a.pf.caps.PluginHostOpenWorld || a.anyMissingReach {
		if a.diag != nil {
			why := "missing-reach-summary"
			if a.pf.caps.PluginHostOpenWorld {
				why = "open-world"
			}
			for sym := range a.funcReachable {
				a.diag.recordPkgInternalReason(sym, why)
			}
		}
		return
	}
	extRef := make(map[string]bool)
	var extReason map[string]string
	if a.diag != nil {
		extReason = make(map[string]string)
	}
	mark := func(sym, prefix, detail string) {
		if sym == "" {
			return
		}
		extRef[sym] = true
		if extReason != nil {
			if _, exists := extReason[sym]; !exists {
				extReason[sym] = prefix + detail
			}
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		if s == nil {
			continue
		}
		markIfCrossPkg := func(ref string) {
			if ref == "" {
				return
			}
			if rec, ok := a.funcBySym[ref]; ok && rec.pkgPath != pkgPath {
				mark(ref, "cross-pkg-ref:", pkgPath)
			}
		}
		if r := s.Reach; r != nil {
			for _, sym := range r.AsmRefs {
				mark(sym, "asm-ref:", pkgPath)
			}
			for _, refs := range r.SymbolRefs {
				for _, ref := range refs {
					markIfCrossPkg(ref)
				}
			}
			for _, fvts := range r.GlobalFuncValSigs {
				for _, fvt := range fvts {
					markIfCrossPkg(fvt.TargetSym)
				}
			}
			for _, stmt := range r.InitStmts {
				for _, ref := range stmt.Refs {
					markIfCrossPkg(ref)
				}
			}
		}
		for _, bi := range s.BoxedImpls {
			markIfCrossPkg(bi.ConcreteMethod)
		}
		for _, ig := range s.ImmutableGlobals {
			markIfCrossPkg(ig.StaticSym)
			for _, sym := range ig.StaticSyms {
				markIfCrossPkg(sym)
			}
		}
		for _, sff := range s.StructFuncFields {
			for _, sym := range sff.InitSyms {
				markIfCrossPkg(sym)
			}
		}
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			_, publishedInl := a.pf.inlineSummaries[fs.Sym]
			checkRef := func(ref string) {
				if ref == "" {
					return
				}
				if publishedInl {
					mark(ref, "inline-candidate-ref:", fs.Sym)
					return
				}
				markIfCrossPkg(ref)
			}
			for _, c := range fs.DirectCalls {
				checkRef(c)
			}
			for _, d := range fs.DataRefs {
				checkRef(d)
			}
			for _, fvt := range fs.FuncValSigs {
				checkRef(fvt.TargetSym)
			}
			for _, sfvt := range fs.ScopedFuncValSigs {
				checkRef(sfvt.TargetSym)
			}
			checkRef(fs.FactoryClosureSym)
			for _, st := range fs.FuncSlotStores {
				checkRef(st.TargetSym)
				checkRef(st.FactoryEdge.Callee)
			}
			for _, c := range fs.LoopExitDirectCalls {
				checkRef(c)
			}
		}
	}
	for sym, rec := range a.funcBySym {
		if !a.funcReachable[sym] {
			continue
		}
		if extRef[sym] {
			if a.diag != nil {
				a.diag.recordPkgInternalReason(sym, extReason[sym])
			}
			continue
		}
		if rec.pkgPath == "" || rec.pkgPath == "runtime" || strings.HasPrefix(rec.pkgPath, "internal/runtime/") {
			if a.diag != nil {
				a.diag.recordPkgInternalReason(sym, "runtime-pkg")
			}
			continue
		}
		if !strings.HasPrefix(sym, rec.pkgPath+".") {
			if a.diag != nil {
				why := "non-pkg-symbol"
				if rec.fs.MethodSlotKey != "" || isMethodFuncSym(sym) {
					why = "method"
				}
				a.diag.recordPkgInternalReason(sym, why)
			}
			continue
		}
		if a.effectiveSharedStd[rec.pkgPath] || a.pkgSeedAll[rec.pkgPath] {
			if a.diag != nil {
				a.diag.recordPkgInternalReason(sym, "shared-or-seed-all-pkg")
			}
			continue
		}
		if rec.fs.IsRoot || rec.fs.IsDecl || rec.fs.MethodSlotKey != "" || rec.fs.InlineCandidate {
			if a.diag != nil {
				why := "inline-candidate"
				switch {
				case rec.fs.IsRoot:
					why = "entry-root"
				case rec.fs.IsDecl:
					why = "external-decl"
				case rec.fs.MethodSlotKey != "":
					why = "method"
				}
				a.diag.recordPkgInternalReason(sym, why)
			}
			continue
		}
		if _, published := a.pf.inlineSummaries[sym]; published {
			if a.diag != nil {
				a.diag.recordPkgInternalReason(sym, "inline-candidate")
			}
			continue
		}
		if ff, ok := a.pf.funcs[sym]; ok && ff.reachable {
			ff.pkgInternal = true
			a.pf.funcs[sym] = ff
			if a.diag != nil {
				a.diag.recordPkgInternalReason(sym, "internal-linkage")
			}
		}
	}
}

func (a *analyzeState) collectReachableGlobalFuncValSigs(
	idx *closedFuncSigIndex,
	funcID map[string]int,
	seenEdge map[uint64]struct{},
) {
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil || s.Reach == nil || len(s.Reach.GlobalFuncValSigs) == 0 {
			continue
		}
		gSyms := make([]string, 0, len(s.Reach.GlobalFuncValSigs))
		for gSym := range s.Reach.GlobalFuncValSigs {
			if a.symReachable[gSym] {
				gSyms = append(gSyms, gSym)
			}
		}
		if len(gSyms) == 0 {
			continue
		}
		slices.Sort(gSyms)
		for _, gSym := range gSyms {
			for _, fvt := range s.Reach.GlobalFuncValSigs[gSym] {
				sid, needed := idx.nodeID[fvt.SigKey]
				if !needed {
					continue
				}
				if tid, ok := funcID[fvt.TargetSym]; ok {
					ek := (uint64(sid) << 32) | uint64(uint32(tid))
					if _, dup := seenEdge[ek]; !dup {
						seenEdge[ek] = struct{}{}
						idx.targets[fvt.SigKey] = append(idx.targets[fvt.SigKey], tid)
					}
				} else {
					idx.unknown[fvt.SigKey] = true
					if !a.isKnownNoBareRecoverUnindexed(fvt.TargetSym) {
						if idx.externUnknown == nil {
							idx.externUnknown = make(map[string]bool)
						}
						idx.externUnknown[fvt.SigKey] = true
					}
				}
			}
		}
	}
}
