package ipa

import "github.com/xgo-dev/llgo/internal/goir"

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
	mode          effectSolveMode
	cr            *callResolution
	trace         *maySuspendTrace
	base          []bool
	actualArg     []uint64
	may           []bool
	slotMay       []bool
	sigMay        []bool
	paramArgLabel map[uint64]string
	paramArgNext  map[uint64]string
}

func (s *parametricEffectSolver) setBase(uid int, label, srcKey string) bool {
	if s.base[uid] {
		return false
	}
	s.base[uid] = true
	if s.trace != nil {
		if srcKey == "" {
			s.trace.recordFuncSeed(s.cr.reachFuncs[uid].fs.Sym, label)
		} else {
			s.trace.recordFuncEdge(s.cr.reachFuncs[uid].fs.Sym, label, srcKey)
		}
	}
	return true
}

func (s *parametricEffectSolver) paramSigHasEffect(uid int, pIdx uint8) (bool, string) {
	gi, sk, closed := s.cr.resolveParamSig(uid, pIdx)
	if !closed {
		return true, ""
	}
	return s.sigMay[gi], sk
}

// solveParametricEffect runs the unified parametric fixed-point solver over
// the shared callResolution view for either MayAtomic (effectModeAtomic) or
// MaySuspend (effectModeSuspend).
func (a *analyzeState) solveParametricEffect(
	mode effectSolveMode,
	cr *callResolution,
	loopsNoSusp []bool,
) parametricEffectResult {
	numFuncs := len(cr.reachFuncs)
	numSlots := len(cr.calledSlots)
	numSigs := len(cr.funcSigIdx.sigs)

	var tr *maySuspendTrace
	if mode == effectModeSuspend {
		tr = a.trace
	} else if a.diag != nil {
		tr = newMaySuspendTrace()
	}

	s := &parametricEffectSolver{
		mode:      mode,
		cr:        cr,
		trace:     tr,
		base:      make([]bool, numFuncs),
		actualArg: make([]uint64, numFuncs),
		may:       make([]bool, numFuncs),
		slotMay:   make([]bool, numSlots),
		sigMay:    make([]bool, numSigs),
	}

	s.initSeeds(loopsNoSusp)
	s.runFixpoint()
	return s.buildResult()
}

func (s *parametricEffectSolver) initSeeds(loopsNoSusp []bool) {
	cr := s.cr
	a := cr.a
	tr := s.trace

	for si, sl := range cr.calledSlots {
		if !cr.slotClosedUnderDynIface[si] {
			s.slotMay[si] = true
			if tr != nil {
				tr.recordSlotEdge(sl, "open-or-shared-iface:"+sl, "")
			}
			continue
		}
		targets := a.sortedSlotTargets[sl]
		if len(targets) == 0 && !a.slotHasEmbeddedDeleg[sl] && a.anyMissingReach {
			s.slotMay[si] = true
			if tr != nil {
				tr.recordSlotEdge(sl, "missing-reach-empty-slot", "")
			}
			continue
		}
		if unres := cr.slotUnresolved[si]; unres != "" {
			s.slotMay[si] = true
			if tr != nil {
				tr.recordSlotEdge(sl, "unindexed-target:"+unres, "")
			}
		}
	}
	for gi, sk := range cr.funcSigIdx.sigs {
		if cr.funcSigIdx.unknown[sk] {
			s.sigMay[gi] = true
			if tr != nil {
				why := "unknown-funcval-target"
				if cr.funcSigIdx.makeFuncUnknown[sk] {
					why = "makefunc-sig:" + sk
				}
				tr.recordSigEdge(sk, why, "")
			}
		}
	}

	for uid, rec := range cr.reachFuncs {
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
		if reason := cr.paramFailReason[uid]; reason != "" {
			s.setBase(uid, reason, "")
		}

		for _, c := range fs.DirectCalls {
			if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) || a.shouldDeferMakeMethodVal(rec.pkgPath, fs.Sym, c) {
				continue
			}
			if _, ok := cr.funcID[c]; !ok && !isArchSIMDIntrinsic(c) {
				s.setBase(uid, "unknown-callee:"+c, "")
			}
		}
		sOnly := cr.specialIfaceSlot[uid]
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" || sOnly[sl] {
				continue
			}
			if _, closed, reason := cr.resolveIfaceSlot(uid, sl); !closed {
				s.setBase(uid, reason, "")
			}
		}
		for _, gic := range fs.GlobalIfaceCalls {
			rg := cr.resolveGlobalIfaceCall(uid, gic)
			if rg.kind == globalIfaceNil || rg.kind == globalIfaceConcrete {
				continue
			}
			if _, closed, reason := cr.resolveIfaceSlot(uid, rg.slotKey); !closed {
				s.setBase(uid, reason, "")
			}
		}
		for _, sk := range fs.IndirectCallSigs {
			if sk == "" {
				continue
			}
			if _, kind, reason := cr.resolveIndirectSig(uid, sk); kind == indirectSigOpen {
				s.setBase(uid, reason, "")
			}
		}
		for _, gc := range fs.GlobalFuncCalls {
			rg := cr.resolveGlobalFuncCall(uid, gc)
			switch rg.kind {
			case globalFuncNil, globalFuncFactory:
			case globalFuncDirect:
				if _, okC := cr.funcID[rg.targetSym]; !okC && !isPureStdIntrinsic(rg.targetSym) && !isArchSIMDIntrinsic(rg.targetSym) {
					s.setBase(uid, "unknown-callee:"+rg.targetSym, "")
				}
			case globalFuncSig:
				if _, kind, reason := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigOpen {
					s.setBase(uid, reason, "")
				}
			}
		}
		if s.base[uid] {
			s.may[uid] = true
		}
	}
}

