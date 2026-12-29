package ipa

import (
	"slices"

	"github.com/xgo-dev/llgo/internal/goir"
)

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
				// while remaining independent of dead callees for SliceHash stability.
				a.pf.funcs[sym] = unknownFuncFacts
			}
		}
	}

	numFuncs := len(reachFuncs)
	funcID := make(map[string]int, numFuncs)
	for i, rec := range reachFuncs {
		funcID[rec.fs.Sym] = i
	}

	a.validImmutableGlobals = a.computeValidImmutableGlobals(reachFuncs)
	escRes := a.computeEscapeFacts(reachFuncs, funcID)

	var calledSlots []string
	if !a.opts.PluginHostOpenWorld {
		slotSet := make(map[string]struct{}, len(a.slotCalled)+len(a.slotHasEmbeddedDeleg))
		for sl := range a.slotCalled {
			slotSet[sl] = struct{}{}
		}
		for sl := range a.slotHasEmbeddedDeleg {
			slotSet[sl] = struct{}{}
		}
		calledSlots = make([]string, 0, len(slotSet))
		for sl := range slotSet {
			calledSlots = append(calledSlots, sl)
		}
		slices.Sort(calledSlots)
	}
	slotID := make(map[string]int, len(calledSlots))
	for i, sl := range calledSlots {
		slotID[sl] = i
	}

	funcSigIdx := a.collectClosedFuncSigs(reachFuncs, funcID, numFuncs+len(calledSlots), escRes.noEsc)
	sigIdxByKey := make(map[string]int, len(funcSigIdx.sigs))
	for i, sk := range funcSigIdx.sigs {
		sigIdxByKey[sk] = i
	}

	// Precompute slot delegation integer edges.
	slotDelegIDs := make([][]int, len(calledSlots))
	for si, sl := range calledSlots {
		if dset := a.slotDelegations[sl]; len(dset) > 0 {
			ids := make([]int, 0, len(dset))
			for emb := range dset {
				if esi, ok := slotID[emb]; ok && esi != si {
					ids = append(ids, esi)
				}
			}
			slices.Sort(ids)
			slotDelegIDs[si] = ids
		}
	}

	// 1. Solve whole-program atomic-operation reachability to resolve
	//    LoopsNoSuspendIfNoAtomicCall and LoopExitParamMask without
	//    misclassifying wrapped atomic spins.
	loopsNoSusp := a.solveLoopsNoSuspend(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey,
	)

	// 2. Solve MaySafepoint, MayPanic, MayRecover, and MayAlloc via flat O(V+E) CSR worklist.
	maySP, mayPanic, mayRecover, mayAlloc, slotPanic, slotRecover := a.solveSafepointAndPanic(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey,
	)
	if a.attrTrace != nil {
		a.recordAttrProvenance(reachFuncs, funcID, calledSlots, funcSigIdx)
	}

	// 3. Solve parametric and closure-factory MaySuspend fixed point.
	suspRes := a.solveParametricMaySuspend(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey, loopsNoSusp,
	)

	for si, sl := range calledSlots {
		a.slotMaySusp[sl] = suspRes.slotMaySusp[si]
		a.slotMayPanic[sl] = slotPanic[si]
		a.slotMayRecover[sl] = slotRecover[si]
	}

	// Public FuncSigMaySuspendForPkg / FuncSigMayPanicForPkg are queried by
	// downstream coro and LIR lowering passes for ALL OpCallIndirect and
	// indirect OpDeferPush sites of signature sk, including OpParam(k),
	// factory-captured, and non-escaping closure calls whose targets were
	// scoped out of global FuncValSigs during IPA. Include ScopedFuncValSigs
	// targets when publishing funcSigNoSuspend/funcSigNoPanic so coro lowering
	// never drops a suspend site and LIR lowering never adds false nounwind.
	scopedSigSusp := make(map[string]bool)
	scopedSigPanic := make(map[string]bool)
	for _, rec := range reachFuncs {
		for _, sv := range rec.fs.ScopedFuncValSigs {
			if sv.SigKey == "" {
				continue
			}
			tid, ok := funcID[sv.TargetSym]
			if !ok || suspRes.maySusp[tid] {
				scopedSigSusp[sv.SigKey] = true
			}
			if !ok || mayPanic[tid] {
				scopedSigPanic[sv.SigKey] = true
			}
		}
	}

	for gi, sk := range funcSigIdx.sigs {
		if !suspRes.sigMaySusp[gi] && !scopedSigSusp[sk] {
			if a.pf.funcSigNoSuspend == nil {
				a.pf.funcSigNoSuspend = make(map[string]bool)
			}
			a.pf.funcSigNoSuspend[sk] = true
		}
		if !mayPanic[numFuncs+len(calledSlots)+gi] && !scopedSigPanic[sk] {
			if a.pf.funcSigNoPanic == nil {
				a.pf.funcSigNoPanic = make(map[string]bool)
			}
			a.pf.funcSigNoPanic[sk] = true
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		ms := suspRes.maySusp[uid]
		sp := maySP[uid] || ms
		pureLeaf := !sp && (fs.IsLocallyPureLeaf() || isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)))
		a.pf.funcs[fs.Sym] = FuncFacts{
			reachable:         true,
			maySuspend:        ms,
			maySafepoint:      sp,
			mayPanic:          mayPanic[uid],
			mayRecover:        mayRecover[uid],
			mayAlloc:          mayAlloc[uid],
			noNormalSafepoint: pureLeaf,
			baseMaySuspend:    suspRes.baseMaySusp[uid],
			paramSuspendMask:  suspRes.paramSuspMask[uid],
			paramCount:        fs.ParamCount,
			escape:            escRes.summaryFor(uid, fs.Escape),
		}
	}
}

