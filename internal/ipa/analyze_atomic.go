package ipa

import "github.com/xgo-dev/llgo/internal/goir"

// isRuntimeSyncPollSym reports whether a package-runtime symbol explicitly
// observes or drives global scheduler/GC state in a way user code may poll in
// a spin-wait loop (e.g. `for runtime.NumGoroutine() > 1 {}`). Internal runtime
// infrastructure locks and caches (allocator, PC-to-line cache, runtime.Frames)
// are excluded so user iterator loops that allocate or walk stack frames are
// not misclassified as atomic spin-waits.
func isRuntimeSyncPollSym(sym string) bool {
	return sym == "runtime.NumGoroutine" || sym == "runtime.GC" || sym == "runtime.ReadMemStats"
}

// paramCallMeta holds shared per-function callback/parameter metadata built
// once in propagateCallFacts and reused by both computeParamArgMayAtomic and
// maySuspendSolver.
type paramCallMeta struct {
	a                *analyzeState
	reachFuncs       []funcRecord
	funcID           map[string]int
	funcSigIdx       closedFuncSigIndex
	dynCalled        []bool
	paramSigID       []map[uint8]int
	paramEdgeCallees []map[int]bool
}

func (m *paramCallMeta) resolveStaticSym(sa goir.ParamStaticArg) (string, bool) {
	if !sa.IsFactoryRet {
		return sa.TargetSym, true
	}
	if fid, ok := m.funcID[sa.TargetSym]; ok {
		ffs := m.reachFuncs[fid].fs
		if ffs.FactoryClosureSym != "" && ffs.FactoryClosureParamMask == 0 {
			return ffs.FactoryClosureSym, true
		}
	}
	return "", false
}

func (m *paramCallMeta) paramSigFlag(uid int, pIdx uint8, sigFlags []bool) (bool, string) {
	if !m.funcSigIdx.enabled || m.a.effectiveSharedStd[m.reachFuncs[uid].pkgPath] || m.reachFuncs[uid].pkgPath == "runtime" {
		return true, ""
	}
	pm := m.paramSigID[uid]
	if pm == nil {
		return true, ""
	}
	gi, ok := pm[pIdx]
	if !ok || gi < 0 {
		return true, ""
	}
	return sigFlags[gi], m.funcSigIdx.sigs[gi]
}

