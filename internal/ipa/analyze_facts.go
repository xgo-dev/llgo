package ipa

import (
	"slices"
	"strings"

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

	totalNodes := numFuncs + len(calledSlots)
	maySusp := make([]bool, totalNodes)
	maySP := make([]bool, totalNodes)
	revDeg := make([]int, totalNodes)

	// Pass 1: seed initial monotone facts and count reverse-edge degrees for flat CSR.
	for i, sl := range calledSlots {
		sid := numFuncs + i
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 {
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
			}
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		isShared := a.effectiveSharedStd[rec.pkgPath]

		susp := fs.LocalSuspend || fs.HasIndirectCall
		sp := fs.LocalSafepoint || susp

		for _, callee := range fs.DirectCalls {
			if callee == "" {
				continue
			}
			if cid, ok := funcID[callee]; ok {
				revDeg[cid]++
			} else {
				// Unknown external callee: share unknownFuncFacts fallback.
				susp = true
				sp = true
			}
		}

		for _, sl := range fs.IfaceCallSlots {
			if sl == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				susp = true
				sp = true
				continue
			}
			if sid, ok := slotID[sl]; ok {
				revDeg[sid]++
			} else {
				susp = true
				sp = true
			}
		}

		maySusp[uid] = susp
		maySP[uid] = sp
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
	for uid, rec := range reachFuncs {
		fs := rec.fs
		isShared := a.effectiveSharedStd[rec.pkgPath]
		for _, callee := range fs.DirectCalls {
			if callee == "" {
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
	}

	queue := make([]int, 0, totalNodes)
	inQueue := make([]bool, totalNodes)
	for id := range totalNodes {
		if maySusp[id] || maySP[id] {
			inQueue[id] = true
			queue = append(queue, id)
		}
	}

	// Each node has two monotone boolean facts (maySusp, maySP) that only
	// transition false -> true, so each node is dequeued at most twice.
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		inQueue[nid] = false
		cs, csp := maySusp[nid], maySP[nid]
		for _, parent := range revEdges[revOff[nid]:revOff[nid+1]] {
			os, osp := maySusp[parent], maySP[parent]
			ns := os || cs
			nsp := osp || csp || cs
			if ns != os || nsp != osp {
				maySusp[parent] = ns
				maySP[parent] = nsp
				if !inQueue[parent] {
					inQueue[parent] = true
					queue = append(queue, parent)
				}
			}
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		sp := maySP[uid]
		a.pf.funcs[fs.Sym] = FuncFacts{
			reachable:         true,
			maySuspend:        maySusp[uid],
			maySafepoint:      sp,
			noNormalSafepoint: !sp && fs.IsLocallyPureLeaf(),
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
		switch len(targets) {
		case 1:
			sf.monoTarget = targets[0]
		case 2:
			sf.hasBi = true
			sf.biTargets = [2]string{targets[0], targets[1]}
		}
		anySusp := false
		for _, tgt := range targets {
			if a.pf.Func(tgt).MaySuspend() {
				anySusp = true
				break
			}
		}
		sf.noSuspend = !anySusp
		esc := a.pf.Func(targets[0]).Escape()
		for i := 1; i < len(targets) && esc.Known(); i++ {
			esc = meetEscape(esc, a.pf.Func(targets[i]).Escape())
		}
		sf.escape = esc
		a.pf.ifaceSlots[sl] = sf
	}
}

// normalizeReceiverType strips whitespace and optional outer parentheses from a
// concrete FactoryReturnType (e.g. "(*demo.Impl)" -> "*demo.Impl").
func normalizeReceiverType(receiverType string) string {
	typ := strings.TrimSpace(receiverType)
	if strings.HasPrefix(typ, "(") && strings.HasSuffix(typ, ")") && len(typ) > 2 {
		typ = typ[1 : len(typ)-1]
	}
	return typ
}

// parseMethodReceiver extracts the receiver type key and whether it is a
// pointer receiver from a concrete Go/LLGo method symbol without allocating:
//   - "(*pkg.T).M" -> (recv="*pkg.T", isPtr=true, ok=true)
//   - "(pkg.T).M"  -> (recv="pkg.T", isPtr=false, ok=true)
//   - "pkg.T.M"    -> (recv="pkg.T", isPtr=false, ok=true)
func parseMethodReceiver(methodSym string) (recv string, isPtr bool, ok bool) {
	if methodSym == "" {
		return "", false, false
	}
	if methodSym[0] == '(' {
		end := strings.LastIndex(methodSym, ").")
		if end <= 1 {
			return "", false, false
		}
		tail := methodSym[end+2:]
		if tail == "" || strings.ContainsAny(tail, "./()") {
			return "", false, false
		}
		recv = methodSym[1:end]
		return recv, strings.HasPrefix(recv, "*"), true
	}
	lastDot := strings.LastIndexByte(methodSym, '.')
	if lastDot <= 0 || lastDot+1 >= len(methodSym) {
		return "", false, false
	}
	tail := methodSym[lastDot+1:]
	if strings.ContainsAny(tail, "./()") {
		return "", false, false
	}
	recv = methodSym[:lastDot]
	return recv, false, true
}

func (a *analyzeState) buildFactoryMethods() {
	if a.opts.PluginHostOpenWorld || len(a.sortedSlotTargets) == 0 {
		return
	}
	byRetType := make(map[string][]string)
	wantedPromotedBase := make(map[string]bool)
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		for i := range s.Funcs {
			fs := &s.Funcs[i]
			if fs.Sym == "" || fs.FactoryReturnType == "" || !a.funcReachable[fs.Sym] {
				continue
			}
			rt := normalizeReceiverType(fs.FactoryReturnType)
			if rt == "" {
				continue
			}
			byRetType[rt] = append(byRetType[rt], fs.Sym)
			if strings.HasPrefix(rt, "*") && len(rt) > 1 {
				wantedPromotedBase[rt[1:]] = true
			}
		}
	}
	if len(byRetType) == 0 {
		return
	}

	sortedSlots := make([]string, 0, len(a.sortedSlotTargets))
	for sl := range a.sortedSlotTargets {
		sortedSlots = append(sortedSlots, sl)
	}
	slices.Sort(sortedSlots)

	// Inverted single-pass index over live interface slot targets keyed by
	// receiver type: avoids the |FactoryReturnTypes| x |Slots| Cartesian product
	// and performs zero short-string allocations while scanning targets.
	type slotMatch struct {
		slot   string
		method string
		count  int
	}
	appendMatch := func(m map[string][]slotMatch, key, sl, method string) {
		list := m[key]
		if n := len(list); n > 0 && list[n-1].slot == sl {
			list[n-1].count++
			return
		}
		m[key] = append(list, slotMatch{slot: sl, method: method, count: 1})
	}

	exactByRecv := make(map[string][]slotMatch, len(byRetType))
	promotedByBase := make(map[string][]slotMatch, len(wantedPromotedBase))
	for _, sl := range sortedSlots {
		for _, m := range a.sortedSlotTargets[sl] {
			recv, isPtr, ok := parseMethodReceiver(m)
			if !ok {
				continue
			}
			if _, want := byRetType[recv]; want {
				appendMatch(exactByRecv, recv, sl, m)
			}
			if !isPtr && wantedPromotedBase[recv] {
				appendMatch(promotedByBase, recv, sl, m)
			}
		}
	}

	retTypes := make([]string, 0, len(byRetType))
	for rt := range byRetType {
		retTypes = append(retTypes, rt)
	}
	slices.Sort(retTypes)

	factoryMethods := make(map[FactoryKey]string)
	for _, rt := range retTypes {
		callSyms := byRetType[rt]
		exacts := exactByRecv[rt]
		var exactSlots map[string]struct{}
		if strings.HasPrefix(rt, "*") && len(exacts) > 0 && len(promotedByBase[rt[1:]]) > 0 {
			exactSlots = make(map[string]struct{}, len(exacts))
			for _, em := range exacts {
				exactSlots[em.slot] = struct{}{}
			}
		}
		for _, em := range exacts {
			if em.count != 1 {
				continue
			}
			for _, callSym := range callSyms {
				factoryMethods[FactoryKey{CallSym: callSym, SlotKey: em.slot}] = em.method
			}
		}
		if strings.HasPrefix(rt, "*") && len(rt) > 1 {
			for _, pm := range promotedByBase[rt[1:]] {
				if pm.count != 1 {
					continue
				}
				if _, shadowed := exactSlots[pm.slot]; shadowed {
					continue
				}
				for _, callSym := range callSyms {
					factoryMethods[FactoryKey{CallSym: callSym, SlotKey: pm.slot}] = pm.method
				}
			}
		}
	}
	if len(factoryMethods) > 0 {
		a.pf.factoryMethods = factoryMethods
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
	if a.pf.caps.UsesReflect || a.pf.caps.RuntimeInitFlags&goir.UsesConcurrency != 0 {
		a.pf.caps.RuntimeInitFlags |= goir.UsesPanic | goir.UsesAlloc
	}

	for _, pkgPath := range a.sortedPkgPaths {
		s := a.pkgByPath[pkgPath]
		a.pf.pkgSliceHash[pkgPath] = a.pf.ComputeSliceHash(s, a.opts.BuildConfigSalt)
	}
}