// computeValidImmutableGlobals determines which defining-package ImmutableGlobals
// candidates remain genuinely immutable across the entire reachable program.
// Any reachable function in any package writing or taking an escaping address
// of an unexported global (including generic instantiations and //go:linkname),
// or any assembly reference, disqualifies that global.
func (a *analyzeState) computeValidImmutableGlobals(reachFuncs []funcRecord) map[string]goir.ImmutableGlobalBinding {
	if a.opts.PluginHostOpenWorld || a.anyMissingReach {
		return nil
	}
	written := make(map[string]bool)
	for _, rec := range reachFuncs {
		for _, g := range rec.fs.WrittenUnexportedGlobals {
			written[g] = true
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		if r := a.pkgByPath[pkgPath].Reach; r != nil {
			for _, sym := range r.AsmRefs {
				written[sym] = true
			}
		}
	}
	valid := make(map[string]goir.ImmutableGlobalBinding)
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] || a.effectiveSharedStd[pkgPath] {
			continue
		}
		s := a.pkgByPath[pkgPath]
		if s == nil || len(s.ImmutableGlobals) == 0 {
			continue
		}
		initReach := a.pkgInitReachable[pkgPath]
		for _, b := range s.ImmutableGlobals {
			if written[b.Sym] {
				continue
			}
			if !initReach && b.Kind != goir.ImmutableGlobalNil {
				valid[b.Sym] = goir.ImmutableGlobalBinding{
					Sym:     b.Sym,
					Kind:    goir.ImmutableGlobalNil,
					IsIface: b.IsIface,
				}
				continue
			}
			valid[b.Sym] = b
		}
	}
	return valid
}