func (s *parametricEffectSolver) runFixpoint() {
	cr := s.cr
	tr := s.trace
	for changed := true; changed; {
		changed = false

		for si, sl := range cr.calledSlots {
			if s.slotMay[si] {
				continue
			}
			for _, tid := range cr.slotTargetIDs[si] {
				if s.may[tid] {
					s.slotMay[si] = true
					if tr != nil {
						tr.recordSlotEdge(sl, "call:"+cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym)
					}
					changed = true
					break
				}
			}
			if s.slotMay[si] {
				continue
			}
			for _, esi := range cr.slotDelegIDs[si] {
				if s.slotMay[esi] {
					s.slotMay[si] = true
					if tr != nil {
						tr.recordSlotEdge(sl, "iface:"+cr.calledSlots[esi], "slot:"+cr.calledSlots[esi])
					}
					changed = true
					break
				}
			}
		}

		for gi, sk := range cr.funcSigIdx.sigs {
			if s.sigMay[gi] {
				continue
			}
			for _, tid := range cr.funcSigIdx.targets[sk] {
				if s.may[tid] {
					s.sigMay[gi] = true
					if tr != nil {
						tr.recordSigEdge(sk, "call:"+cr.reachFuncs[tid].fs.Sym, "fn:"+cr.reachFuncs[tid].fs.Sym)
					}
					changed = true
					break
				}
			}
		}

		for uid, rec := range cr.reachFuncs {
			if s.stepFunc(uid, rec) {
				changed = true
			}
		}
	}
}

