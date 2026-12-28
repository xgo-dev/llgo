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
	revDeg := make([]int, total)

	for si, sl := range calledSlots {
		nid := slotBase + si
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] && a.anyMissingReach {
			mayAt[nid] = true
		}
		for _, tgt := range targets {
			if tid, ok := funcID[tgt]; ok {
				revDeg[tid]++
			} else {
				mayAt[nid] = true
			}
		}
		for _, esi := range slotDelegIDs[si] {
			revDeg[slotBase+esi]++
		}
	}
	for gi, sk := range funcSigIdx.sigs {
		nid := sigBase + gi
		if funcSigIdx.unknown[sk] {
			mayAt[nid] = true
			continue
		}
		for _, tid := range funcSigIdx.targets[sk] {
			revDeg[tid]++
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
				revDeg[cid]++
			} else if !isArchSIMDIntrinsic(c) {
				mayAt[uid] = true
			}
		}
		var globalNilIfaceSlots map[string]bool
		if len(fs.GlobalIfaceCalls) > 0 && !a.opts.PluginHostOpenWorld && !isShared {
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
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" || globalNilIfaceSlots[sl] {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				mayAt[uid] = true
			} else if si, ok := slotID[sl]; ok {
				revDeg[slotBase+si]++
			} else {
				mayAt[uid] = true
			}
		}
		for _, pic := range fs.ParamIfaceCalls {
			if pic.SlotKey == "" {
				continue
			}
			if a.opts.PluginHostOpenWorld || isShared {
				mayAt[uid] = true
			} else if si, ok := slotID[pic.SlotKey]; ok {
				revDeg[slotBase+si]++
			} else {
				mayAt[uid] = true
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				continue
			}
			if !funcSigIdx.enabled || isShared {
				mayAt[uid] = true
			} else if gi, ok := sigIdxByKey[sk]; ok {
				revDeg[sigBase+gi]++
			} else {
				mayAt[uid] = true
			}
		}
		for _, ps := range fs.ParamCallSigs {
			if ps.SigKey == "" {
				continue
			}
			if !funcSigIdx.enabled || isShared {
				mayAt[uid] = true
			} else if gi, ok := sigIdxByKey[ps.SigKey]; ok {
				revDeg[sigBase+gi]++
			} else {
				mayAt[uid] = true
			}
		}
		for _, fc := range fs.FactoryClosureCalls {
			if fid, ok := funcID[fc.FactoryEdge.Callee]; ok {
				if c1 := reachFuncs[fid].fs.FactoryClosureSym; c1 != "" {
					if c1ID, okC := funcID[c1]; okC {
						revDeg[c1ID]++
						continue
					}
				}
			}
			if !funcSigIdx.enabled || isShared || fc.CallArgs.Callee == "" {
				mayAt[uid] = true
			} else if gi, ok := sigIdxByKey[fc.CallArgs.Callee]; ok {
				revDeg[sigBase+gi]++
			} else {
				mayAt[uid] = true
			}
		}
		for _, gc := range fs.GlobalFuncCalls {
			if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && !isShared {
				switch b.Kind {
				case goir.ImmutableGlobalNil:
					continue
				case goir.ImmutableGlobalFunc:
					if cid, okC := funcID[b.StaticSym]; okC {
						revDeg[cid]++
					} else {
						mayAt[uid] = true
					}
					continue
				case goir.ImmutableGlobalFactory:
					if fid, okF := funcID[b.FactoryEdge.Callee]; okF {
						if c1 := reachFuncs[fid].fs.FactoryClosureSym; c1 != "" {
							if c1ID, okC := funcID[c1]; okC {
								revDeg[c1ID]++
								continue
							}
						}
					}
				}
			}
			if !funcSigIdx.enabled || isShared || gc.SigKey == "" {
				mayAt[uid] = true
			} else if gi, ok := sigIdxByKey[gc.SigKey]; ok {
				revDeg[sigBase+gi]++
			} else {
				mayAt[uid] = true
			}
		}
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
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) || rec.pkgPath == "runtime" {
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
			var globalNilIfaceSlots map[string]bool
			if len(fs.GlobalIfaceCalls) > 0 {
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
			for _, sl := range fs.IfaceCallSlots {
				if globalNilIfaceSlots[sl] {
					continue
				}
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
		if funcSigIdx.enabled && !isShared {
			for _, sk := range fs.IndirectCallSigs {
				if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
					continue
				}
				if gi, ok := sigIdxByKey[sk]; ok {
					addRev(sigBase+gi, uid)
				}
			}
			for _, ps := range fs.ParamCallSigs {
				if gi, ok := sigIdxByKey[ps.SigKey]; ok {
					addRev(sigBase+gi, uid)
				}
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
			if funcSigIdx.enabled && !isShared && fc.CallArgs.Callee != "" {
				if gi, ok := sigIdxByKey[fc.CallArgs.Callee]; ok {
					addRev(sigBase+gi, uid)
				}
			}
		}
		for _, gc := range fs.GlobalFuncCalls {
			if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && !isShared {
				switch b.Kind {
				case goir.ImmutableGlobalNil:
					continue
				case goir.ImmutableGlobalFunc:
					if cid, okC := funcID[b.StaticSym]; okC {
						addRev(cid, uid)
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
			if funcSigIdx.enabled && !isShared && gc.SigKey != "" {
				if gi, ok := sigIdxByKey[gc.SigKey]; ok {
					addRev(sigBase+gi, uid)
				}
			}
		}
	}

	queue := make([]int, 0, total)
	for id := range total {
		if mayAt[id] {
			queue = append(queue, id)
		}
	}
	for head := 0; head < len(queue); head++ {
		nid := queue[head]
		for _, parent := range revEdges[revOff[nid]:revOff[nid+1]] {
			if !mayAt[parent] {
				mayAt[parent] = true
				queue = append(queue, parent)
			}
		}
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
		paramArgMayAtomic = a.computeParamArgMayAtomic(reachFuncs, funcID, calledSlots, funcSigIdx, sigIdxByKey, mayAtFuncs, mayAtSigs)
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
	calledSlots []string,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	mayAtFuncs []bool,
	mayAtSigs []bool,
) []uint64 {
	numFuncs := len(reachFuncs)
	paramArgAt := make([]uint64, numFuncs)
	paramSigID := make([]map[uint8]int, numFuncs)
	paramEdgeCallees := make([]map[int]bool, numFuncs)
	dynCalled := make([]bool, numFuncs)

	for _, sl := range calledSlots {
		for _, tgt := range a.sortedSlotTargets[sl] {
			if tid, ok := funcID[tgt]; ok {
				dynCalled[tid] = true
			}
		}
	}
	for _, sk := range funcSigIdx.sigs {
		for _, tid := range funcSigIdx.targets[sk] {
			dynCalled[tid] = true
		}
	}
	for uid, rec := range reachFuncs {
		fs := rec.fs
		if fs.IsRoot || fs.IsDecl || a.effectiveSharedStd[rec.pkgPath] || a.opts.PluginHostOpenWorld || a.anyMissingReach ||
			(a.allMTActivated && a.isReflectCallableMethod(fs)) {
			dynCalled[uid] = true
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
			paramSigID[uid] = m
		}
		if len(fs.ParamCallEdges) > 0 {
			m := make(map[int]bool, len(fs.ParamCallEdges))
			for _, e := range fs.ParamCallEdges {
				if cid, ok := funcID[e.Callee]; ok {
					m[cid] = true
				}
			}
			paramEdgeCallees[uid] = m
		}
		for _, fvt := range fs.FuncValSigs {
			if tid, ok := funcID[fvt.TargetSym]; ok {
				dynCalled[tid] = true
			}
		}
		for _, sv := range fs.ScopedFuncValSigs {
			if sv.Callee == "" {
				continue
			}
			if tid, ok := funcID[sv.TargetSym]; ok {
				dynCalled[tid] = true
			}
		}
		for _, e := range fs.ParamCallEdges {
			for _, sa := range e.StaticArgs {
				if tid, ok := funcID[sa.TargetSym]; ok {
					dynCalled[tid] = true
				}
			}
		}
		for _, fc := range fs.FactoryClosureCalls {
			for _, sa := range fc.FactoryEdge.StaticArgs {
				if tid, ok := funcID[sa.TargetSym]; ok {
					dynCalled[tid] = true
				}
			}
			for _, sa := range fc.CallArgs.StaticArgs {
				if tid, ok := funcID[sa.TargetSym]; ok {
					dynCalled[tid] = true
				}
			}
		}
	}

	paramSigAt := func(uid int, pIdx uint8) bool {
		if !funcSigIdx.enabled || a.effectiveSharedStd[reachFuncs[uid].pkgPath] || reachFuncs[uid].pkgPath == "runtime" {
			return true
		}
		pm := paramSigID[uid]
		if pm == nil {
			return true
		}
		gi, ok := pm[pIdx]
		if !ok || gi < 0 {
			return true
		}
		return mayAtSigs[gi]
	}

	// Backward-propagate ParamCallSigs across forwarding edges so multi-level
	// wrappers inherit exact signature lookup for dynamic args.
	for fwdChanged := true; fwdChanged; {
		fwdChanged = false
		for uid, rec := range reachFuncs {
			for _, e := range rec.fs.ParamCallEdges {
				cid, ok := funcID[e.Callee]
				if !ok || paramSigID[cid] == nil {
					continue
				}
				for _, pf := range e.ForwardParams {
					gi, okSig := paramSigID[cid][pf.CalleeParam]
					if !okSig {
						continue
					}
					if paramSigID[uid] == nil {
						paramSigID[uid] = make(map[uint8]int)
					}
					if prev, exists := paramSigID[uid][pf.CallerParam]; !exists {
						paramSigID[uid][pf.CallerParam] = gi
						fwdChanged = true
					} else if prev != gi && prev >= 0 {
						paramSigID[uid][pf.CallerParam] = -1
						fwdChanged = true
					}
				}
			}
		}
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
			if dynCalled[uid] && watchMask[uid] != 0 {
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
			peMap := paramEdgeCallees[uid]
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
						target := sa.TargetSym
						if sa.IsFactoryRet {
							if fid, okF := funcID[sa.TargetSym]; okF && reachFuncs[fid].fs.FactoryClosureSym != "" && reachFuncs[fid].fs.FactoryClosureParamMask == 0 {
								target = reachFuncs[fid].fs.FactoryClosureSym
							} else {
								if paramSigAt(cid, j) {
									paramArgAt[cid] |= bit
									changed = true
								}
								continue
							}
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
