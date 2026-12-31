package ipa

import (
	"github.com/xgo-dev/llgo/internal/goir"
)

type effectSolveMode uint8

const (
	effectModeSuspend effectSolveMode = iota
	effectModeAtomic
)

type parametricEffectResult struct {
	may       []bool
	base      []bool
	paramMask []uint64
	actualArg []uint64
	slotMay   []bool
	sigMay    []bool
	trace     *maySuspendTrace
}

type parametricEffectSolver struct {
	mode             effectSolveMode
	a                *analyzeState
	trace            *maySuspendTrace
	reachFuncs       []funcRecord
	funcID           map[string]int
	calledSlots      []string
	slotID           map[string]int
	slotDelegIDs     [][]int
	funcSigIdx       closedFuncSigIndex
	sigIdxByKey      map[string]int
	base             []bool
	paramMask        []uint64
	actualArg        []uint64
	may              []bool
	factoryOwner     []int
	factoryOwnerMask []uint64
	slotMay          []bool
	sigMay           []bool
	paramMeta        *paramCallMeta
	paramIface       *paramIfaceIndex
	specialIfaceSlot []map[string]bool
	slotTargetIDs    [][]int
	paramArgLabel    map[uint64]string
	paramArgNext     map[uint64]string
}

func (s *parametricEffectSolver) resolveStaticSym(sa goir.ParamStaticArg) (string, bool) {
	return s.paramMeta.resolveStaticSym(sa)
}

func (s *parametricEffectSolver) setBase(uid int, label, srcKey string) bool {
	if s.base[uid] {
		return false
	}
	s.base[uid] = true
	if s.trace != nil {
		if srcKey == "" {
			s.trace.recordFuncSeed(s.reachFuncs[uid].fs.Sym, label)
		} else {
			s.trace.recordFuncEdge(s.reachFuncs[uid].fs.Sym, label, srcKey)
		}
	}
	return true
}

func (s *parametricEffectSolver) paramSigHasEffect(uid int, pIdx uint8) (bool, string) {
	return s.paramMeta.paramSigFlag(uid, pIdx, s.sigMay)
}

func (s *parametricEffectSolver) mergeFactoryOwner(uid, owner int, mask uint64) bool {
	if owner < 0 || mask == 0 {
		return false
	}
	if s.a.effectiveSharedStd[s.reachFuncs[uid].pkgPath] || s.a.isOpenIfaceWorld() {
		return s.setBase(uid, "factory-shared", "")
	}
	if s.factoryOwner[uid] < 0 {
		s.factoryOwner[uid] = owner
		s.factoryOwnerMask[uid] = mask
		return true
	}
	if s.factoryOwner[uid] == owner {
		if s.factoryOwnerMask[uid]|mask != s.factoryOwnerMask[uid] {
			s.factoryOwnerMask[uid] |= mask
			return true
		}
		return false
	}
	return s.setBase(uid, "factory-owner-conflict", "")
}

// solveParametricEffect runs the single unified parametric fixed-point solver
// for either MayAtomic (effectModeAtomic) or MaySuspend (effectModeSuspend).
func (a *analyzeState) solveParametricEffect(
	mode effectSolveMode,
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	loopsNoSusp []bool,
	paramMeta *paramCallMeta,
	paramIface *paramIfaceIndex,
) parametricEffectResult {
	numFuncs := len(reachFuncs)
	numSlots := len(calledSlots)
	numSigs := len(funcSigIdx.sigs)

	var tr *maySuspendTrace
	if mode == effectModeSuspend {
		tr = a.trace
	} else if a.diag != nil {
		tr = newMaySuspendTrace()
	}

	s := &parametricEffectSolver{
		mode:             mode,
		a:                a,
		trace:            tr,
		reachFuncs:       reachFuncs,
		funcID:           funcID,
		calledSlots:      calledSlots,
		slotID:           slotID,
		slotDelegIDs:     slotDelegIDs,
		funcSigIdx:       funcSigIdx,
		sigIdxByKey:      sigIdxByKey,
		base:             make([]bool, numFuncs),
		paramMask:        make([]uint64, numFuncs),
		actualArg:        make([]uint64, numFuncs),
		may:              make([]bool, numFuncs),
		factoryOwner:     make([]int, numFuncs),
		factoryOwnerMask: make([]uint64, numFuncs),
		slotMay:          make([]bool, numSlots),
		sigMay:           make([]bool, numSigs),
		paramMeta:        paramMeta,
		paramIface:       paramIface,
		specialIfaceSlot: make([]map[string]bool, numFuncs),
		slotTargetIDs:    make([][]int, numSlots),
	}
	for i := range numFuncs {
		s.factoryOwner[i] = -1
	}

	s.initSeeds(loopsNoSusp)
	s.runFixpoint()
	return s.buildResult()
}

