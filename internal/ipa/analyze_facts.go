package ipa

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

// propagateCallFacts propagates MaySuspend and MaySafepoint backward along
// DirectCalls and closed-world resolved IfaceCallSlots in O(V + E) time using
// a flat CSR integer-indexed reverse-edge worklist. Interface slots act as
// intermediate nodes to avoid quadratic caller-x-target expansion on
// high-fan-in slots.
func (a *analyzeState) propagateCallFacts() {
	reachFuncs := make([]funcRecord, 0, len(a.funcReachable))
	seenSym := make(map[string]bool, len(a.funcBySym))
	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		for i := range s.Funcs {
			sym := s.Funcs[i].Sym
			if sym == "" || seenSym[sym] {
				continue
			}
			seenSym[sym] = true
			rec := a.funcBySym[sym]
			if a.funcReachable[sym] {
				reachFuncs = append(reachFuncs, rec)
			} else {
				// Record unreachable functions with conservative unknownFuncFacts
				// (Reachable=false, MaySuspend=true, MaySafepoint=true, IsPureLeaf=false,
				// Escape().Known()==false). This keeps ProgramFacts.Func(sym) strictly
				// conservative even if a caller does not check Reachable() first, while
				// remaining completely independent of dead callees for SliceHash stability.
				a.pf.funcs[sym] = unknownFuncFacts
			}
		}
	}

	numFuncs := len(reachFuncs)
	funcID := make(map[string]int, numFuncs)
	for i, rec := range reachFuncs {
		funcID[rec.fs.Sym] = i
	}

	var calledSlots []string
	if !a.opts.PluginHostOpenWorld {
		calledSlots = make([]string, 0, len(a.slotCalled))
		for sl := range a.slotCalled {
			calledSlots = append(calledSlots, sl)
		}
		slices.Sort(calledSlots)
	}
	slotID := make(map[string]int, len(calledSlots))
	for i, sl := range calledSlots {
		slotID[sl] = numFuncs + i
	}

	funcSigIdx := a.collectClosedFuncSigs(reachFuncs, funcID, numFuncs+len(calledSlots))
	totalNodes := numFuncs + len(calledSlots) + len(funcSigIdx.sigs)
	maySusp := make([]bool, totalNodes)
	maySP := make([]bool, totalNodes)
	mayPanic := make([]bool, totalNodes)
	revDeg := make([]int, totalNodes)

	// Pass 1: seed initial monotone facts and count reverse-edge degrees for flat CSR.
	for i, sl := range calledSlots {
		sid := numFuncs + i
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 {
			mayPanic[sid] = true // Nil interface call panics.
			if a.anyMissingReach {
				maySusp[sid] = true
				maySP[sid] = true
			} else {
				// Calling an interface slot with zero concrete implementations
				// traps on nil interface dereference (safepoint, never suspends).
				maySP[sid] = true
			}
			continue
		}
		for _, tgt := range targets {
			if tid, ok := funcID[tgt]; ok {
				revDeg[tid]++
			} else {
				// Unindexed concrete target: fall back to conservative unknownFuncFacts.
				maySusp[sid] = true
				maySP[sid] = true
				mayPanic[sid] = true
			}
		}
	}
	for i, sk := range funcSigIdx.sigs {
		sid := numFuncs + len(calledSlots) + i
		maySP[sid] = true // Indirect calls always trap on nil or perform a call safepoint.
		if funcSigIdx.unknown[sk] {
			maySusp[sid] = true
			mayPanic[sid] = true
			continue
		}
		for _, tid := range funcSigIdx.targets[sk] {
			revDeg[tid]++
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) {
			// Unconditionally lowered to a pure hardware LLVM intrinsic or
			// non-allocating leaf routine: zero safepoint, zero panic, zero suspension.
			continue
		}
		if fs.IsDecl && isArchSIMDIntrinsic(fs.Sym) {
			if isArchSIMDMayPanic(fs.Sym) {
				mayPanic[uid] = true
			}
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		s := a.pkgByPath[rec.pkgPath]

		loopPoll := a.pf.loopPreemptActive && !fs.IsDecl && fs.HasLoop &&
			!fs.SuppressLoopPreempt && !a.pkgSuppressLoopPreempt[rec.pkgPath]
		loopPreempt := loopPoll && !fs.LoopsNoSuspend && !isPureStdIntrinsicHelper(fs.Sym)
		susp := fs.LocalSuspend || fs.HasIndirectCall || loopPreempt
		sp := fs.LocalSafepoint || susp || loopPoll
		pan := fs.LocalMayPanic || fs.HasIndirectCall || s == nil || s.Reach == nil

		for _, callee := range fs.DirectCalls {
			if callee == "" || isPureStdIntrinsic(callee) {
				continue
			}
			if goir.IsNoReturnTrapSym(callee) {
				sp = true
				if goir.IsDirectPanicTrapSym(callee) {
					pan = true
				}
				continue
			}
			if cid, ok := funcID[callee]; ok {
				revDeg[cid]++
			} else if isArchSIMDIntrinsic(callee) {
				if isArchSIMDMayPanic(callee) {
					pan = true
				}
				continue
			} else {
				// Unknown external callee: share unknownFuncFacts fallback.
				susp = true
				sp = true
				pan = true
			}
		}

		for _, sl := range fs.IfaceCallSlots {
			if sl == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				susp = true
				sp = true
				pan = true
				continue
			}
			if sid, ok := slotID[sl]; ok {
				revDeg[sid]++
			} else {
				susp = true
				sp = true
				pan = true
			}
		}

		for _, sk := range fs.IndirectCallSigs {
			if sk == "" {
				continue
			}
			if isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				sp = true
				pan = true
				continue
			}
			if !funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
				susp = true
				sp = true
				pan = true
				continue
			}
			if sid, ok := funcSigIdx.nodeID[sk]; ok {
				revDeg[sid]++
			} else {
				susp = true
				sp = true
				pan = true
			}
		}

		maySusp[uid] = susp
		maySP[uid] = sp
		mayPanic[uid] = pan
	}

	// Build flat CSR reverse adjacency table with 2 allocations total.
	revOff := make([]int, totalNodes+1)
	for i := range totalNodes {
		revOff[i+1] = revOff[i] + revDeg[i]
	}
	revEdges := make([]int, revOff[totalNodes])
	cursor := make([]int, totalNodes)
	copy(cursor, revOff[:totalNodes])

	for i, sl := range calledSlots {
		sid := numFuncs + i
		for _, tgt := range a.sortedSlotTargets[sl] {
			if tid, ok := funcID[tgt]; ok {
				revEdges[cursor[tid]] = sid
				cursor[tid]++
			}
		}
	}
	for i, sk := range funcSigIdx.sigs {
		if funcSigIdx.unknown[sk] {
			continue
		}
		sid := numFuncs + len(calledSlots) + i
		for _, tid := range funcSigIdx.targets[sk] {
			revEdges[cursor[tid]] = sid
			cursor[tid]++
		}
	}
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		for _, callee := range fs.DirectCalls {
			if callee == "" || isPureStdIntrinsic(callee) || goir.IsNoReturnTrapSym(callee) {
				continue
			}
			if cid, ok := funcID[callee]; ok {
				revEdges[cursor[cid]] = uid
				cursor[cid]++
			}
		}
		if !a.opts.PluginHostOpenWorld && !isShared {
			for _, sl := range fs.IfaceCallSlots {
				if sl == "" {
					continue
				}
				if sid, ok := slotID[sl]; ok {
					revEdges[cursor[sid]] = uid
					cursor[sid]++
				}
			}
		}
		if funcSigIdx.enabled && !isShared && rec.pkgPath != "runtime" {
			for _, sk := range fs.IndirectCallSigs {
				if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
					continue
				}
				if sid, ok := funcSigIdx.nodeID[sk]; ok {
					revEdges[cursor[sid]] = uid
					cursor[sid]++
				}
			}
		}
	}

	queue := make([]int, 0, totalNodes)
	inQueue := make([]bool, totalNodes)
	for id := range totalNodes {
		if maySusp[id] || maySP[id] || mayPanic[id] {
			inQueue[id] = true
			queue = append(queue, id)
		}
	}

	// Each node has three monotone boolean facts (maySusp, maySP, mayPanic)
	// that only transition false -> true, so each node is dequeued at most 3x.
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		inQueue[nid] = false
		cs, csp, cp := maySusp[nid], maySP[nid], mayPanic[nid]
		for _, parent := range revEdges[revOff[nid]:revOff[nid+1]] {
			os, osp, op := maySusp[parent], maySP[parent], mayPanic[parent]
			ns := os || cs
			nsp := osp || csp || cs
			np := op || cp
			if ns != os || nsp != osp || np != op {
				maySusp[parent] = ns
				maySP[parent] = nsp
				mayPanic[parent] = np
				if !inQueue[parent] {
					inQueue[parent] = true
					queue = append(queue, parent)
				}
			}
		}
	}

	for i, sk := range funcSigIdx.sigs {
		sid := numFuncs + len(calledSlots) + i
		if !maySusp[sid] {
			if a.pf.funcSigNoSuspend == nil {
				a.pf.funcSigNoSuspend = make(map[string]bool)
			}
			a.pf.funcSigNoSuspend[sk] = true
		}
		if !mayPanic[sid] {
			if a.pf.funcSigNoPanic == nil {
				a.pf.funcSigNoPanic = make(map[string]bool)
			}
			a.pf.funcSigNoPanic[sk] = true
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		sp := maySP[uid]
		pureLeaf := !sp && (fs.IsLocallyPureLeaf() || isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)))
		a.pf.funcs[fs.Sym] = FuncFacts{
			reachable:         true,
			maySuspend:        maySusp[uid],
			maySafepoint:      sp,
			mayPanic:          mayPanic[uid],
			noNormalSafepoint: pureLeaf,
			escape:            escapeSummaryFromLocal(fs.Escape),
		}
	}
	a.propagateEscapeFacts(reachFuncs, funcID)
}