func (a *analyzeState) buildParamCallMeta(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
) paramCallMeta {
	numFuncs := len(reachFuncs)
	meta := paramCallMeta{
		a:                a,
		reachFuncs:       reachFuncs,
		funcID:           funcID,
		funcSigIdx:       funcSigIdx,
		dynCalled:        make([]bool, numFuncs),
		paramSigID:       make([]map[uint8]int, numFuncs),
		paramEdgeCallees: make([]map[int]bool, numFuncs),
	}
	markDyn := func(sym string) {
		if tid, ok := funcID[sym]; ok {
			meta.dynCalled[tid] = true
		}
	}
	markStaticArgs := func(args []goir.ParamStaticArg) {
		for _, sa := range args {
			if sym, ok := meta.resolveStaticSym(sa); ok {
				markDyn(sym)
			}
		}
	}

	for _, sl := range calledSlots {
		for _, tgt := range a.sortedSlotTargets[sl] {
			markDyn(tgt)
		}
	}
	for _, sk := range funcSigIdx.sigs {
		for _, tid := range funcSigIdx.targets[sk] {
			meta.dynCalled[tid] = true
		}
	}

	for uid, rec := range reachFuncs {
		fs := rec.fs
		for _, fvt := range fs.FuncValSigs {
			markDyn(fvt.TargetSym)
		}
		for _, sv := range fs.ScopedFuncValSigs {
			if sv.Callee != "" {
				markDyn(sv.TargetSym)
			}
		}
		for _, e := range fs.ParamCallEdges {
			markStaticArgs(e.StaticArgs)
		}
		for _, fc := range fs.FactoryClosureCalls {
			markStaticArgs(fc.FactoryEdge.StaticArgs)
			markStaticArgs(fc.CallArgs.StaticArgs)
		}
		for _, gc := range fs.GlobalFuncCalls {
			markStaticArgs(gc.CallArgs.StaticArgs)
			if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && b.Kind == goir.ImmutableGlobalFactory {
				markStaticArgs(b.FactoryEdge.StaticArgs)
			}
		}
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		if fs.IsRoot || fs.IsDecl || a.effectiveSharedStd[rec.pkgPath] || a.isOpenIfaceWorld() || a.anyMissingReach ||
			(a.allMTActivated && a.isReflectCallableMethod(fs)) {
			meta.dynCalled[uid] = true
		}
		if len(fs.ParamCallSigs) > 0 {
			m := make(map[uint8]int, len(fs.ParamCallSigs))
			for _, ps := range fs.ParamCallSigs {
				if gi, ok := sigIdxByKey[ps.SigKey]; ok {
					m[ps.ParamIdx] = gi
				} else {
					m[ps.ParamIdx] = -1
				}
			}
			meta.paramSigID[uid] = m
		}
		if len(fs.ParamCallEdges) > 0 {
			m := make(map[int]bool, len(fs.ParamCallEdges))
			for _, e := range fs.ParamCallEdges {
				if cid, ok := funcID[e.Callee]; ok {
					m[cid] = true
				}
			}
			meta.paramEdgeCallees[uid] = m
		}
	}
	for _, pkgPath := range a.sortedPkgPaths {
		if !a.pkgReachable[pkgPath] {
			continue
		}
		if pkg := a.pkgByPath[pkgPath]; pkg != nil && pkg.Reach != nil {
			for _, sym := range pkg.Reach.AsmRefs {
				markDyn(sym)
			}
			for gSym, list := range pkg.Reach.GlobalFuncValSigs {
				if !a.symReachable[gSym] {
					continue
				}
				for _, fvt := range list {
					markDyn(fvt.TargetSym)
				}
			}
		}
	}

	// Backward-propagate ParamCallSigs across forwarding edges so multi-level
	// wrappers inherit exact signature lookup for dynamic args.
	for fwdChanged := true; fwdChanged; {
		fwdChanged = false
		for uid, rec := range reachFuncs {
			for _, e := range rec.fs.ParamCallEdges {
				cid, ok := funcID[e.Callee]
				if !ok || meta.paramSigID[cid] == nil {
					continue
				}
				for _, pf := range e.ForwardParams {
					gi, okSig := meta.paramSigID[cid][pf.CalleeParam]
					if !okSig {
						continue
					}
					if meta.paramSigID[uid] == nil {
						meta.paramSigID[uid] = make(map[uint8]int)
					}
					if prev, exists := meta.paramSigID[uid][pf.CallerParam]; !exists {
						meta.paramSigID[uid][pf.CallerParam] = gi
						fwdChanged = true
					} else if prev != gi && prev >= 0 {
						meta.paramSigID[uid][pf.CallerParam] = -1
						fwdChanged = true
					}
				}
			}
		}
	}
	return meta
}