func (s *parametricEffectSolver) initSeeds(loopsNoSusp []bool) {
	a := s.a
	tr := s.trace
	for si, sl := range s.calledSlots {
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] && a.anyMissingReach {
			s.slotMay[si] = true
			if tr != nil {
				tr.recordSlotEdge(sl, "missing-reach-empty-slot", "")
			}
			continue
		}
		for _, tgt := range targets {
			if tid, ok := s.funcID[tgt]; ok {
				s.slotTargetIDs[si] = append(s.slotTargetIDs[si], tid)
			} else {
				s.slotMay[si] = true
				if tr != nil {
					tr.recordSlotEdge(sl, "unindexed-target:"+tgt, "")
				}
			}
		}
	}
	for gi, sk := range s.funcSigIdx.sigs {
		if s.funcSigIdx.unknown[sk] {
			s.sigMay[gi] = true
			if tr != nil {
				why := "unknown-funcval-target"
				if s.funcSigIdx.makeFuncUnknown[sk] {
					why = "makefunc-sig:" + sk
				}
				tr.recordSigEdge(sk, why, "")
			}
		}
	}

	for uid, rec := range s.reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		if s.mode == effectModeAtomic && rec.pkgPath == "runtime" {
			if isRuntimeSyncPollSym(fs.Sym) {
				s.setBase(uid, "runtime sync poll", "")
				s.may[uid] = true
			}
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]

		if s.mode == effectModeSuspend {
			loopPoll := a.pf.loopPreemptActive && !fs.IsDecl && fs.HasLoop &&
				!fs.SuppressLoopPreempt && !a.pkgSuppressLoopPreempt[rec.pkgPath]
			loopPreempt := loopPoll && !loopsNoSusp[uid] && !isPureStdIntrinsicHelper(fs.Sym)
			if fs.LocalSuspend {
				s.setBase(uid, "local-suspend", "")
			} else if fs.HasIndirectCall {
				s.setBase(uid, "has-indirect-call", "")
			} else if loopPreempt {
				s.setBase(uid, "loop-preempt", "")
			}
		} else {
			if fs.HasAtomicOp {
				s.setBase(uid, "local atomic op", "")
			} else if fs.HasIndirectCall {
				s.setBase(uid, "unresolved indirect call", "")
			}
		}

		if fs.ParamCallMask != 0 {
			if !s.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" || a.isOpenIfaceWorld() {
				s.setBase(uid, "param-call-conservative", "")
			} else {
				s.paramMask[uid] = fs.ParamCallMask
			}
		}
		if len(fs.ParamIfaceCalls) > 0 || len(fs.GlobalIfaceCalls) > 0 {
			if a.isOpenIfaceWorld() || isShared || a.anyMissingReach {
				sl := ""
				if len(fs.ParamIfaceCalls) > 0 {
					sl = fs.ParamIfaceCalls[0].SlotKey
				} else {
					sl = fs.GlobalIfaceCalls[0].SlotKey
				}
				s.setBase(uid, "open-or-shared-iface:"+sl, "")
			} else {
				sm := make(map[string]bool, len(fs.ParamIfaceCalls)+len(fs.GlobalIfaceCalls))
				for _, pic := range fs.ParamIfaceCalls {
					if pic.SlotKey == "" {
						continue
					}
					if _, ok := s.slotID[pic.SlotKey]; !ok {
						s.setBase(uid, "unindexed-iface:"+pic.SlotKey, "")
					} else if pic.ParamIdx < 64 {
						s.paramMask[uid] |= 1 << pic.ParamIdx
						sm[pic.SlotKey] = true
					}
				}
				for _, gic := range fs.GlobalIfaceCalls {
					if gic.SlotKey == "" {
						continue
					}
					sm[gic.SlotKey] = true
					if b, ok := a.validImmutableGlobals[gic.GlobalSym]; ok && b.IsIface &&
						(b.Kind == goir.ImmutableGlobalNil || b.Kind == goir.ImmutableGlobalIfaceConcrete) {
						continue
					}
					if _, ok := s.slotID[gic.SlotKey]; !ok {
						s.setBase(uid, "unindexed-iface:"+gic.SlotKey, "")
					}
				}
				if len(sm) > 0 {
					s.specialIfaceSlot[uid] = sm
				}
			}
		}
		if fs.FactoryOwnerSym != "" && fs.FactoryOwnerParamMask != 0 {
			if oid, ok := s.funcID[fs.FactoryOwnerSym]; ok && !isShared && !a.isOpenIfaceWorld() {
				s.factoryOwner[uid] = oid
				s.factoryOwnerMask[uid] = fs.FactoryOwnerParamMask
			} else {
				s.setBase(uid, "factory-owner-unknown:"+fs.FactoryOwnerSym, "")
			}
		}

		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
				continue
			}
			if _, ok := s.funcID[c]; !ok && !isArchSIMDIntrinsic(c) {
				s.setBase(uid, "unknown-callee:"+c, "")
			}
		}
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" {
				continue
			}
			if a.isOpenIfaceWorld() || isShared {
				s.setBase(uid, "open-or-shared-iface:"+sl, "")
			} else if _, ok := s.slotID[sl]; !ok {
				s.setBase(uid, "unindexed-iface:"+sl, "")
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				continue
			}
			if !s.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
				why := "indirect-sig-disabled:" + sk
				if rec.pkgPath == "runtime" {
					why = "runtime-indirect:" + sk
				} else if isShared {
					why = "shared-indirect:" + sk
				}
				s.setBase(uid, why, "")
			} else if _, ok := s.sigIdxByKey[sk]; !ok {
				s.setBase(uid, "unindexed-indirect-sig:"+sk, "")
			}
		}
		for _, gc := range fs.GlobalFuncCalls {
			if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && !isShared && !a.isOpenIfaceWorld() {
				switch b.Kind {
				case goir.ImmutableGlobalNil:
					continue
				case goir.ImmutableGlobalFunc:
					if _, okC := s.funcID[b.StaticSym]; !okC && !isPureStdIntrinsic(b.StaticSym) && !isArchSIMDIntrinsic(b.StaticSym) {
						s.setBase(uid, "unknown-callee:"+b.StaticSym, "")
					}
					continue
				case goir.ImmutableGlobalFactory:
					continue
				}
			}
			sk := gc.SigKey
			if sk == "" {
				s.setBase(uid, "has-indirect-call", "")
			} else if !s.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" {
				why := "indirect-sig-disabled:" + sk
				if rec.pkgPath == "runtime" {
					why = "runtime-indirect:" + sk
				} else if isShared {
					why = "shared-indirect:" + sk
				}
				s.setBase(uid, why, "")
			} else if _, ok := s.sigIdxByKey[sk]; !ok {
				s.setBase(uid, "unindexed-indirect-sig:"+sk, "")
			}
		}
		if s.base[uid] {
			s.may[uid] = true
		}
	}
}