// propagateEscapeFacts solves cross-package parameter escape, read-only, and
// return-slot aliasing facts to a monotone fixed point over EscapeCallEdge
// metadata recorded in Stage 2 summaries (zero IR decoding).
func (a *analyzeState) propagateEscapeFacts(reachFuncs []funcRecord, funcID map[string]int) {
	numFuncs := len(reachFuncs)
	if numFuncs == 0 {
		return
	}
	var edgeFuncs []int
	noEsc := make([]uint64, numFuncs)
	ro := make([]uint64, numFuncs)
	retAlias := make([]uint64, numFuncs)
	retSlots := make([][]uint64, numFuncs)

	for uid, rec := range reachFuncs {
		le := rec.fs.Escape
		if len(le.CallEdges) > 0 {
			edgeFuncs = append(edgeFuncs, uid)
			noEsc[uid] = le.BaseNoEscapeMask
			ro[uid] = le.BaseReadOnlyMask
			retAlias[uid] = le.BaseRetAliasMask
			if len(le.BaseRetSlotMasks) > 0 {
				retSlots[uid] = slices.Clone(le.BaseRetSlotMasks)
			}
		} else {
			noEsc[uid] = le.NoEscapeParamMask
			ro[uid] = le.ReadOnlyParamMask
			retAlias[uid] = le.RetAliasParamMask
			if len(le.RetSlotParamMasks) > 0 {
				retSlots[uid] = slices.Clone(le.RetSlotParamMasks)
			}
		}
	}
	if len(edgeFuncs) == 0 {
		return
	}

	// Build reverse adjacency from callee -> callers with CallEdges for O(V+E) worklist.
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

	// Monotone fixed point: noEsc and ro strictly shrink (&^=), retAlias and
	// retSlots strictly grow (|=), guaranteeing convergence in O((V+E)*bits).
	for head := 0; head < len(queue); head++ {
		uid := queue[head]
		inQueue[uid] = false
		oldNoEsc, oldRO, oldRet := noEsc[uid], ro[uid], retAlias[uid]
		changed := false

		for _, ce := range reachFuncs[uid].fs.Escape.CallEdges {
			cid, ok := funcID[ce.Callee]
			if !ok {
				for _, pm := range ce.ArgParamMasks {
					if pm == 0 {
						continue
					}
					noEsc[uid] &^= pm
					ro[uid] &^= pm
				}
				continue
			}
			cNoEsc, cRO, cRet := noEsc[cid], ro[cid], retAlias[cid]
			for j, pm := range ce.ArgParamMasks {
				if pm == 0 {
					continue
				}
				if j >= 64 || cNoEsc&(1<<j) == 0 {
					noEsc[uid] &^= pm
				}
				if j >= 64 || cRO&(1<<j) == 0 {
					ro[uid] &^= pm
				}
				if j < 64 && cRet&(1<<j) != 0 {
					if ce.RetEscapes {
						noEsc[uid] &^= pm
					}
					if ce.RetMutated {
						ro[uid] &^= pm
					}
					if ce.RetSlotMask != 0 {
						retAlias[uid] |= pm
						m := ce.RetSlotMask
						for r := 0; m != 0 && r < 64; r++ {
							if m&(1<<r) != 0 {
								m &^= 1 << r
								if len(retSlots[uid]) <= r {
									grown := make([]uint64, r+1)
									copy(grown, retSlots[uid])
									retSlots[uid] = grown
								}
								if retSlots[uid][r]|pm != retSlots[uid][r] {
									retSlots[uid][r] |= pm
									changed = true
								}
							}
						}
					}
				}
			}
		}
		if noEsc[uid] != oldNoEsc || ro[uid] != oldRO || retAlias[uid] != oldRet {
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

	for _, uid := range edgeFuncs {
		sym := reachFuncs[uid].fs.Sym
		ff := a.pf.funcs[sym]
		le := reachFuncs[uid].fs.Escape
		le.NoEscapeParamMask = noEsc[uid]
		le.ReadOnlyParamMask = ro[uid]
		le.RetAliasParamMask = retAlias[uid]
		le.RetSlotParamMasks = retSlots[uid]
		ff.escape = escapeSummaryFromLocal(le)
		a.pf.funcs[sym] = ff
	}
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
	out := EscapeSummary{
		known:                true,
		noEscapeParamMask:    a.noEscapeParamMask & b.noEscapeParamMask,
		readOnlyParamMask:    a.readOnlyParamMask & b.readOnlyParamMask,
		envFieldNoEscapeMask: a.envFieldNoEscapeMask & b.envFieldNoEscapeMask,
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
		// Open-world plugin hosts forbid unconditional monomorphic/bimorphic
		// devirtualization and closed-world interface escape specialization.
		return
	}
	for sl, targets := range a.sortedSlotTargets {
		if len(targets) == 0 {
			if !a.anyMissingReach {
				// Closed-world unimplemented slot traps on nil iface without suspending.
				a.pf.ifaceSlots[sl] = IfaceSlotFacts{noSuspend: true}
			}
			continue
		}
		var sf IfaceSlotFacts
		if !a.slotNoDevirt[sl] {
			switch len(targets) {
			case 1:
				sf.monoTarget = targets[0]
			case 2:
				sf.hasBi = true
				sf.biTargets = [2]string{targets[0], targets[1]}
			}
		}
		anySusp := false
		anyPanic := a.slotNoDevirt[sl]
		for _, tgt := range targets {
			tf := a.pf.Func(tgt)
			if tf.MaySuspend() {
				anySusp = true
			}
			if tf.MayPanic() {
				anyPanic = true
			}
			if anySusp && anyPanic {
				break
			}
		}
		sf.noSuspend = !anySusp
		sf.noPanic = !anyPanic
		esc := a.pf.Func(targets[0]).Escape()
		for i := 1; i < len(targets) && esc.Known(); i++ {
			esc = meetEscape(esc, a.pf.Func(targets[i]).Escape())
		}
		sf.escape = esc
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
			cp := fs
			cp.DataRefs = slices.Clone(fs.DataRefs)
			cp.DirectCalls = slices.Clone(fs.DirectCalls)
			cp.IfaceCallSlots = slices.Clone(fs.IfaceCallSlots)
			cp.IfaceMethodNames = slices.Clone(fs.IfaceMethodNames)
			cp.BoxedImpls = slices.Clone(fs.BoxedImpls)
			cp.BoxedTypes = slices.Clone(fs.BoxedTypes)
			cp.TypeAssertTypes = slices.Clone(fs.TypeAssertTypes)
			cp.FuncValSigs = slices.Clone(fs.FuncValSigs)
			cp.IndirectCallSigs = slices.Clone(fs.IndirectCallSigs)
			end := len(fs.Escape.RetSlotParamMasks)
			for end > 0 && fs.Escape.RetSlotParamMasks[end-1] == 0 {
				end--
			}
			if end > 0 {
				cp.Escape.RetSlotParamMasks = slices.Clone(fs.Escape.RetSlotParamMasks[:end])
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

	a.pf.hasPanicOnFault = a.pf.hasPanicOnFault || a.pf.caps.PluginHostOpenWorld || a.anyMissingReach ||
		a.funcReachable["runtime/debug.SetPanicOnFault"] ||
		a.funcReachable["runtime/debug.setPanicOnFault"]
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

	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		a.pf.pkgSliceHash[pkgPath] = a.pf.ComputeSliceHash(s, a.opts.BuildConfigSalt)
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
				}
			}
		}
	}
}