func (a *analyzeState) computeMayAtomic(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
) (mayAtFuncs []bool, mayAtSigs []bool) {
	numFuncs := len(reachFuncs)
	slotBase := numFuncs
	sigBase := numFuncs + len(calledSlots)
	total := sigBase + len(funcSigIdx.sigs)

	mayAt := make([]bool, total)
	pairs := make([]revEdgePair, 0, total*2)
	addRev := func(src, dst int) {
		pairs = append(pairs, revEdgePair{src: int32(src), dst: int32(dst)})
	}

	for si, sl := range calledSlots {
		nid := slotBase + si
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] && a.anyMissingReach {
			mayAt[nid] = true
		}
		for _, tgt := range targets {
			if tid, ok := funcID[tgt]; ok {
				addRev(tid, nid)
			} else {
				mayAt[nid] = true
			}
		}
		for _, esi := range slotDelegIDs[si] {
			addRev(slotBase+esi, nid)
		}
	}
	for gi, sk := range funcSigIdx.sigs {
		nid := sigBase + gi
		if funcSigIdx.unknown[sk] {
			mayAt[nid] = true
			continue
		}
		for _, tid := range funcSigIdx.targets[sk] {
			addRev(tid, nid)
		}
	}
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		if rec.pkgPath == "runtime" {
			if isRuntimeSyncPollSym(fs.Sym) {
				mayAt[uid] = true
			}
			continue
		}
		if fs.HasAtomicOp || fs.HasIndirectCall || fs.FactoryOwnerParamMask != 0 {
			mayAt[uid] = true
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]
		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
				continue
			}
			if cid, ok := funcID[c]; ok {
				addRev(cid, uid)
			} else if !isArchSIMDIntrinsic(c) {
				mayAt[uid] = true
			}
		}
		var globalNilIfaceSlots map[string]bool
		if len(fs.GlobalIfaceCalls) > 0 && !a.isOpenIfaceWorld() && !isShared {
			allNilBySlot := make(map[string]bool, len(fs.GlobalIfaceCalls))
			for _, gi := range fs.GlobalIfaceCalls {
				b, ok := a.validImmutableGlobals[gi.GlobalSym]
				isNil := ok && b.IsIface && b.Kind == goir.ImmutableGlobalNil
				if prev, exists := allNilBySlot[gi.SlotKey]; exists {
					allNilBySlot[gi.SlotKey] = prev && isNil
				} else {
					allNilBySlot[gi.SlotKey] = isNil
				}
			}
			for sl, ok := range allNilBySlot {
				if ok {
					if globalNilIfaceSlots == nil {
						globalNilIfaceSlots = make(map[string]bool)
					}
					globalNilIfaceSlots[sl] = true
				}
			}
		}
		visitIfaceSlot := func(sl string) {
			if sl == "" {
				return
			}
			if a.isOpenIfaceWorld() || isShared {
				mayAt[uid] = true
			} else if si, ok := slotID[sl]; ok {
				addRev(slotBase+si, uid)
			} else {
				mayAt[uid] = true
			}
		}
		for _, sl := range fs.IfaceCallSlots {
			if !globalNilIfaceSlots[sl] {
				visitIfaceSlot(sl)
			}
		}
		for _, pic := range fs.ParamIfaceCalls {
			visitIfaceSlot(pic.SlotKey)
		}
		visitSig := func(sk string) {
			if !funcSigIdx.enabled || isShared || sk == "" {
				mayAt[uid] = true
			} else if gi, ok := sigIdxByKey[sk]; ok {
				addRev(sigBase+gi, uid)
			} else {
				mayAt[uid] = true
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				continue
			}
			visitSig(sk)
		}
		for _, ps := range fs.ParamCallSigs {
			if ps.SigKey != "" {
				visitSig(ps.SigKey)
			}
		}
		for _, fc := range fs.FactoryClosureCalls {
			if fid, ok := funcID[fc.FactoryEdge.Callee]; ok {
				if c1 := reachFuncs[fid].fs.FactoryClosureSym; c1 != "" {
					if c1ID, okC := funcID[c1]; okC {
						addRev(c1ID, uid)
						continue
					}
				}
			}
			visitSig(fc.CallArgs.Callee)
		}
		for _, gc := range fs.GlobalFuncCalls {
			if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && !isShared {
				switch b.Kind {
				case goir.ImmutableGlobalNil:
					continue
				case goir.ImmutableGlobalFunc:
					if cid, okC := funcID[b.StaticSym]; okC {
						addRev(cid, uid)
					} else {
						mayAt[uid] = true
					}
					continue
				case goir.ImmutableGlobalFactory:
					if fid, okF := funcID[b.FactoryEdge.Callee]; okF {
						if c1 := reachFuncs[fid].fs.FactoryClosureSym; c1 != "" {
							if c1ID, okC := funcID[c1]; okC {
								addRev(c1ID, uid)
								continue
							}
						}
					}
				}
			}
			visitSig(gc.SigKey)
		}
	}

	csr := buildRevCSR(total, pairs)
	queue := make([]int, 0, total)
	for id := range total {
		if mayAt[id] {
			queue = append(queue, id)
		}
	}
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		for _, p32 := range csr.parents(nid) {
			parent := int(p32)
			if !mayAt[parent] {
				mayAt[parent] = true
				queue = append(queue, parent)
			}
		}
	}
	if a.diag != nil {
		a.recordAtomicDiag(reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey, mayAt, pairs)
	}
	return mayAt[:numFuncs], mayAt[sigBase : sigBase+len(funcSigIdx.sigs)]
}

func (a *analyzeState) solveLoopsNoSuspend(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	paramMeta *paramCallMeta,
) []bool {
	numFuncs := len(reachFuncs)
	mayAtFuncs, mayAtSigs := a.computeMayAtomic(
		reachFuncs, funcID, calledSlots, slotID, slotDelegIDs, funcSigIdx, sigIdxByKey,
	)

	// Determine whether any caller passes a mayAtomic callback into any
	// LoopExitParamMask slot (e.g. `retry(func() bool { return stop.Load() })`
	// vs `os.ignoringEINTR(syscall.Open)`).
	needParamAtomic := false
	for _, rec := range reachFuncs {
		if rec.fs.LoopsNoSuspendIfNoAtomicCall && !rec.fs.LoopExitDynamic && rec.fs.LoopExitParamMask != 0 {
			needParamAtomic = true
			break
		}
	}
	var paramArgMayAtomic []uint64
	if needParamAtomic {
		paramArgMayAtomic = a.computeParamArgMayAtomic(reachFuncs, funcID, paramMeta, mayAtFuncs, mayAtSigs)
	}

	loopsNoSusp := make([]bool, numFuncs)
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if fs.LoopsNoSuspend {
			loopsNoSusp[uid] = true
			continue
		}
		if fs.LoopsNoSuspendIfNoAtomicCall && !fs.LoopExitDynamic {
			allNoAtomic := true
			for _, c := range fs.LoopExitDirectCalls {
				cid, ok := funcID[c]
				if !ok || mayAtFuncs[cid] {
					allNoAtomic = false
					break
				}
			}
			if allNoAtomic && fs.LoopExitParamMask != 0 {
				if paramArgMayAtomic == nil || paramArgMayAtomic[uid]&fs.LoopExitParamMask != 0 {
					allNoAtomic = false
				}
			}
			loopsNoSusp[uid] = allNoAtomic
		}
	}
	return loopsNoSusp
}