func (s *parametricEffectSolver) runFixpoint() {
	tr := s.trace
	for changed := true; changed; {
		changed = false

		for si, sl := range s.calledSlots {
			if s.slotMay[si] {
				continue
			}
			for _, tid := range s.slotTargetIDs[si] {
				if s.may[tid] {
					s.slotMay[si] = true
					if tr != nil {
						tr.recordSlotEdge(sl, "call:"+s.reachFuncs[tid].fs.Sym, "fn:"+s.reachFuncs[tid].fs.Sym)
					}
					changed = true
					break
				}
			}
			if s.slotMay[si] {
				continue
			}
			for _, esi := range s.slotDelegIDs[si] {
				if s.slotMay[esi] {
					s.slotMay[si] = true
					if tr != nil {
						tr.recordSlotEdge(sl, "iface:"+s.calledSlots[esi], "slot:"+s.calledSlots[esi])
					}
					changed = true
					break
				}
			}
		}

		for gi, sk := range s.funcSigIdx.sigs {
			if s.sigMay[gi] {
				continue
			}
			for _, tid := range s.funcSigIdx.targets[sk] {
				if s.may[tid] {
					s.sigMay[gi] = true
					if tr != nil {
						tr.recordSigEdge(sk, "call:"+s.reachFuncs[tid].fs.Sym, "fn:"+s.reachFuncs[tid].fs.Sym)
					}
					changed = true
					break
				}
			}
		}

		for uid, rec := range s.reachFuncs {
			if s.stepFunc(uid, rec) {
				changed = true
			}
		}
	}
}

