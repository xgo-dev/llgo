package ipa

import (
	"github.com/xgo-dev/llgo/internal/goir"
)

type maySuspendResult struct {
	maySusp       []bool
	baseMaySusp   []bool
	paramSuspMask []uint64
	slotMaySusp   []bool
	sigMaySusp    []bool
}

type maySuspendSolver struct {
	a                *analyzeState
	reachFuncs       []funcRecord
	funcID           map[string]int
	calledSlots      []string
	slotID           map[string]int
	slotDelegIDs     [][]int
	funcSigIdx       closedFuncSigIndex
	sigIdxByKey      map[string]int
	baseMaySusp      []bool
	paramSuspMask    []uint64
	actualArgMaySusp []uint64
	maySusp          []bool
	factoryOwner     []int
	factoryOwnerMask []uint64
	slotMaySusp      []bool
	sigMaySusp       []bool
	paramMeta        *paramCallMeta
	paramIface       paramIfaceIndex
	specialIfaceSlot []map[string]bool
	slotTargetIDs    [][]int
	paramArgLabel    map[uint64]string
	paramArgNext     map[uint64]string
}

func (s *maySuspendSolver) markParamArgSusp(uid int, pIdx uint8, label, nextKey string) bool {
	bit := uint64(1) << pIdx
	if s.actualArgMaySusp[uid]&bit != 0 {
		return false
	}
	s.actualArgMaySusp[uid] |= bit
	if s.a.trace != nil && label != "" {
		s.storeParamArgTrace(uid, pIdx, label, nextKey)
	}
	return true
}

func (s *maySuspendSolver) markParamArgSuspParts(uid int, pIdx uint8, lblPrefix, lblSym, nextPrefix, nextSym string) bool {
	bit := uint64(1) << pIdx
	if s.actualArgMaySusp[uid]&bit != 0 {
		return false
	}
	s.actualArgMaySusp[uid] |= bit
	if s.a.trace != nil && lblPrefix != "" {
		nextKey := ""
		if nextPrefix != "" {
			nextKey = nextPrefix + nextSym
		}
		s.storeParamArgTrace(uid, pIdx, lblPrefix+lblSym, nextKey)
	}
	return true
}

func (s *maySuspendSolver) storeParamArgTrace(uid int, pIdx uint8, label, nextKey string) {
	k := (uint64(uid) << 6) | uint64(pIdx)
	if s.paramArgLabel == nil {
		s.paramArgLabel = make(map[uint64]string)
		s.paramArgNext = make(map[uint64]string)
	}
	if _, exists := s.paramArgLabel[k]; !exists {
		s.paramArgLabel[k] = label
		s.paramArgNext[k] = nextKey
	}
}

func (s *maySuspendSolver) setBaseParts(uid int, lblPrefix, lblSym, nextPrefix, nextSym string) bool {
	if s.baseMaySusp[uid] {
		return false
	}
	s.baseMaySusp[uid] = true
	if s.a.trace != nil {
		lbl := lblPrefix + lblSym
		if nextPrefix == "" {
			s.a.trace.recordFuncSeed(s.reachFuncs[uid].fs.Sym, lbl)
		} else {
			s.a.trace.recordFuncEdge(s.reachFuncs[uid].fs.Sym, lbl, nextPrefix+nextSym)
		}
	}
	return true
}

func (s *maySuspendSolver) forwardParamArgSusp(uid int, uIdx uint8, cid int, cIdx uint8) bool {
	if s.actualArgMaySusp[uid]&(1<<uIdx) == 0 {
		return false
	}
	lbl, nextKey := "param-cb-susp", ""
	if s.a.trace != nil {
		uk := (uint64(uid) << 6) | uint64(uIdx)
		if l := s.paramArgLabel[uk]; l != "" {
			lbl = l
			nextKey = s.paramArgNext[uk]
		}
	}
	return s.markParamArgSusp(cid, cIdx, lbl, nextKey)
}

func (s *maySuspendSolver) lookupParamArgTrace(uid int, mask uint64) (string, string) {
	if s.a.trace == nil || s.paramArgLabel == nil || mask == 0 {
		return "", ""
	}
	for k := uint8(0); mask != 0 && k < 64; k++ {
		bit := uint64(1) << k
		if mask&bit == 0 {
			continue
		}
		mask &^= bit
		key := (uint64(uid) << 6) | uint64(k)
		if lbl := s.paramArgLabel[key]; lbl != "" {
			return lbl, s.paramArgNext[key]
		}
	}
	return "", ""
}

func (s *maySuspendSolver) resolveStaticSym(sa goir.ParamStaticArg) (string, bool) {
	return s.paramMeta.resolveStaticSym(sa)
}