func (a *analyzeState) computeParamArgMayAtomic(
	reachFuncs []funcRecord,
	funcID map[string]int,
	paramMeta *paramCallMeta,
	mayAtFuncs []bool,
	mayAtSigs []bool,
) []uint64 {
	numFuncs := len(reachFuncs)
	paramArgAt := make([]uint64, numFuncs)
	paramSigAt := func(uid int, pIdx uint8) bool {
		at, _ := paramMeta.paramSigFlag(uid, pIdx, mayAtSigs)
		return at
	}

	// Track which parameter bits matter for loop-exit atomic checking (seeded from
	// LoopExitParamMask and propagated backward along ForwardParams).
	watchMask := make([]uint64, numFuncs)
	for uid, rec := range reachFuncs {
		watchMask[uid] = rec.fs.LoopExitParamMask
	}
	for changed := true; changed; {
		changed = false
		for uid, rec := range reachFuncs {
			for _, e := range rec.fs.ParamCallEdges {
				cid, ok := funcID[e.Callee]
				if !ok || watchMask[cid] == 0 {
					continue
				}
				for _, pf := range e.ForwardParams {
					if watchMask[cid]&(1<<pf.CalleeParam) != 0 {
						bit := uint64(1) << pf.CallerParam
						if watchMask[uid]&bit == 0 {
							watchMask[uid] |= bit
							changed = true
						}
					}
				}
			}
		}
	}

	// Propagate actual mayAtomic arguments forward into watchMask bits.
	for changed := true; changed; {
		changed = false
		for uid, rec := range reachFuncs {
			fs := rec.fs
			if paramMeta.dynCalled[uid] && watchMask[uid] != 0 {
				m := watchMask[uid]
				for k := uint8(0); m != 0 && k < 64; k++ {
					bit := uint64(1) << k
					if m&bit == 0 {
						continue
					}
					m &^= bit
					if paramArgAt[uid]&bit == 0 && paramSigAt(uid, k) {
						paramArgAt[uid] |= bit
						changed = true
					}
				}
			}
			peMap := paramMeta.paramEdgeCallees[uid]
			for _, c := range fs.DirectCalls {
				cid, ok := funcID[c]
				if !ok || peMap[cid] || watchMask[cid] == 0 {
					continue
				}
				if paramArgAt[cid]|watchMask[cid] != paramArgAt[cid] {
					paramArgAt[cid] |= watchMask[cid]
					changed = true
				}
			}
			for _, e := range fs.ParamCallEdges {
				cid, ok := funcID[e.Callee]
				if !ok || watchMask[cid] == 0 {
					continue
				}
				m := watchMask[cid]
				for j := uint8(0); m != 0 && j < 64; j++ {
					bit := uint64(1) << j
					if m&bit == 0 || paramArgAt[cid]&bit != 0 {
						m &^= bit
						continue
					}
					m &^= bit
					if sa, hasStatic := findStaticArg(e.StaticArgs, j); hasStatic {
						if sa.TargetSym == "" {
							continue
						}
						target, resolved := paramMeta.resolveStaticSym(sa)
						if !resolved {
							if paramSigAt(cid, j) {
								paramArgAt[cid] |= bit
								changed = true
							}
							continue
						}
						tid, okT := funcID[target]
						if !okT || mayAtFuncs[tid] {
							paramArgAt[cid] |= bit
							changed = true
						}
					} else if pf, hasFwd := findForwardParam(e.ForwardParams, j); hasFwd {
						if paramArgAt[uid]&(1<<pf.CallerParam) != 0 {
							paramArgAt[cid] |= bit
							changed = true
						}
					} else if paramSigAt(cid, j) {
						paramArgAt[cid] |= bit
						changed = true
					}
				}
			}
		}
	}
	return paramArgAt
}