func (s *parametricEffectSolver) stepFunc(uid int, rec funcRecord) bool {
	a := s.a
	fs := rec.fs
	if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
		return false
	}
	if s.mode == effectModeAtomic && rec.pkgPath == "runtime" {
		return false
	}
	changed := false
	isShared := a.effectiveSharedStd[rec.pkgPath]

	if !s.base[uid] && !a.isOpenIfaceWorld() && !isShared {
		sOnly := s.specialIfaceSlot[uid]
		for _, sl := range fs.IfaceCallSlots {
			if sOnly[sl] {
				continue
			}
			if si, ok := s.slotID[sl]; ok && s.slotMay[si] {
				if s.setBase(uid, "iface:"+sl, "slot:"+sl) {
					changed = true
				}
				break
			}
		}
		if !s.base[uid] {
			for _, gic := range fs.GlobalIfaceCalls {
				if b, ok := a.validImmutableGlobals[gic.GlobalSym]; ok && b.IsIface {
					if b.Kind == goir.ImmutableGlobalNil {
						continue
					}
					if b.Kind == goir.ImmutableGlobalIfaceConcrete {
						eff, lbl, tk := a.ifaceSlotEffectForRecv(
							paramIfaceSlotRef{slotKey: gic.SlotKey},
							b.StaticSym, s.funcID, s.slotID, s.may, s.slotMay, s.paramMeta.boxedConcrete,
						)
						if eff {
							if s.setBase(uid, lbl, tk) {
								changed = true
							}
							break
						}
						continue
					}
				}
				if si, ok := s.slotID[gic.SlotKey]; ok && s.slotMay[si] {
					if s.setBase(uid, "iface:"+gic.SlotKey, "slot:"+gic.SlotKey) {
						changed = true
					}
					break
				}
			}
		}
	}
	if !s.base[uid] && s.funcSigIdx.enabled && !isShared && rec.pkgPath != "runtime" {
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				continue
			}
			if gi, ok := s.sigIdxByKey[sk]; ok && s.sigMay[gi] {
				if s.setBase(uid, "funcsig:"+sk, "sig:"+sk) {
					changed = true
				}
				break
			}
		}
	}

	peMap := s.paramMeta.paramEdgeCallees[uid]
	for _, c := range fs.DirectCalls {
		if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
			continue
		}
		cid, ok := s.funcID[c]
		if !ok || peMap[cid] {
			continue
		}
		if s.base[cid] && s.setBase(uid, "call:"+c, "fn:"+c) {
			changed = true
		}
		if pm := s.paramMask[cid]; pm != 0 {
			if ch, _ := s.applyCalleeParamArgs(uid, cid, c, goir.ParamCallEdge{Callee: c}, pm); ch {
				changed = true
			}
		}
		if s.factoryOwner[cid] >= 0 && s.factoryOwnerMask[cid] != 0 {
			if s.mergeFactoryOwner(uid, s.factoryOwner[cid], s.factoryOwnerMask[cid]) {
				changed = true
			}
		}
	}

	stepDirectEdge := func(callee string, e goir.ParamCallEdge) {
		cid, ok := s.funcID[callee]
		if !ok {
			if !isPureStdIntrinsic(callee) && !isArchSIMDIntrinsic(callee) && s.setBase(uid, "unknown-callee:"+callee, "") {
				changed = true
			}
			return
		}
		if s.base[cid] && s.setBase(uid, "call:"+callee, "fn:"+callee) {
			changed = true
		}
		if s.factoryOwner[cid] >= 0 && s.factoryOwnerMask[cid] != 0 {
			if s.mergeFactoryOwner(uid, s.factoryOwner[cid], s.factoryOwnerMask[cid]) {
				changed = true
			}
		}
		if mask := s.paramMask[cid]; mask != 0 {
			if ch, _ := s.applyCalleeParamArgs(uid, cid, callee, e, mask); ch {
				changed = true
			}
		}
		if c1Sym := s.reachFuncs[cid].fs.FactoryClosureSym; c1Sym != "" {
			if c1ID, okC1 := s.funcID[c1Sym]; okC1 && s.factoryOwner[c1ID] == cid {
				if s.feedFactoryArgs(uid, cid, s.factoryOwnerMask[c1ID], e) {
					changed = true
				}
			}
		}
	}
	for _, e := range fs.ParamCallEdges {
		stepDirectEdge(e.Callee, e)
	}

	for _, fc := range fs.FactoryClosureCalls {
		if s.stepFactoryCallSite(uid, rec, isShared, fc) {
			changed = true
		}
	}

	for _, gc := range fs.GlobalFuncCalls {
		if b, ok := a.validImmutableGlobals[gc.GlobalSym]; ok && !b.IsIface && !isShared && !a.isOpenIfaceWorld() {
			switch b.Kind {
			case goir.ImmutableGlobalNil:
				continue
			case goir.ImmutableGlobalFunc:
				stepDirectEdge(b.StaticSym, gc.CallArgs)
				continue
			case goir.ImmutableGlobalFactory:
				if s.stepFactoryCallSite(uid, rec, isShared, goir.FactoryCallSite{
					FactoryEdge: b.FactoryEdge,
					CallArgs:    gc.CallArgs,
				}) {
					changed = true
				}
				continue
			}
		}
		if !s.base[uid] && s.funcSigIdx.enabled && !isShared && rec.pkgPath != "runtime" {
			if gi, ok := s.sigIdxByKey[gc.SigKey]; ok && s.sigMay[gi] {
				if s.setBase(uid, "funcsig:"+gc.SigKey, "sig:"+gc.SigKey) {
					changed = true
				}
			}
		}
	}

	if s.paramMeta.dynCalled[uid] {
		uIfaceMap := s.paramIface.funcSlots[uid]
		if mask := s.paramMask[uid]; mask != 0 {
			for k := uint8(0); mask != 0 && k < 64; k++ {
				bit := uint64(1) << k
				if mask&bit == 0 || s.actualArg[uid]&bit != 0 {
					mask &^= bit
					continue
				}
				mask &^= bit
				if slots := uIfaceMap[k]; len(slots) > 0 {
					for _, ref := range slots {
						if si, okS := s.slotID[ref.slotKey]; !okS || s.slotMay[si] {
							nextPrefix := ""
							if okS {
								nextPrefix = "slot:"
							}
							if s.markParamArgParts(uid, k, "iface:", ref.slotKey, nextPrefix, ref.slotKey) {
								changed = true
							}
							break
						}
					}
					continue
				}
				if hasSig, sk := s.paramSigHasEffect(uid, k); hasSig {
					if sk != "" {
						if s.markParamArgParts(uid, k, "funcsig:", sk, "sig:", sk) {
							changed = true
						}
					} else if s.markParamArg(uid, k, "param-cb-susp", "") {
						changed = true
					}
				}
			}
		}
		if fs.FactoryClosureSym != "" && fs.FactoryClosureParamMask != 0 {
			fMask := fs.FactoryClosureParamMask
			for k := uint8(0); fMask != 0 && k < 64; k++ {
				bit := uint64(1) << k
				if fMask&bit == 0 || s.actualArg[uid]&bit != 0 {
					fMask &^= bit
					continue
				}
				fMask &^= bit
				if hasSig, sk := s.paramSigHasEffect(uid, k); hasSig {
					if sk != "" {
						if s.markParamArgParts(uid, k, "funcsig:", sk, "sig:", sk) {
							changed = true
						}
					} else if s.markParamArg(uid, k, "factory-param-susp", "") {
						changed = true
					}
				}
			}
		}
	}

	ms := s.base[uid] || (s.paramMask[uid]&s.actualArg[uid] != 0)
	if !ms && s.factoryOwner[uid] >= 0 && s.factoryOwnerMask[uid]&s.actualArg[s.factoryOwner[uid]] != 0 {
		ms = true
	}
	if ms && !s.may[uid] {
		s.may[uid] = true
		if s.trace != nil && !s.base[uid] {
			if s.factoryOwner[uid] >= 0 {
				oid := s.factoryOwner[uid]
				if lbl, nextKey := s.lookupParamArgTrace(oid, s.factoryOwnerMask[uid]&s.actualArg[oid]); lbl != "" {
					if nextKey != "" {
						s.trace.recordFuncEdge(fs.Sym, lbl, nextKey)
					} else {
						s.trace.recordFuncSeed(fs.Sym, lbl)
					}
				} else {
					s.trace.recordFuncSeed(fs.Sym, "factory-param-susp:"+s.reachFuncs[oid].fs.Sym)
				}
			} else if lbl, nextKey := s.lookupParamArgTrace(uid, s.paramMask[uid]&s.actualArg[uid]); lbl != "" {
				if nextKey != "" {
					s.trace.recordFuncEdge(fs.Sym, lbl, nextKey)
				} else {
					s.trace.recordFuncSeed(fs.Sym, lbl)
				}
			} else {
				s.trace.recordFuncSeed(fs.Sym, "param-cb-susp")
			}
		}
		changed = true
	}
	return changed
}

func (s *parametricEffectSolver) buildResult() parametricEffectResult {
	return parametricEffectResult{
		may:       s.may,
		base:      s.base,
		paramMask: s.paramMask,
		actualArg: s.actualArg,
		slotMay:   s.slotMay,
		sigMay:    s.sigMay,
		trace:     s.trace,
	}
}