func (a *analyzeState) solveSafepointAndPanic(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
) (maySP []bool, mayPanic []bool, mayRecover []bool, mayAlloc []bool, slotPanic []bool, slotRecover []bool) {
	numFuncs := len(reachFuncs)
	slotBase := numFuncs
	sigBase := numFuncs + len(calledSlots)
	total := sigBase + len(funcSigIdx.sigs)

	maySP = make([]bool, total)
	mayPanic = make([]bool, total)
	mayRecover = make([]bool, total)
	mayAlloc = make([]bool, total)
	revDeg := make([]int, total)

	for si, sl := range calledSlots {
		nid := slotBase + si
		targets := a.sortedSlotTargets[sl]
		if a.slotHasEmbeddedDeleg[sl] {
			maySP[nid] = true
			mayPanic[nid] = true
			mayRecover[nid] = true
			mayAlloc[nid] = true
		}
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] {
			maySP[nid] = true
			mayPanic[nid] = true
			mayAlloc[nid] = true
			continue
		}
		for _, tgt := range targets {
			if tid, ok := funcID[tgt]; ok {
				revDeg[tid]++
			} else {
				maySP[nid] = true
				mayPanic[nid] = true
				mayRecover[nid] = true
				mayAlloc[nid] = true
			}
		}
		for _, esi := range slotDelegIDs[si] {
			revDeg[slotBase+esi]++
		}
	}
	for gi, sk := range funcSigIdx.sigs {
		nid := sigBase + gi
		maySP[nid] = true
		if funcSigIdx.unknown[sk] {
			mayPanic[nid] = true
			mayRecover[nid] = true
			mayAlloc[nid] = true
			continue
		}
		for _, tid := range funcSigIdx.targets[sk] {
			revDeg[tid]++
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) {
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
		dynIndirect := fs.HasIndirectCall ||
			fs.ParamCallMask != 0 || len(fs.ParamIfaceCalls) > 0 || len(fs.FactoryClosureCalls) > 0 ||
			fs.FactoryOwnerParamMask != 0 || len(fs.GlobalFuncCalls) > 0
		sp := fs.LocalSafepoint || fs.LocalSuspend || loopPoll || dynIndirect
		pan := fs.LocalMayPanic || s == nil || s.Reach == nil || dynIndirect
		recov := fs.LocalRecover || dynIndirect
		alloc := fs.LocalAlloc || dynIndirect

		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) {
				continue
			}
			if goir.IsNoReturnTrapSym(c) {
				sp = true
				if goir.IsDirectPanicTrapSym(c) {
					pan = true
				}
				continue
			}
			if cid, ok := funcID[c]; ok {
				revDeg[cid]++
			} else if isArchSIMDIntrinsic(c) {
				if isArchSIMDMayPanic(c) {
					pan = true
				}
			} else {
				sp = true
				pan = true
				recov = true
				alloc = true
			}
		}
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				sp = true
				pan = true
				recov = true
				alloc = true
			} else if si, ok := slotID[sl]; ok {
				revDeg[slotBase+si]++
			} else {
				sp = true
				pan = true
				recov = true
				alloc = true
			}
		}
		for _, pic := range fs.ParamIfaceCalls {
			if pic.SlotKey == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				sp = true
				pan = true
				recov = true
				alloc = true
			} else if si, ok := slotID[pic.SlotKey]; ok {
				revDeg[slotBase+si]++
			} else {
				sp = true
				pan = true
				recov = true
				alloc = true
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
				sp = true
				pan = true
				recov = true
				alloc = true
			} else if gi, ok := sigIdxByKey[sk]; ok {
				revDeg[sigBase+gi]++
			} else {
				sp = true
				pan = true
				recov = true
				alloc = true
			}
		}
		maySP[uid] = sp
		mayPanic[uid] = pan
		mayRecover[uid] = recov
		mayAlloc[uid] = alloc
	}

	revOff := make([]int, total+1)
	for i := range total {
		revOff[i+1] = revOff[i] + revDeg[i]
	}
	revEdges := make([]int, revOff[total])
	cur := make([]int, total)
	copy(cur, revOff[:total])
	addRev := func(src, dst int) {
		revEdges[cur[src]] = dst
		cur[src]++
	}

	for si, sl := range calledSlots {
		nid := slotBase + si
		for _, tgt := range a.sortedSlotTargets[sl] {
			if tid, ok := funcID[tgt]; ok {
				addRev(tid, nid)
			}
		}
		for _, esi := range slotDelegIDs[si] {
			addRev(slotBase+esi, nid)
		}
	}
	for gi, sk := range funcSigIdx.sigs {
		if funcSigIdx.unknown[sk] {
			continue
		}
		nid := sigBase + gi
		for _, tid := range funcSigIdx.targets[sk] {
			addRev(tid, nid)
		}
	}
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
				continue
			}
			if cid, ok := funcID[c]; ok {
				addRev(cid, uid)
			}
		}
		if !a.opts.PluginHostOpenWorld && !isShared {
			for _, sl := range fs.IfaceCallSlots {
				if si, ok := slotID[sl]; ok {
					addRev(slotBase+si, uid)
				}
			}
			for _, pic := range fs.ParamIfaceCalls {
				if si, ok := slotID[pic.SlotKey]; ok {
					addRev(slotBase+si, uid)
				}
			}
		}
		if funcSigIdx.enabled && !isShared && rec.pkgPath != "runtime" {
			for _, sk := range fs.IndirectCallSigs {
				if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
					continue
				}
				if gi, ok := sigIdxByKey[sk]; ok {
					addRev(sigBase+gi, uid)
				}
			}
		}
	}

	queue := make([]int, 0, total)
	inQueue := make([]bool, total)
	for id := range total {
		if maySP[id] || mayPanic[id] || mayRecover[id] || mayAlloc[id] {
			inQueue[id] = true
			queue = append(queue, id)
		}
	}
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		inQueue[nid] = false
		csp, cp, cr, ca := maySP[nid], mayPanic[nid], mayRecover[nid], mayAlloc[nid]
		for _, parent := range revEdges[revOff[nid]:revOff[nid+1]] {
			nsp := maySP[parent] || csp
			np := mayPanic[parent] || cp
			nr := mayRecover[parent] || cr
			na := mayAlloc[parent] || ca
			if nsp != maySP[parent] || np != mayPanic[parent] || nr != mayRecover[parent] || na != mayAlloc[parent] {
				maySP[parent] = nsp
				mayPanic[parent] = np
				mayRecover[parent] = nr
				mayAlloc[parent] = na
				if !inQueue[parent] {
					inQueue[parent] = true
					queue = append(queue, parent)
				}
			}
		}
	}
	return maySP[:numFuncs], mayPanic, mayRecover[:numFuncs], mayAlloc[:numFuncs],
		mayPanic[slotBase : slotBase+len(calledSlots)], mayRecover[slotBase : slotBase+len(calledSlots)]
}