func (s *maySuspendSolver) setBase(uid int, label, srcKey string) bool {
	if s.baseMaySusp[uid] {
		return false
	}
	s.baseMaySusp[uid] = true
	if s.a.trace != nil {
		if srcKey == "" {
			s.a.trace.recordFuncSeed(s.reachFuncs[uid].fs.Sym, label)
		} else {
			s.a.trace.recordFuncEdge(s.reachFuncs[uid].fs.Sym, label, srcKey)
		}
	}
	return true
}

func (s *maySuspendSolver) paramSigIsSusp(uid int, pIdx uint8) (bool, string) {
	return s.paramMeta.paramSigFlag(uid, pIdx, s.sigMaySusp)
}

func (s *maySuspendSolver) mergeFactoryOwner(uid, owner int, mask uint64) bool {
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

func (a *analyzeState) solveParametricMaySuspend(
	reachFuncs []funcRecord,
	funcID map[string]int,
	calledSlots []string,
	slotID map[string]int,
	slotDelegIDs [][]int,
	funcSigIdx closedFuncSigIndex,
	sigIdxByKey map[string]int,
	loopsNoSusp []bool,
	paramMeta *paramCallMeta,
) maySuspendResult {
	numFuncs := len(reachFuncs)
	numSlots := len(calledSlots)
	numSigs := len(funcSigIdx.sigs)

	s := &maySuspendSolver{
		a:                a,
		reachFuncs:       reachFuncs,
		funcID:           funcID,
		calledSlots:      calledSlots,
		slotID:           slotID,
		slotDelegIDs:     slotDelegIDs,
		funcSigIdx:       funcSigIdx,
		sigIdxByKey:      sigIdxByKey,
		baseMaySusp:      make([]bool, numFuncs),
		paramSuspMask:    make([]uint64, numFuncs),
		actualArgMaySusp: make([]uint64, numFuncs),
		maySusp:          make([]bool, numFuncs),
		factoryOwner:     make([]int, numFuncs),
		factoryOwnerMask: make([]uint64, numFuncs),
		slotMaySusp:      make([]bool, numSlots),
		sigMaySusp:       make([]bool, numSigs),
		paramMeta:        paramMeta,
		paramIface:       a.buildParamIfaceIndex(reachFuncs, funcID),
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

func (s *maySuspendSolver) initSeeds(loopsNoSusp []bool) {
	a := s.a
	for si, sl := range s.calledSlots {
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] && a.anyMissingReach {
			s.slotMaySusp[si] = true
			a.trace.recordSlotEdge(sl, "missing-reach-empty-slot", "")
			continue
		}
		for _, tgt := range targets {
			if tid, ok := s.funcID[tgt]; ok {
				s.slotTargetIDs[si] = append(s.slotTargetIDs[si], tid)
			} else {
				s.slotMaySusp[si] = true
				a.trace.recordSlotEdge(sl, "unindexed-target:"+tgt, "")
			}
		}
	}
	for gi, sk := range s.funcSigIdx.sigs {
		if s.funcSigIdx.unknown[sk] {
			s.sigMaySusp[gi] = true
			why := "unknown-funcval-target"
			if s.funcSigIdx.makeFuncUnknown[sk] {
				why = "makefunc-sig:" + sk
			}
			a.trace.recordSigEdge(sk, why, "")
		}
	}

	for uid, rec := range s.reachFuncs {
		fs := rec.fs
		if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
			continue
		}
		isShared := a.effectiveSharedStd[rec.pkgPath]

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

		if fs.ParamCallMask != 0 {
			if !s.funcSigIdx.enabled || isShared || rec.pkgPath == "runtime" || a.isOpenIfaceWorld() {
				s.setBase(uid, "param-call-conservative", "")
			} else {
				s.paramSuspMask[uid] = fs.ParamCallMask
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
						s.paramSuspMask[uid] |= 1 << pic.ParamIdx
						sm[pic.SlotKey] = true
					}
				}
				for _, gic := range fs.GlobalIfaceCalls {
					if gic.SlotKey == "" {
						continue
					}
					sm[gic.SlotKey] = true
					if b, ok := a.validImmutableGlobals[gic.GlobalSym]; ok && b.IsIface && b.Kind == goir.ImmutableGlobalNil {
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
		if s.baseMaySusp[uid] {
			s.maySusp[uid] = true
		}
	}
}

func (s *maySuspendSolver) runFixpoint() {
	a := s.a
	for changed := true; changed; {
		changed = false

		for si, sl := range s.calledSlots {
			if s.slotMaySusp[si] {
				continue
			}
			for _, tid := range s.slotTargetIDs[si] {
				if s.maySusp[tid] {
					s.slotMaySusp[si] = true
					a.trace.recordSlotEdge(sl, "call:"+s.reachFuncs[tid].fs.Sym, "fn:"+s.reachFuncs[tid].fs.Sym)
					changed = true
					break
				}
			}
			if s.slotMaySusp[si] {
				continue
			}
			for _, esi := range s.slotDelegIDs[si] {
				if s.slotMaySusp[esi] {
					s.slotMaySusp[si] = true
					a.trace.recordSlotEdge(sl, "iface:"+s.calledSlots[esi], "slot:"+s.calledSlots[esi])
					changed = true
					break
				}
			}
		}

		for gi, sk := range s.funcSigIdx.sigs {
			if s.sigMaySusp[gi] {
				continue
			}
			for _, tid := range s.funcSigIdx.targets[sk] {
				if s.maySusp[tid] {
					s.sigMaySusp[gi] = true
					a.trace.recordSigEdge(sk, "call:"+s.reachFuncs[tid].fs.Sym, "fn:"+s.reachFuncs[tid].fs.Sym)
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

func (s *maySuspendSolver) stepFunc(uid int, rec funcRecord) bool {
	a := s.a
	fs := rec.fs
	if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
		return false
	}
	changed := false
	isShared := a.effectiveSharedStd[rec.pkgPath]

	if !s.baseMaySusp[uid] && !a.isOpenIfaceWorld() && !isShared {
		sOnly := s.specialIfaceSlot[uid]
		for _, sl := range fs.IfaceCallSlots {
			if sOnly[sl] {
				continue
			}
			if si, ok := s.slotID[sl]; ok && s.slotMaySusp[si] {
				if s.setBase(uid, "iface:"+sl, "slot:"+sl) {
					changed = true
				}
				break
			}
		}
		if !s.baseMaySusp[uid] {
			for _, gic := range fs.GlobalIfaceCalls {
				if b, ok := a.validImmutableGlobals[gic.GlobalSym]; ok && b.IsIface && b.Kind == goir.ImmutableGlobalNil {
					continue
				}
				if si, ok := s.slotID[gic.SlotKey]; ok && s.slotMaySusp[si] {
					if s.setBase(uid, "iface:"+gic.SlotKey, "slot:"+gic.SlotKey) {
						changed = true
					}
					break
				}
			}
		}
	}
	if !s.baseMaySusp[uid] && s.funcSigIdx.enabled && !isShared && rec.pkgPath != "runtime" {
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" || isNonSuspendingRuntimeSig(fs.Sym, rec.pkgPath, sk) {
				continue
			}
			if gi, ok := s.sigIdxByKey[sk]; ok && s.sigMaySusp[gi] {
				if s.setBase(uid, "funcsig:"+sk, "sig:"+sk) {
					changed = true
				}
				break
			}
		}
	}

	// DirectCalls not covered by ParamCallEdges.
	peMap := s.paramMeta.paramEdgeCallees[uid]
	for _, c := range fs.DirectCalls {
		if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
			continue
		}
		cid, ok := s.funcID[c]
		if !ok || peMap[cid] {
			continue
		}
		if s.baseMaySusp[cid] && s.setBase(uid, "call:"+c, "fn:"+c) {
			changed = true
		}
		if pm := s.paramSuspMask[cid]; pm != 0 {
			if s.applyCalleeParamArgs(uid, cid, c, goir.ParamCallEdge{Callee: c}, pm) {
				changed = true
			}
		}
		if s.factoryOwner[cid] >= 0 && s.factoryOwnerMask[cid] != 0 {
			if s.mergeFactoryOwner(uid, s.factoryOwner[cid], s.factoryOwnerMask[cid]) {
				changed = true
			}
		}
	}

	// ParamCallEdges: call-site callback and interface-receiver refinement.
	stepDirectEdge := func(callee string, e goir.ParamCallEdge) {
		cid, ok := s.funcID[callee]
		if !ok {
			if !isPureStdIntrinsic(callee) && !isArchSIMDIntrinsic(callee) && s.setBase(uid, "unknown-callee:"+callee, "") {
				changed = true
			}
			return
		}
		if s.baseMaySusp[cid] && s.setBase(uid, "call:"+callee, "fn:"+callee) {
			changed = true
		}
		if s.factoryOwner[cid] >= 0 && s.factoryOwnerMask[cid] != 0 {
			if s.mergeFactoryOwner(uid, s.factoryOwner[cid], s.factoryOwnerMask[cid]) {
				changed = true
			}
		}
		if mask := s.paramSuspMask[cid]; mask != 0 {
			if s.applyCalleeParamArgs(uid, cid, callee, e, mask) {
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

	// FactoryClosureCalls: invoking closures returned by direct calls.
	for _, fc := range fs.FactoryClosureCalls {
		if s.stepFactoryCallSite(uid, rec, isShared, fc) {
			changed = true
		}
	}

	// GlobalFuncCalls: OpCallIndirect through unexported package globals
	// (same-package or cross-package generic reads).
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
		if !s.baseMaySusp[uid] && s.funcSigIdx.enabled && !isShared && rec.pkgPath != "runtime" {
			if gi, ok := s.sigIdxByKey[gc.SigKey]; ok && s.sigMaySusp[gi] {
				if s.setBase(uid, "funcsig:"+gc.SigKey, "sig:"+gc.SigKey) {
					changed = true
				}
			}
		}
	}

	// Dynamically reachable functions must conservatively test their callback sigs
	// and interface-receiver slots.
	if s.paramMeta.dynCalled[uid] {
		uIfaceMap := s.paramIface.funcSlots[uid]
		if mask := s.paramSuspMask[uid]; mask != 0 {
			for k := uint8(0); mask != 0 && k < 64; k++ {
				bit := uint64(1) << k
				if mask&bit == 0 || s.actualArgMaySusp[uid]&bit != 0 {
					mask &^= bit
					continue
				}
				mask &^= bit
				if slots := uIfaceMap[k]; len(slots) > 0 {
					for _, ref := range slots {
						if si, okS := s.slotID[ref.slotKey]; !okS || s.slotMaySusp[si] {
							nextPrefix := ""
							if okS {
								nextPrefix = "slot:"
							}
							if s.markParamArgSuspParts(uid, k, "iface:", ref.slotKey, nextPrefix, ref.slotKey) {
								changed = true
							}
							break
						}
					}
					continue
				}
				if suspSig, sk := s.paramSigIsSusp(uid, k); suspSig {
					if sk != "" {
						if s.markParamArgSuspParts(uid, k, "funcsig:", sk, "sig:", sk) {
							changed = true
						}
					} else if s.markParamArgSusp(uid, k, "param-cb-susp", "") {
						changed = true
					}
				}
			}
		}
		if fs.FactoryClosureSym != "" && fs.FactoryClosureParamMask != 0 {
			fMask := fs.FactoryClosureParamMask
			for k := uint8(0); fMask != 0 && k < 64; k++ {
				bit := uint64(1) << k
				if fMask&bit == 0 || s.actualArgMaySusp[uid]&bit != 0 {
					fMask &^= bit
					continue
				}
				fMask &^= bit
				if suspSig, sk := s.paramSigIsSusp(uid, k); suspSig {
					if sk != "" {
						if s.markParamArgSuspParts(uid, k, "funcsig:", sk, "sig:", sk) {
							changed = true
						}
					} else if s.markParamArgSusp(uid, k, "factory-param-susp", "") {
						changed = true
					}
				}
			}
		}
	}

	ms := s.baseMaySusp[uid] || (s.paramSuspMask[uid]&s.actualArgMaySusp[uid] != 0)
	if !ms && s.factoryOwner[uid] >= 0 && s.factoryOwnerMask[uid]&s.actualArgMaySusp[s.factoryOwner[uid]] != 0 {
		ms = true
	}
	if ms && !s.maySusp[uid] {
		s.maySusp[uid] = true
		if a.trace != nil && !s.baseMaySusp[uid] {
			if s.factoryOwner[uid] >= 0 {
				oid := s.factoryOwner[uid]
				if lbl, nextKey := s.lookupParamArgTrace(oid, s.factoryOwnerMask[uid]&s.actualArgMaySusp[oid]); lbl != "" {
					if nextKey != "" {
						a.trace.recordFuncEdge(fs.Sym, lbl, nextKey)
					} else {
						a.trace.recordFuncSeed(fs.Sym, lbl)
					}
				} else {
					a.trace.recordFuncSeed(fs.Sym, "factory-param-susp:"+s.reachFuncs[oid].fs.Sym)
				}
			} else if lbl, nextKey := s.lookupParamArgTrace(uid, s.paramSuspMask[uid]&s.actualArgMaySusp[uid]); lbl != "" {
				if nextKey != "" {
					a.trace.recordFuncEdge(fs.Sym, lbl, nextKey)
				} else {
					a.trace.recordFuncSeed(fs.Sym, lbl)
				}
			} else {
				a.trace.recordFuncSeed(fs.Sym, "param-cb-susp")
			}
		}
		changed = true
	}
	return changed
}

func (s *maySuspendSolver) buildResult() maySuspendResult {
	return maySuspendResult{
		maySusp:       s.maySusp,
		baseMaySusp:   s.baseMaySusp,
		paramSuspMask: s.paramSuspMask,
		slotMaySusp:   s.slotMaySusp,
		sigMaySusp:    s.sigMaySusp,
	}
}
