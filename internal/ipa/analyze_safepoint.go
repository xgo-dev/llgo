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

	// 2. Solve MaySafepoint and MayPanic via flat O(V+E) CSR worklist.
	maySP, mayPanic, slotPanic := a.solveSafepointAndPanic(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey,
	)

	// 3. Solve parametric, closure-factory, and short-mutex MaySuspend fixed point.
	suspRes := a.solveParametricMaySuspend(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey, loopsNoSusp,
	)

	for si, sl := range calledSlots {
		a.slotMaySusp[sl] = suspRes.slotMaySusp[si]
		a.slotMayPanic[sl] = slotPanic[si]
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
			reachable:           true,
			maySuspend:          ms,
			maySafepoint:        sp,
			mayPanic:            mayPanic[uid],
			noNormalSafepoint:   pureLeaf,
			baseMaySuspend:      suspRes.baseMaySusp[uid],
			paramSuspendMask:    suspRes.paramSuspMask[uid],
			shortMutexNoSuspend: suspRes.shortMutexNoSusp[uid],
			shortMutexParamWrap: suspRes.shortMutexParamWrap[uid],
			escape:              escRes.summaryFor(uid, fs.Escape),
		}
	}
}

func (a *analyzeState) solveSafepointAndPanic(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
) (maySP []bool, mayPanic []bool, slotPanic []bool) {
	numFuncs := len(reachFuncs)
	slotBase := numFuncs
	sigBase := numFuncs + len(calledSlots)
	total := sigBase + len(funcSigIdx.sigs)

	maySP = make([]bool, total)
	mayPanic = make([]bool, total)
	revDeg := make([]int, total)

	for si, sl := range calledSlots {
		nid := slotBase + si
		targets := a.sortedSlotTargets[sl]
		if a.slotHasEmbeddedDeleg[sl] {
			maySP[nid] = true
			mayPanic[nid] = true
		}
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] {
			maySP[nid] = true
			mayPanic[nid] = true
			continue
		}
		for _, tgt := range targets {
			if tid, ok := funcID[tgt]; ok {
				revDeg[tid]++
			} else {
				maySP[nid] = true
				mayPanic[nid] = true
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
		sp := fs.LocalSafepoint || fs.LocalSuspend || fs.HasIndirectCall || loopPoll ||
			fs.ParamCallMask != 0 || len(fs.ParamIfaceCalls) > 0 || len(fs.FactoryClosureCalls) > 0 || fs.FactoryOwnerParamMask != 0
		pan := fs.LocalMayPanic || fs.HasIndirectCall || s == nil || s.Reach == nil ||
			fs.ParamCallMask != 0 || len(fs.ParamIfaceCalls) > 0 || len(fs.FactoryClosureCalls) > 0 || fs.FactoryOwnerParamMask != 0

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
			}
		}
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				sp = true
				pan = true
			} else if si, ok := slotID[sl]; ok {
				revDeg[slotBase+si]++
			} else {
				sp = true
				pan = true
			}
		}
		for _, pic := range fs.ParamIfaceCalls {
			if pic.SlotKey == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				sp = true
				pan = true
			} else if si, ok := slotID[pic.SlotKey]; ok {
				revDeg[slotBase+si]++
			} else {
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
				sp = true
				pan = true
			} else if gi, ok := sigIdxByKey[sk]; ok {
				revDeg[sigBase+gi]++
			} else {
				sp = true
				pan = true
			}
		}
		maySP[uid] = sp
		mayPanic[uid] = pan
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
		if maySP[id] || mayPanic[id] {
			inQueue[id] = true
			queue = append(queue, id)
		}
	}
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		inQueue[nid] = false
		csp, cp := maySP[nid], mayPanic[nid]
		for _, parent := range revEdges[revOff[nid]:revOff[nid+1]] {
			nsp := maySP[parent] || csp
			np := mayPanic[parent] || cp
			if nsp != maySP[parent] || np != mayPanic[parent] {
				maySP[parent] = nsp
				mayPanic[parent] = np
				if !inQueue[parent] {
					inQueue[parent] = true
					queue = append(queue, parent)
				}
			}
		}
	}
	return maySP[:numFuncs], mayPanic, mayPanic[slotBase : slotBase+len(calledSlots)]
}