func (s *parametricEffectSolver) stepFunc(uid int, rec funcRecord) bool {
	cr := s.cr
	fs := rec.fs
	if isPureStdIntrinsic(fs.Sym) || (fs.IsDecl && isArchSIMDIntrinsic(fs.Sym)) {
		return false
	}
	if s.mode == effectModeAtomic && rec.pkgPath == "runtime" {
		return false
	}
	changed := false

	if !s.base[uid] {
		sOnly := cr.specialIfaceSlot[uid]
		for _, sl := range fs.IfaceCallSlots {
			if sl == "" || sOnly[sl] {
				continue
			}
			if si, closed, _ := cr.resolveIfaceSlot(uid, sl); closed && s.slotMay[si] {
				if s.setBaseParts(uid, "iface:", sl, "slot:", sl) {
					changed = true
				}
				break
			}
		}
		if !s.base[uid] {
			for _, gic := range fs.GlobalIfaceCalls {
				rg := cr.resolveGlobalIfaceCall(uid, gic)
				switch rg.kind {
				case globalIfaceNil:
				case globalIfaceConcrete:
					eff, lbl, tk := cr.ifaceSlotHasEffectForRecv(
						paramIfaceSlotRef{slotKey: rg.slotKey},
						rg.concreteRecv, s.may, s.slotMay,
					)
					if eff && s.setBase(uid, lbl, tk) {
						changed = true
					}
				case globalIfaceSlot:
					if si, closed, _ := cr.resolveIfaceSlot(uid, rg.slotKey); closed && s.slotMay[si] {
						if s.setBaseParts(uid, "iface:", rg.slotKey, "slot:", rg.slotKey) {
							changed = true
						}
					}
				}
				if s.base[uid] {
					break
				}
			}
		}
		if !s.base[uid] {
			for _, sk := range fs.IndirectCallSigs {
				if sk == "" {
					continue
				}
				if gi, kind, _ := cr.resolveIndirectSig(uid, sk); kind == indirectSigClosed && s.sigMay[gi] {
					if s.setBaseParts(uid, "funcsig:", sk, "sig:", sk) {
						changed = true
					}
					break
				}
			}
		}
		if !s.base[uid] {
			for _, cid := range cr.factoryConflictCalle[uid] {
				if s.may[cid] {
					csym := cr.reachFuncs[cid].fs.Sym
					if s.setBaseParts(uid, "call:", csym, "fn:", csym) {
						changed = true
					}
					break
				}
			}
		}
	}

	peMap := cr.paramMeta.paramEdgeCallees[uid]
	for _, c := range fs.DirectCalls {
		if c == "" || isPureStdIntrinsic(c) || goir.IsNoReturnTrapSym(c) {
			continue
		}
		cid, ok := cr.funcID[c]
		if !ok || peMap[cid] {
			continue
		}
		if s.base[cid] && s.setBaseParts(uid, "call:", c, "fn:", c) {
			changed = true
		}
		if pm := cr.paramMask[cid]; pm != 0 {
			if ch, _ := s.applyCalleeParamArgs(uid, cid, c, goir.ParamCallEdge{Callee: c}, pm); ch {
				changed = true
			}
		}
	}

	stepDirectEdge := func(callee string, e goir.ParamCallEdge) {
		cid, ok := cr.funcID[callee]
		if !ok {
			if !isPureStdIntrinsic(callee) && !isArchSIMDIntrinsic(callee) && s.setBaseParts(uid, "unknown-callee:", callee, "", "") {
				changed = true
			}
			return
		}
		if s.base[cid] && s.setBaseParts(uid, "call:", callee, "fn:", callee) {
			changed = true
		}
		if mask := cr.paramMask[cid]; mask != 0 {
			if ch, _ := s.applyCalleeParamArgs(uid, cid, callee, e, mask); ch {
				changed = true
			}
		}
		if c1Sym := cr.reachFuncs[cid].fs.FactoryClosureSym; c1Sym != "" {
			if c1ID, okC1 := cr.funcID[c1Sym]; okC1 && cr.factoryOwner[c1ID] == cid {
				if s.feedFactoryArgs(uid, cid, cr.factoryOwnerMask[c1ID], e) {
					changed = true
				}
			}
		}
	}
	for _, e := range fs.ParamCallEdges {
		stepDirectEdge(e.Callee, e)
	}
	for _, fc := range fs.FactoryClosureCalls {
		if s.stepFactoryCallSite(uid, fc) {
			changed = true
		}
	}
	for _, gc := range fs.GlobalFuncCalls {
		rg := cr.resolveGlobalFuncCall(uid, gc)
		switch rg.kind {
		case globalFuncNil:
		case globalFuncDirect:
			stepDirectEdge(rg.targetSym, rg.callArgs)
		case globalFuncFactory:
			if s.stepFactoryCallSite(uid, rg.factorySite) {
				changed = true
			}
		case globalFuncSig:
			if !s.base[uid] {
				if gi, kind, _ := cr.resolveIndirectSig(uid, rg.sigKey); kind == indirectSigClosed && s.sigMay[gi] {
					if s.setBaseParts(uid, "funcsig:", rg.sigKey, "sig:", rg.sigKey) {
						changed = true
					}
				}
			}
		}
	}

	if cr.paramMeta.dynCalled[uid] {
		uIfaceMap := cr.paramIface.funcSlots[uid]
		if mask := cr.paramMask[uid]; mask != 0 {
			for k := uint8(0); mask != 0 && k < 64; k++ {
				bit := uint64(1) << k
				if mask&bit == 0 || s.actualArg[uid]&bit != 0 {
					mask &^= bit
					continue
				}
				mask &^= bit
				if slots := uIfaceMap[k]; len(slots) > 0 {
					for _, ref := range slots {
						if si, okS := cr.slotID[ref.slotKey]; !okS || s.slotMay[si] {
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

	ms := s.base[uid] || (cr.paramMask[uid]&s.actualArg[uid] != 0)
	if !ms && cr.factoryOwner[uid] >= 0 && cr.factoryOwnerMask[uid]&s.actualArg[cr.factoryOwner[uid]] != 0 {
		ms = true
	}
	if ms && !s.may[uid] {
		s.may[uid] = true
		if s.trace != nil && !s.base[uid] {
			if cr.factoryOwner[uid] >= 0 {
				oid := cr.factoryOwner[uid]
				if lbl, nextKey := s.lookupParamArgTrace(oid, cr.factoryOwnerMask[uid]&s.actualArg[oid]); lbl != "" {
					if nextKey != "" {
						s.trace.recordFuncEdge(fs.Sym, lbl, nextKey)
					} else {
						s.trace.recordFuncSeed(fs.Sym, lbl)
					}
				} else {
					s.trace.recordFuncSeed(fs.Sym, "factory-param-susp:"+cr.reachFuncs[oid].fs.Sym)
				}
			} else if lbl, nextKey := s.lookupParamArgTrace(uid, cr.paramMask[uid]&s.actualArg[uid]); lbl != "" {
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
		paramMask: s.cr.paramMask,
		actualArg: s.actualArg,
		slotMay:   s.slotMay,
		sigMay:    s.sigMay,
		trace:     s.trace,
	}
}