const (
	shortLockKindMutex   uint8 = 1 << 0
	shortLockKindRWRead  uint8 = 1 << 1
	shortLockKindRWWrite uint8 = 1 << 2
)

func isMutexLockSym(sym string) bool {
	return sym == "(*sync.Mutex).Lock" ||
		sym == "(*internal/sync.Mutex).Lock" ||
		sym == "(*internal/sync.Mutex).lockSlow"
}

func isMutexUnlockSym(sym string) bool {
	return sym == "(*sync.Mutex).Unlock" ||
		sym == "(*internal/sync.Mutex).Unlock" ||
		sym == "(*internal/sync.Mutex).unlockSlow"
}

func isRWMutexRLockSym(sym string) bool {
	return sym == "(*sync.RWMutex).RLock" || sym == "sync.runtime_SemacquireRWMutexR"
}

func isRWMutexRUnlockSym(sym string) bool {
	return sym == "(*sync.RWMutex).RUnlock" || sym == "(*sync.RWMutex).rUnlockSlow"
}

func isRWMutexWLockSym(sym string) bool {
	return sym == "(*sync.RWMutex).Lock" || sym == "sync.runtime_SemacquireRWMutex"
}

func isRWMutexWUnlockSym(sym string) bool {
	return sym == "(*sync.RWMutex).Unlock"
}

func pairedMutexLockMask(fs *goir.FuncSummary) uint8 {
	var hasMuL, hasMuU, hasRL, hasRU, hasWL, hasWU bool
	for _, c := range fs.DirectCalls {
		switch {
		case isMutexLockSym(c):
			hasMuL = true
		case isMutexUnlockSym(c):
			hasMuU = true
		case isRWMutexRLockSym(c):
			hasRL = true
		case isRWMutexRUnlockSym(c):
			hasRU = true
		case isRWMutexWLockSym(c):
			hasWL = true
		case isRWMutexWUnlockSym(c):
			hasWU = true
		}
	}
	var mask uint8
	if hasMuL && hasMuU {
		mask |= shortLockKindMutex
	}
	if hasRL && hasRU {
		mask |= shortLockKindRWRead
	}
	if hasWL && hasWU {
		mask |= shortLockKindRWWrite
	}
	return mask
}

func isPairedLockSymFor(mask uint8, sym string) bool {
	if mask == 0 {
		return false
	}
	if mask&shortLockKindMutex != 0 && isMutexLockSym(sym) {
		return true
	}
	if mask&shortLockKindRWRead != 0 && isRWMutexRLockSym(sym) {
		return true
	}
	if mask&shortLockKindRWWrite != 0 && isRWMutexWLockSym(sym) {
		return true
	}
	return false
}

func isSyncLockPrimitiveSym(sym string) bool {
	return len(sym) > 0 && (hasPrefix(sym, "(*sync.Mutex).") ||
		hasPrefix(sym, "(*internal/sync.Mutex).") ||
		hasPrefix(sym, "(*sync.RWMutex).") ||
		hasPrefix(sym, "(*sync.rlocker).") ||
		hasPrefix(sym, "sync.runtime_Semacquire") ||
		hasPrefix(sym, "internal/sync.runtime_Semacquire"))
}

func hasPrefix(s, p string) bool {
	return len(s) >= len(p) && s[:len(p)] == p
}

func (a *analyzeState) isShortMutexEligibleFunc(pkgPath, sym string) bool {
	if a.opts.PluginHostOpenWorld || a.anyMissingReach || a.effectiveSharedStd[pkgPath] {
		return false
	}
	switch pkgPath {
	case "", "runtime", "internal/poll", "testing", "testing/synctest", "internal/synctest":
		return false
	}
	return !isSyncLockPrimitiveSym(sym)
}

// propagateCallFacts solves whole-program escape, atomic-call reachability,
// MaySafepoint, MayPanic, and parametric/short-mutex/closure-factory MaySuspend
// over frozen L2 RawSummary metadata.
